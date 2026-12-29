//go:build linux

package receipts

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// limitFile2 makes writes past n bytes fail (partly written), as a full disk does.
func limitFile2(t *testing.T, n int64) func() {
	t.Helper()
	signal.Ignore(syscall.SIGXFSZ)
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: uint64(n), Max: old.Max}); err != nil {
		t.Skip(err)
	}
	return func() { syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }
}

func checkOutput2(t *testing.T, rs *Receipts, want map[string]bool) {
	t.Helper()
	for _, how := range []string{"stream", "recent"} {
		var b bytes.Buffer
		emit := func(l []byte) error { b.Write(l); return nil }
		if how == "stream" {
			cur, _, err := rs.Stream(0, rs.StoreID(), math.MaxInt, math.MaxInt64, emit)
			if fi, _ := os.Stat(rs.path); err != nil || cur != fi.Size() {
				t.Errorf("%s: cursor %d, file %d, err %v", how, cur, fi.Size(), err)
			}
		} else {
			rs.StreamRecent(1000, math.MaxInt64, emit)
		}
		b.WriteString("{\"cursor\":1}\n") // the closing line of a sync
		got := map[string]bool{}
		lines := bytes.Split(b.Bytes(), []byte("\n"))
		for _, l := range lines {
			if len(bytes.TrimSpace(l)) == 0 {
				continue
			}
			var sr SignedReceipt
			if err := json.Unmarshal(l, &sr); err != nil {
				t.Errorf("%s: a client cannot read this line (it stops the sync): %v: ...%s", how, err, l[max(0, len(l)-60):])
				continue
			}
			if sr.Receipt.Job != "" {
				if got[sr.Receipt.Job] {
					t.Errorf("%s: sent twice", how)
				}
				got[sr.Receipt.Job] = true
			}
		}
		for j := range want {
			if !got[j] {
				t.Errorf("%s: receipt %s missing", how, j)
			}
		}
	}
}

// The disk is full when the node opens the file, and has room again before Open ends.
func TestOpenDiskFullThenRoom(t *testing.T) {
	path := storePath(t)
	c, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	var srs []SignedReceipt
	want := map[string]bool{}
	for i := range 6000 {
		sr := receipt(t, c, s, now-int64(i), 100)
		srs = append(srs, sr)
	}
	writeLines(t, path, srs...)
	b, _ := os.ReadFile(path)
	b = b[:len(b)-50]
	os.WriteFile(path, b, 0o600)
	os.WriteFile(idPath(path), []byte("0123456789abcdef0123456789abcdef\n"), 0o600)
	undo := limitFile2(t, int64(len(b)))
	defer undo()
	done := make(chan struct{})
	go func() { time.Sleep(30 * time.Millisecond); undo(); close(done) }()
	rs := openStore(t, path)
	<-done
	for _, sr := range srs[:5999] {
		want[sr.Receipt.Job] = true
	}
	fi, _ := os.Stat(path)
	t.Logf("cut file %d, now %d, rs.size %d", len(b), fi.Size(), rs.size)
	s2 := newParty(t)
	sr := receipt(t, c, s2, now, 5)
	if !rs.Add(sr) {
		t.Fatal("refused")
	}
	want = map[string]bool{sr.Receipt.Job: true}
	checkOutput2(t, rs, want)
}

// Cut exactly before the newline.
func TestCutBeforeNewline(t *testing.T) {
	path := storePath(t)
	rs := openStore(t, path)
	c, s := newParty(t), newParty(t)
	a, b := receipt(t, c, s, time.Now().Unix()-5, 10), receipt(t, c, s, time.Now().Unix(), 10)
	rs.Add(a)
	l, _ := json.Marshal(b)
	undo := limitFile2(t, rs.size+int64(len(l)))
	rs.Add(b)
	undo()
	checkOutput2(t, rs, map[string]bool{a.Receipt.Job: true})
}

func TestTornRandom(t *testing.T) {
	for round := range 60 {
		rng := rand.New(rand.NewPCG(1, uint64(round)))
		path := storePath(t)
		rs := openStore(t, path)
		c := newParty(t)
		ss := []party{newParty(t), newParty(t), newParty(t)}
		want := map[string]bool{}
		all := 0
		for range 40 {
			if rng.IntN(8) == 0 {
				rs.Close()
				if rng.IntN(2) == 0 {
					f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
					f.WriteString(`{"receipt":{"job":"x`)
					f.Close()
				}
				rs = openStore(t, path)
			}
			sr := receipt(t, c, ss[rng.IntN(3)], time.Now().Unix()-int64(rng.IntN(1000)), 100)
			l, _ := json.Marshal(sr)
			if rng.IntN(3) == 0 {
				undo := limitFile2(t, rs.size+int64(rng.IntN(len(l)-1)))
				rs.Add(sr)
				undo()
				continue
			}
			if !rs.Add(sr) {
				t.Fatal("refused")
			}
			want[sr.Receipt.Job] = true
			all++
		}
		checkOutput2(t, rs, want)
		rs.Close()
		rs = openStore(t, path)
		checkOutput2(t, rs, want)
		n := 0
		for _, x := range rs.Tally() {
			n += x.Jobs
		}
		if n != all {
			t.Fatalf("round %d: %d jobs after restart, want %d", round, n, all)
		}
		if t.Failed() {
			t.Fatalf("round %d", round)
		}
	}
}
