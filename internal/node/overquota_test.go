package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A node past its daily quota is refused by default; with --spare-over-quota
// it is served on spare slots and yields to a normal peer that waits.
func TestSpareOverQuota(t *testing.T) {
	heavy := peer.ID("12D3KooWHeavyUser")
	other := peer.ID("12D3KooWOtherUser")
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cfg := Config{Concurrency: 4, Open: true, OpenSlots: 4, FreeDaily: 1000, OpenDaily: 1_000_000}

	off := testNode(t, t.Context(), cfg)
	off.quota.Add("node:"+heavy.String(), 1000, now)
	if st, _, _ := off.admitWithAddr(heavy, "", "m", now, 0, 500); st != 429 {
		t.Fatalf("without the flag a node past quota is refused, got %d", st)
	}

	cfg.SpareOverQuota = true
	n := testNode(t, t.Context(), cfg)
	n.quota.Add("node:"+heavy.String(), 1000, now)
	st, _, a := n.admitWithAddr(heavy, "", "m", now, 0, 500)
	if st != 0 || !a.t.overQuota || !a.t.throttle || a.t.open {
		t.Fatalf("idle server should serve the node past quota on the spare lane: st=%d ticket=%+v", st, a.t)
	}
	if got := n.refused.overQuota.Load(); got != 1 {
		t.Fatalf("overquota admissions = %d, want 1", got)
	}
	// It may not take every slot: the throttled lane keeps one in reserve.
	var held []admission
	for range 3 {
		if st, _, b := n.admitWithAddr(heavy, "", "m", now, 0, 500); st == 0 {
			held = append(held, b)
		}
	}
	if n.inflight.Load() >= int32(cfg.Concurrency) {
		t.Fatalf("over-quota node took every slot (%d)", n.inflight.Load())
	}
	// A normal peer still gets a slot at once.
	if st, _, b := n.admitWithAddr(other, "", "m", now, 0, 500); st != 0 || b.t.overQuota {
		t.Fatalf("normal peer should be served normally, got %d", st)
	} else {
		n.done(b.t, 100, now)
	}
	// Its usage is still charged, the open pool is not.
	n.done(a.t, 300, now)
	for _, b := range held {
		n.done(b.t, 0, now)
	}
	if used := n.quota.Used("node:"+heavy.String(), now); used != 1300 {
		t.Fatalf("heavy used %d, want 1300", used)
	}
	if n.throttleInflight != 0 || n.inflight.Load() != 0 {
		t.Fatalf("slots leaked: throttled %d inflight %d", n.throttleInflight, n.inflight.Load())
	}

	// A throttled node past its reduced cap stays refused: the flag is for
	// nodes the owner has nothing against.
	gray := peer.ID("12D3KooWGrayNode")
	n = testNode(t, t.Context(), cfg)
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, "throttle.txt"), []byte(gray.String()+" daily=1000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.quota.Add("node:"+gray.String(), 1000, now)
	if st, _, _ := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 500); st != 429 {
		t.Fatalf("throttled node past its cap should be refused, got %d", st)
	}
}

// On an idle 12-slot server a node past its quota is not held to the
// throttled lane's farm cap: it gets every spare slot up to its per-peer
// share, leaving only the reserve for normal users.
func TestSpareOverQuotaBeyondLaneCap(t *testing.T) {
	heavy := peer.ID("12D3KooWHeavyUser")
	other := peer.ID("12D3KooWOtherUser")
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cfg := Config{Concurrency: 12, Open: true, OpenSlots: 8, FreeDaily: 1000, OpenDaily: 1_000_000, SpareOverQuota: true}
	n := testNode(t, t.Context(), cfg)
	n.quota.Add("node:"+heavy.String(), 1000, now)
	laneCap := n.throttleCapLocked()
	want := min(n.perPeerSlots(), int32(cfg.Concurrency)-n.throttleReserve())
	if want <= laneCap {
		t.Fatalf("test needs per-peer share %d above lane cap %d", want, laneCap)
	}
	var held []admission
	for range 12 {
		if st, _, b := n.admitWithAddr(heavy, "", "m", now, 0, 500); st == 0 {
			held = append(held, b)
		}
	}
	if int32(len(held)) != want {
		t.Fatalf("over-quota node got %d slots at once, want %d (lane cap %d)", len(held), want, laneCap)
	}
	// A normal peer still gets a slot at once from the reserve.
	if st, _, b := n.admitWithAddr(other, "", "m", now, 0, 500); st != 0 {
		t.Fatalf("normal peer should be served at once, got %d", st)
	} else {
		n.done(b.t, 0, now)
	}
	for _, b := range held {
		n.done(b.t, 0, now)
	}
	if n.throttleInflight != 0 || n.inflight.Load() != 0 {
		t.Fatalf("slots leaked: throttled %d inflight %d", n.throttleInflight, n.inflight.Load())
	}
}
