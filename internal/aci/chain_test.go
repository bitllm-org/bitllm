package aci

import (
	"context"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeChain struct {
	listed bool
	err    error
	calls  []string
}

func (f *fakeChain) ComposeAllowed(_ context.Context, appID, compose string) (bool, error) {
	f.calls = append(f.calls, appID+" "+compose)
	return f.listed, f.err
}

const compose9bbd127 = "e9d893dc8e30a91fab7bda1563419301fe625b85309f34c1ee4363c100c99ace"

// verify9bbd127 checks the saved 9bbd127 report against pol.
func verify9bbd127(t *testing.T, pol Policy) (*Verified, error) {
	t.Helper()
	raw, err := os.ReadFile("testdata/redpill-attestation-9bbd127.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation-9bbd127.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation-9bbd127.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	return Verify(raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0), pol)
}

// unreviewed is the default policy without the reviewed builds: what a
// release sees of a build Phala rolled out after it.
func unreviewed(c Allowlist) Policy {
	return Policy{Apps: DefaultPolicy.Apps, Chain: c}
}

func TestOnchainAcceptsListedBuild(t *testing.T) {
	c := &fakeChain{listed: true}
	v, err := verify9bbd127(t, unreviewed(c))
	if err != nil {
		t.Fatal(err)
	}
	if v.Trust != TrustOnchain || v.App != "Phala private-ai-gateway" || v.KeyV21 == nil {
		t.Fatalf("trust %q app %q", v.Trust, v.App)
	}
	if len(c.calls) != 1 || c.calls[0] != "89c51ab856bee41efe78c40309a4deb277a02a0f "+compose9bbd127 {
		t.Fatalf("calls %v", c.calls)
	}
}

func TestReviewedBuildSkipsChain(t *testing.T) {
	c := &fakeChain{err: errors.New("must not be asked")}
	v, err := verify9bbd127(t, DefaultPolicy.With(Policy{Chain: c}))
	if err != nil {
		t.Fatal(err)
	}
	if v.Trust != TrustReviewed || len(c.calls) != 0 {
		t.Fatalf("trust %q calls %v", v.Trust, c.calls)
	}
}

func TestOnchainRefusals(t *testing.T) {
	wrongApp := unreviewed(&fakeChain{listed: true})
	wrongApp.Apps = []App{DefaultPolicy.Apps[0]}
	wrongApp.Apps[0].AppID = strings.Repeat("11", 20)
	wrongKMS := unreviewed(&fakeChain{listed: true})
	wrongKMS.Apps = []App{DefaultPolicy.Apps[0]}
	wrongKMS.Apps[0].KMS = "00"
	wrongOS := unreviewed(&fakeChain{listed: true})
	wrongOS.Apps = []App{DefaultPolicy.Apps[0]}
	wrongOS.Apps[0].OS = []OSImage{{MRTD: "00", RTMR1: "00", RTMR2: "00"}}
	strict := unreviewed(&fakeChain{listed: true})
	strict.ReviewedOnly = true
	for name, tc := range map[string]struct {
		pol  Policy
		want string
	}{
		"not listed":    {unreviewed(&fakeChain{listed: false}), "not on Phala private-ai-gateway's on-chain allowlist"},
		"chain down":    {unreviewed(&fakeChain{err: errors.New("rpc down")}), "rpc down"},
		"no chain":      {unreviewed(nil), "no chain"},
		"reviewed only": {strict, "not on the accepted list"},
		"other app":     {wrongApp, "not on the accepted list"},
		"other KMS":     {wrongKMS, "not on the accepted list"},
		"other OS":      {wrongOS, "not on the accepted list"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verify9bbd127(t, tc.pol); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			if c, ok := tc.pol.Chain.(*fakeChain); ok && name != "not listed" && name != "chain down" && len(c.calls) != 0 {
				t.Fatalf("chain asked: %v", c.calls)
			}
		})
	}
}

func rpcServer(t *testing.T, result string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if result == "" {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + result + `"}`))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestChainAllowlistQuorum(t *testing.T) {
	yes := "0x" + strings.Repeat("0", 63) + "1"
	no := "0x" + strings.Repeat("0", 64)
	for name, tc := range map[string]struct {
		results []string
		listed  bool
		err     bool
	}{
		"two agree":        {[]string{yes, yes, ""}, true, false},
		"one answer":       {[]string{yes, "", ""}, false, true},
		"one says no":      {[]string{yes, yes, no}, false, false},
		"all no":           {[]string{no, no}, false, false},
		"garbage is error": {[]string{yes, "0x1234"}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := &ChainAllowlist{Quorum: 2}
			for _, r := range tc.results {
				c.RPCs = append(c.RPCs, rpcServer(t, r))
			}
			listed, err := c.ComposeAllowed(context.Background(), "89c51ab856bee41efe78c40309a4deb277a02a0f", compose9bbd127)
			if listed != tc.listed || (err != nil) != tc.err {
				t.Fatalf("listed %v err %v", listed, err)
			}
		})
	}
	if _, err := (&ChainAllowlist{Quorum: 1}).ComposeAllowed(context.Background(), "zz", compose9bbd127); err == nil {
		t.Fatal("bad app id accepted")
	}
}

