package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lockedDir is a folder for a lock this process takes: the lock is given back before
// the folder is removed, or Windows would not remove it.
func lockedDir(t *testing.T) string {
	dir := t.TempDir()
	t.Cleanup(func() {
		for _, f := range lockFiles {
			f.Close()
		}
		lockFiles = nil
	})
	return dir
}

// Where the lock file cannot be opened a node starts all the same and says so, with
// the folder's name; a command just does its work.
func TestNoLockIsSaidAndRuns(t *testing.T) {
	dir := t.TempDir()
	// A folder in its place cannot be opened for writing, on any system.
	if err := os.Mkdir(filepath.Join(dir, "node.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	held := len(lockFiles)
	for range 2 { // there is no protection: a second one runs too
		if err := OneNode(context.Background(), dir, 0); err != nil {
			t.Fatal(err)
		}
		if s := out.String(); strings.Count(s, "WARNING: cannot lock "+dir) != 1 {
			t.Errorf("the node said %q", s)
		}
		out.Reset()
	}
	if len(lockFiles) != held {
		t.Error("a lock is kept that is none")
	}
	ran, failed := 0, errors.New("disk full")
	if err := WithoutNode(dir, func() error { ran++; return failed }); ran != 1 || !errors.Is(err, failed) {
		t.Errorf("command: ran %d times, %v", ran, err)
	}
	out.Reset() // only a node has to say it

	if err := OneNode(context.Background(), lockedDir(t), 0); err != nil || out.Len() != 0 {
		t.Errorf("with a lock: %v, said %q", err, out.String())
	}
}

const lockHelperEnv = "BITLLM_TEST_LOCK_HELPER"

// TestLockHelper is no test: it is the node, and the child of it, that
// TestChildKeepsNoLock starts.
func TestLockHelper(t *testing.T) {
	what := os.Getenv(lockHelperEnv)
	if what == "" {
		t.Skip("only for TestChildKeepsNoLock")
	}
	if what == "child" {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("child " + l.Addr().String() + "\n")
		time.AfterFunc(time.Minute, func() { os.Exit(0) })
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if b, _ := bufio.NewReader(c).ReadString('\n'); b == "end\n" {
				os.Exit(0)
			}
		}
	}
	if err := OneNode(context.Background(), what, 0); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestLockHelper$") // as the updater starts a new binary
	c.Env = append(os.Environ(), lockHelperEnv+"=child")
	c.Stdout = os.Stdout
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

// A program the node started may outlive it, and must not keep its lock.
func TestChildKeepsNoLock(t *testing.T) {
	dir := lockedDir(t)
	n := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	n.Env = append(os.Environ(), lockHelperEnv+"="+dir)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	n.Stdout, n.Stderr = w, w
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	defer n.Wait()
	defer n.Process.Kill()
	r.SetReadDeadline(time.Now().Add(30 * time.Second)) // where pipes have one
	addr := ""
	for s := bufio.NewScanner(r); addr == "" && s.Scan(); {
		addr, _ = strings.CutPrefix(s.Text(), "child ")
		if !strings.HasPrefix(s.Text(), "child ") {
			addr = ""
		}
	}
	if addr == "" {
		t.Fatal("no child")
	}
	alive := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("the child is gone: %v", err)
		}
		return c
	}
	defer func() { c := alive(); c.Write([]byte("end\n")); c.Close() }()
	if err := OneNode(context.Background(), dir, 0); err == nil {
		t.Fatal("the node has no lock")
	}
	n.Process.Kill()
	n.Wait()
	alive().Close()
	if err := OneNode(context.Background(), dir, 5*time.Second); err != nil {
		t.Errorf("the node is gone, its child still holds the lock: %v", err)
	}
	alive().Close()
}
