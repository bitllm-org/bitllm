package node

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// docs/abuse.md: daily=5000000 after the id changes the quota for that line.
func TestThrottleLineDaily(t *testing.T) {
	gray := peer.ID("12D3KooWGrayNode")
	n := testNode(t, t.Context(), Config{Roots: []string{"0x00000000000000000000000000000000000000aa"}, Concurrency: 4, Open: true, OpenSlots: 3, FreeDaily: 2_000_000, NewDaily: 300_000, OpenDaily: 125_000_000})
	os.WriteFile(filepath.Join(n.cfg.DataDir, "throttle.txt"), []byte(gray.String()+" slots=2 daily=5000000\n"), 0o600)
	now := time.Now()
	st, msg, a := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 1_000_000)
	if st != 0 || a.t.reserved != 1_000_000 {
		t.Fatalf("status %d %s, reserved %d of 1000000", st, msg, a.t.reserved)
	}
}

// A serving node pins another server of the model it serves too, up or down.
func TestPinnedFromServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	own := mockUpstream(t, "local-ds")
	a := testNode(t, ctx, Config{Bootstrap: bs, Upstream: own.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	b := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	for deadline := time.Now().Add(20 * time.Second); len(a.candidates("ds")) < 1; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ask := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := gwReq("POST", "/v1/chat/completions", strings.NewReader(`{"model":"ds","messages":[]}`))
		if p != "" {
			r.Header.Set(askPeerHeader, p)
		}
		a.Gateway().ServeHTTP(w, r)
		return w
	}
	bid := b.host.ID().String()
	if w := ask(bid); w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != bid {
		t.Errorf("pinned: %d %q %s", w.Code, w.Header().Get("X-Bitllm-Peer"), w.Body)
	}
	if w := ask(a.host.ID().String()); w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != "" {
		t.Errorf("self: %d %s", w.Code, w.Body)
	}
	if w := ask(""); w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != "" {
		t.Errorf("own: %d %s", w.Code, w.Body)
	}
	own.Close()
	a.upOK.Store(false)
	if w := ask(""); w.Code != 503 {
		t.Errorf("own server down, unpinned request left this machine: %d", w.Code)
	}
}

func TestLegacyQuota(t *testing.T) {
	for _, reported := range []bool{false, true} {
		m := &meter{}
		m.line([]byte(`data: {"choices":[{"text":"` + strings.Repeat("a", 4000) + `"}]}` + "\n"))
		if reported {
			m.line([]byte(`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":1000}}` + "\n"))
		}
		p, c := m.tokens()
		t.Log(reported, p, c, m.credits(), quotaCredits(m, 400, true))
		if quotaCredits(m, 400, true) != 1025 || (reported && m.credits() != 1025) || (!reported && m.credits() != 0) {
			t.Fatal("wrong count")
		}
	}
}
