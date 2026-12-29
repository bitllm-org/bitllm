package node

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/receipts"
	"github.com/libp2p/go-libp2p/core/peer"
)

// docs/sharing.md: a paid peer skips --new-daily, and throttle.txt still wins:
// the owner's line says how much it may use a day.
func TestPaidThrottledNew(t *testing.T) {
	pool := peer.ID("12D3KooWPoolNode")
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	n := testNode(t, t.Context(), Config{Concurrency: 8, FreeDaily: 1, NewDaily: 1, OpenDailyHard: true,
		Roots: testRoots, PaidPeers: map[peer.ID]bool{pool: true}})
	os.WriteFile(filepath.Join(n.cfg.DataDir, "throttle.txt"), []byte(pool.String()+" slots=2 daily=5000000\n"), 0o600)
	st, msg, a := n.admitWithAddr(pool, "", "m", now, 0, 1000)
	if st != 0 {
		t.Fatalf("first: %d %s", st, msg)
	}
	if a.t.limit != 5_000_000 {
		t.Errorf("limit %d, want 5000000 from the owner's line", a.t.limit)
	}
	n.done(a.t, 1000, now)
	if st, msg, _ := n.admitWithAddr(pool, "", "m", now, 0, 1000); st != 0 {
		t.Fatalf("paying peer refused after 1000 of 5000000 credits: %d %s", st, msg)
	}
}

const rvStream = "data: {\"choices\":[{\"text\":\"hello world, this is it\"}]}\n\ndata: {\"choices\":[{\"text\":\"\",\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

// A client of the release before signs 0 completion tokens for a /completions
// stream without usage. An upgraded server must still countersign it (docs/compat.md).
func TestOldClientCompletionsReceipt(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Write([]byte(`{"data":[{"id":"ds"}]}`))
			return
		}
		w.Write([]byte(rvStream))
	}))
	defer up.Close()
	srv := testNode(t, t.Context(), Config{Upstream: up.URL + "/v1", Models: map[string]string{"ds": "ds"}, Open: true})
	cl := testNode(t, t.Context(), Config{Bootstrap: srv.Addrs()[:1]})
	for i := 0; len(cl.candidates("ds")) == 0; i++ {
		if i > 200 {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	p := srv.host.ID()
	s, err := cl.openInfer(t.Context(), p, "/bitllm/infer/1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(inferReq{Job: "old-job", Path: "/completions", Body: json.RawMessage(`{"model":"ds","prompt":"x","stream":true}`)})
	s.Write(append(b, '\n'))
	s.CloseWrite()
	var got strings.Builder
	buf := make([]byte, 4096)
	for {
		k, err := s.Read(buf)
		got.Write(buf[:k])
		if err != nil {
			break
		}
	}
	_, body, _ := strings.Cut(got.String(), "\n")
	var m meter
	pipe(&strings.Builder{}, nil, strings.NewReader(body), true, &m)
	m.chars = 0 // what the release before counts here
	key, _ := receipts.Key(cl.receiptSeed, p, time.Now())
	id, _ := peer.IDFromPrivateKey(key)
	r := receipts.Receipt{Job: "old-job", Model: "ds", Client: id.String(), Server: p.String(), Output: m.sum(), TS: time.Now().Unix()}
	sig, _ := key.Sign(r.Bytes())
	time.Sleep(300 * time.Millisecond)
	if err := cl.deliverReceipt(p, receipts.SignedReceipt{Receipt: r, ClientSig: sig}); err != nil {
		t.Fatalf("the receipt is lost: %v (body %q)", err, body)
	}
}

func TestPinnedOwnModel(t *testing.T) {
	mk := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/models") {
				w.Write([]byte(`{"data":[{"id":"ds"}]}`))
				return
			}
			w.Write([]byte(`{"who":"` + name + `","usage":{"prompt_tokens":4,"completion_tokens":1}}`))
		}))
	}
	ua, ub := mk("a"), mk("b")
	defer ua.Close()
	defer ub.Close()
	a := testNode(t, t.Context(), Config{Upstream: ua.URL + "/v1", Models: map[string]string{"ds": "ds"}, Open: true})
	b := testNode(t, t.Context(), Config{Upstream: ub.URL + "/v1", Models: map[string]string{"ds": "ds"}, Open: true, Bootstrap: a.Addrs()[:1]})
	for i := 0; len(b.candidates("ds")) == 0; i++ {
		if i > 200 {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ask := func(p string) string {
		w := httptest.NewRecorder()
		r := gwReq("POST", "/v1/chat/completions", strings.NewReader(`{"model":"ds","messages":[]}`))
		if p != "" {
			r.Header.Set(askPeerHeader, p)
		}
		b.Gateway().ServeHTTP(w, r)
		return w.Body.String()
	}
	for p, want := range map[string]string{"": `"b"`, a.host.ID().String(): `"a"`, b.host.ID().String(): `"b"`} {
		if got := ask(p); !strings.Contains(got, `"who":`+want) {
			t.Errorf("pinned %q: %s, want %s", p, got, want)
		}
	}
}
