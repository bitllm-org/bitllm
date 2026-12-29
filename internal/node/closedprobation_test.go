package node

import (
	"testing"
	"time"
)

// TestClosedServerServesUninvitedOnlyWhenIdle: a server that is not --open
// serves an uninvited node only when nothing else runs (docs/access.md, rule
// 1), whether or not --probation is set: a fresh uninvited id must not take a
// slot while a member's job runs, and must not be served ahead of an uninvited
// id this server has known for longer, which is refused until the server is
// idle.
func TestClosedServerServesUninvitedOnlyWhenIdle(t *testing.T) {
	t.Parallel()
	root, memberKey := newEthKey(t), newEthKey(t)
	n := testNode(t, t.Context(), Config{Roots: []string{root.addr}, Concurrency: 4, Probation: time.Hour})
	if !n.members.Add(root.invite(memberKey.addr, 1)) {
		t.Fatal("invite refused")
	}
	member, _ := claimNode(t, n, memberKey)
	now := time.Now()
	st, msg, a := n.admitWithAddr(member, "", "m", now, 0, 1)
	if st != 0 {
		t.Fatalf("member job: %d %s", st, msg)
	}
	defer n.done(a.t, 0, now)

	// An uninvited id this server has known for a while is idle-only.
	old := randomPeer(t)
	n.onProbation(old, now)
	n.rep.mu.Lock()
	n.rep.f.IDs[old.String()] = &repEntry{F: 1, G: 1} // graduated, not on probation
	n.rep.mu.Unlock()
	if st, msg, _ := n.admitWithAddr(old, "", "m", now, 0, 1); st != 429 || msg != msgUninvited {
		t.Fatalf("an established uninvited id while a job runs: %d %q, want 429 %q", st, msg, msgUninvited)
	}
	// A brand-new uninvited id is on probation, and must be treated the same
	// way on a server that is not --open: no slot while a job runs.
	fresh := randomPeer(t)
	st, msg, got := n.admitWithAddr(fresh, "", "m", now, 0, 1)
	if st != 429 || msg != msgUninvited {
		if st == 0 {
			n.done(got.t, 0, now)
		}
		t.Fatalf("a new uninvited id on a closed, busy server: %d %q, want 429 %q", st, msg, msgUninvited)
	}
}
