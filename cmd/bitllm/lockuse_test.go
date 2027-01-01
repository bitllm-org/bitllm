package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/node"
)

// While a node runs on the data directory, a link that cannot reach it leaves
// claims.json alone and says so; once no node runs it is written there.
func TestLinkLeavesARunningNodesFileAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	var out syncBuffer
	first := runMain(ctx, dir, nodeArgs(dir)...)
	started(t, first, &out)
	defer func() { first.Process.Kill(); first.Wait() }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()

	code := inviteCodePrefix + hex.EncodeToString(make([]byte, 16))
	accept := func() ([]byte, error) {
		return runMain(ctx, t.TempDir(), "accept", code, "--data", dir, "--gateway", dead, "--wait", "0s").CombinedOutput()
	}
	file := filepath.Join(dir, "claims.json")
	before, _ := os.ReadFile(file)
	if out, err := accept(); err == nil || !bytes.Contains(out, []byte("a node is running on")) || !bytes.Contains(out, []byte("--gateway")) || !bytes.Contains(out, []byte("recovery words of this invite's account are in")) {
		t.Fatalf("%v: %s", err, out)
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
		t.Fatalf("claims.json was written: %s", after)
	}

	first.Process.Kill()
	first.Wait()
	if out, err := accept(); err != nil || !bytes.Contains(out, []byte("announced when the node starts")) {
		t.Fatalf("%v: %s", err, out)
	}
	if b, _ := os.ReadFile(file); !bytes.Contains(b, []byte(accountFromEntropy(make([]byte, 16)))) {
		t.Fatalf("claims.json has no claim: %s", b)
	}
	var out2 syncBuffer
	second := runMain(ctx, dir, nodeArgs(dir)...) // and the lock is free again
	started(t, second, &out2)
	second.Process.Kill()
	second.Wait()
}

// A stop while waiting for another node's lock is a clean one.
func TestStopWhileWaitingForTheLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	if err := node.OneNode(ctx, dir, 0); err != nil {
		t.Fatal(err)
	}
	cmd := runMain(ctx, dir, nodeArgs(dir)...)
	cmd.Env = append(cmd.Env, "BITLLM_TEST_LOCK_WAIT=40s")
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); !strings.Contains(out.String(), "waiting up to 40s"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			cmd.Process.Kill()
			t.Fatalf("did not wait: %s", out.String())
		}
	}
	sent := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil || time.Since(sent) > 15*time.Second {
		t.Errorf("%v after %v: %s", err, time.Since(sent), out.String())
	}
}
