package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestThrottleFileMatching(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	n := &Node{cfg: Config{DataDir: dir}}
	gray := peer.ID("12D3KooWGrayNode")
	other := peer.ID("12D3KooWNormalNode")
	path := filepath.Join(dir, "throttle.txt")

	if _, ok := n.fileThrottled(gray, "/ip4/1.2.3.4/tcp/4001"); ok {
		t.Fatal("throttled before throttle.txt exists")
	}

	content := "# comment\n" +
		gray.String() + " slots=1 daily=3000000 # gray operator\n" +
		"5.6.7.8 # host ip\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	n.throttleFile.checked = time.Time{}

	r, ok := n.fileThrottled(gray, "/ip4/1.2.3.4/tcp/4001")
	if !ok || r.slots != 1 || r.daily != 3_000_000 {
		t.Fatalf("peer match got (%+v, %v), want slots=1 daily=3000000", r, ok)
	}
	r, ok = n.fileThrottled(other, "/ip4/5.6.7.8/udp/4001/quic-v1")
	if !ok || r.slots != 1 || r.daily != 0 {
		t.Fatalf("direct IP match got (%+v, %v), want slots=1 daily=0", r, ok)
	}
	// Relayed connection must never match the relay IP.
	if _, ok := n.fileThrottled(other, "/ip4/5.6.7.8/tcp/4001/p2p/"+gray.String()+"/p2p-circuit"); ok {
		t.Fatal("relayed peer matched relay IP in throttle.txt")
	}
	if _, ok := n.fileThrottled(other, "/ip4/9.9.9.9/tcp/4001"); ok {
		t.Fatal("unrelated peer matched throttle.txt")
	}

	// Removing the file unthrottles live.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	n.throttleFile.checked = time.Time{}
	if _, ok := n.fileThrottled(gray, "/ip4/1.2.3.4/tcp/4001"); ok {
		t.Fatal("still throttled after removing throttle.txt")
	}
}

func TestThrottleSchedulingAndQuota(t *testing.T) {
	t.Parallel()
	gray := peer.ID("12D3KooWGrayNode")
	norm1 := peer.ID("12D3KooWNormal1")
	norm2 := peer.ID("12D3KooWNormal2")
	norm3 := peer.ID("12D3KooWNormal3")

	n := testNode(t, t.Context(), Config{
		Concurrency: 4, // throttleReserve = 1 -> gray can only run while inflight < 3
		Open:        true,
		OpenSlots:   3,
		FreeDaily:   25_000_000, // defaultThrottleDaily -> 2,500,000
		OpenDaily:   125_000_000,
	})
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, "throttle.txt"), []byte(gray.String()+" # gray\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Noon, UTC: step 2 goes ten minutes back, which in the first ten minutes
	// of a UTC day was yesterday, where the daily quota starts over.
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)

	// 1. Gray peer gets at most 1 concurrent slot even when server is otherwise idle.
	st, _, a1 := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 1000)
	if st != 0 || a1.w != nil {
		t.Fatalf("first gray request should take 1 slot, got status=%d", st)
	}
	st, _, _ = n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 1000)
	if st != 429 {
		t.Fatalf("second concurrent gray request should be refused (429), got %d", st)
	}
	// Gray peer gets at most 1 queued waiter; a second queued request is rejected immediately.
	st, _, aq1 := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, time.Minute, 1000)
	if st != 202 || aq1.w == nil {
		t.Fatalf("first queued gray request should queue (202), got %d", st)
	}
	st, _, _ = n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, time.Minute, 1000)
	if st != 429 {
		t.Fatalf("second queued gray request should be rejected (429), got %d", st)
	}
	n.cancelWait(aq1.w)
	n.done(a1.t, 1000, now)

	// 2. Spare-slot reserve: when 3 of 4 slots are busy (1 left = reserve), gray cannot take the last slot,
	//    but a normal peer CAN take it immediately.
	_, _, n1 := n.admitWithAddr(norm1, "", "m", now, 0, 1000)
	_, _, n2 := n.admitWithAddr(norm2, "", "m", now, 0, 1000)
	_, _, n3 := n.admitWithAddr(norm3, "", "m", now, 0, 1000)
	if n.inflight.Load() != 3 {
		t.Fatalf("expected 3 inflight, got %d", n.inflight.Load())
	}
	st, _, _ = n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 1000)
	if st != 429 {
		t.Fatalf("gray should not take the reserved last slot, got %d", st)
	}
	// Queue gray, age it by 10 minutes, then queue a normal peer: normal peer must still win!
	st, _, gq := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now.Add(-10*time.Minute), time.Minute, 1000)
	if st != 202 || gq.w == nil {
		t.Fatalf("expected gray to queue, got %d", st)
	}
	if ageClass(gq.w, now) != classThrottled {
		t.Fatalf("throttled waiter aged up to %d", ageClass(gq.w, now))
	}
	_, _, n4 := n.admitWithAddr(norm1, "", "m", now, 0, 1000)
	if n.inflight.Load() != 4 {
		t.Fatalf("normal peer should take the reserved 4th slot, inflight=%d", n.inflight.Load())
	}
	st, _, nq := n.admitWithAddr(norm2, "", "m", now, time.Minute, 1000)
	if st != 202 || nq.w == nil {
		t.Fatalf("expected normal peer to queue, got %d", st)
	}
	// Release one slot: normal waiter MUST be granted ahead of the 10-min-old gray waiter.
	n.done(n4.t, 1000, now)
	select {
	case <-nq.w.ready:
	default:
		t.Fatal("normal waiter was not granted ahead of aged throttled waiter")
	}
	select {
	case <-gq.w.ready:
		t.Fatal("throttled waiter should not have been granted while normal waiter existed")
	default:
	}
	n.cancelWait(gq.w)
	n.done(nq.w.t, 1000, now)
	n.done(n1.t, 1000, now)
	n.done(n2.t, 1000, now)
	n.done(n3.t, 1000, now)

	// 3. Reduced daily quota (2,500,000 for 25M server): exhausting 2.5M blocks gray with 429 quota.
	st, _, aq := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 2_499_000)
	if st != 0 {
		t.Fatalf("expected gray within 2.5M cap, got %d", st)
	}
	n.done(aq.t, 2_499_000, now)
	st, msg, _ := n.admitWithAddr(gray, "/ip4/1.2.3.4/tcp/4001", "m", now, 0, 5_000)
	if st != 429 || msg != msgQuotaSpent {
		t.Fatalf("expected gray quota exhausted (429), got %d %q", st, msg)
	}
	if n.refused.throttled.Load() == 0 {
		t.Fatal("expected refused.throttled counter > 0")
	}
}
