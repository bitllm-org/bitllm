package node

import (
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

var testRoots = []string{"0xf3f527b70af6012f328d3ede7fcd3f5f3ca6cba2"}

// Fresh uninvited ids share the throttled slots, however many there are.
func TestProbationCapsRotatingIDs(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{
		Concurrency: 12, Open: true, OpenSlots: 10, Roots: testRoots,
		Probation: 2 * time.Hour, // throttleSlots = 2, 4 while normal load is light
	})
	now := time.Now()
	granted := 0
	for i := 0; i < 8; i++ {
		id := peer.ID("12D3KooWFarm" + string(rune('A'+i)))
		if st, _, a := n.admitWithAddr(id, "", "m", now, 0, 1000); st == 0 && a.w == nil {
			granted++
		}
	}
	if granted != 4 {
		t.Fatalf("8 fresh ids on an idle server got %d slots, want 4", granted)
	}
	// A refused probation request says why.
	_, msg, _ := n.admitWithAddr(peer.ID("12D3KooWFarmZ"), "", "m", now, 0, 1000)
	if !strings.HasPrefix(msg, msgBusy) || !strings.Contains(msg, "new node") {
		t.Fatalf("probation refusal %q", msg)
	}
	// An established id is a normal open peer.
	old := peer.ID("12D3KooWOldUser")
	n.rep.f.IDs[old.String()] = &repEntry{F: 1, G: 1}
	for i := 0; i < 4; i++ {
		if st, msg, a := n.admitWithAddr(old, "", "m", now, 0, 1000); st != 0 || a.w != nil {
			t.Fatalf("established id refused at job %d: %d %s", i, st, msg)
		}
	}
}

// Waiting alone never graduates an id: it must also use credits on
// probation, and only so many ids graduate per day.
func TestProbationGraduation(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{
		Concurrency: 12, Open: true, Roots: testRoots,
		Probation: 2 * time.Hour, ProbationCredits: 2_000_000, GraduationsDaily: 2,
	})
	now := time.Now()
	ids := []peer.ID{"12D3KooWAgedA", "12D3KooWAgedB", "12D3KooWAgedC"}
	for _, id := range ids {
		n.onProbation(id, now)
	}
	later := now.Add(3 * time.Hour)
	if !n.onProbation(ids[0], later) {
		t.Fatal("pre-aged id with no usage graduated")
	}
	for _, id := range ids {
		n.repCharge(id, 2_500_000, later)
	}
	if n.onProbation(ids[0], later) || n.onProbation(ids[1], later) {
		t.Fatal("aged id with enough usage did not graduate")
	}
	if !n.onProbation(ids[2], later) {
		t.Fatal("third graduation passed the daily cap of 2")
	}
	if n.onProbation(ids[2], later.Add(24*time.Hour)) {
		t.Fatal("did not graduate the next day")
	}
	// Usage alone without the time does not graduate either.
	fresh := peer.ID("12D3KooWFreshHeavy")
	n.onProbation(fresh, later)
	n.repCharge(fresh, 10_000_000, later)
	if !n.onProbation(fresh, later.Add(time.Hour)) {
		t.Fatal("heavy fresh id graduated before the probation time")
	}
}

// Releasing a throttled job frees the shared cap for the next one, and the
// cap shrinks back once normal users take the server.
func TestProbationSlotReleased(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{Concurrency: 4, Open: true, OpenSlots: 4, Probation: time.Hour, Roots: testRoots})
	now := time.Now()
	var adms []admission
	for _, id := range []peer.ID{"12D3KooWNewA", "12D3KooWNewB"} {
		st, _, a := n.admitWithAddr(id, "", "m", now, 0, 1000)
		if st != 0 || a.w != nil {
			t.Fatalf("new id %s not served on an idle server: %d", id, st)
		}
		adms = append(adms, a)
	}
	if st, _, _ := n.admitWithAddr(peer.ID("12D3KooWNewC"), "", "m", now, 0, 1000); st == 0 {
		t.Fatal("third new id served past the widened cap of 2")
	}
	n.qmu.Lock()
	n.releaseLocked(adms[0].t)
	n.qmu.Unlock()
	if st, _, a := n.admitWithAddr(peer.ID("12D3KooWNewC"), "", "m", now, 0, 1000); st != 0 || a.w != nil {
		t.Fatalf("new id not served after a release: %d", st)
	}
}
