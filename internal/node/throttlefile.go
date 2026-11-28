package node

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// throttleRule is the per-peer limit applied when a peer matches throttle.txt.
// Zero values use the server's defaults (1 concurrent slot, reduced daily cap).
type throttleRule struct {
	slots int32
	daily int64
}

// throttleFile is throttle.txt in the data directory: one peer id or IP address
// per line, optional key=value overrides (slots=1 daily=5000000), '#' starts a
// comment. It is reread live when it changes, without restarting the node.
// An IP matches direct connections only, never relayed ones.
type throttleFile struct {
	mu      sync.Mutex
	checked time.Time
	mod     time.Time
	size    int64
	entries map[string]throttleRule
}

func defaultThrottleDaily(freeDaily int64) int64 {
	const maxDefault = 5_000_000
	const minDefault = 500_000
	if freeDaily <= 0 {
		return maxDefault
	}
	d := freeDaily / 10
	if d > maxDefault {
		return maxDefault
	}
	if d < minDefault {
		return minDefault
	}
	return d
}

func parseThrottleLine(line string) (string, throttleRule, bool) {
	if i := strings.IndexByte(line, '#'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", throttleRule{}, false
	}
	key := fields[0]
	r := throttleRule{slots: 1}
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "slots":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				r.slots = int32(n)
			}
		case "daily":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				r.daily = n
			}
		}
	}
	return key, r, true
}

func (n *Node) fileThrottled(remote peer.ID, addr string) (throttleRule, bool) {
	d := &n.throttleFile
	d.mu.Lock()
	defer d.mu.Unlock()
	if now := time.Now(); now.Sub(d.checked) > 2*time.Second {
		d.checked = now
		path := filepath.Join(n.cfg.DataDir, "throttle.txt")
		if st, err := os.Stat(path); err != nil {
			d.entries, d.mod, d.size = nil, time.Time{}, 0
		} else if !st.ModTime().Equal(d.mod) || st.Size() != d.size {
			if b, err := os.ReadFile(path); err == nil {
				d.entries = map[string]throttleRule{}
				for _, line := range strings.Split(string(b), "\n") {
					if key, r, ok := parseThrottleLine(line); ok {
						d.entries[key] = r
					}
				}
				d.mod, d.size = st.ModTime(), st.Size()
			}
		}
	}
	if r, ok := d.entries[remote.String()]; ok {
		return r, true
	}
	if strings.Contains(addr, "/p2p-circuit") {
		return throttleRule{}, false
	}
	if p := strings.Split(addr, "/"); len(p) > 2 && (p[1] == "ip4" || p[1] == "ip6") {
		if r, ok := d.entries[p[2]]; ok {
			return r, true
		}
	}
	return throttleRule{}, false
}
