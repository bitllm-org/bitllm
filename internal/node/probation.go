package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// Peer ids are free, so an uninvited node's first hours on this server are a
// probation: it is served like a throttled peer (one slot, spare slots only,
// inside the shared throttled cap) until it has been known for
// cfg.Probation. A new id therefore cannot crowd out anyone, and rotating ids
// gains nothing. firstseen.json remembers when each id was first admitted.
const maxProbationIDs = 200_000 // ids are free; past this, new ids stay on probation

type probationBook struct {
	mu     sync.Mutex
	m      map[string]int64 // peer id -> unix seconds first seen
	loaded bool
	dirty  bool
	saved  time.Time
}

func (n *Node) firstSeenPath() string { return filepath.Join(n.cfg.DataDir, "firstseen.json") }

// onProbation records remote's first sighting and reports whether it is
// still within the probation window at now.
func (n *Node) onProbation(remote peer.ID, now time.Time) bool {
	f := &n.probation
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.loaded {
		f.loaded = true
		f.m = map[string]int64{}
		if b, err := os.ReadFile(n.firstSeenPath()); err == nil {
			_ = json.Unmarshal(b, &f.m)
		} else if n.ledger != nil {
			// First run: every peer the ledger already knows is established.
			for id := range n.ledger.Snapshot() {
				f.m[id] = 1
			}
			f.dirty = true
		}
	}
	id := remote.String()
	t, ok := f.m[id]
	if !ok {
		if len(f.m) >= maxProbationIDs {
			return true
		}
		t = now.Unix()
		f.m[id] = t
		f.dirty = true
	}
	if f.dirty && now.Sub(f.saved) > 30*time.Second {
		f.saved = now
		if b, err := json.Marshal(f.m); err == nil {
			tmp := n.firstSeenPath() + ".tmp"
			if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, n.firstSeenPath()) == nil {
				f.dirty = false
			}
		}
	}
	return now.Sub(time.Unix(t, 0)) < n.cfg.Probation
}

// throttleSlots is how many slots throttled and probation peers may hold
// together: 2 on a 12-slot server, 1 on a 4-slot one.
func (n *Node) throttleSlots() int32 {
	if n.cfg.ThrottleSlots > 0 {
		return int32(n.cfg.ThrottleSlots)
	}
	return int32(max(1, n.cfg.Concurrency/6))
}
