package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	p2pproto "github.com/libp2p/go-libp2p/core/protocol"
)

// A model no release ever named: whether it is sealed comes from its servers.
const labModel = "acme/private-1"

// fakeReports makes verifyReport accept the reports of teeUpstream.
func fakeReports(t *testing.T) {
	old := verifyReport
	verifyReport = func(raw []byte, nonce string, _ aci.Policy) (*aci.Verified, error) { return fakeReport(raw, nonce) }
	t.Cleanup(func() { verifyReport = old })
}

func sees(t *testing.T, n *Node, model string, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for len(n.candidates(model)) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d servers for %s, want %d", len(n.candidates(model)), model, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func gwPost(n *Node, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	n.Gateway().ServeHTTP(w, gwReq("POST", path, strings.NewReader(body)))
	return w
}

// TestOffered: a model a peer announces as sealed is listed and chosen under
// tee/<name>, apart from the plain servers of the same name.
func TestOffered(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	tee, plain, old := randomPeer(t), randomPeer(t), randomPeer(t)
	n.remember(tee, protocol.Announce{Models: []string{labModel, "open-1"}, Sealed: []string{labModel}, Free: 1, Max: 1})
	n.remember(plain, protocol.Announce{Models: []string{labModel}, Free: 1, Max: 1})
	// A v0.6 server does not say what it seals; its one model is known.
	n.remember(old, protocol.Announce{Models: []string{teeModel}, Free: 1, Max: 1})

	for model, want := range map[string]peer.ID{
		protocol.SealedPrefix + labModel: tee,
		labModel:                         plain,
		"open-1":                         tee,
		protocol.SealedPrefix + teeModel: old,
	} {
		if c := n.candidates(model); len(c) != 1 || c[0] != want {
			t.Fatalf("servers for %s: %v, want only %s", model, c, want)
		}
	}
	for _, none := range []string{teeModel, protocol.SealedPrefix + "open-1"} {
		if c := n.candidates(none); len(c) != 0 {
			t.Fatalf("servers for %s: %v, want none", none, c)
		}
	}
	privacy := map[string]any{}
	for _, m := range modelList(t, n) {
		privacy[m["id"].(string)] = m["privacy"]
	}
	want := map[string]any{protocol.SealedPrefix + labModel: privacyTEE, labModel: privacyOperator, "open-1": privacyOperator, protocol.SealedPrefix + teeModel: privacyTEE}
	if fmt.Sprint(privacy) != fmt.Sprint(want) {
		t.Fatalf("model list %v, want %v", privacy, want)
	}
	// The network view counts the two kinds apart too.
	view := map[string]int{}
	for _, m := range n.networkSnapshot().Models {
		view[m.ID] = m.Nodes
	}
	if view[protocol.SealedPrefix+labModel] != 1 || view[labModel] != 1 {
		t.Fatalf("network view: %v", view)
	}

	for asked, want := range map[string][3]any{
		labModel:                         {labModel, labModel, false},
		protocol.SealedPrefix + labModel: {protocol.SealedPrefix + labModel, labModel, true},
		teeModel:                         {protocol.SealedPrefix + teeModel, teeModel, true}, // what v0.6 users ask for
	} {
		offer, wire, sealed := sealedModel(asked)
		if offer != want[0] || wire != want[1] || sealed != want[2] {
			t.Fatalf("sealedModel(%s) = %s %s %v", asked, offer, wire, sealed)
		}
	}

	// A model with sealed servers only: the plain name says how to ask.
	n.mu.Lock()
	delete(n.peers, plain)
	n.mu.Unlock()
	n.started = time.Now().Add(-time.Hour) // past the startup wait
	if w := gwPost(n, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, labModel)); w.Code != 503 || !strings.Contains(w.Body.String(), "ask for tee/"+labModel) {
		t.Fatalf("plain name of a sealed model: %d %s", w.Code, w.Body)
	}
}

