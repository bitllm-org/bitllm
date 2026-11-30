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
	verifyReport = func(raw []byte, nonce string) (*aci.Verified, error) {
		var r struct{ Key, Nonce string }
		json.Unmarshal(raw, &r)
		if r.Nonce != nonce {
			return nil, fmt.Errorf("stale report")
		}
		var k []byte
		fmt.Sscanf(r.Key, "%x", &k)
		return &aci.Verified{Key: k, NotAfter: time.Now().Add(time.Hour), RepoCommit: "abc123", TCB: "up-to-date"}, nil
	}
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
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up1.URL + "/v1", E2EEOnly: true, Models: models, Open: true})
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up2.URL + "/v1", E2EEOnly: true, Models: models, Open: true})
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: plainUp.URL + "/v1", Models: models, Open: true})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	sees(t, client, protocol.SealedPrefix+labModel, 2)
	sees(t, client, labModel, 1)

	for i := range 8 {
		stream := i%2 == 1
		w := gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"secret-%d"}]}`, protocol.SealedPrefix+labModel, stream, i))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get(teeHeader), "verified;") {
			t.Fatalf("sealed request %d: %d %s (%s)", i, w.Code, w.Body, w.Header().Get(teeHeader))
		}
		if !stream && !strings.Contains(w.Body.String(), fmt.Sprintf("you said: secret-%d", i)) {
			t.Fatalf("sealed request %d: %s", i, w.Body)
		}
	}
	if got := len(*seen1) + len(*seen2); got != 8 {
		t.Fatalf("the TEE servers got %d requests, want 8", got)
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
	if got := len(*seen1) + len(*seen2); got != 8 {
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
	// A report that does not verify is as good as none.
	liar.SetStreamHandler(p2pproto.ID(protocol.ACIProto), func(s network.Stream) {
		defer s.Close()
		s.Write([]byte("{\"status\":200}\n{\"key\":\"00\"}"))
	})
	client.aciMu.Lock()
	client.teeKeys = nil // past the wait after a failed report
	client.aciMu.Unlock()
	w = gwPost(client, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":8,"messages":[{"role":"user","content":"secret"}]}`, protocol.SealedPrefix+labModel))
	if w.Code != 502 || !strings.Contains(w.Body.String(), "could not verify the TEE") {
		t.Fatalf("bad report: %d %s", w.Code, w.Body)
	}
	if got.Load() != 0 {
		t.Fatal("a request was sent to a server whose TEE did not verify")
	}
}
