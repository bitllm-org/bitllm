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
	"strconv"
	"strings"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	p2pproto "github.com/libp2p/go-libp2p/core/protocol"
)

const msgSealedOnly = "this server takes only chat requests sealed to its TEE (end-to-end encrypted). Ask your own node for the model by its tee/ name; if GET /v1/models lists no such name, run bitllm update first"

// msgOldServer is what a client says of a sealed server whose bitllm predates
// E2EE v2.1: that server drops the request key, a header it does not know, and
// refuses the request as not sealed. The client sends nothing weaker instead.
const msgOldServer = "this server runs a bitllm too old to pass on a request sealed with E2EE v2.1, which its TEE takes; its owner must update bitllm. Nothing was sent in a weaker form"

// sealedHeaders keeps the E2EE headers of a peer's request: the five of E2EE
// v2, or the six of v2.1. It returns nil unless all of them are there and look
// right.
func sealedHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	return aci.RequestHeaders(h)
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
		return nil, n.dialFailed(p, err)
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
		return nil, &peerError{status: hdr.Status, msg: cleanPeerText(hdr.Error, maxPeerText)}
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
// teeUnchecked how long one is whose platform Intel could not be asked about,
// and teeRetry how long a server whose report failed is left alone.
const (
	teeRecheck   = time.Hour
	teeUnchecked = 5 * time.Minute
	teeRetry     = time.Minute
)

// teeKey is what the last report through one server showed: a verified key,
// or why it could not be verified.
type teeKey struct {
	v    *aci.Verified
	err  error
	when time.Time
	p    peer.ID // the server it came through
	bad  error   // for GET /status: its next report was refused
}

func (k teeKey) fresh(now time.Time) bool {
	if k.err != nil {
		return now.Sub(k.when) < teeRetry
	}
	use := teeRecheck
	if k.v.TCB != aci.TCBUpToDate {
		use = teeUnchecked
	}
	return now.Before(k.v.NotAfter) && now.Sub(k.when) < use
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
		k := teeKey{v: v, err: err, when: now, p: p}
		if len(n.teeKeys) < maxPeers {
			n.teeKeys[p] = k
		}
		delete(n.teeCaps, p) // asked again with the next request, like the report
		if err == nil {
			n.noteTEE(offer, k)
		} else {
			n.refuseTEE(k)
		}
	}
	n.aciMu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("TEE report for %s via %s: %v", offer, p, err)
		}
		return nil, err
	}
	log.Printf("%s the TEE behind %s at %s: build %s (%s), keyset %.24s…, Intel TCB %s, valid until %s", verdict(v), offer, p, v.RepoCommit, trustNote(v), v.Digest, tcbOr(v.TCB), v.NotAfter.Format(time.DateOnly))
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

// refuseTEE marks what GET /status shows of a server whose report was refused
// just now: it was verified, and is not any more. The caller holds aciMu.
func (n *Node) refuseTEE(k teeKey) {
	for offer, last := range n.teeLast {
		if last.p == k.p {
			last.bad, last.when = k.err, k.when
			n.teeLast[offer] = last
		}
	}
}

// teeHeader is the response header that says what an answer was sealed to.
const teeHeader = "X-BitLLM-TEE"

// teeSummary is the X-BitLLM-TEE value for an answer sealed to v.
func teeSummary(v *aci.Verified) string {
	return fmt.Sprintf("%s; e2ee=%s; tcb=%s; trust=%s; build=%s; compose=%s; keyset=%s; valid_until=%s",
		verdict(v), v.E2EE(), tcbOr(v.TCB), trustOr(v.Trust), v.RepoCommit, v.ComposeHash, v.Digest, v.NotAfter.UTC().Format(time.RFC3339))
}

// verdict is "verified" only when every check ran. With Intel out of reach the
// quote, the build and the key are checked but not whether the platform is
// patched and not revoked, and then it is "unverified".
func verdict(v *aci.Verified) string {
	if v.TCB == aci.TCBUpToDate {
		return "verified"
	}
	return "unverified"
}

