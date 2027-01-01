package update

import (
	"errors"
	"slices"
	"testing"
)

// A release that was sent back but runs on in memory, because there is no
// restart in place or it failed, stays on the skip list and is not healthy.
// A later start of it, installed by hand, can still prove itself.
func TestReleaseSentBackDoesNotCallItselfHealthy(t *testing.T) {
	const failed = "v0.5.1"
	for name, restart := range map[string]func(string) error{
		"no restart in place": nil,
		"restart fails":       func(string) error { return errors.New("no") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStart(t, failed)
			f.s.restart = restart
			f.write(t, state{PendingTag: failed, Attempts: maxStartAttempts})
			if got := f.s.check(); got != failed {
				t.Fatalf("start returned %q, want a way back from %q", got, failed)
			}
			run := &Runner{Current: failed, Executable: f.exe, DataDir: f.data, Logf: t.Logf}
			run.markHealthy()
			if st := f.read(t); !slices.Contains(st.Skip, failed) || st.Healthy == failed {
				t.Fatalf("skip %v, healthy %q after running on", st.Skip, st.Healthy)
			}

			f.s.check()
			run.markHealthy()
			if st := f.read(t); slices.Contains(st.Skip, failed) || st.Healthy != failed {
				t.Fatalf("skip %v, healthy %q after a new start that lasted", st.Skip, st.Healthy)
			}
		})
	}
}
