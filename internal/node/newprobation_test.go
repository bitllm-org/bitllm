package node

import (
	"testing"
	"time"
)

// A new node on probation is held to --new-daily, not to the larger --free-daily.
func TestNewNodeOnProbationKeepsNewDaily(t *testing.T) {
	t.Parallel()
	root := newEthKey(t)
	n := testNode(t, t.Context(), Config{Roots: []string{root.addr}, Open: true, OpenSlots: 2, OpenDaily: 1000,
		FreeDaily: 500, NewDaily: 10, Probation: 2 * time.Hour, Concurrency: 3})
	st, msg, a := n.admit(randomPeer(t), "", time.Now(), 0, 0)
	if st != 0 {
		t.Fatalf("not admitted: %d %s", st, msg)
	}
	if !a.t.probation || a.t.limit != 10 {
		t.Fatalf("probation=%v limit=%d, want true and the new-node quota 10", a.t.probation, a.t.limit)
	}
}
