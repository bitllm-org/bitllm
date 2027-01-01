package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/node"
)

// runMain runs this program as bitllm with its home in dir.
func runMain(ctx context.Context, dir string, args ...string) *exec.Cmd {
	self, _ := os.Executable()
	cmd := exec.CommandContext(ctx, self, args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=v0.0.1", "HOME="+dir, "USERPROFILE="+dir, "BITLLM_TEST_LOCK_WAIT=1s")
	return cmd
}

func nodeArgs(data string) []string {
	return []string{"--data", data, "--gateway", "127.0.0.1:0", "--port", "0", "--mdns=false", "--upnp=false", "--dht-server", "--auto-update=false"}
}

// started waits until the node has the lock and says who it is.
func started(t *testing.T, cmd *exec.Cmd, out *syncBuffer) {
	t.Helper()
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(30 * time.Second); !strings.Contains(out.String(), "peer id"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no node: %s", out.String())
		}
	}
}

// Only a flag starts a node: a word that is no command is an error, and nothing
// is written.
func TestUnknownCommandIsRefused(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		want string
	}{{[]string{"version"}, 0, "bitllm v0.0.1"}, {[]string{"serve"}, 2, `unknown command "serve"`}, {[]string{"-"}, 2, "unknown command"}, {[]string{"", "--version"}, 0, "bitllm v0.0.1"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		dir := t.TempDir()
		cmd := runMain(ctx, dir, c.args...)
		out, _ := cmd.CombinedOutput()
		cancel()
		if cmd.ProcessState.ExitCode() != c.code || !strings.Contains(string(out), c.want) {
			t.Errorf("%q: exit %d: %s", c.args, cmd.ProcessState.ExitCode(), out)
		}
		if _, err := os.Stat(filepath.Join(dir, ".bitllm")); err == nil {
			t.Errorf("%q made a data directory", c.args)
		}
	}
}

// A node refused for another one's lock writes nothing, also not that it started.
func TestRefusedNodeWritesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("", "onenode") // not t.TempDir: Windows removes no folder with a lock in it, and this one stays
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := node.OneNode(context.Background(), dir, 0); err != nil {
		t.Fatal(err)
	}
	runtime.GC() // the lock outlives the call
	runtime.GC()
	args := nodeArgs(dir)
	out, err := runMain(ctx, dir, args[:len(args)-1]...).CombinedOutput() // with updates on
	if err == nil || !bytes.Contains(out, []byte("already running on")) {
		t.Fatalf("%v: %s", err, out)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("files: %v", es)
	}
}

// A node that was told to stop may take a while: the next one waits for it. And
// where no lock can be had it runs all the same.
func TestNodeWaitsForTheLastOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	var out1, out2, out3 syncBuffer
	first := runMain(ctx, dir, nodeArgs(dir)...)
	started(t, first, &out1)
	next := runMain(ctx, dir, nodeArgs(dir)...)
	next.Env = append(next.Env, "BITLLM_TEST_LOCK_WAIT=40s")
	time.AfterFunc(4*time.Second, func() { first.Process.Kill() })
	started(t, next, &out2)
	if !strings.Contains(out2.String(), "waiting up to 40s") {
		t.Errorf("did not wait: %s", out2.String())
	}
	first.Wait()
	next.Process.Kill()
	next.Wait()
	if lockWait <= node.Drain {
		t.Error("waits less than a stop may take")
	}
	// A folder in its place cannot be opened for writing, on any system.
	if err := os.Remove(filepath.Join(dir, "node.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "node.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	third := runMain(ctx, dir, nodeArgs(dir)...)
	started(t, third, &out3)
	if !strings.Contains(out3.String(), "WARNING: cannot lock") {
		t.Errorf("no warning: %s", out3.String())
	}
	third.Process.Kill()
	third.Wait()
}

// A second node on the same data is refused; one on other data runs, and the data
// is free again when the first was killed.
func TestOneNodePerDataDirectory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	var out1, out3, out4 syncBuffer
	first := runMain(ctx, dir, nodeArgs(data)...)
	started(t, first, &out1)
	defer first.Process.Kill()
	second := runMain(ctx, dir, nodeArgs(data)...)
	out, err := second.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("already running on")) || bytes.Contains(out, []byte("peer id")) {
		t.Fatalf("second node: %v: %s", err, out)
	}
	other := runMain(ctx, dir, nodeArgs(filepath.Join(dir, "other"))...)
	started(t, other, &out3)
	other.Process.Kill()
	other.Wait()
	first.Process.Kill()
	first.Wait()
	again := runMain(ctx, dir, nodeArgs(data)...)
	started(t, again, &out4)
	again.Process.Kill()
	again.Wait()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
