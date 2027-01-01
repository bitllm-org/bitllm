package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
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
// last, more servers go first in between, and the context is the shortest one stated.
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

	var ids []string
	for _, m := range modelList(t, n) {
		ids = append(ids, m["id"].(string))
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
	if got := strings.Join(ids, " "); got != "z-works shared m-new a-dead" {
		t.Fatalf("order: %s", got)
	}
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

// TestServerHeardWhileDialing: right after a start a node may know only a
// server it cannot reach. A server that announces while the request waits on
// that dial is asked before the request gives up (#74).
func TestServerHeardWhileDialing(t *testing.T) {
	setVar(t, &dialTimeout, 500*time.Millisecond)
	client, _ := clientWithSilentServer(t)
	time.AfterFunc(100*time.Millisecond, func() { addScriptedPeer(t, client, "m", 1, honestAnswer) })
	if got, _, body, err := ask(t, gatewayOf(t, client), chatPath, chatBody); err != nil || got != 200 {
		t.Fatalf("got %d %q, %v", got, body, err)
	}
}

// TestAskPeerHeardWhileDialing: a request that names its server gets no answer
// from another one, also when that other one announces during the dial.
func TestAskPeerHeardWhileDialing(t *testing.T) {
	setVar(t, &dialTimeout, 500*time.Millisecond)
	client, silent := clientWithSilentServer(t)
	time.AfterFunc(100*time.Millisecond, func() { addScriptedPeer(t, client, "m", 1, honestAnswer) })
	w := httptest.NewRecorder()
	r := gwReq("POST", chatPath, strings.NewReader(chatBody))
	r.Header.Set(askPeerHeader, silent.String())
	client.Gateway().ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("got %d from %q: %s", w.Code, w.Header().Get("X-Bitllm-Peer"), w.Body)
	}
}

// TestBusyServerOutlastsUnreachableOne: a round in which one server says busy
// and another cannot be dialed is still a reason to wait for the busy one
// (#74).
func TestBusyServerOutlastsUnreachableOne(t *testing.T) {
	setVar(t, &dialTimeout, 300*time.Millisecond)
	setVar(t, &busyBackoff, 10*time.Millisecond)
	client, _ := clientWithSilentServer(t)
	var refusals atomic.Int32
	busy := addScriptedPeer(t, client, "m", 1, func(s network.Stream, req inferReq) {
		if refusals.Add(1) <= 3 {
			refuseWith(429, msgBusy)(s, req)
			return
		}
		honestAnswer(s, req)
	})
	got, hdr, body, err := ask(t, gatewayOf(t, client), chatPath, chatBody)
	if err != nil || got != 200 || hdr.Get("X-Bitllm-Peer") != busy.id.String() {
		t.Fatalf("got %d %q from %q, %v", got, body, hdr.Get("X-Bitllm-Peer"), err)
	}
}

// clientWithSilentServer returns a client that knows one server of model "m".
// That server takes the connection and never answers, so a dial to it runs
// until dialTimeout.
func clientWithSilentServer(t *testing.T) (*Node, peer.ID) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	addr, err := ma.NewMultiaddr(fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", l.Addr().(*net.TCPAddr).Port))
	if err != nil {
		t.Fatal(err)
	}
	client := clientNode(t)
	silent := randomPeer(t)
	client.host.Peerstore().AddAddr(silent, addr, peerstore.PermanentAddrTTL)
	client.remember(silent, protocol.Announce{Models: []string{"m"}, Free: 1, Max: 1})
	return client, silent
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
