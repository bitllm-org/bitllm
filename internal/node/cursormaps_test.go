package node

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
)

// The file never gets a cursor that was only good in memory.
func TestUnheldCursorsAreNotSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	id := func(i int) peer.ID { return peer.ID(fmt.Sprintf("seed-%04d", i)) }
	c := openSyncCursors(path)
	c.set(id(0), syncCursor{Since: 1, ID: "a"}, true)
	c.set(id(0), syncCursor{Since: 9, ID: "a", Recent: true}, false)
	c.set(id(1), syncCursor{Since: 5, ID: "b"}, true) // must not save seed 0's
	if !c.partial() || c.get(id(0)).Since != 9 {
		t.Fatal("memory")
	}
	d := openSyncCursors(path)
	if d.get(id(0)) != (syncCursor{Since: 1, ID: "a"}) || d.get(id(1)).Since != 5 {
		t.Fatalf("disk %+v", d.by)
	}
	d.set(id(0), syncCursor{Since: 7, ID: "a"}, false) // the clone is a real one
	if d.saved[id(0).String()].Since != 1 {
		t.Fatal("shared map")
	}
	for i := 2; i < syncMaxCursors; i++ {
		c.set(id(i), syncCursor{Since: 2, ID: "x"}, i%2 == 0)
	}
	// Full: an unsaved one throws all away in memory; the file stays as it was.
	c.set(id(9999), syncCursor{Since: 3, ID: "y"}, false)
	if len(c.by) != 1 || len(c.saved) != 0 {
		t.Fatalf("%d %d", len(c.by), len(c.saved))
	}
	if d := openSyncCursors(path); d.get(id(0)).Since != 1 || d.get(id(9999)) != (syncCursor{}) {
		t.Fatal("disk after eviction")
	}
	c.set(id(1), syncCursor{Since: 6, ID: "b"}, true)
	if d := openSyncCursors(path); len(d.by) != 1 || d.get(id(1)).Since != 6 {
		t.Fatalf("disk %+v", d.by)
	}
}
