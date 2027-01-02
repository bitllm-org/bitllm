package receipts

import (
	"os"
	"testing"
	"time"
)

// A failed disk sync is remembered: the next one may succeed without the lines.
func TestFailedSyncIsRemembered(t *testing.T) {
	a := openStore(t, storePath(t))
	c, s := newParty(t), newParty(t)
	a.Add(receipt(t, c, s, time.Now().Unix(), 1))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe() // cannot be synced
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	good := a.f
	a.f = w
	err = a.Flush()
	a.f = good
	if err == nil {
		t.Skip("a pipe can be synced here")
	}
	if a.Flush() == nil {
		t.Error("forgotten")
	}
}
