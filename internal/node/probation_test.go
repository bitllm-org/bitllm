package node

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// New uninvited ids on probation share the throttled slots: rotating ids
// cannot hold more than throttleSlots together, and a known id is unaffected.
func TestProbationCapsRotatingIDs(t *testing.T) {
	n := testNode(t, t.Context(), Config{
		Concurrency: 12, Open: true, OpenSlots: 10,
		Probation: 2 * time.Hour, // throttleSlots = 2, throttleReserve = 3
		Roots:     []string{"0xf3f527b70af6012f328d3ede7fcd3f5f3ca6cba2"},
	})
	now := time.Now()
	var granted int
	for i := 0; i < 8; i++ {
		id := peer.ID("12D3KooWFarm" + string(rune('A'+i)))
		st, _, a := n.admitWithAddr(id, "", "m", now, 0, 1000)
		if st == 0 && a.w == nil {
			granted++
		}
	}
	if granted != 2 {
		t.Fatalf("8 fresh ids got %d slots, want 2 (shared throttled cap)", granted)
	}
	// An id first seen long ago is a normal open peer and is still served.
	old := peer.ID("12D3KooWOldUser")
	n.probation.m[old.String()] = now.Add(-3 * time.Hour).Unix()
	for i := 0; i < 6; i++ {
		if st, msg, a := n.admitWithAddr(old, "", "m", now, 0, 1000); st != 0 || a.w != nil {
			t.Fatalf("established id refused at job %d: %d %s", i, st, msg)
		}
	}
	// After the window the fresh id graduates.
	if n.onProbation(peer.ID("12D3KooWFarmA"), now.Add(3*time.Hour)) {
		t.Fatal("still on probation after the window")
	}
	if n.refused.probation.Load() != 8 {
		t.Fatalf("probation counter %d, want 8", n.refused.probation.Load())
	}
}

// Releasing a throttled job frees the shared cap for the next one.
func TestProbationSlotReleased(t *testing.T) {
	n := testNode(t, t.Context(), Config{Concurrency: 4, Open: true, OpenSlots: 3, Probation: time.Hour, Roots: []string{"0xf3f527b70af6012f328d3ede7fcd3f5f3ca6cba2"}})
	now := time.Now()
	a := peer.ID("12D3KooWNewA")
	b := peer.ID("12D3KooWNewB")
	st, _, adm := n.admitWithAddr(a, "", "m", now, 0, 1000)
	if st != 0 || adm.w != nil {
		t.Fatalf("first new id not served: %d", st)
	}
	if st, _, _ := n.admitWithAddr(b, "", "m", now, 0, 1000); st == 0 {
		t.Fatal("second new id served past throttle-slots=1")
	}
	n.qmu.Lock()
	n.releaseLocked(adm.t)
	n.qmu.Unlock()
	if st, _, adm2 := n.admitWithAddr(b, "", "m", now, 0, 1000); st != 0 || adm2.w != nil {
		t.Fatalf("second new id not served after release: %d", st)
	}
}
