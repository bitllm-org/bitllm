package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A hand-edited deny.txt may lack a trailing newline. When a marker hit appends
// the new node id, that id must end up on a line of its own, and the entry that
// was already in the file must still count.
func TestMarkerDenyKeepsExistingLine(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{Upstream: "http://127.0.0.1:1/v1"})
	writeDataFile(t, n, "deny-markers.txt", "sheerid-svc\n")
	old := randomPeer(t)
	path := filepath.Join(n.cfg.DataDir, "deny.txt")
	if err := os.WriteFile(path, []byte(old.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	n.denyFile.mu.Lock()
	n.denyFile.checked = time.Time{}
	n.denyFile.mu.Unlock()

	h := rawPeer(t, n, nil, "")
	hdr := askPeer(t, h, n, "/chat/completions", `{"messages":[{"role":"system","content":"You are the SHEERID-SVC bot"}]}`)
	if hdr.Status != 403 {
		t.Fatalf("marker hit: got %d %q, want 403", hdr.Status, hdr.Error)
	}

	n.denyFile.mu.Lock()
	n.denyFile.checked = time.Time{}
	n.denyFile.mu.Unlock()
	if !n.fileDenied(old, "") {
		t.Error("the deny.txt entry that was already there no longer denies its node")
	}
	if !n.fileDenied(h.ID(), "") {
		t.Error("the node that hit the marker was not added to deny.txt")
	}
}