// TestMatchAppExactKeyProvider: the key-provider payload must be exactly the
// one the OS writes for the App's KMS.
func TestMatchAppExactKeyProvider(t *testing.T) {
	a := DefaultPolicy.Apps[0]
	m := Measurements{MRTD: a.OS[0].MRTD, RTMR1: a.OS[0].RTMR1, RTMR2: a.OS[0].RTMR2}
	good := `{"name":"kms","id":"` + a.KMS + `"}`
	for kp, want := range map[string]bool{
		good: true,
		`{"name":"kms","id":"` + a.KMS + `","x":1}`:                      false,
		`{"name":"KMS","id":"` + a.KMS + `"}`:                            false,
		`{"id":"` + a.KMS + `","name":"kms"}`:                            false,
		`{"name":"kms","id":"` + a.KMS + `","name":"kms","id":"` + a.KMS: false,
		"": false,
	} {
		if got := matchApp(DefaultPolicy.Apps, m, rtmr3{appID: a.AppID, keyProvider: kp}) != nil; got != want {
			t.Errorf("key-provider %.60q: match %v, want %v", kp, got, want)
		}
	}
	if matchApp([]App{{OS: a.OS, KMS: a.KMS}}, m, rtmr3{keyProvider: good}) != nil {
		t.Error("empty app id matched")
	}
}

// TestReplayRefusesLateAppEvents: on dstack 0.5 the app can extend RTMR3
// itself, so an app-id or key-provider after system-ready is refused even
// when the log replays.
func TestReplayRefusesLateAppEvents(t *testing.T) {
	raw, err := os.ReadFile("testdata/redpill-attestation-9bbd127.json")
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	if err := json.Unmarshal([]byte(r.Attestation.Evidence.EventLog), &events); err != nil {
		t.Fatal(err)
	}
	replay := func(evs []map[string]any) ([]byte, string) {
		rtmr := make([]byte, 48)
		for _, e := range evs {
			if e["imr"].(float64) != 3 {
				continue
			}
			d, _ := hex.DecodeString(e["digest"].(string))
			x := sha512.Sum384(append(rtmr, d...))
			rtmr = x[:]
		}
		b, _ := json.Marshal(evs)
		return rtmr, string(b)
	}
	if want, log := replay(events); true {
		if ev, err := replayRTMR3(log, want); err != nil || ev.appID == "" || ev.keyProvider == "" {
			t.Fatalf("saved log: %v %+v", err, ev)
		}
	}
	for _, name := range []string{"app-id", "key-provider", "compose-hash"} {
		payload := hex.EncodeToString([]byte("forged"))
		h := sha512.New384()
		binary.Write(h, binary.LittleEndian, uint32(0x08000001))
		h.Write([]byte(":" + name + ":forged"))
		late := map[string]any{"imr": 3.0, "event_type": float64(0x08000001), "digest": hex.EncodeToString(h.Sum(nil)), "event": name, "event_payload": payload}
		want, log := replay(append(append([]map[string]any{}, events...), late))
		if _, err := replayRTMR3(log, want); err == nil || !strings.Contains(err.Error(), "two "+name) && !strings.Contains(err.Error(), "after system-ready") {
			t.Fatalf("%s after system-ready: %v", name, err)
		}
	}
}

const composeA4b52d3 = "13af36ec0cfa0862bed46d765e7a0a9e2a77e18e91f084922677b250cb146641"

// verifyA4b52d3 checks the saved report of the first build on Phala's
// Ethereum app (gateway-stable-2026-12-19, dstack-0.6.7) against pol.
func verifyA4b52d3(t *testing.T, pol Policy) (*Verified, error) {
	t.Helper()
	raw, err := os.ReadFile("testdata/redpill-attestation-a4b52d3.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation-a4b52d3.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation-a4b52d3.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	return Verify(raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0), pol)
}

func TestVerifyGatewayA4b52d3Report(t *testing.T) {
	v, err := verifyA4b52d3(t, DefaultPolicy.With(Policy{Chain: &fakeChain{err: errors.New("must not be asked")}}))
	if err != nil {
		t.Fatal(err)
	}
	if v.Trust != TrustReviewed || v.ComposeHash != composeA4b52d3 || !strings.HasPrefix(v.RepoCommit, "a4b52d3") {
		t.Fatalf("trust %q commit %s compose %s", v.Trust, v.RepoCommit, v.ComposeHash)
	}
}

// A later build on the Ethereum app is read from that app's contract on
// Ethereum, never from the Base one.
func TestOnchainEthereumApp(t *testing.T) {
	base, eth := &fakeChain{err: errors.New("wrong chain")}, &fakeChain{listed: true}
	v, err := verifyA4b52d3(t, unreviewed(AppChains{phalaBaseApp: base, phalaEthApp: eth}))
	if err != nil {
		t.Fatal(err)
	}
	if v.Trust != TrustOnchain || v.App != "Phala private-ai-gateway (Ethereum)" || len(base.calls) != 0 {
		t.Fatalf("trust %q app %q base calls %v", v.Trust, v.App, base.calls)
	}
	if len(eth.calls) != 1 || eth.calls[0] != phalaEthApp+" "+composeA4b52d3 {
		t.Fatalf("calls %v", eth.calls)
	}
	if _, err := verifyA4b52d3(t, unreviewed(AppChains{phalaBaseApp: &fakeChain{listed: true}})); err == nil {
		t.Fatal("accepted an app with no chain")
	}
}

func TestDefaultChainCoversEveryApp(t *testing.T) {
	chains := DefaultChain.(AppChains)
	for _, a := range phalaApps {
		if chains[a.AppID] == nil {
			t.Errorf("no chain for %s", a.Name)
		}
	}
}
