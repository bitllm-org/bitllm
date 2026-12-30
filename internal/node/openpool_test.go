package node

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// poolNet is an open server with probation, a member, an uninvited id it has
// known for long, and a shared pool of 100 credits.
func poolNet(t *testing.T, change func(*Config)) (n *Node, member, old peer.ID) {
	root, key := newEthKey(t), newEthKey(t)
	cfg := Config{Roots: []string{root.addr}, Open: true, OpenDaily: 100, FreeDaily: 1000, NewDaily: 500,
		Probation: time.Hour, ProbationCredits: 60, Concurrency: 12}
	if change != nil {
		change(&cfg)
	}
	n = testNode(t, t.Context(), cfg)
	if !n.members.Add(root.invite(key.addr, 1)) {
		t.Fatal("invite refused")
	}
	member, _ = claimNode(t, n, key)
	old = randomPeer(t)
	n.onProbation(old, time.Now())
	n.rep.mu.Lock()
	n.rep.f.IDs[old.String()] = &repEntry{F: 1, G: 1}
	n.rep.mu.Unlock()
	return n, member, old
}

// Once --open-daily is spent, a new id waits for an idle server like any other
// uninvited one. On an idle server its first request is still served.
func TestOpenPoolSpentIsIdleOnlyForAll(t *testing.T) {
	t.Parallel()
	for _, spare := range []bool{false, true} {
		n, member, old := poolNet(t, func(c *Config) { c.SpareOverQuota = spare })
		now := time.Now()
		n.quota.Settle(openPool, 0, 100, now)
		for _, id := range []peer.ID{randomPeer(t), old} {
			_, _, job := n.admit(member, "", now, 0, 1)
			if st, msg, _ := n.admit(id, "", now, 0, 1); st != 429 || msg != msgUninvited {
				t.Fatalf("spare %v, busy: %d %q, want 429 %q", spare, st, msg, msgUninvited)
			}
			st, _, a := n.admit(id, "", now, time.Minute, 1) // it may wait for the idle server
			if st != 202 || a.w == nil {
				t.Fatalf("spare %v, busy: %d, want a place in the queue", spare, st)
			}
			n.done(job.t, 0, now)
			select {
			case <-a.w.ready:
			default:
				t.Fatal("still waiting on an idle server")
			}
			n.done(a.w.t, 0, now)
			used := n.quota.Used(openPool, now)
			st, msg, a := n.admit(id, "", now, 0, 1)
			if st != 0 {
				t.Fatalf("spare %v, idle: %d %q, want served", spare, st, msg)
			}
			n.done(a.t, 7, now)
			if got := n.quota.Used(openPool, now) - used; id != old && got != 7 {
				t.Fatalf("spare %v: the pool counted %d of 7 credits", spare, got)
			}
		}
		if n.inflight.Load() != 0 || n.openInflight.Load() != 0 || n.throttleInflight != 0 {
			t.Fatal("slots leaked")
		}
	}
}

// A new id past its own quota is refused, as before: --spare-over-quota is not for it.
func TestOpenPoolSpentNewIDKeepsItsQuota(t *testing.T) {
	t.Parallel()
	n, member, _ := poolNet(t, func(c *Config) { c.SpareOverQuota = true })
	now, id := time.Now(), randomPeer(t)
	n.quota.Settle(openPool, 0, 100, now)
	_, _, a := n.admit(id, "", now, 0, 1)
	if a.t.limit != 500 {
		t.Fatalf("limit %d, want --new-daily", a.t.limit)
	}
	n.done(a.t, 500, now)
	if n.rep.f.IDs[id.String()].C != 500 {
		t.Fatal("its credits no longer count toward graduation")
	}
	if st, msg, _ := n.admit(id, "", now, 0, 1); st != 429 || msg != msgQuotaSpent {
		t.Fatalf("idle: %d %q", st, msg)
	}
	n.admit(member, "", now, 0, 1)
	if st, msg, _ := n.admit(id, "", now, 0, 1); st != 429 || msg != msgQuotaSpent {
		t.Fatalf("busy: %d %q", st, msg)
	}
}

