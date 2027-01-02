package update

import (
	"context"
	"testing"
)

// The stop comes just after the last look at whether the node is idle.
func TestNoRestartAfterStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	restarted := false
	r := &Runner{Current: "v0.5.0", DataDir: t.TempDir(), Logf: t.Logf,
		Idle:    func() bool { cancel(); return true },
		Restart: func(string) error { restarted = true; return nil }}
	r.restartWhenIdle(ctx, "v0.5.1")
	if restarted {
		t.Error("restarted though a stop had come: the new process does not know of it")
	}
}
