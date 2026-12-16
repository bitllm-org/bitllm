package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log"
	"path/filepath"
	"time"

	"github.com/bitllm-org/bitllm/internal/ghpass"
	"github.com/libp2p/go-libp2p/core/peer"
)

// passPath is where this node keeps its GitHub pass.
func (n *Node) passPath() string {
	if n.cfg.PassFile != "" {
		return n.cfg.PassFile
	}
	return filepath.Join(n.cfg.DataDir, ghpass.FileName)
}

// passKeys are the issuer keys this server accepts.
func (n *Node) passKeys() []ed25519.PublicKey {
	return append(append([]ed25519.PublicKey{}, ghpass.IssuerKeys...), n.cfg.PassKeys...)
}

// passSub is the GitHub account behind a pass a peer sent, or "" when there is
// none or it does not check out. Only a --verified-only server reads passes.
func (n *Node) passSub(remote peer.ID, p *ghpass.Pass) string {
	if !n.cfg.VerifiedOnly || p == nil {
		return ""
	}
	if p.Verify(remote.String(), time.Now(), n.passKeys()) != nil {
		return ""
	}
	return p.Sub
}

// passFor is the pass to send to server p: ours, if we hold a valid one and p
// asks for passes. No other server sees it, so a GitHub account's node ids
// stay unlinked everywhere else.
func (n *Node) passFor(p peer.ID) *ghpass.Pass {
	s := n.pass.Load()
	if s == nil || s.Pass.Exp <= time.Now().Unix() {
		return nil
	}
	n.mu.Lock()
	pi := n.peers[p]
	wants := pi != nil && pi.VerifiedOnly
	n.mu.Unlock()
	if !wants {
		return nil
	}
	pass := s.Pass
	return &pass
}

// passLoop picks up the pass `bitllm verify` writes, and renews it at the
// issuer once less than half its life is left.
func (n *Node) passLoop(ctx context.Context) {
	every := n.cfg.PassRenewEvery
	if every <= 0 {
		every = 10 * time.Minute
	}
	for {
		n.passTick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// passTick is one round of passLoop.
func (n *Node) passTick(ctx context.Context, now time.Time) {
	path, self := n.passPath(), n.host.ID().String()
	s, err := ghpass.Load(path)
	if err != nil {
		log.Printf("github pass: %v", err)
		return
	}
	if s == nil {
		n.pass.Store(nil)
		return
	}
	if s.Pass.Node != self {
		// The data directory was copied from another node, or verify ran
		// for another identity. Renewal fixes it: a pass names one node.
		s.Pass.Exp = 0
	}
	// Passes last a day by default; renewing with half of that left rides
	// out an issuer outage of up to 12 h.
	if time.Unix(s.Pass.Exp, 0).Sub(now) < 12*time.Hour && s.Renew != "" && s.Issuer != "" {
		c := &ghpass.Client{Issuer: s.Issuer}
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.Renew(rctx, s, self)
		cancel()
		var ie *ghpass.IssuerError
		switch {
		case err == nil:
			if err := s.Save(path); err != nil {
				log.Printf("github pass: save: %v", err)
			}
		case errors.As(err, &ie) && ie.Status >= 400 && ie.Status < 500:
			log.Printf("github pass: %v (servers that need a pass will refuse this node; run `bitllm verify`)", err)
		default:
			log.Printf("github pass: renew: %v (will retry)", err)
		}
	}
	if s.Pass.Node != self {
		n.pass.Store(nil)
		return
	}
	n.pass.Store(s)
}
