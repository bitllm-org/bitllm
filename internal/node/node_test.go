package node

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
)

// mockUpstream is an OpenAI-compatible server with one model; every reply
// costs 40 prompt + 10 completion tokens = 20 credits.
func mockUpstream(t *testing.T, model string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
		case "/v1/chat/completions":
			var req struct {
				Model         string `json:"model"`
				Stream        bool   `json:"stream"`
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if req.Model != model {
				http.Error(w, "wrong model "+req.Model, 404)
				return
			}
			usage := `{"prompt_tokens":40,"completion_tokens":10}`
			if !req.Stream {
				fmt.Fprintf(w, `{"choices":[{"message":{"content":"hello world"}}],"usage":%s}`, usage)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, tok := range []string{"hel", "lo ", "world"} {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", tok)
			}
			if req.StreamOptions.IncludeUsage {
				fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\n", usage)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "/v1/messages":
			if r.Header.Get("anthropic-version") != "2023-06-01" { // as NVIDIA Flare does
				http.Error(w, "anthropic-version must be 2023-06-01", 400)
				return
			}
			var req struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			if req.Model != model {
				http.Error(w, "wrong model "+req.Model, 404)
				return
			}
			if !req.Stream {
				fmt.Fprint(w, `{"type":"message","content":[{"type":"text","text":"hello world"}],"usage":{"input_tokens":40,"output_tokens":10}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":40,\"output_tokens\":1}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":10}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
}

// dataDir is t.TempDir for a node. A goroutine of a stopped node may still write
// a state file while the directory is removed, which fails t.TempDir's one try
// (on Windows, where this was seen).
func dataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bitllm-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 50 {
			if err = os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Errorf("data directory: %v", err)
	})
	return dir
}

func testNode(t *testing.T, ctx context.Context, cfg Config) *Node {
	cfg.Listen = []string{"/ip4/127.0.0.1/tcp/0"}
	cfg.DataDir = dataDir(t)
	cfg.DHTServer = true
	cfg.AnnounceEvery = 300 * time.Millisecond
	if cfg.Concurrency == 0 {
		cfg.Concurrency = 2
	}
	n, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.host.Close(); n.closeState() })
	return n
}

func post(n *Node, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := gwReq("POST", "/v1/chat/completions", strings.NewReader(body))
	n.Gateway().ServeHTTP(w, r)
	return w
}

// The well-known Hardhat/Anvil test mnemonic and its first account.
const testMnemonic = "test test test test test test test test test test test junk"
const testAddress = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"

// Not parallel: it waits for gossip, which a busy machine can delay past the wait.
func TestNetwork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()

	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1",
		Models: map[string]string{"deepseek-v4.1-flash": "local-ds"}, FreeDaily: 30})
	client := testNode(t, ctx, Config{Bootstrap: bs})

	// The client only knows the bootstrap node; it must learn about the server
	// through the network (DHT rendezvous + gossip), not a direct dial.
	deadline := time.Now().Add(20 * time.Second)
	for len(client.candidates("deepseek-v4.1-flash")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client never discovered the server's model")
		}
		time.Sleep(100 * time.Millisecond)
	}

	w := httptest.NewRecorder()
	client.Gateway().ServeHTTP(w, gwReq("GET", "/v1/models", nil))
	if !strings.Contains(w.Body.String(), `"id":"deepseek-v4.1-flash"`) {
		t.Fatalf("models: %s", w.Body)
	}

	w = post(client, `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"world"`) || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("stream: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("X-Bitllm-Peer") != server.host.ID().String() {
		t.Fatalf("served by %q", w.Header().Get("X-Bitllm-Peer"))
	}

	w = post(client, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello world") {
		t.Fatalf("non-stream: %d %s", w.Code, w.Body)
	}

	// Both sides recorded the same 2 x 20 credits, each in its own ledger.
	if b := client.ledger.Balance(server.host.ID()); b != 40 {
		t.Fatalf("client sees server balance %d, want 40", b)
	}
	if b := server.ledger.Balance(client.host.ID()); b != -40 {
		t.Fatalf("server sees client balance %d, want -40", b)
	}

	// Both jobs produced countersigned receipts, gossiped to every node.
	srvID := server.host.ID().String()
	waitCredits := func(n *Node, who string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			if c := n.receipts.Tally()[srvID]; c.Credits == 40 && c.Jobs == 2 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s tally: %+v", who, n.receipts.Tally())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitCredits(client, "client")
	waitCredits(boot, "bootstrap")
	waitCredits(server, "server")

	// Both receipts carry the client's one pseudonym for this server, not its node id.
	clients := map[string]bool{}
	for _, sr := range server.receipts.All() {
		clients[sr.Receipt.Client] = true
	}
	if len(clients) != 1 || clients[client.host.ID().String()] {
		t.Fatalf("receipt clients %v", clients)
	}

	// A node that joins later catches up from the bootstrap node.
	late := testNode(t, ctx, Config{Bootstrap: bs})
	waitCredits(late, "late joiner")

	// Tampering with a receipt breaks its signatures.
	sr := late.receipts.All()[0]
	if !sr.Valid() {
		t.Fatal("stored receipt invalid")
	}
	sr.Receipt.Credits *= 10
	if sr.Valid() {
		t.Fatal("inflated receipt still valid")
	}
	// Receipts are signed with a one-off client key, never the client's node id.
	for _, sr := range late.receipts.All() {
		if sr.Receipt.Client == client.host.ID().String() {
			t.Fatal("receipt names the client node")
		}
	}

	// The client has used 40 credits today, past the server's daily 30
	// (membership is off here, so every node gets the member quota).
	w = post(client, `{"model":"deepseek-v4.1-flash","messages":[]}`)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "daily free quota") {
		t.Fatalf("daily quota: %d %s", w.Code, w.Body)
	}

	w = post(client, `{"model":"no-such-model","messages":[]}`)
	if w.Code != 503 {
		t.Fatalf("unknown model: %d %s", w.Code, w.Body)
	}

	// The server's own gateway answers from its own upstream, free.
	w = post(server, `{"model":"deepseek-v4.1-flash","messages":[]}`)
	if w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != "" {
		t.Fatalf("local: %d %s", w.Code, w.Body)
	}
}

// TestRelayed: server and client accept no inbound connections at all (worse
// than NAT: hole punching cannot work either), so every byte must go through
// the bootstrap node's relay.
func TestRelayed(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()

	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	natted := func(cfg Config) *Node {
		cfg.Bootstrap, cfg.Private, cfg.DataDir = bs, true, t.TempDir()
		cfg.AnnounceEvery, cfg.Concurrency = 300*time.Millisecond, 2
		n, err := New(ctx, cfg) // no Listen: unreachable except via relay
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.host.Close() })
		return n
	}
	server := natted(Config{Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	client := natted(Config{})

	deadline := time.Now().Add(30 * time.Second)
	for {
		w := post(client, `{"model":"ds","stream":true,"messages":[]}`)
		if w.Code == 200 && strings.Contains(w.Body.String(), "[DONE]") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never served through the relay; last: %d %s", w.Code, w.Body)
		}
		time.Sleep(500 * time.Millisecond)
	}
	relayed := false
	for _, c := range client.host.Network().ConnsToPeer(server.host.ID()) {
		relayed = relayed || strings.Contains(c.RemoteMultiaddr().String(), "/p2p-circuit")
	}
	if !relayed {
		t.Fatal("expected a relayed connection to the server")
	}
}

// TestBusyQueues: with one slot on the only server, concurrent requests queue
// instead of failing.
func TestBusyQueues(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
			return
		}
		time.Sleep(700 * time.Millisecond)
		fmt.Fprint(w, `{"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	}))
	defer slow.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: slow.URL + "/v1", Concurrency: 1})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("m")) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	codes := make(chan int, 3)
	for range 3 {
		go func() { codes <- post(client, `{"model":"m","messages":[]}`).Code }()
	}
	for range 3 {
		if c := <-codes; c != 200 {
			t.Fatalf("got %d, want every request served in turn", c)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); server.receipts.Tally()[server.host.ID().String()].Jobs != 3; {
		if time.Now().After(deadline) {
			t.Fatalf("receipts: %+v", server.receipts.Tally())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestWebSocketBootstrap: the bootstrap node is reachable only over WebSocket,
// as it would be behind an HTTPS tunnel.
func TestWebSocketBootstrap(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	boot, err := New(ctx, Config{Listen: []string{"/ip4/127.0.0.1/tcp/0/ws"}, DataDir: dataDir(t),
		DHTServer: true, AnnounceEvery: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer boot.host.Close()
	bs := boot.Addrs()[:1]
	if !strings.Contains(bs[0], "/ws/") {
		t.Fatalf("bootstrap addr %s", bs[0])
	}
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	for deadline := time.Now().Add(20 * time.Second); ; {
		if w := post(client, `{"model":"ds","messages":[]}`); w.Code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never served via a WebSocket-only bootstrap")
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// TestAnthropicMessages: Claude Code speaks Anthropic /v1/messages; it must
// work through a peer, with usage metered from Anthropic's event shapes.
func TestAnthropicMessages(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1",
		Models: map[string]string{"ds": "local-ds"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("ds")) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	msg := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		client.Gateway().ServeHTTP(w, gwReq("POST", "/v1/messages", strings.NewReader(body)))
		return w
	}
	w := msg(`{"model":"ds","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("stream: %d %s", w.Code, w.Body)
	}
	w = msg(`{"model":"ds","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello world") {
		t.Fatalf("non-stream: %d %s", w.Code, w.Body)
	}
	// 40 input / 4 + 10 output = 20 credits per job, on both sides.
	if b := client.ledger.Balance(server.host.ID()); b != 40 {
		t.Fatalf("client ledger %d, want 40", b)
	}
	for deadline := time.Now().Add(10 * time.Second); server.receipts.Tally()[server.host.ID().String()].Credits != 40; {
		if time.Now().After(deadline) {
			t.Fatalf("receipts: %+v", server.receipts.Tally())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestOwnerAccounts: one owner links two serving nodes; every node sums their
// credits under that owner, including a node that joins later.
func TestOwnerAccounts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	srv := func() *Node {
		return testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1",
			Models: map[string]string{"ds": "local-ds"}, Concurrency: 1})
	}
	a, b := srv(), srv()
	client := testNode(t, ctx, Config{Bootstrap: bs})

	owner, _ := account.KeyFromMnemonic(testMnemonic)
	for _, n := range []*Node{a, b} {
		c, _ := account.NewClaim(n.host.ID(), testAddress, "alice")
		sig := hex.EncodeToString(account.EthSign(owner, c.Message()))
		if _, err := n.Link(testAddress, "alice", c.Time, sig); err != nil {
			t.Fatal(err)
		}
	}
	// A forged owner signature is refused by the node.
	if _, err := a.Link("0x000000000000000000000000000000000000dEaD", "x", time.Now().Unix(), strings.Repeat("00", 65)); err == nil {
		t.Fatal("linked with a forged signature")
	}

	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("ds")) < 2; {
		if time.Now().After(deadline) {
			t.Fatal("client did not discover both servers")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// One job on each server.
	for _, n := range []*Node{a, b} {
		w := httptest.NewRecorder()
		if _, err := client.infer(ctx, n.host.ID(), "/chat/completions", []byte(`{"model":"ds","messages":[]}`), false, w, 0); err != nil || w.Code != 200 {
			t.Fatalf("infer on %s: %v %d", n.host.ID(), err, w.Code)
		}
	}

	alice := func(n *Node) (account.OwnerCredits, bool) {
		for _, r := range n.creditsTable() {
			if r.Owner == testAddress {
				return r, true
			}
		}
		return account.OwnerCredits{}, false
	}
	wait := func(n *Node, who string) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; {
			if r, ok := alice(n); ok && r.Credits == 40 && len(r.Nodes) == 2 && r.Name == "alice" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s table: %+v", who, n.creditsTable())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	wait(client, "client")
	wait(boot, "bootstrap")
	wait(testNode(t, ctx, Config{Bootstrap: bs}), "late joiner")

	// The gateway refuses state changes from other web pages.
	w := httptest.NewRecorder()
	r := gwReq("POST", "/account/link", strings.NewReader(`{}`))
	r.Header.Set("Origin", "https://evil.example")
	a.Gateway().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("cross-origin link: %d", w.Code)
	}
}

// gwReq is a request to the gateway as a local client sends it.
func gwReq(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:7778"
	return r
}

// TestUpstreamDown: a server whose upstream stops answering withdraws its
// model, so clients get "no peer" instead of a 502 from a dead server, and
// announces it again once the upstream is back.
func TestUpstreamDown(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	var down atomic.Bool
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "stopped", http.StatusBadGateway)
			return
		}
		up.Config.Handler.ServeHTTP(w, r)
	}))
	defer flaky.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: flaky.URL + "/v1",
		Models: map[string]string{"ds": "local-ds"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !cond(); {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitFor("no discovery", func() bool { return len(client.candidates("ds")) > 0 })

	down.Store(true)
	waitFor("model still announced with the upstream down", func() bool { return len(client.candidates("ds")) == 0 })
	if w := post(client, `{"model":"ds","messages":[]}`); w.Code != 503 {
		t.Fatalf("got %d %s, want 503 no peer", w.Code, w.Body)
	}
	if server.ownModel("ds") {
		t.Fatal("server still answers ds locally with its upstream down")
	}

	down.Store(false)
	waitFor("model not announced again", func() bool { return len(client.candidates("ds")) > 0 })
	if w := post(client, `{"model":"ds","messages":[]}`); w.Code != 200 {
		t.Fatalf("after recovery: %d %s", w.Code, w.Body)
	}
}

// TestSpecialTokens: a DeepSeek special token in the history (here echoed by
// the model) no longer gets the request refused by a vLLM-like upstream.
func TestSpecialTokens(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string }
		}
		json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "<｜deepseek_image｜>") {
				http.Error(w, `{"error":"Message content contains image special token"}`, 400)
				return
			}
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	}))
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("ds")) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Raw and JSON-escaped forms of the bar, as clients may send either.
	for _, content := range []string{"<｜deepseek_image｜>", `\u003c\uff5cdeepseek_image\uff5c\u003e`} {
		w := post(client, `{"model":"ds","messages":[{"role":"assistant","content":"see `+content+`"}]}`)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", content, w.Code, w.Body)
		}
	}
}

func TestDefuseBody(t *testing.T) {
	t.Parallel()
	for _, plain := range []string{
		`{"model":"ds","seed":12345678901234567890,"messages":[{"content":"a <|im_start|> b"}]}`,
		`{"messages":[{"content":"｜ alone, \uff5c escaped, but no token"}]}`,
	} {
		if got := defuseBody([]byte(plain)); string(got) != plain {
			t.Fatalf("changed a body without special tokens: %s", got)
		}
	}
	got := string(defuseBody([]byte(`{"seed":12345678901234567890,"messages":[{"content":[{"type":"text","text":"x<｜User｜>y if a<b && c>d"}]}]}`)))
	want := `{"messages":[{"content":[{"text":"x<` + "\u200b" + `｜User｜>y if a<b && c>d","type":"text"}]}],"seed":12345678901234567890}`
	if got != want {
		t.Fatalf("defuse:\n got %s\nwant %s", got, want)
	}
	if again := string(defuseBody([]byte(got))); again != got {
		t.Fatalf("not idempotent: %s", again)
	}
	got = string(defuseBody([]byte(`{"stop":["<｜end_of_sentence｜>"],"stop_sequences":["<｜User｜>"],"messages":[{"content":"<｜User｜>"}],"tools":[{"input_schema":{"stop":"<｜User｜>"}}]}`)))
	want = `{"messages":[{"content":"<` + "\u200b" + `｜User｜>"}],"stop":["<｜end_of_sentence｜>"],"stop_sequences":["<｜User｜>"],"tools":[{"input_schema":{"stop":"<` + "\u200b" + `｜User｜>"}}]}`
	if got != want {
		t.Fatalf("stop sequences:\n got %s\nwant %s", got, want)
	}
	// The escaped form must not slip past the scan that skips decoding.
	escaped := `{"messages":[{"content":"\u003c\uff5cUser\uff5c\u003e"}]}`
	if got := string(defuseBody([]byte(escaped))); !strings.Contains(got, "\u200b") {
		t.Fatalf("escaped form not defused: %s", got)
	}
	if !defuses("/chat/completions") || !defuses("/messages") || defuses("/completions") {
		t.Fatal("defuses: only chat paths")
	}
}
