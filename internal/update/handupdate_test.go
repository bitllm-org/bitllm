package update

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func rvSetup(t *testing.T) (*release, *Runner, string) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, script("v0.3.0"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Restart = func(string) error { return nil }
	return r, run, target
}

func rvPrev(t *testing.T, target string) {
	t.Helper()
	if err := runsAs(context.Background(), PrevPath(target), "v0.3.0"); err != nil {
		t.Fatalf("nothing to go back to: %v", err)
	}
	if err := runsAs(context.Background(), target, "v9.9.9"); err != nil {
		t.Fatal(err)
	}
}

func rvByHand(t *testing.T, r *release, target string) {
	t.Helper()
	src := target + "-hand"
	os.WriteFile(src, r.bin, 0o755)
	if err := Swap(src, target); err != nil {
		t.Fatal(err)
	}
}

// "bitllm update" before this node's check.
func TestHandUpdateBeforeCheck(t *testing.T) {
	r, run, target := rvSetup(t)
	rvByHand(t, r, target)
	run.once(context.Background())
	rvPrev(t, target)
	st := run.loadState()
	if st.PendingTag != "v9.9.9" || st.Applied != "v9.9.9" {
		t.Fatalf("%+v", st)
	}
}

// "bitllm update" finishes while this node downloads the same release.
func TestHandUpdateDuringDownload(t *testing.T) {
	r, run, target := rvSetup(t)
	h := r.server.Config.Handler
	r.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.HasSuffix(q.URL.Path, "/"+r.asset) {
			rvByHand(t, r, target)
		}
		h.ServeHTTP(w, q)
	})
	run.once(context.Background())
	rvPrev(t, target)
}
