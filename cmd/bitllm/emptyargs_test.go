package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Several empty variables in front are no command, just like one.
func TestEmptyArgumentsInFront(t *testing.T) {
	for _, args := range [][]string{{"", "", "--version"}, {"", "", "", "version"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := runMain(ctx, t.TempDir(), args...)
		out, _ := cmd.CombinedOutput()
		cancel()
		if cmd.ProcessState.ExitCode() != 0 || !strings.Contains(string(out), "bitllm v0.0.1") {
			t.Errorf("%q: exit %d: %s", args, cmd.ProcessState.ExitCode(), out)
		}
	}
}