// trustOr names why a build was accepted. Tests build a Verified by hand and
// leave Trust empty; a release-listed build is the only other way in.
func trustOr(s string) string {
	if s == "" {
		return aci.TrustReviewed
	}
	return s
}

// sealNote is what X-BitLLM-TEE adds about the limits of a sealed request.
//
// Under E2EE v2: tools=unsealed when the request carried tool definitions or
// tool calls. Those crossed readable, whole, and the answer's tool calls are
// not authenticated.
//
// Under E2EE v2.1: readable= and the parts of the request that crossed
// readable and can hold text of the user's (aci.Session.Readable). A server
// on the way can read those and cannot change them. And stream=unsequenced on
// a streamed answer: each event is the TEE's own, but nothing numbers them, so
// a server on the way can drop, repeat or reorder whole events.
func sealNote(sess *aci.Session, stream bool) string {
	if sess.Version() != "2.1" {
		if sess.ToolsInClear() {
			return "; tools=unsealed"
		}
		return ""
	}
	note := ""
	if r := sess.Readable(); len(r) > 0 {
		note += "; readable=" + strings.Join(r, ",")
	}
	if stream {
		note += "; stream=unsequenced"
	}
	return note
}

// teeCap is the token limit server p named for sealed requests, 0 if none.
func (n *Node) teeCap(p peer.ID) int {
	n.aciMu.Lock()
	defer n.aciMu.Unlock()
	return n.teeCaps[p]
}

// setTEECap remembers the token limit server p named, until its TEE is
// checked again.
func (n *Node) setTEECap(p peer.ID, limit int) {
	n.aciMu.Lock()
	defer n.aciMu.Unlock()
	if n.teeCaps == nil {
		n.teeCaps = map[peer.ID]int{}
	}
	if _, known := n.teeCaps[p]; known || len(n.teeCaps) < maxPeers {
		n.teeCaps[p] = limit
	}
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
		st := map[string]any{
			"verified":    k.bad == nil && k.v.TCB == aci.TCBUpToDate,
			"checked_at":  k.when.UTC().Format(time.RFC3339),
			"build":       k.v.RepoCommit,
			"compose":     k.v.ComposeHash,
			"keyset":      k.v.Digest,
			"valid_until": k.v.NotAfter.UTC().Format(time.RFC3339),
			"e2ee":        k.v.E2EE(),
			"tcb":         tcbOr(k.v.TCB),
			"trust":       trustOr(k.v.Trust),
		}
		if k.bad != nil {
			st["refused"] = k.bad.Error()
		}
		out[model] = st
	}
	return out
}

// prepareSealed makes a chat request one that a server can pass to its TEE as
// it is. A request sealed with E2EE v2.1 carries a digest of its whole body,
// so the server can no longer fix anything in it (checkSealedBody): what a
// server does to every peer's request, the client does here, before sealing.
// Fields a server does not pass on are left out, one answer is asked for,
// within limit new tokens if the server named a limit, a stream reports its
// usage, and the TEE's gateway is told to use only a provider it verified.
//
// It also leaves out what E2EE v2.1 would not seal and the model does not
// need: the caller's user id, and any member of a message beyond the ones the
// protocol seals (aci.Unsealed), such as an earlier refusal text.
func prepareSealed(body map[string]any, limit int) {
	const path = "/chat/completions"
	var dropped []string
	for k := range body {
		if !peerFields[path][k] || k == "user" {
			dropped = append(dropped, k)
			delete(body, k)
		}
	}
	for _, at := range aci.Unsealed(body) {
		if dropMember(body, strings.Split(at, ".")) {
			dropped = append(dropped, at)
		}
	}
	if dropped = append(dropped, limitTemplateKwargs(body)...); len(dropped) > 0 {
		log.Printf("left %d field(s) %s out of a sealed request: servers do not pass them on, or they would cross readable", len(dropped), fieldNames(dropped))
	}
	clampTokens(path, body, limit)
	if stream, _ := body["stream"].(bool); stream {
		so, _ := body["stream_options"].(map[string]any)
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		body["stream_options"] = so
	}
	body["provider"] = aciVerified()
}

