package node

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A pool that pays is one node id for many customers: the free limits that
// bound an unknown id must not bound it, and free traffic waits behind it.
func TestPaidPeer(t *testing.T) {
	t.Parallel()
	pool, free := peer.ID("12D3KooWPoolNode"), peer.ID("12D3KooWFreeUser")
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cfg := Config{Concurrency: 4, Open: true, OpenSlots: 4, FreeDaily: 1000, NewDaily: 500, OpenDaily: 2000,
		OpenDailyHard: true, Probation: time.Hour, Roots: testRoots, PaidPeers: map[peer.ID]bool{pool: true}}
	n := testNode(t, t.Context(), cfg)
	n.quota.Add(openPool, 2000, now) // the free pool is spent
	if st, _, _ := n.admitWithAddr(free, "", "m", now, 0, 100); st != 429 {
		t.Fatalf("free peer with the pool spent: %d, want 429", st)
	}
	// It takes every slot, far past any daily quota, also with others waiting.
	var held []ticket
	for i := range 4 {
		st, msg, a := n.admitWithAddr(pool, "", "m", now, 0, 1_000_000)
		if st != 0 || a.t.key != "" || a.t.open || a.t.throttle {
			t.Fatalf("paid job %d: %d %s %+v", i, st, msg, a.t)
		}
		held = append(held, a.t)
	}
	// A free peer queued earlier, and aged, still goes after a paid one.
	wf := queueDirect(t, n, free, classOpen, time.Now().Add(-time.Minute))
	st, _, a := n.admitWithAddr(pool, "", "m", now, time.Minute, 100)
	if st != 202 {
		t.Fatalf("paid job with all slots taken: %d, want queued", st)
	}
	n.done(held[0], 100, now)
	select {
	case <-a.w.ready:
	default:
		t.Fatal("the free slot did not go to the paid job")
	}
	if wf.state != waitPending {
		t.Fatal("the free job was served ahead of the paid one")
	}
	if n.quota.Used("node:"+pool.String(), now) != 0 {
		t.Fatal("a paid job was charged to the free quota")
	}
	// It may queue more than one ordinary peer's share.
	for i := range maxPerPeerQueue + 2 {
		if st, msg, _ := n.admitWithAddr(pool, "", "m", now, time.Minute, 100); st != 202 {
			t.Fatalf("queued paid job %d: %d %s", i, st, msg)
		}
	}
	// The owner's deny still wins.
	cfg.Deny = map[peer.ID]bool{pool: true}
	if st, _, _ := testNode(t, t.Context(), cfg).admitWithAddr(pool, "", "m", now, 0, 1); st != 403 {
		t.Fatalf("denied paid peer: %d", st)
	}
}
