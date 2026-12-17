package node

import (
	"context"
	"encoding/json"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAskPeer: X-Bitllm-Ask-Peer sends a request to that server only, so a
// client can test servers one by one; a server that does not serve the model
// is a clear 503, not a different server's answer. GET /v1/models?peers=1
// lists who serves each model.
func TestAskPeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	client := testNode(t, ctx, Config{Bootstrap: bs})
	a := testNode(t, ctx, Config{Bootstrap: bs, Name: "ana-gpu", Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"},
		Open: true, FreeDaily: 2_000_000, NewDaily: 300_000, Probation: 2 * time.Hour, SpareOverQuota: true})
	b := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("ds")) < 2; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}

	ask := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := gwReq("POST", "/v1/chat/completions", strings.NewReader(`{"model":"ds","messages":[]}`))
		r.Header.Set(askPeerHeader, p)
		client.Gateway().ServeHTTP(w, r)
		return w
	}
	for _, srv := range []*Node{a, b, a, b} {
		w := ask(srv.host.ID().String())
		if w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != srv.host.ID().String() {
			t.Fatalf("asked %s: %d answered by %s: %s", srv.host.ID(), w.Code, w.Header().Get("X-Bitllm-Peer"), w.Body)
		}
	}
	if w := ask(boot.host.ID().String()); w.Code != 503 || !strings.Contains(w.Body.String(), "does not serve") {
		t.Fatalf("asked a node that serves nothing: %d %s", w.Code, w.Body)
	}
	if w := ask("not-a-peer"); w.Code != 400 {
		t.Fatalf("bad peer id: %d %s", w.Code, w.Body)
	}

	w := httptest.NewRecorder()
	client.Gateway().ServeHTTP(w, gwReq("GET", "/v1/models?peers=1", nil))
	var list struct {
		Data []struct {
			ID    string   `json:"id"`
			Peers []string `json:"peers"`
		} `json:"data"`
		Names map[string]string         `json:"names"`
		Terms map[string]protocol.Terms `json:"terms"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	// Only the node that chose a name has one.
	if len(list.Names) != 1 || list.Names[a.host.ID().String()] != "ana-gpu" {
		t.Fatalf("names = %v", list.Names)
	}
	// Every serving node states what it gives for free, as set by its flags.
	want := protocol.Terms{Open: true, Daily: 2_000_000, New: 300_000, Probation: 7200, Spare: true}
	if got := list.Terms[a.host.ID().String()]; got != want {
		t.Fatalf("terms of a = %+v, want %+v", got, want)
	}
	if got, ok := list.Terms[b.host.ID().String()]; !ok || got != (protocol.Terms{}) {
		t.Fatalf("terms of b = %+v %v, want none set", got, ok)
	}
	for _, m := range list.Data {
		if m.ID == "ds" {
			if !slices.Contains(m.Peers, a.host.ID().String()) || !slices.Contains(m.Peers, b.host.ID().String()) {
				t.Fatalf("peers of ds = %v", m.Peers)
			}
			return
		}
	}
	t.Fatalf("ds not listed: %s", w.Body)
}
