package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestModelsTest(t *testing.T) {
	listed := []listedModel{{ID: "gone", Nodes: 1}, {ID: "slow", Nodes: 1}, {ID: "fast", Nodes: 2, Context: 131072}, {ID: "full", Nodes: 1}, {ID: "late", Nodes: 1}}
	var mu sync.Mutex
	asked := map[string]int{}
	got := testModels(listed, func(_ context.Context, id string) (string, string, time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		asked[id]++
		switch id {
		case "slow":
			return "ok", "other/model", 3 * time.Second
		case "fast":
			return "ok", "fast", 400 * time.Millisecond
		case "full":
			return "busy", "", 0
		case "late": // reached on the second dial
			if asked[id] == 2 {
				return "ok", "late", time.Second
			}
		}
		return "unreachable", "", 0
	})
	var order []string
	for _, r := range got {
		order = append(order, r.ID+"="+r.State)
	}
	if s := strings.Join(order, " "); s != "fast=ok late=ok slow=ok gone=unreachable full=busy" {
		t.Fatalf("order: %s", s)
	}
	if asked["gone"] != testTries || asked["full"] != 1 {
		t.Fatalf("asked %v", asked)
	}
	text := describeModels(got, true)
	works, rest, _ := strings.Cut(text, "Busy, may work in a minute:")
	busy, avoid, ok := strings.Cut(rest, "Do not use now:")
	if !ok || !strings.Contains(works, "answered in 0.4 s, 2 nodes, context 131072 tokens") ||
		!strings.Contains(works, "the server calls it other/model") || strings.Contains(works, "calls it fast") ||
		!strings.Contains(avoid, "cannot be reached from here") || !strings.Contains(busy, "every slot is taken") {
		t.Fatalf("text:\n%s", text)
	}
}

func TestModelsTestIsCapped(t *testing.T) {
	var listed []listedModel
	for range testMaxModels + 5 {
		listed = append(listed, listedModel{ID: "m"})
	}
	var mu sync.Mutex
	n := 0
	testModels(listed, func(context.Context, string) (string, string, time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		n++
		return "failed", "", 0
	})
	if n != testMaxModels {
		t.Fatalf("asked %d models", n)
	}
}

func TestAskModel(t *testing.T) {
	for _, c := range []struct {
		status          int
		body, state, as string
	}{
		{200, `{"model":"real-name","choices":[{}]}`, "ok", "real-name"},
		{200, `{"model":"\u001b[31mred","choices":[{}]}`, "ok", ""}, // not printed to a terminal
		{200, `{"choices":[]}`, "failed", ""},
		{200, `nonsense`, "failed", ""},
		{429, `{"error":{"message":"busy"}}`, "busy", ""},
		{502, `{"error":{"message":"all peers failed: failed to dial any server for m"}}`, "unreachable", ""},
		{502, `{"error":{"message":"all peers refused: upstream unavailable"}}`, "failed", ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer k" {
				t.Error("the key was not sent")
			}
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		state, as, _ := askModel(t.Context(), strings.TrimPrefix(srv.URL, "http://"), "k", "m")
		srv.Close()
		if state != c.state || as != c.as {
			t.Errorf("%d %s: %q %q", c.status, c.body, state, as)
		}
	}
}

// TestAskModelSlow: no answer in time is told apart from a broken answer.
func TestAskModelSlow(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
	defer srv.Close()
	defer close(done)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if state, _, _ := askModel(ctx, strings.TrimPrefix(srv.URL, "http://"), "", "m"); state != "slow" {
		t.Fatalf("state %q", state)
	}
}

// The plain list says what the node saw itself, and nothing for a model it
// has not tried or a node too old to say.
func TestModelsListSaysWhatTheNodeSaw(t *testing.T) {
	now := time.Now()
	text := describeModels([]modelResult{
		{listedModel: listedModel{ID: "works", Nodes: 1, Reachable: "answered", ReachableAt: now.Add(-3 * time.Minute).Unix()}},
		{listedModel: listedModel{ID: "new", Nodes: 1, Reachable: "untested"}},
		{listedModel: listedModel{ID: "far", Nodes: 1, Reachable: "unreachable", ReachableAt: now.Unix()}},
		{listedModel: listedModel{ID: "old", Nodes: 1}},
	}, false)
	for _, want := range []string{
		"works\n      1 node, answered here 3 minutes ago\n",
		"new\n      1 node\n",
		"far\n      1 node, could not be reached from here just now\n",
		"old\n      1 node\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