// While the pool lasts nothing changes: a new id gets spare slots, counted.
func TestOpenPoolLeftNewIDGetsSpareSlots(t *testing.T) {
	t.Parallel()
	n, member, _ := poolNet(t, nil)
	now := time.Now()
	n.admit(member, "", now, 0, 1)
	st, _, a := n.admit(randomPeer(t), "", now, 0, 1)
	if st != 0 || !a.t.throttle || !a.t.probation || !a.t.open {
		t.Fatalf("%d %+v", st, a.t)
	}
	n.done(a.t, 9, now)
	if got := n.quota.Used(openPool, now); got != 9 {
		t.Fatalf("pool %d, want 9", got)
	}
}

// Credits that a running job holds are not used: a new id keeps its spare slots.
func TestOpenPoolHeldIsNotSpent(t *testing.T) {
	t.Parallel()
	n, _, old := poolNet(t, nil)
	now := time.Now()
	_, _, job := n.admit(old, "", now, 0, 100)
	st, _, a := n.admit(randomPeer(t), "", now, 0, 1)
	if st != 0 || !a.t.throttle {
		t.Fatalf("%d %+v", st, a.t)
	}
	n.done(a.t, 9, now)
	n.done(job.t, 1, now)
	if got := n.quota.Used(openPool, now); got != 10 {
		t.Fatalf("pool %d, want 10", got)
	}
}

// A new id that waits for an idle server is in nobody's way.
func TestNewIDWaitingForIdleBlocksNobody(t *testing.T) {
	t.Parallel()
	n, member, _ := poolNet(t, func(c *Config) { c.Concurrency = 4 })
	now := time.Now()
	n.quota.Settle(openPool, 0, 100, now)
	n.admit(member, "", now, 0, 1)
	if st, _, _ := n.admit(randomPeer(t), "", now, time.Minute, 1); st != 202 {
		t.Fatal(st)
	}
	for i := range 2 {
		if st, msg, _ := n.admit(member, "", now, 0, 1); st != 0 {
			t.Fatalf("member's job %d: %d %s", i+2, st, msg)
		}
	}
	n.qmu.Lock()
	defer n.qmu.Unlock()
	if n.nonThrottledWaiterLocked() || n.otherWaiterLocked(member) {
		t.Fatal("others make room for it")
	}
}

// What a waiting new id may use follows the pool, also across midnight.
func TestNewIDWaitingFollowsThePool(t *testing.T) {
	t.Parallel()
	n, member, old := poolNet(t, func(c *Config) { c.Concurrency = 4; c.OpenSlots = 1 })
	now := time.Now()
	_, _, m := n.admit(member, "", now, 0, 1)
	_, _, held := n.admit(old, "", now, 0, 100)
	_, _, m2 := n.admit(member, "", now, 0, 1) // 3 of 4 slots: only the reserve is left
	st, _, a := n.admit(randomPeer(t), "", now, time.Minute, 1)
	if st != 202 || a.w.class != classThrottled {
		t.Fatalf("%d %+v", st, a.w)
	}
	waits := func() bool {
		select {
		case <-a.w.ready:
			return false
		default:
			return true
		}
	}
	n.done(held.t, 100, now) // the pool is used up now
	n.done(m2.t, 0, now)
	if !waits() {
		t.Fatal("served on a busy server after the pool was used up")
	}
	n.quota.Settle(openPool, 0, -100, now) // as a new day does
	n.dispatch()
	if waits() || !a.w.t.throttle {
		t.Fatalf("still waiting though the pool has room: %+v", a.w.t)
	}
	n.done(a.w.t, 1, now)
	n.done(m.t, 0, now)
	if n.inflight.Load() != 0 || n.throttleInflight != 0 {
		t.Fatal("slots leaked")
	}
}
