//go:build !windows

package update

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Restart replaces the process image: the new program gets argv and env and is
// the one that exits.
func TestRestartReplacesTheProcess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "show")
	body := "#!/bin/sh\necho \"args:$*\"\necho \"var:$BITLLM_RESTART_TEST\"\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestartHelper$")
	cmd.Env = append(os.Environ(), "BITLLM_RESTART_HELPER=1", "BITLLM_RESTART_PATH="+path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restarted process failed: %v\n%s", err, out)
	}
	for _, want := range []string{"args:alpha beta", "var:yes"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output = %q, want %q", out, want)
		}
	}
}

// TestRestartHelper is the process TestRestartReplacesTheProcess restarts.
func TestRestartHelper(t *testing.T) {
	if os.Getenv("BITLLM_RESTART_HELPER") != "1" {
		return
	}
	path := os.Getenv("BITLLM_RESTART_PATH")
	err := Restart(path, []string{path, "alpha", "beta"}, []string{
		"BITLLM_RESTART_TEST=yes",
		"PATH=" + os.Getenv("PATH"),
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	t.Fatal("Restart returned without replacing the process")
}

// A binary that cannot be executed is an error, and the process carries on.
func TestRestartErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	if err := Restart(missing, []string{missing}, os.Environ()); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("Restart(missing) = %v, want ENOENT", err)
	}
	noexec := filepath.Join(dir, "noexec")
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Restart(noexec, []string{noexec}, os.Environ()); !errors.Is(err, syscall.EACCES) {
		t.Errorf("Restart(noexec) = %v, want EACCES", err)
	}
}
