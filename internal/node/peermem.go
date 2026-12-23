package node

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// How long a peer ranks behind the others after a failure that was not a busy
// refusal. These are vars so tests can shorten them.
var (
	peerCooldown    = 60 * time.Second
	peerCooldownMax = 15 * time.Minute
)

const (
	maxPeerMemory    = 1024          // entries kept, across peers and models
	answeredRecently = 1 * time.Hour // how long a complete answer counts in a peer's favour

	// speedFresh is how long a measured speed counts. A peer that got faster
	// since, but ranks too low to be asked, is measured anew once it expires.
	speedFresh = 6 * time.Hour
	// speedWeight is how much the newest measurement moves the average.
	speedWeight = 0.3
)

type peerModel struct {
	id    peer.ID
	model string
}

type peerRecord struct {
	until   time.Time     // in cooldown until then
	backoff time.Duration // length of the last cooldown
	okAt    time.Time     // last complete answer
	tps     float64       // average generation speed, tokens per second; 0 = not measured
	tpsAt   time.Time     // last speed measurement
	downAt  time.Time     // last failure of its own since it answered, not a refusal of one request
	touched time.Time     // last change, for eviction
}

// peerMemory is how each peer has done for each model, as seen from here. The
// zero value is ready to use.
type peerMemory struct {
	mu sync.Mutex
	m  map[peerModel]peerRecord
}

// put stores a record, evicting the one unchanged for longest when full.
func (pm *peerMemory) put(k peerModel, r peerRecord, now time.Time) {
	if pm.m == nil {
		pm.m = map[peerModel]peerRecord{}
	}
	if _, ok := pm.m[k]; !ok && len(pm.m) >= maxPeerMemory {
		var oldest peerModel
		at := now
		for o, or := range pm.m {
			if !or.touched.After(at) {
				oldest, at = o, or.touched
			}
		}
		delete(pm.m, oldest)
	}
	r.touched = now
	pm.m[k] = r
}

// failed starts a cooldown, twice as long as the last one. Failures while one
// is running, such as parallel requests hitting the same outage, count once.
func (pm *peerMemory) failed(p peer.ID, model string, now time.Time) {
	pm.cool(p, model, now, true)
}

// refusedRequest starts the same cooldown for a server that would not take this
// one request (too long, malformed). That says nothing about the next one.
func (pm *peerMemory) refusedRequest(p peer.ID, model string, now time.Time) {
	pm.cool(p, model, now, false)
}

func (pm *peerMemory) cool(p peer.ID, model string, now time.Time, down bool) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	k := peerModel{p, model}
	r := pm.m[k]
	if down {
		r.downAt = now
	}
	if now.Before(r.until) {
		pm.put(k, r, now)
		return
	}
	r.backoff = min(max(2*r.backoff, peerCooldown), peerCooldownMax)
	r.until = now.Add(r.backoff)
	pm.put(k, r, now)
}

// answered records a complete answer and ends any cooldown. The measured
// speed stays.
func (pm *peerMemory) answered(p peer.ID, model string, now time.Time) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	k := peerModel{p, model}
	r := pm.m[k]
	pm.put(k, peerRecord{okAt: now, tps: r.tps, tpsAt: r.tpsAt}, now)
}

// measured records the speed of one streamed answer, in tokens per second.
func (pm *peerMemory) measured(p peer.ID, model string, tps float64, now time.Time) {
	if !(tps > 0) {
		return
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	k := peerModel{p, model}
	r := pm.m[k]
	if r.tps > 0 && now.Sub(r.tpsAt) < speedFresh {
		tps = r.tps + speedWeight*(tps-r.tps)
	}
	r.tps, r.tpsAt = tps, now
	pm.put(k, r, now)
}

// speed is p's average speed for model in tokens per second, or 0 when it has
// no measurement from the last speedFresh.
func (pm *peerMemory) speed(p peer.ID, model string, now time.Time) float64 {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	r := pm.m[peerModel{p, model}]
	if r.tps <= 0 || now.Sub(r.tpsAt) >= speedFresh {
		return 0
	}
	return r.tps
}

// failing says whether p's last word on model, within the last hour, was a
// failure of its own. It outlasts the cooldown, which only says when to ask p again.
func (pm *peerMemory) failing(p peer.ID, model string, now time.Time) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	r := pm.m[peerModel{p, model}]
	return !r.downAt.IsZero() && now.Sub(r.downAt) < answeredRecently
}

// answeredEver says whether p has ever answered us for model, as far as we recall.
func (pm *peerMemory) answeredEver(p peer.ID, model string) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return !pm.m[peerModel{p, model}].okAt.IsZero()
}

// rank says whether p is in cooldown for model, and whether it answered recently.
func (pm *peerMemory) rank(p peer.ID, model string, now time.Time) (cooling, recent bool) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	r := pm.m[peerModel{p, model}]
	return now.Before(r.until), !r.okAt.IsZero() && now.Sub(r.okAt) < answeredRecently
}
