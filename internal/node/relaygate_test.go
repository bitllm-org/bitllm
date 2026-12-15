package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"

	"github.com/bitllm-org/bitllm/internal/protocol"
)

func gateTestHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// TestRelayGate runs the gate in front of a real relay: once the shared slots
// are taken, a new peer is refused, a holder may renew, a priority server still
// gets in, and slots that close are open again. A priority server's reservation
// counts against the shared slots too, so both holders must leave.
func TestRelayGate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := gateTestHost(t)
	a, b, prio := gateTestHost(t), gateTestHost(t), gateTestHost(t)

	g := newRelayGate(map[peer.ID]bool{prio.ID(): true}, 1, time.Hour)
	rc := relayResources(true, 1+1) // behind a proxy: every peer here is 127.0.0.1
	svc, err := relay.New(r, relay.WithResources(rc), relay.WithACL(g), relay.WithMetricsTracer(g))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	ri := peer.AddrInfo{ID: r.ID(), Addrs: r.Addrs()}
	reserve := func(h host.Host) error {
		if err := h.Connect(ctx, ri); err != nil {
			t.Fatal(err)
		}
		_, err := client.Reserve(ctx, h, ri)
		return err
	}

	if err := reserve(a); err != nil {
		t.Fatalf("first peer refused: %v", err)
	}
	if err := reserve(b); err == nil {
		t.Fatal("second peer got a reservation with the shared slot taken")
	}
	if err := reserve(a); err != nil {
		t.Fatalf("renewal refused: %v", err)
	}
	if err := reserve(prio); err != nil {
		t.Fatalf("priority server refused: %v", err)
	}

	// The relay drops a reservation when its holder disconnects.
	a.Network().ClosePeer(r.ID())
	prio.Network().ClosePeer(r.ID())
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if reserve(b) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the freed slot never opened for the waiting peer")
		}
	}
}

func TestRelaySourceSeedsOnlyAndDenied(t *testing.T) {
	t.Parallel()
	seed1, seed2 := relayAddr(t, newPeerID(t)), relayAddr(t, newPeerID(t))
	public := relayAddr(t, newPeerID(t))
	dir := t.TempDir()
	n := &Node{
		cfg:    Config{AnnounceEvery: time.Second, DataDir: dir, Upstream: "http://127.0.0.1:1/v1"},
		self:   newPeerID(t),
		relays: []peer.AddrInfo{seed1, seed2},
		peers: map[peer.ID]*peerInfo{
			public.ID: {Announce: protocol.Announce{Relay: true}, seen: time.Now(), addrs: public.Addrs},
		},
	}
	ids := func() []peer.ID {
		var got []peer.ID
		for ai := range n.relaySource(context.Background(), 4) {
			got = append(got, ai.ID)
		}
		return got
	}
	if got := ids(); len(got) != 3 {
		t.Fatalf("default source = %v, want both seeds and the public relay", got)
	}

	n.cfg.RelaySeedsOnly = true
	if got := ids(); len(got) != 2 || got[0] != seed1.ID || got[1] != seed2.ID {
		t.Fatalf("seeds-only source = %v, want [%s %s]", got, seed1.ID, seed2.ID)
	}

	// A denied relay is never a candidate, even in the default mode.
	n.cfg.RelaySeedsOnly = false
	if err := os.WriteFile(filepath.Join(dir, "deny.txt"), []byte(public.ID.String()+" # hostile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.denyFile.checked = time.Time{} // deny.txt is reread at most every two seconds
	for _, id := range ids() {
		if id == public.ID {
			t.Fatal("a denied relay was offered as a candidate")
		}
	}
}

// TestRelaySourceClientReservesNothing: a node with no upstream serves nobody,
// so it never takes a relay slot, however many relays it knows.
func TestRelaySourceClientReservesNothing(t *testing.T) {
	t.Parallel()
	seed := relayAddr(t, newPeerID(t))
	n := &Node{cfg: Config{AnnounceEvery: time.Second}, self: newPeerID(t), relays: []peer.AddrInfo{seed}, peers: map[peer.ID]*peerInfo{}}
	for ai := range n.relaySource(context.Background(), 2) {
		t.Fatalf("a client got relay candidate %s", ai.ID)
	}
}
