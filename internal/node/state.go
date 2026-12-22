package node

import (
	"log"
	"path/filepath"
)

// wireState connects the stores to each other once they all exist.
func (n *Node) wireState() {
	n.syncCursors = openSyncCursors(filepath.Join(n.cfg.DataDir, "sync-cursors.json"))
	n.claims.SetSelf(n.host.ID().String())
	if n.members.Enabled() {
		n.claims.SetMembership(func(owner string) bool { return n.memberSet().Member[owner] })
		n.receipts.SetMembership(n.ofMember)
	}
}

// ofMember reports whether a node belongs to a member, by its signed claim.
func (n *Node) ofMember(node string) bool {
	c, ok := n.claims.Get(node)
	return ok && n.memberSet().Member[c.Owner]
}

// flushState writes every store's pending changes now, for a clean shutdown.
func (n *Node) flushState() {
	n.saveState(n.members.Flush, n.claims.Flush, n.ledger.Flush, n.quota.Flush, n.receipts.Flush)
}

// closeState is flushState that also stops the stores' background writes, so
// nothing touches the data directory afterward.
func (n *Node) closeState() {
	n.saveState(n.members.Close, n.claims.Close, n.ledger.Close, n.quota.Close, n.receipts.Flush, n.share.save.Close)
}

func (n *Node) saveState(steps ...func() error) {
	for _, step := range steps {
		if err := step(); err != nil {
			log.Printf("save state: %v", err)
		}
	}
}
