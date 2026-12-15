package node

import (
	"fmt"
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	ma "github.com/multiformats/go-multiaddr"
)

// opened is how many of 40 inbound connections from one address get in.
func opened(t *testing.T, rm network.ResourceManager, addr string) int {
	t.Helper()
	n := 0
	for range 40 {
		scope, err := rm.OpenConnection(network.DirInbound, false, ma.StringCast(addr))
		if err == nil {
			n++
			defer scope.Done()
		}
	}
	return n
}

func TestRelayedPeersDoNotShareTheRelaysIPLimit(t *testing.T) {
	t.Parallel()
	relay := "/ip4/203.0.113.7/udp/4001/quic-v1"
	circuit := fmt.Sprintf("%s/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM/p2p-circuit", relay)
	plain := func() network.ResourceManager {
		rm, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(rcmgr.InfiniteLimits))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rm.Close() })
		return rm
	}
	if n := opened(t, plain(), circuit); n >= 40 {
		t.Fatalf("the library let in all %d relayed connections: relayedByPeer is no longer needed", n)
	}
	if n := opened(t, relayedByPeer{plain()}, circuit); n != 40 {
		t.Errorf("%d of 40 relayed connections through one relay got in, want all", n)
	}
	if n := opened(t, relayedByPeer{plain()}, relay); n > 8 {
		t.Errorf("%d direct connections from one address got in, want the library's limit of 8", n)
	}
}
