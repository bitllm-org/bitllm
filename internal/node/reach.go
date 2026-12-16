package node

import (
	"fmt"

	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// ReachWarning says what to do when this node shares a model and gives peers
// no public address but a relay's. It is empty when there is nothing to say.
//
// A node that is not public tells libp2p it is behind NAT, and then libp2p
// keeps the node's own public addresses to itself as soon as it has a relay.
// So an open port is not enough: without --announce a new client does not
// learn that it can dial the node directly.
func (n *Node) ReachWarning() string {
	if n.cfg.Upstream == "" || n.onLocalNetwork() {
		return ""
	}
	return reachWarning(n.host.Addrs(), listenPort(n.host.Network().ListenAddresses()))
}

func reachWarning(addrs []ma.Multiaddr, port string) string {
	relayed := false
	for _, a := range addrs {
		if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil {
			relayed = true
		} else if manet.IsPublicAddr(a) {
			return ""
		}
	}
	if !relayed {
		return "" // not settled yet, or cut off, which has its own message
	}
	return fmt.Sprintf("new clients can reach this node only through a relay, and that often fails. "+
		"If this machine can accept connections from the internet, open TCP and UDP %s and restart with "+
		"--announce /ip4/PUBLIC_IP/tcp/%s --announce /ip4/PUBLIC_IP/udp/%s/quic-v1", port, port, port)
}

// listenPort is the TCP port peers connect to, or the default one.
func listenPort(listen []ma.Multiaddr) string {
	for _, a := range listen {
		if _, err := a.ValueForProtocol(ma.P_WS); err == nil {
			continue // the local end of an HTTPS tunnel
		}
		if p, err := a.ValueForProtocol(ma.P_TCP); err == nil {
			return p
		}
	}
	return "4001"
}
