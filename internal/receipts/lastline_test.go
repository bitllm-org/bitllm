package receipts

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestStreamRecentLineEndsWithNewline: a receipts file whose last line is a
// complete receipt with its trailing newline lost (a crash at that moment) keeps
// the earliest receipt as firstLen bytes without the newline. StreamRecent emits
// exactly those bytes into a line-oriented sync stream, so the next record is
// glued to the receipt and the peer cannot parse either.
func TestStreamRecentLineEndsWithNewline(t *testing.T) {
	path := storePath(t)
	cl, s := newParty(t), newParty(t)
	now := time.Now().Unix()
	fresh := receipt(t, cl, s, now, 2)
	earliest := receipt(t, cl, s, now-5*day, 1)
	lf, _ := json.Marshal(fresh)
	le, _ := json.Marshal(earliest)
	// The last line is complete except for its newline.
	if err := os.WriteFile(path, []byte(string(lf)+"\n"+string(le)), 0o600); err != nil {
		t.Fatal(err)
	}
	rs := openStore(t, path)
	var out [][]byte
	if err := rs.StreamRecent(10, 1<<20, func(line []byte) error {
		out = append(out, append([]byte(nil), line...))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("got %d lines, want 2", len(out))
	}
	for i, line := range out {
		if !strings.HasSuffix(string(line), "\n") {
			t.Fatalf("line %d does not end with a newline: %.40q...", i, line)
		}
	}
	// Written out as the sync handler does, every line must be one JSON record.
	var stream strings.Builder
	for _, line := range out {
		stream.Write(line)
	}
	stream.WriteString("{\"cursor\":1}\n")
	var got []string
	for _, l := range strings.Split(strings.TrimSuffix(stream.String(), "\n"), "\n") {
		var v struct {
			Receipt *Receipt `json:"receipt"`
		}
		if err := json.Unmarshal([]byte(l), &v); err != nil {
			t.Fatalf("sync line %q is not one record: %v", l, err)
		}
		if v.Receipt != nil {
			got = append(got, v.Receipt.Job)
		}
	}
	if len(got) != 2 {
		t.Fatalf("sync carried %d receipts, want 2: %v", len(got), got)
	}
}
