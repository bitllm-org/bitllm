package node

import (
	"log"
	"math"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/network"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	ma "github.com/multiformats/go-multiaddr"
)

// relayedByPeer is a resource manager that does not count relayed connections
// against the relay's IP address.
//
// libp2p allows 8 connections per IPv4 address and limits how fast they may
// come, which is a guard against one machine posing as many. The address of a
// relayed connection is the relay's, so to a server behind NAT everybody who
// comes through one seed is one machine: after 7 of them (the server's own
// connection to the seed is the eighth) the server refused every newcomer, and
// idle peers could hold all the places. Direct connections keep both limits.
//
// Relayed ones are still bounded: by the relay, which carries MaxCircuits for
// one peer, and by the system-wide connection limits here.
type relayedByPeer struct{ network.ResourceManager }

// relayedAddr stands in for a relayed address. The library's count and rate
// limits both exempt loopback. An address without an IP would not do: the rate
// limit puts all of those in one bucket.
var relayedAddr = ma.StringCast("/ip4/127.0.0.1")

func (r relayedByPeer) OpenConnection(dir network.Direction, usefd bool, endpoint ma.Multiaddr) (network.ConnManagementScope, error) {
	if endpoint != nil {
		if _, err := endpoint.ValueForProtocol(ma.P_CIRCUIT); err == nil {
			endpoint = relayedAddr
		}
	}
	return r.ResourceManager.OpenConnection(dir, usefd, endpoint)
}

// GetConnLimit keeps the library's startup check that the connection manager
// trims below the resource manager's limit.
func (r relayedByPeer) GetConnLimit() int {
	if l, ok := r.ResourceManager.(connmgr.GetConnLimiter); ok {
		return l.GetConnLimit()
	}
	return math.MaxInt
}

// defaultResourceOptions is the library's own resource manager, with relayed
// connections counted as above. A node that is not public uses it.
func defaultResourceOptions() []libp2p.Option {
	limits := rcmgr.DefaultLimits
	libp2p.SetDefaultServiceLimits(&limits)
	rm, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(limits.AutoScale()))
	if err != nil {
		log.Printf("resource limits: %v (using the defaults)", err)
		return nil
	}
	return []libp2p.Option{libp2p.ResourceManager(relayedByPeer{rm})}
}
