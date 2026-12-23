package node

import (
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

func poolPeer(t *testing.T) peer.ID {
	t.Helper()
	p, err := peer.Decode(protocol.PoolNode)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRefusalSaysWhy: a server that never serves strangers for free does not
// tell them to come back tomorrow, and says where its tokens are sold only when
// the pool is let in. A client takes each of these as final for that server.
func TestRefusalSaysWhy(t *testing.T) {
	t.Parallel()
	pool, other, stranger := poolPeer(t), randomPeer(t), randomPeer(t)
	now := time.Now()
	set := func(p peer.ID) map[peer.ID]bool { return map[peer.ID]bool{p: true} }
	for name, c := range map[string]struct {
		cfg    Config
		status int
		want   string
		sold   bool
	}{
		"sold through the pool": {Config{Roots: testRoots, PaidPeers: set(pool), FreeDaily: 1, NewDaily: 1, OpenDailyHard: true}, 403, msgPaidOnly, true},
		"sold elsewhere":        {Config{Roots: testRoots, PaidPeers: set(other), FreeDaily: 1, OpenDailyHard: true}, 403, msgPaidOnly, false},
		"members only":          {Config{Roots: testRoots, OpenDailyHard: true}, 403, msgMembersOnly, false},
		"a list with the pool":  {Config{Roots: testRoots, Allow: set(pool)}, 403, msgNotAllowed, true},
		"a list":                {Config{Roots: testRoots, Allow: set(other)}, 403, msgNotAllowed, false},
		// Strangers are never served here, but members are, for free.
		"members and buyers": {Config{Roots: testRoots, PaidPeers: set(pool), OpenDailyHard: true}, 403, msgMembersOnly, true},
		"denied pool":        {Config{Roots: testRoots, PaidPeers: set(pool), Deny: set(pool), FreeDaily: 1, OpenDailyHard: true}, 403, msgPaidOnly, false},
		// No members at all: every node has the quota of one credit, and used it.
		"one credit a day": {Config{PaidPeers: set(pool), FreeDaily: 1}, 403, msgPaidOnly, true},
	} {
		c.cfg.Concurrency = 1
		n := testNode(t, t.Context(), c.cfg)
		if name == "one credit a day" {
			n.quota.Add("node:"+stranger.String(), 5, now)
		}
		status, msg, _ := n.admitWithAddr(stranger, "", "m", now, 0, 10)
		if status != c.status || !strings.HasPrefix(msg, c.want) || strings.Contains(msg, protocol.PoolURL) != c.sold ||
			strings.Contains(msg, "00:00") || !notAllowed(status, msg) {
			t.Errorf("%s: %d %q", name, status, msg)
		}
	}
	// A friend on the list who spent a real quota gets it back tomorrow.
	f := testNode(t, t.Context(), Config{Allow: map[peer.ID]bool{stranger: true, pool: true}, PaidPeers: set(pool), Concurrency: 1, FreeDaily: 1000})
	f.quota.Add("node:"+stranger.String(), 1000, now)
	if status, msg, _ := f.admitWithAddr(stranger, "", "m", now, 0, 10); status != 429 || !strings.HasPrefix(msg, msgQuotaSpent) {
		t.Errorf("listed friend past the quota: %d %q", status, msg)
	}
	// A free allowance that is really spent does come back.
	n := testNode(t, t.Context(), Config{Roots: testRoots, Concurrency: 1, Open: true, OpenDaily: 100, OpenDailyHard: true, PaidPeers: set(pool)})
	n.quota.Add(openPool, 100, now)
	if status, msg, _ := n.admitWithAddr(stranger, "", "m", now, 0, 10); status != 429 || !strings.HasPrefix(msg, msgPoolSpent) {
		t.Errorf("open server with its pool spent: %d %q", status, msg)
	}
}

func TestNoFree(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		t    protocol.Terms
		want bool
	}{
		{protocol.Terms{}, false},
		{protocol.Terms{Allow: true}, true},
		{protocol.Terms{Daily: 1, New: 1}, true},
		{protocol.Terms{Daily: 5_000_000, New: 1}, false},      // nothing today, but tomorrow
		{protocol.Terms{Daily: 1, New: 1, Spare: true}, false}, // and more when it is idle
		{protocol.Terms{Open: true, Daily: 5_000_000, New: 1_000_000}, false},
	} {
		if got := c.t.NoFree(); got != c.want {
			t.Errorf("%+v: %v", c.t, got)
		}
	}
}

// TestListStates: the list tells a model worth trying from one that failed and
// one that is not free, and it is in that order. What answered counts for more
// than what its server states.
func TestListStates(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	closed := &protocol.Terms{Allow: true}
	now := time.Now()
	add := func(terms *protocol.Terms, models ...string) peer.ID {
		p := randomPeer(t)
		n.remember(p, protocol.Announce{Models: models, Free: 1, Max: 1, Terms: terms})
		return p
	}
	add(closed, "a-paid", "half")
	add(nil, "half")
	broken := add(nil, "b-broken")
	n.peerMem.failed(broken, "b-broken", now.Add(-10*time.Minute)) // the cooldown is over
	add(nil, "m-new")
	n.peerMem.answered(add(closed, "z-listed"), "z-listed", now)

	var got []string
	for _, m := range modelList(t, n) {
		got = append(got, m["id"].(string)+"="+m["state"].(string))
	}
	if s := strings.Join(got, " "); s != "z-listed=answered half=untested m-new=untested b-broken=failing a-paid=not_free" {
		t.Fatalf("list: %s", s)
	}
}

// TestBadRequestIsNoOutage: a server that refuses one request of ours, as one
// that is too long, is not listed as failing. One that breaks is.
func TestBadRequestIsNoOutage(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]string{400: "answered", 413: "answered", 502: "failing"} {
		client := clientNode(t)
		p := addScriptedPeer(t, client, "m", 1, refuseWith(status, "no"))
		client.peerMem.answered(p.id, "m", time.Now())
		if got, _, body, _ := ask(t, gatewayOf(t, client), chatPath, chatBody); got != status {
			t.Fatalf("got %d %q", got, body)
		}
		if got := modelList(t, client)[0]["state"]; got != want {
			t.Errorf("after a %d: %v, want %s", status, got, want)
		}
	}
}

