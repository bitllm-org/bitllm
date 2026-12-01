package node

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	p2pproto "github.com/libp2p/go-libp2p/core/protocol"
)

const msgSealedOnly = "this server takes only chat requests sealed to its TEE (end-to-end encrypted); update bitllm to use it"

// sealedHeaders keeps the E2EE v2 headers of a peer's request, and returns
// nil unless all five are there and look right.
func sealedHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(aci.HeaderNames))
	for _, k := range aci.HeaderNames {
		v, ok := h[k]
		if !ok || !aci.ValidHeaderValue(k, v) {
			return nil
		}
		out[k] = v
	}
	return out
}

// aciGap spaces the attestation reports this server fetches for peers: each
// one makes the TEE produce a hardware quote.
const aciGap = 200 * time.Millisecond

// handleACI fetches a fresh attestation report from our upstream for a peer's
// nonce. The report is public, and the nonce makes it unusable for anyone else.
func (n *Node) handleACI(s network.Stream) {
	defer s.Close()
	remote := s.Conn().RemotePeer()
	reply := func(status int, msg string) {
		b, _ := json.Marshal(inferHdr{Status: status, Error: msg})
		s.Write(append(b, '\n'))
	}
	if n.cfg.Deny[remote] {
		reply(403, msgDenied)
		return
	}
	s.SetReadDeadline(time.Now().Add(readTimeout))
	line, err := bufio.NewReaderSize(io.LimitReader(s, 512), 512).ReadSlice('\n')
	s.SetReadDeadline(time.Time{})
	var req struct {
		Nonce string `json:"nonce"`
	}
	if err != nil || json.Unmarshal(line, &req) != nil || !lowerHex64(req.Nonce) {
		reply(400, "bad request")
		return
	}
	n.aciMu.Lock()
	wait := time.Until(n.aciLast.Add(aciGap))
	if wait > time.Second {
		n.aciMu.Unlock()
		reply(429, msgBusy)
		return
	}
	n.aciLast = time.Now().Add(max(wait, 0))
	n.aciMu.Unlock()
	time.Sleep(max(wait, 0))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hr, _ := http.NewRequestWithContext(ctx, "GET", n.cfg.Upstream+"/aci/attestation?nonce="+req.Nonce, nil)
	n.upstreamAuth(hr)
	resp, err := n.http.Do(hr)
	if err != nil {
		reply(502, msgUpstream)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, aci.MaxReport+1))
	if err != nil || resp.StatusCode != 200 || len(body) > aci.MaxReport {
		reply(502, msgUpstream)
		return
	}
	reply(200, "")
	s.Write(body)
}

func lowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// attest asks peer p for a fresh report on our nonce and verifies it.
func (n *Node) attest(ctx context.Context, p peer.ID, model string) (*aci.Verified, error) {
	n.addRelayPaths(p)
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	s, err := n.host.NewStream(network.WithAllowLimitedConn(ctx, "aci"), p, p2pproto.ID(protocol.ACIProto))
	if err != nil {
		return nil, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { s.Reset() })
	defer stop()
	nonce := randomHex32()
	b, _ := json.Marshal(map[string]string{"nonce": nonce})
	if _, err := s.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	s.CloseWrite()
	r := bufio.NewReaderSize(io.LimitReader(s, aci.MaxReport+4096), 4096)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	var hdr inferHdr
	if err := json.Unmarshal(line, &hdr); err != nil {
		return nil, err
	}
	if hdr.Status != 200 {
		return nil, &peerError{hdr.Status, cleanPeerText(hdr.Error, maxPeerText)}
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	v, err := verifyReport(raw, nonce, aci.DefaultPolicy.With(n.cfg.TEEPolicy))
	if err != nil {
		return nil, &untrustedTEE{err}
	}
	return v, nil
}

// verifyReport checks a report against pol: the builds this release trusts and
// the ones the operator added (--tee-policy). Tests swap it, having no TDX
// hardware.
var verifyReport = func(raw []byte, nonce string, pol aci.Policy) (*aci.Verified, error) {
	now := time.Now()
	v, err := aci.Verify(raw, nonce, now, pol)
	if err != nil {
		return nil, err
	}
	if v.TCB, err = aci.CheckTCB(raw, now, nil); err != nil {
		return nil, err
	}
	return v, nil
}

// teeRecheck is how long a verified TEE key is used before a fresh report,
// and teeRetry how long a server whose report failed is left alone.
const (
	teeRecheck = time.Hour
	teeRetry   = time.Minute
)

// teeKey is what the last report through one server showed: a verified key,
// or why it could not be verified.
type teeKey struct {
	v    *aci.Verified
	err  error
	when time.Time
}

func (k teeKey) fresh(now time.Time) bool {
	if k.err != nil {
		return now.Sub(k.when) < teeRetry
	}
	return now.Before(k.v.NotAfter) && now.Sub(k.when) < teeRecheck
}

// untrustedTEE is a report that arrived and did not verify, as opposed to one
// that could not be fetched.
type untrustedTEE struct{ err error }

func (e *untrustedTEE) Error() string { return e.err.Error() }
func (e *untrustedTEE) Unwrap() error { return e.err }

// teeKeyOf returns the verified key of the TEE behind server p, from cache or
// from a fresh report through p. Each server is checked by itself: two servers
// of one model name may sit in front of different TEEs, and what a server
// announces is only its claim. One report per server is fetched at a time, and
// requests that arrive meanwhile wait for it, so a burst costs the server one
// hardware quote. Only a report that fails to verify is held against a server;
// one that could not be fetched is tried again by the next request.
func (n *Node) teeKeyOf(ctx context.Context, p peer.ID, offer string) (*aci.Verified, error) {
	var mine chan struct{}
	for mine == nil {
		now := time.Now()
		n.aciMu.Lock()
		if k, ok := n.teeKeys[p]; ok && k.fresh(now) {
			if k.err == nil {
				n.noteTEE(offer, k)
			}
			n.aciMu.Unlock()
			return k.v, k.err
		}
		wait, busy := n.teeBusy[p]
		if !busy {
			if n.teeBusy == nil {
				n.teeBusy = map[peer.ID]chan struct{}{}
			}
			mine = make(chan struct{})
			n.teeBusy[p] = mine
		}
		n.aciMu.Unlock()
		if busy {
			select {
			case <-wait:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	v, err := n.attest(ctx, p, offer)
	now := time.Now()
	var bad *untrustedTEE
	n.aciMu.Lock()
	delete(n.teeBusy, p)
	close(mine)
	if err == nil || errors.As(err, &bad) {
		if n.teeKeys == nil {
			n.teeKeys = map[peer.ID]teeKey{}
		}
		if len(n.teeKeys) >= maxPeers {
			for id, old := range n.teeKeys {
				if !old.fresh(now) {
					delete(n.teeKeys, id)
				}
			}
		}
		k := teeKey{v, err, now}
		if len(n.teeKeys) < maxPeers {
			n.teeKeys[p] = k
		}
		if err == nil {
			n.noteTEE(offer, k)
		}
	}
	n.aciMu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("TEE report for %s via %s: %v", offer, p, err)
		}
		return nil, err
	}
	log.Printf("verified the TEE behind %s at %s: build %s, keyset %.24s…, Intel TCB %s, valid until %s", offer, p, v.RepoCommit, v.Digest, tcbOr(v.TCB), v.NotAfter.Format(time.DateOnly))
	return v, nil
}

// noteTEE records, for GET /status, the TEE a request for offer is sealed to.
// The caller holds aciMu.
func (n *Node) noteTEE(offer string, k teeKey) {
	if n.teeLast == nil {
		n.teeLast = map[string]teeKey{}
	}
	if _, known := n.teeLast[offer]; known || len(n.teeLast) < protocol.MaxPeers {
		n.teeLast[offer] = k
	}
}

// teeHeader is the response header that says what an answer was sealed to.
const teeHeader = "X-BitLLM-TEE"

// teeSummary is the X-BitLLM-TEE value for an answer sealed to v.
func teeSummary(v *aci.Verified) string {
	return fmt.Sprintf("verified; e2ee=v2; tcb=%s; build=%s; compose=%s; keyset=%s; valid_until=%s",
		tcbOr(v.TCB), v.RepoCommit, v.ComposeHash, v.Digest, v.NotAfter.UTC().Format(time.RFC3339))
}

func tcbOr(s string) string {
	if s == "" {
		return aci.TCBUnchecked
	}
	return s
}

// teeStatus lists, per end-to-end encrypted model, the TEE this client last
// verified, for GET /status.
func (n *Node) teeStatus() map[string]any {
	n.aciMu.Lock()
	defer n.aciMu.Unlock()
	out := map[string]any{}
	now := time.Now()
	for model, k := range n.teeLast {
		if !now.Before(k.v.NotAfter) {
			delete(n.teeLast, model) // its key expired: nothing is sealed to it any more
			continue
		}
		out[model] = map[string]any{
			"verified":    true,
			"checked_at":  k.when.UTC().Format(time.RFC3339),
			"build":       k.v.RepoCommit,
			"compose":     k.v.ComposeHash,
			"keyset":      k.v.Digest,
			"valid_until": k.v.NotAfter.UTC().Format(time.RFC3339),
			"e2ee":        "v2",
			"tcb":         tcbOr(k.v.TCB),
		}
	}
	return out
}

// sealRequest seals a chat request body for model and returns it with the
// session that opens the answer.
func sealRequest(v *aci.Verified, model string, body []byte) ([]byte, *aci.Session, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil {
		return nil, nil, err
	}
	sess, err := aci.NewSession(v, model, time.Now())
	if err != nil {
		return nil, nil, err
	}
	doc["model"] = model // the name its servers know, without the tee/ prefix
	if err := sess.SealChat(doc); err != nil {
		return nil, nil, err
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(doc); err != nil {
		return nil, nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), sess, nil
}

// openWriter opens a sealed answer on its way to the local client. A field
// that does not open stops the answer: err says why.
type openWriter struct {
	http.ResponseWriter
	sess   *aci.Session
	stream bool
	buf    []byte
	err    error
}

func (o *openWriter) Write(b []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	if !o.stream {
		// pipePeer writes a buffered answer once, whole.
		out, err := o.sess.OpenBody(b)
		if err != nil {
			o.err = err
			return 0, err
		}
		if _, err := o.ResponseWriter.Write(out); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	o.buf = append(o.buf, b...)
	for {
		i := bytes.IndexByte(o.buf, '\n')
		if i < 0 {
			break
		}
		out, err := o.sess.OpenSSELine(o.buf[:i+1])
		if err != nil {
			o.err = err
			return 0, err
		}
		if len(out) > 0 {
			if _, err := o.ResponseWriter.Write(out); err != nil {
				return 0, err
			}
		}
		o.buf = o.buf[i+1:]
	}
	return len(b), nil
}

func (o *openWriter) Flush() {
	if f, ok := o.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// sealedModel reads a model name as a local client asks for it: the name this
// node lists it under, the name its servers know, and whether every request for
// it must be sealed to a TEE. The client says so with the tee/ prefix, so
// whether a prompt may leave in the clear never depends on what a peer claims.
func sealedModel(asked string) (offer, wire string, sealed bool) {
	if legacySealed[asked] {
		asked = protocol.SealedPrefix + asked
	}
	wire, sealed = strings.CutPrefix(asked, protocol.SealedPrefix)
	return asked, wire, sealed
}

// offered is a peer's announce as this node uses it: a model the peer serves
// only sealed is listed as tee/<model>. Every later choice (who may answer a
// request, what GET /v1/models and GET /network list) then keeps the sealed and
// the plain servers of one model name apart.
func offered(a protocol.Announce) protocol.Announce {
	var out []string
	for i, m := range a.Models {
		if slices.Contains(a.Sealed, m) || legacySealed[m] {
			if out == nil {
				out = slices.Clone(a.Models)
			}
			out[i] = protocol.SealedPrefix + m
		}
	}
	if out != nil {
		a.Models = out
	}
	return a
}

// What GET /v1/models says about who can read a model's requests, so nobody
// mistakes one kind for the other.
const (
	// The gateway seals every request's messages to a TEE it verified; no
	// relay or operator can read them, or the answer. Tool definitions and
	// tool calls are not sealed (E2EE v2), which X-BitLLM-TEE flags as
	// tools=unsealed. Private is all it means: the answer is not proven to
	// be the TEE's, since the TEE's signed receipts are not checked yet.
	privacyTEE = "tee-e2ee"
	// The node that serves the model reads the request, like any API
	// provider: you trust its operator.
	privacyOperator = "operator-trusted"
)

func privacyOf(offer string) string {
	if strings.HasPrefix(offer, protocol.SealedPrefix) {
		return privacyTEE
	}
	return privacyOperator
}

// legacySealed are the sealed models of v0.6, which named them in the program:
// its servers do not announce them as sealed, and its users ask for them
// without the prefix. Both keep working. Nothing is added here: a server says
// what it seals in its announce.
var legacySealed = map[string]bool{
	"phala/deepseek-v4.1-flash-1017-uncensored": true,
}

func teeErr(err error) string {
	return fmt.Sprintf("could not verify the TEE that serves this model, so nothing was sent: %v", err)
}

func randomHex32() string {
	b := make([]byte, 32)
	crand.Read(b)
	return hex.EncodeToString(b)
}
