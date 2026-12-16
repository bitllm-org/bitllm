package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
)

// recentClient is a node that only uses the network. testNode makes a public
// node, which would take the whole history.
func recentClient(t *testing.T, seed *Node) *Node {
	t.Helper()
	client := testNode(t, t.Context(), Config{})
	client.allReceipts = false
	connected(t, client, seed)
	return client
}

// TestClientSyncsRecentReceipts: a node that shares nothing gets the latest
// receipts and everyone's claims, then only what is new.
func TestClientSyncsRecentReceipts(t *testing.T) {
	t.Parallel()
	seed := testNode(t, t.Context(), Config{})
	seed.syncGate.maxReceipts = 2 // what a seed gives at most, whatever is asked
	seedReceipts(t, seed, 30)
	client := recentClient(t, seed)

	if _, err := client.syncReceipts(t.Context(), seed.host.ID()); err != nil {
		t.Fatal(err)
	}
	// Two recent ones, and the server's earliest.
	if got := len(client.receipts.All()); got < 2 || got > 3 {
		t.Fatalf("%d receipts after the first sync", got)
	}
	cur := client.syncCursors.get(seed.host.ID())
	if _, id := seed.receipts.End(); !cur.Recent || cur.ID != id || !seed.receipts.Continues(cur.Since, cur.ID) {
		t.Fatalf("cursor %+v", cur)
	}
	if statusOf(t, client)["credits_partial"] != true {
		t.Fatal("status does not say that credits are partial")
	}
	had := len(client.receipts.All())
	letSyncAgain(seed, client)
	if added, err := client.syncReceipts(t.Context(), seed.host.ID()); err != nil || added != 0 {
		t.Fatalf("nothing is new, yet the next sync added %d, %v", added, err)
	}
	if len(client.receipts.All()) != had || !client.syncCursors.get(seed.host.ID()).Recent {
		t.Fatal("the next sync lost the mark")
	}

	// Once it serves, it needs the rest.
	client.allReceipts = true
	seed.syncGate.maxReceipts = 100
	letSyncAgain(seed, client)
	if _, err := client.syncReceipts(t.Context(), seed.host.ID()); err != nil {
		t.Fatal(err)
	}
	if got, want := len(client.receipts.All()), len(seed.receipts.All()); got != want {
		t.Fatalf("%d of %d receipts after the node began to serve", got, want)
	}
	if client.syncCursors.partial() {
		t.Fatal("still marked as partial")
	}
}

// TestRecentIsOnlyForAFreshCursor: a client that has a valid position gets all
// that follows it, whatever it asks for.
func TestRecentIsOnlyForAFreshCursor(t *testing.T) {
	t.Parallel()
	seed := testNode(t, t.Context(), Config{})
	seed.syncGate.every = time.Nanosecond
	seedReceipts(t, seed, 5)
	client := recentClient(t, seed)
	_, id := seed.receipts.End()
	// Position 0 of this very store is a cursor, so nothing is skipped.
	lines := readResponse(t, client, seed, fmt.Sprintf(`{"since":0,"cursor_id":%q,"recent":1}`+"\n", id))
	receipts := 0
	for _, l := range lines {
		if l["receipt"] != nil {
			receipts++
		}
	}
	last := lines[len(lines)-1]
	if receipts != 5 || last["recent"] != nil {
		t.Fatalf("%d receipts, closing line %v", receipts, last)
	}
}

