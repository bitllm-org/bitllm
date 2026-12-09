package node

import (
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// denyGater refuses connections from deny.txt at the transport, before any
// stream is opened. Requests are refused in handleInfer already; this also
// covers what a node does for others, above all the relay service of a seed:
// a host denied for harm cannot take a relay slot from his own address.
//
// Only addresses are checked here. A denied node id still connects and is
// refused per request with msgDenied, which clients treat as permanent; cut at
// the transport it would only look like a network fault and be retried. An
// inbound connection through a relay carries the relay's address, not the
// peer's, so it is never refused here: that would cut off everyone behind it.
type denyGater struct{ n *Node }

func (g denyGater) InterceptPeerDial(peer.ID) bool               { return true }
func (g denyGater) InterceptAddrDial(peer.ID, ma.Multiaddr) bool { return true }

func (g denyGater) InterceptAccept(cm network.ConnMultiaddrs) bool {
	return !g.deniedAddr(cm.RemoteMultiaddr())
}

func (g denyGater) InterceptSecured(dir network.Direction, p peer.ID, cm network.ConnMultiaddrs) bool {
	if dir != network.DirInbound {
		return true
	}
	return !g.deniedAddr(cm.RemoteMultiaddr())
}

func (g denyGater) InterceptUpgraded(network.Conn) (bool, control.DisconnectReason) {
	return true, 0
}

func (g denyGater) deniedAddr(a ma.Multiaddr) bool {
	if a == nil {
		return false
	}
	if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil {
		return false
	}
	ip, err := manet.ToIP(a)
	if err != nil {
		return false
	}
	return g.n.deniedIP(ip)
}
