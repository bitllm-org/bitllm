package receipts

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// limitFile makes writes past size fail part way, as a full disk does.
func limitFile(t *testing.T, size int64) func() {
	t.Helper()
	signal.Ignore(syscall.SIGXFSZ)
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: uint64(size), Max: old.Max}); err != nil {
		t.Skip(err)
	}
	done := false
	back := func() {
		if !done {
			done = true
			syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old)
		}
	}
	t.Cleanup(back)
	return back
}

func fsize(t *testing.T, p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// Two nodes on one data directory: a full disk in one must not delete what the
// other stored.
func TestTwoProcessesFullDisk(t *testing.T) {
	path := storePath(t)
	c, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	a, b := openStore(t, path), openStore(t, path)
	if !a.Add(receipt(t, c, s, now, 1)) {
		t.Fatal("add")
	}
	for i := range 5 {
		if !b.Add(receipt(t, c, s, now, int64(i+2))) {
			t.Fatal("add")
		}
	}
	before := fsize(t, path)
	back := limitFile(t, before+100)
	a.Add(receipt(t, c, s, now, 50))
	back()
	t.Logf("size %d -> %d", before, fsize(t, path))
	a.Close()
	b.Close()
	if got := openStore(t, path).Tally()[s.id].Jobs; got < 6 {
		t.Fatalf("%d receipts left of the 6 that were on disk", got)
	}
}

// One process: full disk, then space again.
func TestOneProcessFullDisk(t *testing.T) {
	path := storePath(t)
	c, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	a := openStore(t, path)
	a.Add(receipt(t, c, s, now, 1))
	back := limitFile(t, fsize(t, path)+100)
	a.Add(receipt(t, c, s, now, 2))
	a.Add(receipt(t, c, s, now, 3))
	back()
	a.Add(receipt(t, c, s, now, 4))
	a.Close()
	if got := openStore(t, path).Tally()[s.id]; got.Jobs != 2 {
		t.Fatalf("%+v, want jobs 1 and 4", got)
	}
}

// A restart on a disk still full, with a line cut short, then space again.
func TestRestartOnFullDisk(t *testing.T) {
	path := storePath(t)
	c, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	writeLines(t, path, receipt(t, c, s, now, 1), receipt(t, c, s, now, 2), receipt(t, c, s, now, 3),
		receipt(t, c, s, now, 4), receipt(t, c, s, now, 5), receipt(t, c, s, now, 6), receipt(t, c, s, now, 7))
	os.Truncate(path, fsize(t, path)-20)
	back := limitFile(t, fsize(t, path))
	a := openStore(t, path)
	back()
	a.Add(receipt(t, c, s, now, 8))
	a.Close()
	if got := openStore(t, path).Tally()[s.id]; got.Jobs != 7 {
		t.Fatalf("%+v, want the 6 whole ones and the new one", got)
	}
}
