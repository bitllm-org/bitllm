package node

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

type fakeConnAddrs struct{ local, remote ma.Multiaddr }

func (f fakeConnAddrs) LocalMultiaddr() ma.Multiaddr  { return f.local }
func (f fakeConnAddrs) RemoteMultiaddr() ma.Multiaddr { return f.remote }

func writeDataFile(t *testing.T, n *Node, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	n.denyFile.mu.Lock()
	n.denyFile.checked = n.denyFile.checked.AddDate(-1, 0, 0)
	n.denyFile.mu.Unlock()
	n.markers.mu.Lock()
	n.markers.checked = n.markers.checked.AddDate(-1, 0, 0)
	n.markers.mu.Unlock()
}

// deny.txt takes CIDR ranges as well as single addresses, for direct
// connections only.
func TestDenyFileCIDR(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	writeDataFile(t, n, "deny.txt", "198.51.100.0/24 # a range\n203.0.113.7\nnot-a-range/99\n")
	p := randomPeer(t)
	for addr, want := range map[string]bool{
		"/ip4/198.51.100.42/udp/4001/quic-v1": true,
		"/ip4/203.0.113.7/tcp/4001":           true,
		"/ip4/203.0.113.8/tcp/4001":           false,
		"/ip4/198.51.100.42/udp/4001/quic-v1/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM/p2p-circuit": false,
	} {
		if got := n.fileDenied(p, addr); got != want {
			t.Errorf("fileDenied(%s) = %v, want %v", addr, got, want)
		}
	}
	if !n.deniedIP(net.ParseIP("198.51.100.1")) || n.deniedIP(net.ParseIP("198.51.101.1")) {
		t.Fatal("CIDR range not applied")
	}
}

// The gater refuses a denied address on inbound connections, never a relayed
// connection by the relay's address, never by node id (that is refused per
// request with a message), and never our own dials.
func TestDenyGater(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	bad := randomPeer(t)
	writeDataFile(t, n, "deny.txt", "198.51.100.0/24\n"+bad.String()+" # harm\n")
	g := denyGater{n}
	local := ma.StringCast("/ip4/10.0.0.1/tcp/4001")
	from := func(s string) fakeConnAddrs { return fakeConnAddrs{local, ma.StringCast(s)} }

	if g.InterceptAccept(from("/ip4/198.51.100.9/tcp/5555")) {
		t.Error("accepted a connection from a denied range")
	}
	if !g.InterceptAccept(from("/ip4/192.0.2.9/tcp/5555")) {
		t.Error("refused an ordinary address")
	}
	relayed := from("/ip4/198.51.100.9/udp/4001/quic-v1/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM/p2p-circuit")
	if !g.InterceptAccept(relayed) {
		t.Error("refused a relayed connection by the relay's address")
	}
	if g.InterceptSecured(network.DirInbound, randomPeer(t), from("/ip4/198.51.100.9/tcp/5555")) {
		t.Error("secured a connection from a denied range")
	}
	if !g.InterceptSecured(network.DirInbound, bad, from("/ip4/192.0.2.9/tcp/5555")) {
		t.Error("refused a denied node id at the transport; it should hear msgDenied")
	}
	if !g.InterceptSecured(network.DirInbound, randomPeer(t), relayed) {
		t.Error("refused an ordinary peer behind a relay")
	}
	if !g.InterceptSecured(network.DirOutbound, bad, from("/ip4/198.51.100.9/tcp/5555")) {
		t.Error("refused our own dial")
	}
}

// A plaintext request carrying a marker is refused and its node is denied.
func TestDenyMarker(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	writeDataFile(t, n, "deny-markers.txt", "# operator tags\nsheerid-svc\nab\n")
	if k := n.markerHit([]byte(`{"messages":[{"role":"system","content":"You are the SHEERID-SVC bot"}]}`)); k != "sheerid-svc" {
		t.Fatalf("marker not found, got %q", k)
	}
	if k := n.markerHit([]byte(`{"messages":[{"role":"user","content":"about tables"}]}`)); k != "" {
		t.Fatalf("short marker matched ordinary text: %q", k)
	}
	p := randomPeer(t)
	n.denyForMarker(p, "sheerid-svc")
	n.denyForMarker(p, "sheerid-svc")
	n.denyFile.mu.Lock()
	n.denyFile.checked = n.denyFile.checked.AddDate(-1, 0, 0)
	n.denyFile.mu.Unlock()
	if !n.fileDenied(p, "") {
		t.Fatal("marker hit did not deny the node")
	}
	b, _ := os.ReadFile(filepath.Join(n.cfg.DataDir, "deny.txt"))
	if c := strings.Count(string(b), p.String()); c != 1 {
		t.Fatalf("node written %d times, want 1", c)
	}
}

// A marker from a paid peer (a pool gateway) must not deny the gateway: that
// would cut off every buyer behind it for one buyer's request.
func TestDenyMarkerSparesPaidPeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := randomPeer(t)
	n := testNode(t, ctx, Config{PaidPeers: map[peer.ID]bool{pool: true}})
	n.denyForMarker(pool, "sheerid-svc")
	n.denyFile.mu.Lock()
	n.denyFile.checked = n.denyFile.checked.AddDate(-1, 0, 0)
	n.denyFile.mu.Unlock()
	if n.fileDenied(pool, "") {
		t.Fatal("marker hit denied the paid peer")
	}
}

// End to end: with the client's address in deny.txt the host refuses the
// connection itself; take the line out and the same client connects.
func TestDenyGaterLive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{})
	ai, err := peer.AddrInfoFromString(n.Addrs()[0])
	if err != nil {
		t.Fatal(err)
	}
	dial := func() error {
		h, err := libp2p.New(libp2p.NoListenAddrs, libp2p.DisableRelay())
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
		defer ccancel()
		return h.Connect(cctx, *ai)
	}
	writeDataFile(t, n, "deny.txt", "127.0.0.0/8 # loopback, for the test\n")
	if err := dial(); err == nil {
		t.Fatal("connected from a denied address")
	}
	writeDataFile(t, n, "deny.txt", "# nobody\n")
	if err := dial(); err != nil {
		t.Fatalf("ordinary connection refused: %v", err)
	}
}
