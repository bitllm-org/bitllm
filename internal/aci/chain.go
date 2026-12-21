package aci

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// App is a dstack app whose operator publishes the compose hashes it may run
// in an app contract on chain, the list dstack's KMS itself checks before it
// gives the app its keys. A build of the app is accepted without a release
// naming it when it boots one of the OS images listed here, under that app ID
// and that KMS, and the contract lists its compose hash at the time of the
// check. So the operator can roll out a new build without one, but only in
// public: every change to the list is a transaction anyone can read.
type App struct {
	Name  string
	AppID string    // the app contract's address, hex without 0x, as the app-id event records it
	KMS   string    // the KMS root public key the key-provider event names
	OS    []OSImage // dstack OS images accepted for it; the compose is what changes often
}

// OSImage is one dstack OS image, as MRTD, RTMR1 and RTMR2 measure it.
type OSImage struct {
	Name  string
	MRTD  string
	RTMR1 string
	RTMR2 string
}

// Allowlist answers whether an app contract lists a compose hash.
type Allowlist interface {
	ComposeAllowed(ctx context.Context, appID, compose string) (bool, error)
}

// Trust says why a verified build was accepted.
const (
	TrustReviewed = "reviewed" // a release (or the operator's --tee-policy) lists it
	TrustOnchain  = "onchain"  // its app's contract lists it; no release has reviewed it
)

// chainGrace is how long the other endpoints have to answer once a quorum has.
const chainGrace = time.Second

// allowedComposeHashes(bytes32), keccak256 selector. This is the epoch 0 row
// of DstackApp's list. An upgraded contract keeps rows per app epoch and its
// KMS takes a hash any row up to the current epoch allows; revoking one clears
// every row, 0 included (DstackApp.sol, _setAtEpochs). So a hash epoch 0
// lists is one the KMS accepts, and a build listed only in a later epoch is
// refused here until a release reviews it: stricter, never looser.
const selAllowedComposeHashes = "2f6622e5"

// BaseRPCs are public Base mainnet (chain 8453) endpoints run by different
// operators.
var BaseRPCs = []string{
	"https://mainnet.base.org",
	"https://base-rpc.publicnode.com",
	"https://1rpc.io/base",
	"https://base.drpc.org",
	"https://base-mainnet.public.blastapi.io",
}

// ChainAllowlist reads an app contract through several RPC endpoints at once.
// One endpoint could lie, so it takes Quorum answers that the hash is listed
// and none that it is not; endpoints that fail or time out are left out. Fewer
// than Quorum answers is an error, and the caller refuses the build.
type ChainAllowlist struct {
	RPCs   []string
	Quorum int
	Client *http.Client
}

// EthereumRPCs are public Ethereum mainnet (chain 1) endpoints run by
// different operators.
var EthereumRPCs = []string{
	"https://ethereum-rpc.publicnode.com",
	"https://eth.llamarpc.com",
	"https://1rpc.io/eth",
	"https://eth.drpc.org",
	"https://cloudflare-eth.com",
}

// AppChains reads each app's allowlist on the chain its contract lives on,
// keyed by app ID. An app it does not know is an error, so the build is
// refused.
type AppChains map[string]Allowlist

func (c AppChains) ComposeAllowed(ctx context.Context, appID, compose string) (bool, error) {
	a, ok := c[appID]
	if !ok {
		return false, fmt.Errorf("aci: no chain known for app 0x%s", appID)
	}
	return a.ComposeAllowed(ctx, appID, compose)
}

// DefaultChain is the allowlist a node uses: each of phalaApps on its own
// chain, two endpoints must agree.
var DefaultChain Allowlist = AppChains{
	phalaBaseApp: &ChainAllowlist{RPCs: BaseRPCs, Quorum: 2},
	phalaEthApp:  &ChainAllowlist{RPCs: EthereumRPCs, Quorum: 2},
}

func (c *ChainAllowlist) ComposeAllowed(ctx context.Context, appID, compose string) (bool, error) {
	if len(appID) != 40 || len(compose) != 64 {
		return false, errors.New("aci: bad app id or compose hash")
	}
	if _, err := hex.DecodeString(appID + compose); err != nil {
		return false, errors.New("aci: bad app id or compose hash")
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	call, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "eth_call",
		"params": []any{map[string]string{"to": "0x" + appID, "data": "0x" + selAllowedComposeHashes + compose}, "latest"},
	})
	type answer struct {
		listed bool
		err    error
	}
	quorum := max(c.Quorum, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan answer, len(c.RPCs))
	for _, u := range c.RPCs {
		go func() {
			listed, err := ethCallBool(ctx, client, u, call)
			answers <- answer{listed, err}
		}()
	}
	// Once a quorum says listed, the rest get a short grace to say otherwise.
	// A slow endpoint is left out: its answer could only refuse the build.
	var grace <-chan time.Time
	yes, no := 0, 0
	var errs []string
collect:
	for range c.RPCs {
		var a answer
		select {
		case a = <-answers:
		case <-grace:
			break collect
		}
		switch {
		case a.err != nil:
			errs = append(errs, a.err.Error())
		case a.listed:
			yes++
		default:
			no++
		}
		if no > 0 {
			return false, nil
		}
		if yes == quorum {
			grace = time.After(chainGrace)
		}
	}
	if yes < quorum {
		return false, fmt.Errorf("aci: could not read the app's on-chain allowlist (%d of %d endpoints said listed, need %d): %s", yes, len(c.RPCs), quorum, strings.Join(errs, "; "))
	}
	return true, nil
}

// ethCallBool posts one eth_call and reads a bool result.
func ethCallBool(ctx context.Context, client *http.Client, url string, call []byte) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(call))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%s: status %d", url, resp.StatusCode)
	}
	var r struct {
		Result string          `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r); err != nil {
		return false, fmt.Errorf("%s: %w", url, err)
	}
	if len(r.Error) > 0 && string(r.Error) != "null" {
		return false, fmt.Errorf("%s: rpc error", url)
	}
	switch r.Result {
	case "0x" + strings.Repeat("0", 63) + "1":
		return true, nil
	case "0x" + strings.Repeat("0", 64):
		return false, nil
	}
	return false, fmt.Errorf("%s: unexpected result %.80q", url, r.Result)
}

// matchApp returns the app in apps the measured build belongs to, or nil.
func matchApp(apps []App, m Measurements, ev rtmr3) *App {
	for i := range apps {
		a := &apps[i]
		if a.AppID == "" || a.AppID != ev.appID || ev.keyProvider != `{"name":"kms","id":"`+a.KMS+`"}` {
			continue
		}
		for _, os := range a.OS {
			if os.MRTD == m.MRTD && os.RTMR1 == m.RTMR1 && os.RTMR2 == m.RTMR2 {
				return a
			}
		}
	}
	return nil
}
