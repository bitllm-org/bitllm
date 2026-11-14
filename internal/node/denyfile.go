package node

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// denyFile is deny.txt in the data directory: one peer id or IP address per
// line, '#' starts a comment. It is read again when it changes, so the owner
// can refuse a peer without restarting the node and dropping running jobs.
// An IP matches direct connections only: a relayed peer shows the relay's
// address, and refusing that would refuse everyone behind the relay.
type denyFile struct {
	mu      sync.Mutex
	checked time.Time
	mod     time.Time
	size    int64
	entries map[string]bool
}

func (n *Node) fileDenied(remote peer.ID, addr string) bool {
	d := &n.denyFile
	d.mu.Lock()
	defer d.mu.Unlock()
	if now := time.Now(); now.Sub(d.checked) > 2*time.Second {
		d.checked = now
		path := filepath.Join(n.cfg.DataDir, "deny.txt")
		if st, err := os.Stat(path); err != nil {
			d.entries, d.mod, d.size = nil, time.Time{}, 0
		} else if !st.ModTime().Equal(d.mod) || st.Size() != d.size {
			if b, err := os.ReadFile(path); err == nil {
				d.entries = map[string]bool{}
				for _, line := range strings.Split(string(b), "\n") {
					if i := strings.IndexByte(line, '#'); i >= 0 {
						line = line[:i]
					}
					if line = strings.TrimSpace(line); line != "" {
						d.entries[line] = true
					}
				}
				d.mod, d.size = st.ModTime(), st.Size()
			}
		}
	}
	if d.entries[remote.String()] {
		return true
	}
	if strings.Contains(addr, "/p2p-circuit") {
		return false
	}
	if p := strings.Split(addr, "/"); len(p) > 2 && (p[1] == "ip4" || p[1] == "ip6") {
		return d.entries[p[2]]
	}
	return false
}
