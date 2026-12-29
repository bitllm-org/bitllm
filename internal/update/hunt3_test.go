package update

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A release that "bitllm update" put on disk is there and needs no network:
// the comment on the check-failure gate says so ("a release already on disk
// needs no network"). When the node's scheduled check cannot reach the release
// page, it must still restart into the release already on disk.
func TestHandInstalledReleaseIsUsedWhenTheCheckFails(t *testing.T) {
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

	// The operator runs bitllm update: the release is swapped in and the
	// working v0.3.0 is kept as bitllm.prev.
	src := filepath.Join(dir, "bitllm-new")
	if err := os.WriteFile(src, r.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Swap(src, target); err != nil {
		t.Fatal(err)
	}

	// The node still runs v0.3.0. Its last check saw this release, and its
	// copy of that check is older than CacheFor, so this check goes to the
	// network, which is down.
	run := runnerFor(t, r, dir, target)
	run.Current = oldTag
	run.Idle = func() bool { return true }
	restarts := 0
	run.Restart = func(string) error { restarts++; return nil }
	run.saveState(state{
		Checked:   time.Now().Add(-time.Hour),
		Latest:    tag,
		Asset:     AssetName(),
		Sha256:    fmt.Sprintf("%x", sha256.Sum256(r.bin)),
		Signature: SigOK,
		Applied:   oldTag,
		Healthy:   oldTag,
	})
	r.server.Close()

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once: the release is already on disk", restarts)
	}
	if got := run.loadState().Applied; got != tag {
		t.Errorf("state applied = %q, want %q", got, tag)
	}
}