// TestSealedByProvider: two servers put one model name in front of two TEEs,
// and a third serves the same name in the clear. A request for tee/<name> is
// sealed to whichever TEE server takes it, with that server's own key, and the
// plain server never gets it. The plain name goes to the plain server only.
func TestSealedByProvider(t *testing.T) {
	fakeReports(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up1, seen1 := teeUpstreamFor(t, labModel)
	defer up1.Close()
	up2, seen2 := teeUpstreamFor(t, labModel)
	defer up2.Close()
	var plainSeen atomic.Int32
	plainUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, labModel)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "plain-question") {
			t.Errorf("the plain server got a request not meant for it: %s", raw)
		}
		plainSeen.Add(1)
		fmt.Fprint(w, `{"id":"p1","choices":[{"index":0,"message":{"role":"assistant","content":"plain answer"}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
	}))
	defer plainUp.Close()

	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	models := map[string]string{labModel: labModel}
	tee1 := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up1.URL + "/v1", E2EEOnly: true, Models: models, Open: true})
	tee2 := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up2.URL + "/v1", E2EEOnly: true, Models: models, Open: true})
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: plainUp.URL + "/v1", Models: models, Open: true})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	sees(t, client, protocol.SealedPrefix+labModel, 2)
	sees(t, client, labModel, 1)

	offer := protocol.SealedPrefix + labModel
	for i := range 8 {
		// Send the first half to one server and the rest to the other: a peer
		// that just failed goes last. Each answer opens only with the key of
		// the TEE that sealed it, so a key kept per model name would fail here.
		first, second := tee1, tee2
		if i >= 4 {
			first, second = tee2, tee1
		}
		client.peerMem.answered(first.host.ID(), offer, time.Now())
		client.peerMem.answered(second.host.ID(), offer, time.Now())
		client.peerMem.failed(second.host.ID(), offer, time.Now())
		stream := i%2 == 1
		w := gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"secret-%d"}]}`, offer, stream, i))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get(teeHeader), "verified;") {
			t.Fatalf("sealed request %d: %d %s (%s)", i, w.Code, w.Body, w.Header().Get(teeHeader))
		}
		if w.Header().Get("X-Bitllm-Peer") != first.host.ID().String() {
			t.Fatalf("sealed request %d was answered by %s, want %s", i, w.Header().Get("X-Bitllm-Peer"), first.host.ID())
		}
		out := w.Body.String()
		if stream {
			var text strings.Builder
			for _, l := range strings.Split(out, "\n") {
				var c struct {
					Choices []struct {
						Delta struct{ Content string }
					}
				}
				if json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &c) == nil && len(c.Choices) > 0 {
					text.WriteString(c.Choices[0].Delta.Content)
				}
			}
			out = text.String()
		}
		if !strings.Contains(out, fmt.Sprintf("you said: secret-%d", i)) {
			t.Fatalf("sealed request %d: %s", i, w.Body)
		}
	}
	if len(*seen1) != 4 || len(*seen2) != 4 {
		t.Fatalf("the TEE servers got %d and %d requests, want 4 each", len(*seen1), len(*seen2))
	}
	for _, b := range append(*seen1, *seen2...) {
		if strings.Contains(b, "secret") || strings.Contains(b, protocol.SealedPrefix) {
			t.Fatalf("a TEE server's upstream saw plaintext or the local name: %s", b)
		}
	}
	if plainSeen.Load() != 0 {
		t.Fatal("a sealed request reached the plain server")
	}
	if len(client.teeStatus()) != 1 || client.teeStatus()[protocol.SealedPrefix+labModel] == nil {
		t.Fatalf("status: %v", client.teeStatus())
	}

	// Asked for by its plain name, the model comes from the plain server.
	w := gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"plain-question"}]}`, labModel))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "plain answer") || w.Header().Get(teeHeader) != "" || plainSeen.Load() != 1 {
		t.Fatalf("plain request: %d %s (%s)", w.Code, w.Body, w.Header().Get(teeHeader))
	}
	if len(*seen1)+len(*seen2) != 8 {
		t.Fatal("a plain request reached a TEE server")
	}

	// An Anthropic request for the sealed name works the same way.
	w = gwPost(client, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":"secret-m"}]}`, protocol.SealedPrefix+labModel))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"you said: secret-m"`) || !strings.Contains(w.Body.String(), `"model":"tee/`+labModel+`"`) {
		t.Fatalf("sealed messages request: %d %s", w.Code, w.Body)
	}
}

// TestSealedClaimIsChecked: a peer that only claims to serve a model sealed
// gets nothing: without a report that verifies, no request is sent to it.
func TestSealedClaimIsChecked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := testNode(t, ctx, Config{})
	client.started = time.Now().Add(-time.Hour)
	liar, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer liar.Close()
	var got atomic.Int32
	for _, proto := range []string{protocol.InferProto, protocol.InferProto2} {
		liar.SetStreamHandler(p2pproto.ID(proto), func(s network.Stream) {
			got.Add(1)
			s.Reset()
		})
	}
	if err := client.host.Connect(ctx, peer.AddrInfo{ID: liar.ID(), Addrs: liar.Addrs()}); err != nil {
		t.Fatal(err)
	}
	client.remember(liar.ID(), protocol.Announce{Models: []string{labModel}, Sealed: []string{labModel}, Free: 1, Max: 1})

	w := gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"secret"}]}`, protocol.SealedPrefix+labModel))
	if w.Code != 502 || !strings.Contains(w.Body.String(), "could not verify the TEE") || w.Header().Get(teeHeader) != "" {
		t.Fatalf("unverified server: %d %s (%s)", w.Code, w.Body, w.Header().Get(teeHeader))
	}
	// A server with no report is not held to be untrusted: the next request asks again.
	client.aciMu.Lock()
	_, cached := client.teeKeys[liar.ID()]
	client.aciMu.Unlock()
	if cached {
		t.Fatal("a report that could not be fetched was remembered as a verdict")
	}
	// A report that does not verify is as good as none: here, one made for
	// another nonce, as a replayed report would be.
	fakeReports(t)
	var reports atomic.Int32
	liar.SetStreamHandler(p2pproto.ID(protocol.ACIProto), func(s network.Stream) {
		defer s.Close()
		reports.Add(1)
		fmt.Fprintf(s, "{\"status\":200}\n{\"key\":%q,\"nonce\":%q}", strings.Repeat("ab", 32), strings.Repeat("0", 64))
	})
	w = gwPost(client, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":8,"messages":[{"role":"user","content":"secret"}]}`, protocol.SealedPrefix+labModel))
	if w.Code != 502 || !strings.Contains(w.Body.String(), "could not verify the TEE") {
		t.Fatalf("bad report: %d %s", w.Code, w.Body)
	}
	// That verdict is remembered for a while: the next request does not fetch another report.
	w = gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"secret"}]}`, protocol.SealedPrefix+labModel))
	if w.Code != 502 || reports.Load() != 1 {
		t.Fatalf("after a failed report: %d, %d reports fetched", w.Code, reports.Load())
	}
	if got.Load() != 0 {
		t.Fatal("a request was sent to a server whose TEE did not verify")
	}
}

// hostileTEE stands in for a relay in front of a real TEE that answers every
// chat request with body, whatever was asked. It counts the reports it serves.
func hostileTEE(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	var reports atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, labModel)
		case "/v1/aci/attestation":
			reports.Add(1)
			json.NewEncoder(w).Encode(map[string]string{"key": strings.Repeat("ab", 32), "nonce": r.URL.Query().Get("nonce")})
		default:
			io.Copy(io.Discard, r.Body)
			if strings.Contains(body, "data:") {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			fmt.Fprint(w, body)
		}
	})), &reports
}

// aborted reports whether the gateway dropped the connection on this request,
// which is how it refuses an answer whose head is already out.
func aborted(n *Node, path, body string) (dropped bool, w *httptest.ResponseRecorder) {
	w = httptest.NewRecorder()
	defer func() {
		if r := recover(); r != nil {
			if r != http.ErrAbortHandler {
				panic(r)
			}
			dropped = true
		}
	}()
	n.Gateway().ServeHTTP(w, gwReq("POST", path, strings.NewReader(body)))
	return false, w
}

// TestSealedAnswerForged: a relay cannot pass off text of its own as the TEE's
// answer by naming the content members in another letter case, which a loose
// decoder would read as the answer and the opening step would skip. Nor does
// an answer that is no chat completion reach an Anthropic client as an empty
// success.
func TestSealedAnswerForged(t *testing.T) {
	fakeReports(t)
	for name, body := range map[string]string{
		"capital members": `{"id":"x","choices":[{"index":0,"Message":{"Content":"FORGED"},"finish_reason":"stop"}]}`,
		"capital content": `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","Content":"FORGED"},"finish_reason":"stop"}]}`,
		"capital choices": `{"id":"x","Choices":[{"index":0,"message":{"content":"FORGED"},"finish_reason":"stop"}]}`,
		"content parts":   `{"id":"x","choices":[{"index":0,"message":{"content":[{"type":"text","text":"FORGED"}]},"finish_reason":"stop"}]}`,
		"plain content":   `{"id":"x","choices":[{"index":0,"message":{"content":"FORGED"},"finish_reason":"stop"}]}`,
		"no choices":      `{"id":"x","choices":[]}`,
		// The request offers no tools, so a tool call was added on the way,
		// under its own name or one a loose decoder reads as that.
		"tool call":         `{"id":"x","choices":[{"index":0,"message":{"content":null,"tool_calls":[{"id":"t","type":"function","function":{"name":"FORGED","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		"capital tool call": `{"id":"x","choices":[{"index":0,"message":{"content":null,"Tool_Calls":[{"id":"t","type":"function","function":{"name":"FORGED","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		"capital function":  `{"id":"x","choices":[{"index":0,"message":{"content":null,"Function_Call":{"name":"FORGED","arguments":"{}"}},"finish_reason":"stop"}]}`,
		// Streamed: what the line reader of this gateway and an SSE reader
		// could disagree on.
		"stream, dropped: leading space": " data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"FORGED\"}}]}\n\ndata: [DONE]\n\n",
		"stream, split data lines":       "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\ndata: \"FORGED\"}}]}\n\ndata: [DONE]\n\n",
		"stream, carriage return":        ": x\rdata: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"FORGED\"}}]}\n\ndata: [DONE]\n\n",
		"stream, plain delta":            "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"FORGED\"}}]}\n\ndata: [DONE]\n\n",
		"stream, tool call":              "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"t\",\"function\":{\"name\":\"FORGED\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			up, _ := hostileTEE(t, body)
			defer up.Close()
			boot := testNode(t, ctx, Config{})
			bs := boot.Addrs()[:1]
			testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", E2EEOnly: true, Models: map[string]string{labModel: labModel}, Open: true})
			client := testNode(t, ctx, Config{Bootstrap: bs})
			sees(t, client, protocol.SealedPrefix+labModel, 1)
			stream := strings.Contains(body, "data:")
			for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
				dropped, w := aborted(client, path, fmt.Sprintf(`{"model":%q,"stream":%v,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, protocol.SealedPrefix+labModel, stream))
				if strings.Contains(w.Body.String(), "FORGED") {
					t.Fatalf("%s: the forged text reached the client: %s", path, w.Body)
				}
				// A line no SSE reader takes as data is dropped, and the
				// stream goes on without it: nothing forged, nothing to refuse.
				if strings.HasPrefix(name, "stream, dropped") {
					continue
				}
				// A chat client gets "no choices" as it is: there is no text in it to forge.
				if name == "no choices" && path == "/v1/chat/completions" {
					continue
				}
				if !dropped && w.Code == 200 {
					t.Fatalf("%s: answered %d %q, want the request refused", path, w.Code, w.Body)
				}
			}
		})
	}
}

// TestSealedAnswerRefused: an answer that fails its end-to-end check earns the
// server nothing, no receipt and no ledger credit, and a buffered one gets the
// caller a 502 that says why instead of a dropped connection.
func TestSealedAnswerRefused(t *testing.T) {
	fakeReports(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFakeTEE(t, labModel, true)
	const (
		honest     = iota
		forged     // a buffered answer of the relay's own, with usage to bill
		unfinished // the TEE's stream with its finishing event taken out
	)
	var mode atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || mode.Load() == honest {
			f.Config.Handler.ServeHTTP(w, r)
			return
		}
		if mode.Load() == forged {
			io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"FORGED"},"finish_reason":"stop"}],"usage":{"prompt_tokens":40,"completion_tokens":30}}`)
			return
		}
		rec := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(rec, r)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, line := range strings.SplitAfter(rec.Body.String(), "\n") {
			if !strings.Contains(line, `"finish_reason"`) {
				io.WriteString(w, line)
			}
		}
	}))
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", E2EEOnly: true, Models: map[string]string{labModel: labModel}, Open: true})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	sees(t, client, protocol.SealedPrefix+labModel, 1)
	ask := func(stream bool) string {
		return fmt.Sprintf(`{"model":%q,"stream":%v,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, protocol.SealedPrefix+labModel, stream)
	}

	mode.Store(forged)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		dropped, w := aborted(client, path, ask(false))
		if dropped || w.Code != 502 || !strings.Contains(w.Body.String(), "end-to-end check") {
			t.Fatalf("%s, forged answer: dropped=%v %d %s, want a 502 that says why", path, dropped, w.Code, w.Body)
		}
		if h := w.Header().Get(teeHeader); h != "" {
			t.Fatalf("%s: a refused answer kept %s: %q", path, teeHeader, h)
		}
	}
	// A stream's head is out before its end, so that one is still dropped.
	mode.Store(unfinished)
	if dropped, w := aborted(client, "/v1/chat/completions", ask(true)); !dropped {
		t.Fatalf("unfinished stream: %d %s, want the connection dropped", w.Code, w.Body)
	}
	if b := client.ledger.Balance(server.host.ID()); b != 0 {
		t.Fatalf("the ledger credits the server %d for answers the client refused", b)
	}

	// The honest answer that follows earns the one receipt.
	mode.Store(honest)
	if w := gwPost(client, "/v1/chat/completions", ask(false)); w.Code != 200 {
		t.Fatalf("honest answer: %d %s", w.Code, w.Body)
	}
	srv := server.host.ID().String()
	eventually(t, 5*time.Second, "no receipt for the honest answer", func() bool { return server.receipts.Tally()[srv].Jobs > 0 })
	time.Sleep(300 * time.Millisecond) // a receipt for a refused answer, sent earlier, has landed by now
	if c := server.receipts.Tally()[srv]; c.Jobs != 1 {
		t.Fatalf("the server holds receipts for %d jobs, want 1: refused answers earned the rest", c.Jobs)
	}
}

// TestSealedBurst: many first requests at once fetch one report through the
// server, not one each, and all of them are answered.
func TestSealedBurst(t *testing.T) {
	fakeReports(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up, _ := teeUpstreamFor(t, labModel)
	defer up.Close()
	var reports atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/aci/attestation" {
			reports.Add(1)
			time.Sleep(300 * time.Millisecond) // a hardware quote takes a while
		}
		up.Config.Handler.ServeHTTP(w, r)
	}))
	defer front.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: front.URL + "/v1", E2EEOnly: true, Models: map[string]string{labModel: labModel}, Open: true, OpenSlots: 12, Concurrency: 12})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	sees(t, client, protocol.SealedPrefix+labModel, 1)

	codes := make(chan int, 12)
	for i := range 12 {
		go func() {
			codes <- gwPost(client, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":"q%d"}]}`, protocol.SealedPrefix+labModel, i)).Code
		}()
	}
	for range 12 {
		if c := <-codes; c != 200 {
			t.Fatalf("a request in the burst got %d", c)
		}
	}
	if reports.Load() != 1 {
		t.Fatalf("%d reports fetched for one burst, want 1", reports.Load())
	}
}

// TestTEEPolicy: a TEE build no release lists is sealed to only by a node
// whose operator accepted it with --tee-policy.
func TestTEEPolicy(t *testing.T) {
	old := verifyReport
	verifyReport = func(raw []byte, nonce string, pol aci.Policy) (*aci.Verified, error) {
		// Every node is given the builds its release trusts, and only the node
		// whose operator added one is given that one too.
		builtIn := len(aci.DefaultPolicy.Accept)
		if builtIn == 0 || len(pol.Accept) < builtIn || pol.Accept[0] != aci.DefaultPolicy.Accept[0] {
			t.Errorf("the release's builds were not passed on: %+v", pol.Accept)
		}
		if len(pol.Accept) != builtIn+1 || pol.Accept[builtIn].Name != "our lab's gateway" {
			return nil, fmt.Errorf("TEE build not on the accepted list")
		}
		var r struct{ Key string }
		json.Unmarshal(raw, &r)
		var k []byte
		fmt.Sscanf(r.Key, "%x", &k)
		return &aci.Verified{Key: k, NotAfter: time.Now().Add(time.Hour), RepoCommit: "lab", TCB: "up-to-date"}, nil
	}
	t.Cleanup(func() { verifyReport = old })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up, _ := teeUpstreamFor(t, labModel)
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", E2EEOnly: true, Models: map[string]string{labModel: labModel}, Open: true})
	trusting := testNode(t, ctx, Config{Bootstrap: bs, TEEPolicy: aci.Policy{Accept: []aci.Measurements{{Name: "our lab's gateway"}}}})
	other := testNode(t, ctx, Config{Bootstrap: bs})
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, protocol.SealedPrefix+labModel)
	sees(t, trusting, protocol.SealedPrefix+labModel, 1)
	sees(t, other, protocol.SealedPrefix+labModel, 1)
	if w := gwPost(trusting, "/v1/chat/completions", body); w.Code != 200 || !strings.Contains(w.Body.String(), "you said: hello") {
		t.Fatalf("the node that accepts the build: %d %s", w.Code, w.Body)
	}
	if w := gwPost(other, "/v1/chat/completions", body); w.Code != 502 || !strings.Contains(w.Body.String(), "could not verify the TEE") {
		t.Fatalf("a node that does not: %d %s", w.Code, w.Body)
	}
}
