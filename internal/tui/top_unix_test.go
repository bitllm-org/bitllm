//go:build unix

package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runTop draws frame after frame on the alternate screen until interrupted.
func TestRunTopRedrawsAndQuitsOnSignal(t *testing.T) {
	refreshed := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			select {
			case refreshed <- struct{}{}:
			default:
			}
			json.NewEncoder(w).Encode(map[string]any{"version": "v9.9.9", "id": "node", "uptime": 3})
		case "/logs":
			fmt.Fprintln(w, "2026/11/05 up")
		}
	}))
	defer srv.Close()
	v := &view{base: srv.URL, client: srv.Client(), every: 2 * time.Millisecond, started: time.Now()}

	out := captureStdout(t, func() {
		done := make(chan struct{})
		go func() { defer close(done); runTop(v) }()
		<-refreshed
		<-refreshed // the signal handler is up and the loop is drawing
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("signal: %v", err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runTop did not return after SIGTERM")
		}
	})

	if !strings.HasPrefix(out, "\x1b[?1049h\x1b[?25l") {
		t.Fatalf("runTop did not switch to the alternate screen and hide the cursor: %q", out)
	}
	if !strings.HasSuffix(out, "\x1b[?25h\x1b[?1049l") {
		t.Fatalf("runTop did not restore the cursor and screen on exit: %q", out)
	}
	if got := strings.Count(out, "\x1b[H"); got < 2 {
		t.Fatalf("runTop drew %d frames, want at least 2", got)
	}
	for _, want := range []string{"bitllm v9.9.9", "q quit"} {
		if !strings.Contains(out, want) {
			t.Errorf("runTop output missing %q", want)
		}
	}
}
