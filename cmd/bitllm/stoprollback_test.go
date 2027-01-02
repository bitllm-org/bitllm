//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/update"
)

func stateOf(t *testing.T, in *install) map[string]any {
	t.Helper()
	b, err := os.ReadFile(in.statePath())
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// stopDuringRollback starts a release that must go back, and stops it while the previous
// binary is asked for its version, which here takes 3 s.
func stopDuringRollback(t *testing.T, group bool, sig syscall.Signal) (*install, string, time.Duration, error) {
	in := newInstall(t, failedAllItsStarts())
	mark := in.home + "/asked"
	slow := strings.Replace(prevScript, "then echo", "then touch "+mark+"; sleep 3; echo", 1)
	if err := os.WriteFile(update.PrevPath(in.exe), []byte(slow), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args := []string{"--data", in.data, "--dht-server", "--mdns=false", "--upnp=false", "--port", "0", "--gateway", "127.0.0.1:0"}
	cmd := in.command(ctx, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(mark); err == nil || ctx.Err() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	pid := cmd.Process.Pid
	if group {
		pid = -pid
	}
	time.Sleep(200 * time.Millisecond)
	sent := time.Now()
	syscall.Kill(pid, sig)
	err := cmd.Wait()
	return in, out.String(), time.Since(sent), err
}

// The node went back on disk, and ends without a restart.
func TestStopDuringRollback(t *testing.T) {
	in, out, took, err := stopDuringRollback(t, false, syscall.SIGTERM)
	t.Logf("%v after %v, state %v\n%s", err, took, stateOf(t, in), out)
	if strings.Contains(out, "previous binary ran") {
		t.Error("restarted after a stop")
	}
	if err != nil {
		t.Errorf("exit: %v", err)
	}
	if st := stateOf(t, in); st["rolled_back_from"] != failingRelease || st["attempts"] != nil {
		t.Errorf("state %v", st)
	}
}

// Ctrl-C and systemctl stop reach the whole group, so also the child.
func TestStopOfTheGroupDuringRollback(t *testing.T) {
	in, out, took, err := stopDuringRollback(t, true, syscall.SIGINT)
	st := stateOf(t, in)
	t.Logf("%v after %v, state %v\n%s", err, took, st, out)
	if st["rolled_back_from"] != failingRelease && st["attempts"] != float64(3) {
		t.Errorf("not gone back, and attempts went from 3 to %v: the next start tries the failed release again", st["attempts"])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	next, _ := in.command(ctx, "--data", in.data, "--dht-server", "--mdns=false", "--upnp=false", "--port", "0", "--gateway", "127.0.0.1:0").CombinedOutput()
	if !strings.Contains(string(next), "previous binary ran") {
		t.Errorf("the next start does not go back: %s", firstLine(next))
	}
}