// TestOldClientGetsRecentReceipts: a node from before v0.8.16 cannot say what it
// needs. While it does not announce it gets recent receipts and then what is new;
// once it announces, the cursor it was given gets it the whole history.
func TestOldClientGetsRecentReceipts(t *testing.T) {
	t.Parallel()
	seed := testNode(t, t.Context(), Config{})
	seed.syncGate.maxReceipts = 2
	seedReceipts(t, seed, 30)
	total := len(seed.receipts.All())
	// A bare host, since testNode makes a relay, which announces.
	h, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	if err := h.Connect(t.Context(), peer.AddrInfo{ID: seed.host.ID(), Addrs: seed.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	client := &Node{host: h}
	ask := func(since int64, id, more string) (receipts int, end syncEnd) {
		t.Helper()
		letSyncAgain(seed, client)
		lines := readResponse(t, client, seed, fmt.Sprintf(`{"since":%d,"cursor_id":%q%s}`+"\n", since, id, more))
		if len(lines) == 0 {
			t.Fatal("the seed refused the sync")
		}
		for _, l := range lines {
			if l["receipt"] != nil {
				receipts++
			}
		}
		last, _ := json.Marshal(lines[len(lines)-1])
		if err := json.Unmarshal(last, &end); err != nil || end.Cursor == nil {
			t.Fatalf("closing line %s: %v", last, err)
		}
		return receipts, end
	}

	got, end := ask(0, "", "")
	if got < 2 || got > 3 || end.More || !end.Recent {
		t.Fatalf("fresh: %d receipts, closing line %v", got, end)
	}
	since, id := *end.Cursor, end.StoreID
	if id != seed.receipts.StoreID()+recentMark {
		t.Fatalf("store id %q", id)
	}
	// Nothing is new. An updated client repeats the cursor and adds recent.
	for _, more := range []string{"", `,"recent":2`} {
		got, end = ask(since, id, more)
		if got != 0 || end.StoreID != id || !end.Recent {
			t.Fatalf("again with %q: %d receipts, closing line %v", more, got, end)
		}
	}
	// A position in the whole history stays one: a server whose model is down
	// does not announce either.
	seed.syncGate.maxReceipts = 100
	if got, end = ask(0, seed.receipts.StoreID(), ""); got != total || end.Recent {
		t.Fatalf("continue: %d of %d receipts, closing line %v", got, total, end)
	}
	// Asking for all of it works without an announce, marked cursor or not.
	for _, from := range []string{"", id} {
		if got, end = ask(since, from, `,"all":true`); got != total || end.StoreID != seed.receipts.StoreID() {
			t.Fatalf("all from %q: %d of %d receipts, closing line %v", from, got, total, end)
		}
	}
	// It begins to serve.
	seed.remember(client.host.ID(), protocol.Announce{Models: []string{"m"}, Max: 1})
	if got, end = ask(since, id, ""); got != total || end.StoreID != seed.receipts.StoreID() || end.Recent {
		t.Fatalf("serving: %d of %d receipts, closing line %v", got, total, end)
	}
}

// TestModelListOrderAndContext: what answered goes first, what just failed goes
// last, and the context is the shortest one stated.
func TestModelListOrderAndContext(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	a, b, c := randomPeer(t), randomPeer(t), randomPeer(t)
	n.remember(a, protocol.Announce{Models: []string{"a-dead", "shared"}, Max: 1, Context: map[string]int{"shared": 200000}})
	n.remember(b, protocol.Announce{Models: []string{"m-new", "shared"}, Max: 1, Context: map[string]int{"shared": 131072}})
	n.remember(c, protocol.Announce{Models: []string{"z-works"}, Max: 1})
	n.peerMem.failed(a, "a-dead", time.Now())
	n.peerMem.failed(a, "shared", time.Now()) // b may still answer it
	n.peerMem.answered(c, "z-works", time.Now())

	want := map[string]string{"z-works": "answered", "m-new": "untested", "shared": "untested", "a-dead": "unreachable"}
	var ids []string
	for _, m := range modelList(t, n) {
		ids = append(ids, m["id"].(string))
		if m["reachable"] != want[m["id"].(string)] {
			t.Errorf("%s: reachable = %v", m["id"], m["reachable"])
		}
		if _, ok := m["reachable_at"]; ok == (m["reachable"] == "untested") {
			t.Errorf("%s: reachable_at = %v", m["id"], m["reachable_at"])
		}
		switch m["id"] {
		case "shared":
			if m["context_length"] != float64(131072) {
				t.Errorf("context_length = %v", m["context_length"])
			}
		case "m-new":
			if _, ok := m["context_length"]; ok {
				t.Error("a context nobody stated")
			}
		}
	}
	if got := strings.Join(ids, " "); got != "z-works m-new shared a-dead" {
		t.Fatalf("order: %s", got)
	}
}

// TestModelListReachability: a model whose servers failed stays marked and last
// after the first short cooldown, so a newcomer does not pick it again a
// minute later, and is fair again once the failure is old or a server answers.
func TestModelListReachability(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	a, b := randomPeer(t), randomPeer(t)
	n.remember(a, protocol.Announce{Models: []string{"a-far"}, Max: 1})
	n.remember(b, protocol.Announce{Models: []string{"b-new"}, Max: 1})
	list := func() (order string, states map[string]any) {
		states = map[string]any{}
		var ids []string
		for _, m := range modelList(t, n) {
			ids = append(ids, m["id"].(string))
			states[m["id"].(string)] = m["reachable"]
		}
		return strings.Join(ids, " "), states
	}

	n.peerMem.failed(a, "a-far", time.Now().Add(-5*time.Minute)) // its 60 s cooldown is over
	if order, states := list(); order != "b-new a-far" || states["a-far"] != "unreachable" {
		t.Fatalf("after a failure: %s %v", order, states)
	}
	n.peerMem.answered(a, "a-far", time.Now())
	if order, states := list(); order != "a-far b-new" || states["a-far"] != "answered" {
		t.Fatalf("after an answer: %s %v", order, states)
	}
}

func TestPeerMemorySeen(t *testing.T) {
	var pm peerMemory
	p := randomPeer(t)
	now := time.Now()
	check := func(at time.Time, want string) {
		t.Helper()
		if got, _ := pm.seen(p, "m", at); got != want {
			t.Fatalf("at +%v: %s, want %s", at.Sub(now), got, want)
		}
	}
	check(now, reachUntested)
	pm.failed(p, "m", now)
	check(now.Add(peerCooldown+time.Second), reachUnreachable)
	check(now.Add(failedRecently), reachUntested) // a fixed host comes back
	pm.answered(p, "m", now.Add(time.Minute))
	check(now.Add(2*time.Minute), reachAnswered)
	pm.failed(p, "m", now.Add(3*time.Minute)) // the newest event wins
	if got, at := pm.seen(p, "m", now.Add(4*time.Minute)); got != reachUnreachable || !at.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("after answer then failure: %s at %v", got, at)
	}
	check(now.Add(3*time.Minute+failedRecently), reachAnswered) // the hour-old answer still counts
}

// TestUnreachableServerError: the error for a server that cannot be dialed is
// short, holds no address, and names a model that works.
func TestUnreachableServerError(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	n.remember(randomPeer(t), protocol.Announce{Models: []string{"far"}, Free: 1, Max: 1})
	ask := func() string {
		w := post(n, `{"model":"far","messages":[{"role":"user","content":"hi"}]}`)
		var v struct{ Error struct{ Message string } }
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != 502 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return v.Error.Message
	}
	msg := ask()
	if !strings.Contains(msg, "failed to dial") || !strings.Contains(msg, "bitllm models --test") ||
		strings.Contains(msg, "/ip4/") || strings.Contains(msg, "12D3Koo") || len(msg) > 300 {
		t.Fatalf("error: %s", msg)
	}
	near := randomPeer(t)
	n.remember(near, protocol.Announce{Models: []string{"near"}, Max: 1})
	n.peerMem.answered(near, "near", time.Now())
	if msg := ask(); !strings.HasSuffix(msg, "These answered recently: near") {
		t.Fatalf("error: %s", msg)
	}
}

func TestDialFailedKeepsTheCause(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	cause := errors.New("cause")
	if err := n.dialFailed(randomPeer(t), cause); !errors.Is(err, errDial) || !errors.Is(err, cause) {
		t.Fatalf("%v", err)
	}
	other := testNode(t, t.Context(), Config{})
	connected(t, n, other)
	if err := n.dialFailed(other.host.ID(), cause); errors.Is(err, errDial) {
		t.Fatal("a connected server counted as unreachable")
	}
}

// TestContextFromUpstream: the upstream's numbers are announced under the
// public name, and numbers peers would refuse are left out.
func TestContextFromUpstream(t *testing.T) {
	t.Parallel()
	n := &Node{models: map[string]string{"public": "local", "lm": "lm", "odd": "odd", "none": "none"}}
	n.setContexts([]byte(`{"data":[{"id":"local","max_model_len":1048576},{"id":"lm","context_length":8192},{"id":"odd","max_model_len":-5},{"id":"none"}]}`))
	got := n.contexts()
	if len(got) != 2 || got["public"] != 1048576 || got["lm"] != 8192 {
		t.Fatalf("contexts %v", got)
	}
	a := protocol.Announce{Models: []string{"public", "lm"}, Max: 1, Context: got}
	if !protocol.ValidAnnounce(&a) {
		t.Fatal("our own announce is not valid")
	}
	a.Context = map[string]int{"other": 5}
	if protocol.ValidAnnounce(&a) {
		t.Fatal("a context for a model that is not announced")
	}
	capAnnounce(&a)
	if !protocol.ValidAnnounce(&a) {
		t.Fatal("capAnnounce left it in")
	}
}
