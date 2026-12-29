package members_test

import (
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/members"
)

// A member's invite dated before it was a member does not count. A later, valid
// invite from the same member to the same account does, and must make that
// account a member: "A member is the root account or anyone a member invited."
// The store must not refuse it because the earlier invite holds the id.
func TestReinviteAfterStaleInvite(t *testing.T) {
	root, a, b := newEthKey(t), newEthKey(t), newEthKey(t)
	m := openMembers(t, t.TempDir()+"/m.json", []string{root.addr}, nil)
	now := time.Now().Unix()
	if !m.Add(root.invite(a.addr, now)) {
		t.Fatal("root invite refused")
	}
	// a signed its invite to b before it was a member (its clock was behind).
	if m.Add(a.invite(b.addr, now-10)) {
		t.Fatal("an invite that does not count was stored")
	}
	if m.Compute().Member[b.addr] {
		t.Fatal("test setup: the stale invite counts")
	}
	// a invites b again, now that a is a member; Check agrees it would be stored.
	it := a.invite(b.addr, now+1)
	if err := m.Check(it); err != nil {
		t.Fatalf("a valid re-invite was refused by Check: %v", err)
	}
	m.Add(it)
	if !m.Compute().Member[b.addr] {
		t.Fatal("b is not a member after a valid invite from member a")
	}
}

// The same through a sync, whichever invite comes first: every node ends with the
// same members.
func TestReinviteAfterStaleInviteBatch(t *testing.T) {
	root, a, b := newEthKey(t), newEthKey(t), newEthKey(t)
	now := time.Now().Unix()
	stale, good := a.invite(b.addr, now-10), a.invite(b.addr, now+1)
	for _, order := range [][]members.Item{{stale, good}, {good, stale}} {
		m := openMembers(t, t.TempDir()+"/m.json", []string{root.addr}, nil)
		m.AddBatch([]members.Item{root.invite(a.addr, now)})
		for _, it := range order {
			m.AddBatch([]members.Item{it})
		}
		if !m.Compute().Member[b.addr] || len(m.Items()) != 2 {
			t.Fatalf("member %v, %d items", m.Compute().Member[b.addr], len(m.Items()))
		}
	}
}
