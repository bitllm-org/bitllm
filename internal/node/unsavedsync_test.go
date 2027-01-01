package node

import (
	"context"
	"testing"
	"time"
)

// Receipts that a sync brought but the disk did not get come again after a
// restart: the saved cursor does not pass them.
func TestUnsavedReceiptsSyncAgain(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seed := testNode(t, ctx, Config{})
	seedReceipts(t, seed, 2)
	cfg := Config{Listen: []string{"/ip4/127.0.0.1/tcp/0"}, DataDir: t.TempDir(), DHTServer: true,
		AnnounceEvery: 300 * time.Millisecond, Concurrency: 2}
	open := func() (*Node, func()) {
		n, err := New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		connected(t, n, seed)
		letSyncAgain(seed, n)
		return n, func() {
			n.host.Close()
			for _, f := range n.closers {
				f()
			}
			n.closeState()
		}
	}
	syncs := func(n *Node, want int) {
		t.Helper()
		if _, err := n.syncReceipts(ctx, seed.host.ID()); err != nil {
			t.Fatal(err)
		}
		jobs := 0
		for _, c := range n.receipts.Tally() {
			jobs += c.Jobs
		}
		if jobs != want {
			t.Fatalf("%d jobs, want %d", jobs, want)
		}
	}

	first, stop := open()
	syncs(first, 2)
	first.receipts.Close() // from here on nothing reaches the file
	seedReceipts(t, seed, 3)
	letSyncAgain(seed, first)
	syncs(first, 5)
	stop()

	again, stop := open()
	defer stop()
	syncs(again, 5)
}