// TestRefusalRevivesNoFailure: an old failure stays over when the server then
// refuses one request.
func TestRefusalRevivesNoFailure(t *testing.T) {
	t.Parallel()
	var pm peerMemory
	p, t0 := randomPeer(t), time.Now()
	pm.failed(p, "m", t0)
	pm.refusedRequest(p, "m", t0.Add(50*time.Minute))
	if !pm.failing(p, "m", t0.Add(51*time.Minute)) || pm.failing(p, "m", t0.Add(61*time.Minute)) {
		t.Fatal("the failure should count for an hour, whatever was refused since")
	}
}

// TestFreeServerFirst: of two servers of a model, the one that is open to us is
// asked first, until the other one has answered.
func TestFreeServerFirst(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	n.noExplore = true
	closed, open := randomPeer(t), randomPeer(t)
	n.remember(closed, protocol.Announce{Models: []string{"m"}, Free: 9, Max: 9, Terms: &protocol.Terms{Allow: true}})
	n.remember(open, protocol.Announce{Models: []string{"m"}, Free: 0, Max: 1, Terms: &protocol.Terms{Open: true}})
	if c := n.candidates("m"); len(c) != 2 || c[0] != open {
		t.Fatalf("candidates %v, want %v first", c, open)
	}
	// Having answered once, however long ago, it is ranked like any other.
	n.peerMem.answered(closed, "m", time.Now().Add(-2*answeredRecently))
	if c := n.candidates("m"); c[0] != closed {
		t.Fatalf("candidates %v, want %v first", c, closed)
	}
}

