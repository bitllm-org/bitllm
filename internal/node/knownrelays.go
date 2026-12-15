package node

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/bitllm-org/bitllm/internal/store"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	// maxKnownRelays bounds the file: announcing relay=true is free.
	maxKnownRelays = 16
	// knownRelayTTL is how long a relay we no longer meet is worth a dial.
	knownRelayTTL = 30 * 24 * time.Hour
	// knownRelaySaveEvery limits the writes of a list that did not change.
	knownRelaySaveEvery = time.Hour
)

// knownRelay is a public node this one was connected to.
type knownRelay struct {
	Info peer.AddrInfo `json:"peer"`
	Seen time.Time     `json:"seen"`
}

// knownRelays is relays.json: the public nodes to try at a start when no seed
// answers. Bootstrap is the --bootstrap list they were met through. With
// another list the node is on another network, and must not go back to this one.
type knownRelays struct {
	Bootstrap []string     `json:"bootstrap"`
	Relays    []knownRelay `json:"relays"`
}

func (n *Node) knownRelaysPath() string { return filepath.Join(n.cfg.DataDir, "relays.json") }

// loadKnownRelays reads the list. A file that is missing, damaged or from
// another network is an empty list: this is only a fallback.
func (n *Node) loadKnownRelays(now time.Time) []knownRelay {
	b, err := os.ReadFile(n.knownRelaysPath())
	if err != nil {
		return nil
	}
	var k knownRelays
	if err := json.Unmarshal(b, &k); err != nil {
		log.Printf("known relays: %v", err)
		return nil
	}
	if !slices.Equal(k.Bootstrap, n.cfg.Bootstrap) {
		return nil
	}
	return trimKnownRelays(k.Relays, now)
}

// trimKnownRelays puts the last seen first and drops what is too old or too many.
func trimKnownRelays(in []knownRelay, now time.Time) []knownRelay {
	out := slices.DeleteFunc(slices.Clone(in), func(k knownRelay) bool {
		return k.Info.ID == "" || len(k.Info.Addrs) == 0 || now.Sub(k.Seen) > knownRelayTTL
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seen.After(out[j].Seen) })
	return out[:min(len(out), maxKnownRelays)]
}

// connectedRelays lists the seeds and the announced relays we have a direct
// connection to, so each address was good enough to reach or be reached by.
func (n *Node) connectedRelays(now time.Time) []knownRelay {
	var out []knownRelay
	for _, ai := range n.relayInfos(0) {
		if n.host.Network().Connectedness(ai.ID) == network.Connected && !n.deniedRelay(ai) {
			out = append(out, knownRelay{Info: ai, Seen: now})
		}
	}
	return out
}

// knownRelayLoop remembers the public nodes this one meets, and goes back to
// them while no seed answers, so that only a first start needs a seed.
// Connecting is enough: gossip and the DHT bring the rest of the network.
func (n *Node) knownRelayLoop(ctx context.Context) {
	known := n.loadKnownRelays(time.Now())
	saved := time.Time{}
	// The seeds come first: joinSeeds gives each one this long.
	wait := seedConnectTimeout
	if n.cfg.RedialEvery < wait {
		wait = n.cfg.RedialEvery
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = n.cfg.RedialEvery
		now := time.Now()
		met := n.connectedRelays(now)
		if len(met) == 0 {
			n.dialKnownRelays(ctx, known)
			continue
		}
		added := false
		for _, k := range met {
			i := slices.IndexFunc(known, func(o knownRelay) bool { return o.Info.ID == k.Info.ID })
			if i < 0 {
				known, added = append(known, k), true
			} else {
				known[i] = k
			}
		}
		known = trimKnownRelays(known, now)
		if added || now.Sub(saved) >= knownRelaySaveEvery {
			if err := n.saveKnownRelays(known); err != nil {
				log.Printf("known relays: %v", err)
			}
			saved = now
		}
	}
}

func (n *Node) saveKnownRelays(known []knownRelay) error {
	b, err := json.Marshal(knownRelays{Bootstrap: n.cfg.Bootstrap, Relays: known})
	if err != nil {
		return err
	}
	return store.WriteFile(n.knownRelaysPath(), b, 0o600)
}

// dialKnownRelays tries the list in order until one answers.
func (n *Node) dialKnownRelays(ctx context.Context, known []knownRelay) {
	for _, k := range known {
		ai := k.Info
		// redialLoop keeps trying the seeds.
		if n.isSeed(ai.ID) || ai.ID == n.self || n.deniedRelay(ai) {
			continue
		}
		if n.host.Network().Connectedness(ai.ID) == network.Connected {
			return // its first announce is still to come
		}
		n.clearBackoff(ai.ID)
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := n.host.Connect(c, ai)
		cancel()
		if err == nil {
			log.Printf("no seed answers: joined through %s, a relay from an earlier run", ai.ID)
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
}