// dropMember deletes the member of a decoded JSON value that path names, where
// a number steps into a list. It reports false for a path that ends in a list
// entry: those are not dropped, and sealing then refuses the request.
func dropMember(v any, path []string) bool {
	for i, step := range path {
		switch x := v.(type) {
		case map[string]any:
			if i == len(path)-1 {
				delete(x, step)
				return true
			}
			v = x[step]
		case []any:
			n, err := strconv.Atoi(step)
			if err != nil || n < 0 || n >= len(x) || i == len(path)-1 {
				return false
			}
			v = x[n]
		default:
			return false
		}
	}
	return false
}

// sealRequest seals a chat request body for model and returns it with the
// session that opens the answer. limit is the token limit the server named
// for sealed requests, 0 if it named none.
func sealRequest(v *aci.Verified, model string, body []byte, limit int) ([]byte, *aci.Session, error) {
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
	if sess.Version() == "2.1" {
		prepareSealed(doc, limit)
	}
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
// that does not open stops the answer: err says why. A buffered answer's head
// is held until the answer has opened, so one that does not open can still be
// refused with a 502 that says why. A streamed answer's head goes out at once.
type openWriter struct {
	http.ResponseWriter
	sess   *aci.Session
	stream bool
	buf    []byte
	err    error
	head   int   // the status of a buffered answer, held until it opens
	sent   bool  // the head went out to the local client
	gone   error // a write to the local client failed: lines are still opened, not passed on
}

// WriteHeader holds a buffered answer's status until Write has opened the
// answer.
func (o *openWriter) WriteHeader(code int) {
	if !o.stream && !o.sent {
		o.head = code
		return
	}
	o.sent = true
	o.ResponseWriter.WriteHeader(code)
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
		o.sent = true
		if o.head != 0 {
			o.ResponseWriter.WriteHeader(o.head)
		}
		if _, err := o.ResponseWriter.Write(out); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	o.sent = true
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
		o.buf = o.buf[i+1:]
		if len(out) > 0 && o.gone == nil {
			_, o.gone = o.ResponseWriter.Write(out)
		}
	}
	if o.gone != nil {
		return 0, o.gone
	}
	return len(b), nil
}

// end is called once the peer's answer is all in. A last line with no line
// break is opened like any other, and a v2.1 stream must have had the TEE's
// own word that the answer is finished: without it, part of the answer is
// missing, whatever the stream's last lines said.
func (o *openWriter) end() {
	if o.err != nil || !o.stream {
		return
	}
	if len(o.buf) > 0 {
		o.Write([]byte("\n")) // ends the last line, which opens it
	}
	if o.err == nil && !o.sess.Finished() {
		o.err = errors.New("aci: the stream ended before the TEE said the answer was finished: part of it is missing")
	}
}

func (o *openWriter) Flush() {
	if !o.stream && !o.sent {
		return // a flush would send the head we hold
	}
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
// A model named twice is one model.
func offered(a protocol.Announce) protocol.Announce {
	out := make([]string, 0, len(a.Models))
	for _, m := range a.Models {
		if slices.Contains(a.Sealed, m) || legacySealed[m] {
			m = protocol.SealedPrefix + m
		}
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	a.Models = out
	return a
}

// What GET /v1/models says about who can read a model's requests, so nobody
// mistakes one kind for the other.
const (
	// The gateway seals every request's messages to a TEE it verified; no
	// relay or operator can read them, or the answer. With a TEE that takes
	// E2EE v2.1 (X-BitLLM-TEE says e2ee=v2.1) tool call arguments are sealed
	// too, and neither the request nor an answer object can be changed on
	// the way; what stays readable is listed after readable=, and a stream's
	// events can still be dropped or repeated whole (stream=unsequenced).
	// With a TEE that only takes E2EE v2, tool definitions and tool calls are
	// not sealed (tools=unsealed) and the answer is private, not proven to be
	// the TEE's.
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

// trustNote says in a log line why the build was accepted.
func trustNote(v *aci.Verified) string {
	if v.Trust == aci.TrustOnchain {
		return "not yet reviewed by a bitllm release; listed on chain by " + v.App
	}
	return "reviewed by this release"
}
