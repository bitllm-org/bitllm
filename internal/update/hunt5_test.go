package update

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A check timestamp from a clock that was later set back (a VM restored from a
// snapshot, an RTC corrected by NTP, a manual date fix) is in the future. That
// is not a check made "recently": the node must still ask the release page,
// otherwise it can wait until the clock reaches the old timestamp, possibly
// years, before it ever sees a newer release.
func TestCheckFromTheFutureIsNotRecent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	const oldTag, tag = "v0.3.0", "v9.9.9"
	r := newRelease(t, tag, script(tag))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	if err := os.WriteFile(target, script(oldTag), 0o755); err != nil {
		t.Fatal(err)
	}
	run := runnerFor(t, r, dir, target)
	run.Current = oldTag
	run.Idle = func() bool { return true }
	run.Restart = func(string) error { return nil }
	// Last check ran while the clock was a day fast; it is now correct.
	run.saveState(state{
		Checked:   time.Now().Add(24 * time.Hour),
		Latest:    oldTag,
		Asset:     AssetName(),
		Sha256:    "0000000000000000000000000000000000000000000000000000000000000000",
		Signature: SigOK,
		Applied:   oldTag,
		Healthy:   oldTag,
	})

	run.once(context.Background())

	if r.sumsHits.Load() == 0 {
		t.Error("did not check the release page: a timestamp in the future was treated as a recent check")
	}
	if b, _ := os.ReadFile(target); string(b) != string(r.bin) {
		t.Errorf("binary was not updated to %s", tag)
	}
	if got := run.loadState().Applied; got != tag {
		t.Errorf("state applied = %q, want %q", got, tag)
	}
}
