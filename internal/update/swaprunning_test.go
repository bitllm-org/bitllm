package update

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

const waitHelperEnv = "BITLLM_TEST_WAIT_HELPER"

// TestWaitHelper is the running program of the tests below: it ends when its input does.
func TestWaitHelper(t *testing.T) {
	if os.Getenv(waitHelperEnv) == "" {
		t.Skip("only a helper")
	}
	os.Stdout.WriteString("up\n")
	io.Copy(io.Discard, os.Stdin)
}

// runHere copies this test binary to path and runs it until stop is called.
func runHere(t *testing.T, path string) (stop func()) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyDurable(self, path); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, "-test.run=^TestWaitHelper$")
	cmd.Env = append(os.Environ(), waitHelperEnv+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			in.Close()
			cmd.Wait()
		}
	}
	t.Cleanup(stop)
	if _, err := io.ReadFull(out, make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	return stop
}

// A node that cannot restart in place runs on after an update, and the next
// release may come before its owner starts it again.
func TestSwapAgainWhileTheReplacedProgramRuns(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "bitllm")
	if runtime.GOOS == "windows" {
		dst += ".exe"
	}
	stop := runHere(t, dst)
	program, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"one", "two", "three"} {
		src := filepath.Join(dir, "download")
		if err := os.WriteFile(src, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Swap(src, dst); err != nil {
			t.Fatalf("release %s: %v", body, err)
		}
		wantFile(t, dst, body)
		wantNoFile(t, src)
	}
	if runtime.GOOS == "windows" { // the program that ran all the time is the one to go back to
		if b, err := os.ReadFile(PrevPath(dst)); err != nil || !bytes.Equal(b, program) {
			t.Errorf("the running program is not kept: %v", err)
		}
	}
	stop()
	if files, _ := os.ReadDir(dir); len(files) != 2 {
		t.Errorf("left behind: %v", files)
	}
	if err := swapBack(osFS, dst); err != nil {
		t.Fatal(err)
	}
	wantFile(t, FailedPath(dst), "three")
}

// The same by hand: "bitllm update" is itself the program it replaces.
func TestSwapWhileBothProgramsRun(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "bitllm.exe")
	stopNode := runHere(t, dst)
	first := filepath.Join(dir, "first")
	stopUpdate := runHere(t, first)
	stopUpdate() // only its file is needed here
	if err := Swap(first, dst); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(dst, "-test.run=^TestWaitHelper$")
	cmd.Env = append(os.Environ(), waitHelperEnv+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer in.Close()
	if _, err := io.ReadFull(out, make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "download")
	if err := os.WriteFile(src, []byte("two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Swap(src, dst); err != nil {
		t.Fatal(err)
	}
	wantFile(t, dst, "two")
	stopNode()
}
