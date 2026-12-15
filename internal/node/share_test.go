package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shareCount is one session as GET /share and POST /share report it.
type shareCount struct {
	Start      int64 `json:"start"`
	End        int64 `json:"end"`
	Jobs       int64 `json:"jobs"`
	Nodes      int   `json:"nodes"`
	Owners     int   `json:"owners"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Credits    int64 `json:"credits"`
}

type shareAnswer struct {
	On       bool        `json:"on"`
	Upstream bool        `json:"upstream"`
	Changed  bool        `json:"changed"`
	Session  *shareCount `json:"session"`
	Last     *shareCount `json:"last"`
	Closed   *shareCount `json:"closed"`
}

func shareCall(t *testing.T, n *Node, body string) (int, shareAnswer) {
	t.Helper()
	w := httptest.NewRecorder()
	if body == "" {
		n.Gateway().ServeHTTP(w, gwReq("GET", "/share", nil))
	} else {
		n.Gateway().ServeHTTP(w, gwReq("POST", "/share", strings.NewReader(body)))
	}
	var a shareAnswer
	json.Unmarshal(w.Body.Bytes(), &a)
	return w.Code, a
}

// TestShareSwitch: with sharing off a server withdraws its model and refuses
// peers, while its own gateway still answers it, and "off" answers with what
// the session did. On again, it is listed and a new session counts from zero.
func TestShareSwitch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds") // 40 prompt + 10 completion tokens = 20 credits a reply
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1",
		Models: map[string]string{"ds": "local-ds"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	eventually(t, 20*time.Second, "no discovery", func() bool { return len(client.candidates("ds")) > 0 })
	ask := `{"model":"ds","messages":[{"role":"user","content":"hi"}]}`

	for range 2 {
		if w := post(client, ask); w.Code != 200 {
			t.Fatalf("sharing on: %d %s", w.Code, w.Body)
		}
	}
	eventually(t, 5*time.Second, "the session did not count both jobs", func() bool {
		_, a := shareCall(t, server, "")
		return a.Session != nil && a.Session.Jobs == 2
	})

	code, a := shareCall(t, server, `{"on":false}`)
	if code != 200 || a.On || !a.Changed || a.Session != nil || a.Closed == nil {
		t.Fatalf("off: %d %+v", code, a)
	}
	want := shareCount{Start: a.Closed.Start, End: a.Closed.End, Jobs: 2, Nodes: 1, Owners: 1, Prompt: 80, Completion: 20, Credits: 40}
	if *a.Closed != want || a.Closed.End == 0 {
		t.Fatalf("closed session %+v, want %+v", *a.Closed, want)
	}
	eventually(t, 20*time.Second, "model still announced with sharing off", func() bool { return len(client.candidates("ds")) == 0 })
	// A peer that still has the server from an earlier announce is told why.
	_, err := client.infer(ctx, server.host.ID(), "/chat/completions", []byte(ask), false, httptest.NewRecorder(), 0)
	if err == nil || !strings.Contains(err.Error(), "stopped sharing") {
		t.Fatalf("a request with sharing off: %v", err)
	}
	if w := post(server, ask); w.Code != 200 {
		t.Fatalf("the server's own gateway with sharing off: %d %s", w.Code, w.Body)
	}
	if _, a := shareCall(t, server, ""); a.On || a.Last == nil || a.Last.Jobs != 2 {
		t.Fatalf("GET /share with sharing off: %+v", a)
	}
	w := httptest.NewRecorder()
	server.Gateway().ServeHTTP(w, gwReq("GET", "/status", nil))
	if !strings.Contains(w.Body.String(), `"sharing":false`) {
		t.Fatalf("/status with sharing off: %s", w.Body)
	}

	if code, a := shareCall(t, server, `{"on":true}`); code != 200 || !a.On || !a.Changed || a.Session == nil || a.Session.Jobs != 0 {
		t.Fatalf("on: %d %+v", code, a)
	}
	eventually(t, 20*time.Second, "model not announced again", func() bool { return len(client.candidates("ds")) > 0 })
	if w := post(client, ask); w.Code != 200 {
		t.Fatalf("sharing on again: %d %s", w.Code, w.Body)
	}
	eventually(t, 5*time.Second, "the new session did not count its job", func() bool {
		_, a := shareCall(t, server, "")
		return a.Session != nil && a.Session.Jobs == 1 && a.Last != nil && a.Last.Jobs == 2
	})
	if _, a := shareCall(t, server, `{"on":true}`); a.Changed {
		t.Fatal(`a second {"on":true} changed something`)
	}
}

// TestShareStateKept: share.json keeps the switch and the open session across
// a restart, and a job that ends after "off" counts in the session it closed.
func TestShareStateKept(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "share.json")
	start := time.Unix(1_800_000_000, 0)
	s := openShare(path, start)
	t.Cleanup(func() { s.save.Close() })
	held := s.current()
	s.served(held, "p1", 40, 10, 20)
	s.served(held, "p2", 40, 10, 20)
	s.served(held, "p2", 0, 0, 0) // no answer went out
	s.save.Flush()

	s = openShare(path, start.Add(time.Hour))
	if off, open, _ := s.snapshot(); off || open.Start != start.Unix() || open.Jobs != 2 || len(open.Peers) != 2 {
		t.Fatalf("after a restart while on: off=%v %+v", off, open)
	}
	held = s.current()
	changed, closed := s.set(false, start.Add(2*time.Hour))
	if !changed || closed.End != start.Add(2*time.Hour).Unix() || closed.Jobs != 2 || closed.Credits != 40 {
		t.Fatalf("off: %v %+v", changed, closed)
	}
	s.served(held, "p3", 4, 1, 2) // it was running when "off" came
	s.save.Flush()

	s = openShare(path, start.Add(3*time.Hour))
	off, open, last := s.snapshot()
	if !off || !s.isOff() || open != nil || last.Jobs != 3 || last.Peers["p3"] != 2 {
		t.Fatalf("after a restart while off: off=%v open=%+v last=%+v", off, open, last)
	}
	if changed, _ := s.set(false, start.Add(3*time.Hour)); changed {
		t.Fatal("off twice changed something")
	}
	s.set(true, start.Add(4*time.Hour))
	if _, open, _ := s.snapshot(); open.Jobs != 0 || open.Start != start.Add(4*time.Hour).Unix() {
		t.Fatalf("on: %+v", open)
	}
}

// TestShareHeldSession: a job running when sharing is turned off still counts
// in the ended session even if sharing is turned on again before it finishes.
func TestShareHeldSession(t *testing.T) {
	t.Parallel()
	start := time.Unix(1_800_000_000, 0)
	s := openShare(filepath.Join(t.TempDir(), "share.json"), start)
	t.Cleanup(func() { s.save.Close() })
	held := s.current()
	s.set(false, start.Add(time.Hour))
	s.set(true, start.Add(2*time.Hour))
	s.served(held, "p1", 4, 1, 2)
	_, open, last := s.snapshot()
	if last == nil || last.Jobs != 1 || last.Credits != 2 || open == nil || open.Jobs != 0 {
		t.Fatalf("job finished after on again: open=%+v last=%+v", open, last)
	}
}

// TestShareSessionBounded: a session lists at most maxSharePeers nodes, and
// still counts the jobs of the others.
func TestShareSessionBounded(t *testing.T) {
	t.Parallel()
	s := openShare(filepath.Join(t.TempDir(), "share.json"), time.Now())
	t.Cleanup(func() { s.save.Close() })
	held := s.current()
	for i := range maxSharePeers + 5 {
		s.served(held, fmt.Sprintf("p%d", i), 4, 1, 2)
	}
	s.served(held, "p0", 4, 1, 2) // a listed node goes on counting
	_, open, _ := s.snapshot()
	if len(open.Peers) != maxSharePeers || open.Unlisted != 5 || open.Jobs != maxSharePeers+6 || open.Peers["p0"] != 4 {
		t.Fatalf("peers=%d unlisted=%d jobs=%d p0=%d", len(open.Peers), open.Unlisted, open.Jobs, open.Peers["p0"])
	}
}

// TestShareOwners: the nodes linked to one account count as one owner, and a
// node with no account as its own.
func TestShareOwners(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	owner := newEthKey(t)
	c1, id1, _ := signedClaim(t, owner, time.Now().Unix())
	c2, id2, _ := signedClaim(t, owner, time.Now().Unix())
	if !n.claims.Add(c1) || !n.claims.Add(c2) {
		t.Fatal("claims not stored")
	}
	sess := newShareSession(time.Now())
	sess.Peers = map[string]int64{id1.String(): 30, id2.String(): 10, "12D3KooWNoAccount": 20}
	r := n.shareReport(sess, time.Now())
	if r["nodes"] != 3 || r["owners"] != 2 {
		t.Fatalf("nodes=%v owners=%v, want 3 and 2", r["nodes"], r["owners"])
	}
}

// TestShareGateway: the switch takes only a clear request, only on a node that
// shares a model, and only from this machine.
func TestShareGateway(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()
	server := testNode(t, ctx, Config{Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})
	plain := testNode(t, ctx, Config{})
	for _, body := range []string{`{}`, `{"on":"no"}`, `not json`} {
		if code, _ := shareCall(t, server, body); code != 400 {
			t.Fatalf("%s: %d, want 400", body, code)
		}
	}
	if code, _ := shareCall(t, plain, `{"on":false}`); code != 409 {
		t.Fatalf("a node that shares no model: %d, want 409", code)
	}
	if code, a := shareCall(t, plain, ""); code != 200 || a.Upstream {
		t.Fatalf("GET /share on a node that shares no model: %d %+v", code, a)
	}
	r := gwReq("POST", "/share", strings.NewReader(`{"on":false}`))
	r.Header.Set("Origin", "http://evil.example")
	w := httptest.NewRecorder()
	server.Gateway().ServeHTTP(w, r)
	if w.Code != 403 || server.share.isOff() {
		t.Fatalf("a cross-origin POST: %d, sharing off=%v", w.Code, server.share.isOff())
	}
}
