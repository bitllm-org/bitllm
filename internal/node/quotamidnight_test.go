package node

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A request whose clock reading was taken just before 00:00 UTC can reach the
// quota just after it: handleInfer reads time.Now() and passes it to
// admitWithAddr, which does file, member and contributor lookups before it
// touches the quota. That stale day must not throw away credits already
// charged today.
func TestStaleAdmissionKeepsTodaysQuota(t *testing.T) {
	t.Parallel()
	p := peer.ID("12D3KooWBHQuotaUser")
	other := peer.ID("12D3KooWBHQuotaOther")
	n := testNode(t, t.Context(), Config{Concurrency: 2, FreeDaily: 1000})

	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	today := midnight.Add(12 * time.Hour)
	yesterday := midnight.Add(-time.Second)

	// A job served today has charged 500 of the daily credits.
	st, msg, a := n.admitWithAddr(p, "", "m", today, 0, 500)
	if st != 0 || a.w != nil {
		t.Fatalf("p admitted today: %d %s", st, msg)
	}
	n.done(a.t, 500, today)
	if got := n.quota.Used("node:"+p.String(), today); got != 500 {
		t.Fatalf("used today = %d, want 500", got)
	}

	// A request admitted just before midnight reaches the quota with that
	// earlier clock reading, after midnight has already rolled the day.
	st, msg, b := n.admitWithAddr(other, "", "m", yesterday, 0, 100)
	if st != 0 || b.w != nil {
		t.Fatalf("other admitted: %d %s", st, msg)
	}
	n.done(b.t, 0, today)

	// Today credits must still be charged, not forgotten by that stale reading.
	if got := n.quota.Used("node:"+p.String(), today); got != 500 {
		t.Fatalf("used today = %d after a request admitted before midnight, want 500", got)
	}
	if got := n.quota.Room("node:"+p.String(), 1000, today); got != 500 {
		t.Fatalf("room today = %d, want 500 (1000 - 500 used)", got)
	}
}
