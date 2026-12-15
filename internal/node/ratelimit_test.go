package node

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCoolFor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		h    string
		want time.Duration
	}{
		{"", upCoolDefault},
		{"3", 3 * time.Second},
		{"0", upCoolMin},
		{"3600", upCoolMax},
		{now.Add(20 * time.Second).Format(http.TimeFormat), 20 * time.Second},
		{"soon", upCoolDefault},
	} {
		h := http.Header{}
		if c.h != "" {
			h.Set("Retry-After", c.h)
		}
		if got := coolFor(h, now); got != c.want {
			t.Errorf("Retry-After %q: %s, want %s", c.h, got, c.want)
		}
	}
}

func TestCoolUpstreamScope(t *testing.T) {
	t.Parallel()
	n := &Node{}
	now := time.Now()
	h := http.Header{"Retry-After": {"5"}}
	pe := n.coolUpstream("a", `{"error":{"message":"Model-specific rate limit exceeded."}}`, h, now)
	if !isBusy(pe.status, pe.msg) {
		t.Fatalf("not busy: %d %q", pe.status, pe.msg)
	}
	if n.upstreamCooling("a", now) == 0 || n.upstreamCooling("b", now) != 0 {
		t.Fatal("a model's limit should hold that model only")
	}
	n.coolUpstream("a", `{"error":{"message":"Rate limit exceeded."}}`, h, now)
	if n.upstreamCooling("b", now) == 0 {
		t.Fatal("a key's limit should hold every model")
	}
	if n.upstreamCooling("b", now.Add(6*time.Second)) != 0 {
		t.Fatal("still held after the reset")
	}
}

// A client whose request meets the API's rate limit waits it out in its own
// gateway; the server does not call the API again until the limit resets.
func TestUpstreamRateLimitHold(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
			return
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"Model-specific rate limit exceeded. Please retry after the reset time.","type":"rate_limit_error"}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`)
	}))
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	srv := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", Models: map[string]string{"m": "m"}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	for deadline := time.Now().Add(20 * time.Second); len(client.candidates("m")) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no discovery")
		}
		time.Sleep(100 * time.Millisecond)
	}
	start := time.Now()
	w := post(client, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ok") {
		t.Fatalf("%d: %s", w.Code, w.Body)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("API called %d times, want 2 (the 429, then once after the reset)", c)
	}
	if el := time.Since(start); el < 2*time.Second {
		t.Fatalf("answered after %s, before the limit reset", el)
	}
	if srv.upstreamCooling("m", time.Now()) != 0 {
		t.Fatal("still held")
	}
}
