package node

import (
	"net"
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
// An IP or CIDR range (159.146.0.0/16) matches direct connections only: a
// relayed peer shows the relay's address, and refusing that would refuse
// everyone behind the relay. A relay (a seed) refuses the address itself,
// though, so a denied host cannot take a relay slot from it either (gater.go).
type denyFile struct {
	mu      sync.Mutex
	checked time.Time
	mod     time.Time
	size    int64
	entries map[string]bool
	nets    []*net.IPNet
}

// refresh rereads deny.txt when it changed, at most every two seconds. The
// caller holds d.mu.
func (n *Node) refreshDenyLocked(d *denyFile) {
	now := time.Now()
	if now.Sub(d.checked) <= 2*time.Second {
		return
	}
	d.checked = now
	path := filepath.Join(n.cfg.DataDir, "deny.txt")
	st, err := os.Stat(path)
	if err != nil {
		d.entries, d.nets, d.mod, d.size = nil, nil, time.Time{}, 0
		return
	}
	if st.ModTime().Equal(d.mod) && st.Size() == d.size {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	d.entries, d.nets = map[string]bool{}, nil
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if strings.Contains(line, "/") {
			if _, ipnet, err := net.ParseCIDR(line); err == nil {
				d.nets = append(d.nets, ipnet)
			}
			continue
		}
		d.entries[line] = true
	}
	d.mod, d.size = st.ModTime(), st.Size()
}

// deniedIP reports whether deny.txt lists ip, alone or inside a range.
func (n *Node) deniedIP(ip net.IP) bool {
	if ip == nil || n.cfg.DataDir == "" {
		return false
	}
	d := &n.denyFile
	d.mu.Lock()
	defer d.mu.Unlock()
	n.refreshDenyLocked(d)
	if d.entries[ip.String()] {
		return true
	}
	for _, r := range d.nets {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

func (n *Node) fileDenied(remote peer.ID, addr string) bool {
	if n.cfg.DataDir == "" {
		return false
	}
	d := &n.denyFile
	d.mu.Lock()
	n.refreshDenyLocked(d)
	listed := d.entries[remote.String()]
	d.mu.Unlock()
	if listed {
		return true
	}
	if strings.Contains(addr, "/p2p-circuit") {
		return false
	}
	if p := strings.Split(addr, "/"); len(p) > 2 && (p[1] == "ip4" || p[1] == "ip6") {
		return n.deniedIP(net.ParseIP(p[2]))
	}
	return false
}
