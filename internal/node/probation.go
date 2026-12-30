package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// Peer ids are free, so an uninvited node starts on probation: it is served
// like a throttled peer (few slots, spare ones only, inside the shared
// throttled cap). It graduates once this server has known it for
// cfg.Probation AND it has used cfg.ProbationCredits on probation, and only
// while today's cfg.GraduationsDaily allows. Waiting alone never graduates an
// id, so pre-aging a stock of ids buys nothing, and a fresh id is never
// better off than a throttled one, so rotating ids buys nothing either.
const maxRep = 200_000 // ids are free; past this, new ids stay on probation

type repEntry struct {
	F int64 `json:"f"`           // first seen, unix seconds
	C int64 `json:"c,omitempty"` // credits used while on probation
	G int64 `json:"g,omitempty"` // graduated at, unix seconds; 0 = on probation
}

type repFile struct {
	Day   string               `json:"day"`
	Grads int                  `json:"grads"`
	IDs   map[string]*repEntry `json:"ids"`
}

type reputation struct {
	mu     sync.Mutex
	f      repFile
	loaded bool
	dirty  bool
	saved  time.Time
}

func (n *Node) repPath() string { return filepath.Join(n.cfg.DataDir, "firstseen.json") }

func (n *Node) repLoadLocked() {
	r := &n.rep
	if r.loaded {
		return
	}
	r.loaded = true
	r.f = repFile{IDs: map[string]*repEntry{}}
	b, err := os.ReadFile(n.repPath())
	if err == nil {
		var cur repFile // fresh, so an old-format file leaves IDs nil
		if json.Unmarshal(b, &cur) == nil && cur.IDs != nil {
			r.f = cur
			return
		}
		var old map[string]int64 // first format: id -> first seen
		if json.Unmarshal(b, &old) == nil {
			for id, t := range old {
				e := &repEntry{F: t}
				if t <= 1 {
					e.G = 1
				}
				r.f.IDs[id] = e
			}
		}
		r.dirty = true
		return
	}
	if n.ledger != nil {
		// First run: every peer the ledger already knows is established.
		for id := range n.ledger.Snapshot() {
			r.f.IDs[id] = &repEntry{F: 1, G: 1}
		}
		r.dirty = true
	}
}

func (n *Node) repSaveLocked(now time.Time) {
	r := &n.rep
	if !r.dirty || now.Sub(r.saved) < 30*time.Second {
		return
	}
	r.saved = now
	if b, err := json.Marshal(r.f); err == nil {
		tmp := n.repPath() + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil && os.Rename(tmp, n.repPath()) == nil {
			r.dirty = false
		}
	}
}

// repFlush writes unsaved probation records now, for shutdown.
func (n *Node) repFlush() {
	r := &n.rep
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loaded {
		r.saved = time.Time{}
		n.repSaveLocked(time.Now())
	}
}

// onProbation records remote's first sighting, graduates it when it has
// earned it, and reports whether it is still on probation at now.
func (n *Node) onProbation(remote peer.ID, now time.Time) bool {
	r := &n.rep
	r.mu.Lock()
	defer r.mu.Unlock()
	n.repLoadLocked()
	defer n.repSaveLocked(now)
	id := remote.String()
	e, ok := r.f.IDs[id]
	if !ok {
		if len(r.f.IDs) >= maxRep {
			return true
		}
		e = &repEntry{F: now.Unix()}
		r.f.IDs[id] = e
		r.dirty = true
	}
	if e.G > 0 {
		return false
	}
	if now.Sub(time.Unix(e.F, 0)) < n.cfg.Probation || e.C < n.cfg.ProbationCredits {
		return true
	}
	// A request that read the clock just before midnight can come here after one
	// of the new day: it counts for that day, as in quota.roll.
	const date = "2006-01-02"
	day := now.UTC().Format(date)
	if late := day < r.f.Day && now.Add(5*time.Minute).UTC().Format(date) == r.f.Day; r.f.Day != day && !late {
		r.f.Day, r.f.Grads = day, 0
	}
	if n.cfg.GraduationsDaily > 0 && r.f.Grads >= n.cfg.GraduationsDaily {
		return true
	}
	e.G = now.Unix()
	r.f.Grads++
	r.dirty = true
	return false
}

// repCharge adds credits a probation job used to its id's record.
func (n *Node) repCharge(p peer.ID, credits int64, now time.Time) {
	r := &n.rep
	r.mu.Lock()
	defer r.mu.Unlock()
	n.repLoadLocked()
	if e, ok := r.f.IDs[p.String()]; ok && e.G == 0 {
		e.C += credits
		r.dirty = true
		n.repSaveLocked(now)
	}
}

// throttleSlots is how many slots throttled and probation peers may hold
// together: 2 on a 12-slot server, 1 on a 4-slot one.
func (n *Node) throttleSlots() int32 {
	if n.cfg.ThrottleSlots > 0 {
		return int32(n.cfg.ThrottleSlots)
	}
	return int32(max(1, n.cfg.Concurrency/6))
}

// throttleCapLocked is throttleSlots, doubled while normal load is light
// (at most a quarter of the slots), so newcomers get more of an idle server
// and give it back as soon as normal users arrive. The caller holds qmu.
func (n *Node) throttleCapLocked() int32 {
	c := n.throttleSlots()
	if normal := n.inflight.Load() - n.throttleInflight; normal <= int32(n.cfg.Concurrency/4) {
		c *= 2
	}
	return c
}

// openPerPeerSlots is how many slots one uninvited id may hold while others
// wait: a quarter of the server, at least one, since ids are free.
func (n *Node) openPerPeerSlots() int32 {
	return int32(max(1, n.cfg.Concurrency/4))
}