// TestHostErrorIsReadable: the JSON of a host's own model server becomes a
// sentence, with a next step after it.
func TestHostErrorIsReadable(t *testing.T) {
	t.Parallel()
	client := clientNode(t)
	addScriptedPeer(t, client, "m", 1, refuseWith(402, `{"error":{"message":"Monthly limit reached","type":"x"}}`))
	got, _, body, _ := ask(t, gatewayOf(t, client), chatPath, chatBody)
	msg := errorMessage(t, body)
	if got != 502 || !strings.HasPrefix(msg, "all peers refused: the model server behind this host says: Monthly limit reached. ") ||
		!strings.Contains(msg, "bitllm models --test") {
		t.Fatalf("got %d %q", got, msg)
	}
}

// TestOldSellerAndSimilarModel: a seller on an older version blames today's
// quota. Its terms say better, and the closest model that answered is named first.
func TestOldSellerAndSimilarModel(t *testing.T) {
	t.Parallel()
	client := clientNode(t)
	p := addScriptedPeer(t, client, "big-1214-uncensored", 1, refuseWith(429, msgPoolSpent))
	client.remember(p.id, protocol.Announce{Models: []string{"big-1214-uncensored"}, Free: 1, Max: 1, Terms: &protocol.Terms{Daily: 1}})
	for _, m := range []string{"a-tiny", "tee/x/big-1214-uncensored"} {
		q := randomPeer(t)
		client.mu.Lock()
		client.peers[q] = &peerInfo{Announce: protocol.Announce{Models: []string{m}, Max: 1}, seen: time.Now()}
		client.mu.Unlock()
		client.peerMem.answered(q, m, time.Now())
	}
	got, _, body, _ := ask(t, gatewayOf(t, client), chatPath, strings.Replace(chatBody, `"m"`, `"big-1214-uncensored"`, 1))
	msg := errorMessage(t, body)
	if got != 403 || strings.Contains(msg, "00:00") || !strings.Contains(msg, protocol.PoolURL) ||
		!strings.HasSuffix(msg, "recently: tee/x/big-1214-uncensored, a-tiny") {
		t.Fatalf("got %d %q", got, msg)
	}
}

// TestNoPlainAdviceForSealed: when a sealed model fails, the error names no model
// that would get the prompt in the clear.
func TestNoPlainAdviceForSealed(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	p, q := randomPeer(t), randomPeer(t)
	n.remember(p, protocol.Announce{Models: []string{"x/deep-flash"}, Max: 1})
	n.peerMem.answered(p, "x/deep-flash", time.Now())
	if msg := n.instead("tee/x/deep-flash"); strings.Contains(msg, "x/deep-flash") || !strings.Contains(msg, "not encrypted") {
		t.Fatalf("%q", msg)
	}
	n.remember(q, protocol.Announce{Models: []string{"other"}, Sealed: []string{"other"}, Max: 1})
	n.peerMem.answered(q, "tee/other", time.Now())
	if msg := n.instead("tee/x/deep-flash"); !strings.HasSuffix(msg, "recently: tee/other") {
		t.Fatalf("%q", msg)
	}
}

// TestFreeServerHeardWhileRefused: a new node that knows only a seller asks a
// server that announces during the refusal before it gives up.
func TestFreeServerHeardWhileRefused(t *testing.T) {
	t.Parallel()
	client := clientNode(t)
	addScriptedPeer(t, client, "m", 1, func(s network.Stream, req inferReq) {
		addScriptedPeer(t, client, "m", 1, honestAnswer)
		refuseWith(403, msgPaidOnly)(s, req)
	})
	if got, _, body, err := ask(t, gatewayOf(t, client), chatPath, chatBody); err != nil || got != 200 {
		t.Fatalf("got %d %q, %v", got, body, err)
	}
}

// TestUnreachableAndNotFree: waiting does not help with a server that would
// refuse us anyway.
func TestUnreachableAndNotFree(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	n.remember(randomPeer(t), protocol.Announce{Models: []string{"far"}, Free: 1, Max: 1, Terms: &protocol.Terms{Allow: true}})
	w := post(n, `{"model":"far","messages":[{"role":"user","content":"hi"}]}`)
	msg := errorMessage(t, w.Body.String())
	if w.Code != 502 || !strings.Contains(msg, "failed to dial") || strings.Contains(msg, "wait a minute") || !strings.Contains(msg, protocol.PoolURL) {
		t.Fatalf("%d %q", w.Code, msg)
	}
}
