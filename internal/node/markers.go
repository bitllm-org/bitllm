package node

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// denyMarkers is deny-markers.txt in the data directory: one string per line,
// '#' starts a comment. A plaintext request whose body contains one of them,
// ignoring case, is refused before it takes a slot, and the sender's node id
// is appended to deny.txt so its later requests and connections are refused
// too. It is for an operator already denied for harm who keeps coming back on
// fresh node ids with the same system prompt: a unique project name, contact
// address or service tag in that prompt catches the first request of the new
// id instead of waiting for the guard to read a finished session. Sealed (E2EE)
// bodies are never matched, since this node cannot read them.
type denyMarkers struct {
	mu      sync.Mutex
	checked time.Time
	mod     time.Time
	size    int64
	list    [][]byte
	written map[peer.ID]bool // denied by a marker since start, so one line each
}

func (n *Node) markerHit(body []byte) string {
	if n.cfg.DataDir == "" || len(body) == 0 {
		return ""
	}
	m := &n.markers
	m.mu.Lock()
	defer m.mu.Unlock()
	if now := time.Now(); now.Sub(m.checked) > 2*time.Second {
		m.checked = now
		path := filepath.Join(n.cfg.DataDir, "deny-markers.txt")
		if st, err := os.Stat(path); err != nil {
			m.list, m.mod, m.size = nil, time.Time{}, 0
		} else if !st.ModTime().Equal(m.mod) || st.Size() != m.size {
			if b, err := os.ReadFile(path); err == nil {
				m.list = nil
				for _, line := range strings.Split(string(b), "\n") {
					if i := strings.IndexByte(line, '#'); i >= 0 {
						line = line[:i]
					}
					// Short markers would match ordinary text.
					if line = strings.TrimSpace(line); len(line) >= 6 {
						m.list = append(m.list, bytes.ToLower([]byte(line)))
					}
				}
				m.mod, m.size = st.ModTime(), st.Size()
			}
		}
	}
	if len(m.list) == 0 {
		return ""
	}
	low := bytes.ToLower(body)
	for _, k := range m.list {
		if bytes.Contains(low, k) {
			return string(k)
		}
	}
	return ""
}

// denyForMarker appends remote to deny.txt, once. A paid peer is never
// written: it is a pool gateway carrying many buyers, so one buyer's marker
// would cut every buyer off. Its request is still refused; banning the buyer
// is the gateway's job, by key.
func (n *Node) denyForMarker(remote peer.ID, marker string) {
	if n.cfg.PaidPeers[remote] {
		log.Printf("deny marker %q: refused a request from paid peer %s, peer not denied", marker, remote)
		return
	}
	m := &n.markers
	m.mu.Lock()
	done := m.written[remote]
	if m.written == nil {
		m.written = map[peer.ID]bool{}
	}
	m.written[remote] = true
	m.mu.Unlock()
	if done || n.fileDenied(remote, "") {
		return
	}
	path := filepath.Join(n.cfg.DataDir, "deny.txt")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("deny marker: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s # %s deny marker %q\n", remote, time.Now().UTC().Format(time.RFC3339), marker)
	log.Printf("deny marker %q: denied %s", marker, remote)
}
