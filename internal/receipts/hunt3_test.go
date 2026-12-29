//go:build linux

package receipts

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestFailedEarliestKeepsTheEarliest: a store keeps each server's earliest
// receipt past retention, because it is what tells a peer that the server "has
// ever served" (and so how many invites its owner may use). A write that fails
// because the disk is full must not lose the earliest receipt that is already
// on disk: StreamRecent must still send it.
func TestFailedEarliestKeepsTheEarliest(t *testing.T) {
	path := storePath(t)
	cl, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	kept := receipt(t, cl, s, now-200*day, 1) // past retention: kept only as the earliest
	writeLines(t, path, kept)
	rs := openStore(t, path)
	sent := func() map[string]bool {
		t.Helper()
		got := map[string]bool{}
		err := rs.StreamRecent(10, 1<<20, func(line []byte) error {
			var sr SignedReceipt
			if err := json.Unmarshal(line, &sr); err != nil {
				t.Fatalf("line %q is not a receipt: %v", line, err)
			}
			got[sr.Receipt.Job] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !sent()[kept.Receipt.Job] {
		t.Fatal("the earliest receipt was not sent before the failed write")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	undo := limitFile2(t, fi.Size()) // the disk is full: no room for another byte
	older := receipt(t, cl, s, now-300*day, 1)
	if !rs.Add(older) {
		t.Fatal("refused")
	}
	undo()
	if !sent()[kept.Receipt.Job] {
		t.Fatalf("after a failed write StreamRecent no longer sends the server's earliest receipt (it sent %v)", sent())
	}
}
