package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// The first firstseen.json format (id -> unix seconds) still loads: ids seen
// before keep their standing.
func TestProbationOldFileFormat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	n := &Node{cfg: Config{DataDir: dir, Probation: time.Hour}}
	now := time.Now()
	oldID, newID := peer.ID("12D3KooWOld").String(), peer.ID("12D3KooWNew").String()
	old := `{"` + oldID + `":1,"` + newID + `":` + itoa(now.Unix()-60) + `}`
	if err := os.WriteFile(filepath.Join(dir, "firstseen.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if n.onProbation(peer.ID("12D3KooWOld"), now) {
		t.Fatal("established id from the old format is on probation")
	}
	if !n.onProbation(peer.ID("12D3KooWNew"), now) {
		t.Fatal("new id from the old format graduated")
	}
	if len(n.rep.f.IDs) != 2 {
		t.Fatalf("loaded %d ids, want 2", len(n.rep.f.IDs))
	}
}
