package update

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A check saved while the clock was a year ahead must not stop later checks; a
// check of a moment ago still stands in for one.
func TestCheckFromTheFuture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	const tag = "v9.9.9"
	for name, c := range map[string]struct {
		checked time.Time
		install bool
	}{"future": {time.Now().Add(365 * 24 * time.Hour), true}, "recent": {time.Now().Add(-time.Second), false}} {
		r := newRelease(t, tag, script(tag))
		dir := t.TempDir()
		target := filepath.Join(dir, "bitllm")
		os.WriteFile(target, []byte("old"), 0o755)
		run := runnerFor(t, r, dir, target)
		run.CacheFor = 10 * time.Minute
		run.Restart = func(string) error { return nil }
		run.saveState(state{Checked: c.checked})
		run.once(context.Background())
		b, _ := os.ReadFile(target)
		if got := string(b) == string(r.bin); got != c.install {
			t.Errorf("%s: installed %v, want %v", name, got, c.install)
		}
	}
}
