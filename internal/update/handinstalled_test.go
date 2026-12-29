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

// Two processes at once: a node running v0.3.0 with auto-update on, and the
// operator running `bitllm update` in another terminal, as running-a-node.md
// says to. The command installs v9.9.9 next to the running node and keeps the
// working v0.3.0 as bitllm.prev. The node's own updater must not then install
// v9.9.9 over the release it already has on disk: Swap would put a copy of
// v9.9.9 in bitllm.prev and the working v0.3.0 would be gone, so the rollback
// after failed starts has nothing to go back to.
func TestHandInstalledReleaseKeepsThePreviousBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	const oldTag, tag = "v0.3.0", "v9.9.9"
	r := newRelease(t, tag, script(tag))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	old := script(oldTag)
	if err := os.WriteFile(target, old, 0o755); err != nil {
		t.Fatal(err)
	}

	// The other process installs the release: `bitllm update` fetches into the
	// binary's directory and swaps it in, leaving the old binary as .prev.
	src := filepath.Join(dir, "bitllm-new")
	if err := os.WriteFile(src, r.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Swap(src, target); err != nil {
		t.Fatal(err)
	}
	wantFile(t, target, string(r.bin))
	wantFile(t, PrevPath(target), string(old))

	// The node still runs v0.3.0 and its updater now checks. Its state is the
	// one an earlier self-update to v0.3.0 left, and the cached check is old.
	run := runnerFor(t, r, dir, target)
	run.Current = oldTag
	run.Idle = func() bool { return true }
	run.Restart = func(string) error { return nil }
	sum := fmt.Sprintf("%x", sha256.Sum256(old))
	run.saveState(state{
		Checked:   time.Now().Add(-time.Hour),
		Latest:    oldTag,
		Asset:     AssetName(),
		Sha256:    sum,
		Signature: SigOK,
		Applied:   oldTag,
		Healthy:   oldTag,
	})

	run.once(context.Background())

	wantFile(t, target, string(r.bin))
	wantFile(t, PrevPath(target), string(old))

	// And the promise rollback makes holds: after three failed starts, the next
	// start puts the previous binary back and reports the rollback.
	s := starter{
		dataDir:   dir,
		exe:       target,
		version:   tag,
		restart:   func(string) error { return nil },
		logf:      t.Logf,
		versionOf: reportedVersion,
		fs:        osFS,
	}
	for i := range maxStartAttempts {
		if got := s.check(); got != "" {
			t.Fatalf("start %d returned %q", i+1, got)
		}
	}
	if got := s.check(); got != tag {
		t.Fatalf("the fourth start returned %q, want a rollback from %q", got, tag)
	}
	wantFile(t, target, string(old))
}

// The right file that cannot run (its mode was lost) is still installed again.
func TestReleaseOnDiskThatCannotRunIsReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	const tag = "v9.9.9"
	r := newRelease(t, tag, script(tag))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	if err := os.WriteFile(target, r.bin, 0o644); err != nil {
		t.Fatal(err)
	}
	run := runnerFor(t, r, dir, target)
	run.Current = "v0.3.0"
	run.Idle = func() bool { return true }
	run.Restart = func(string) error { return nil }
	run.once(context.Background())
	if err := runsAs(context.Background(), target, tag); err != nil {
		t.Fatal(err)
	}
}
