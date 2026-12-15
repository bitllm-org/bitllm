package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// TestRejoinsThroughKnownRelay: a node that met a public relay finds the
// network again when its only seed is gone, and reaches a server it never
// dialed. With another --bootstrap list it leaves the old network alone.
func TestRejoinsThroughKnownRelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := mockUpstream(t, "local-ds")
	defer up.Close()

	seed := testNode(t, ctx, Config{})
	boot := seed.Addrs()[:1]
	relay := testNode(t, ctx, Config{Bootstrap: boot})
	server := testNode(t, ctx, Config{Bootstrap: boot, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}})

	dir := dataDir(t)
	start := func(bootstrap []string) (*Node, func()) {
		t.Helper()
		cctx, stop := context.WithCancel(ctx)
		n, err := New(cctx, Config{Listen: []string{"/ip4/127.0.0.1/tcp/0"}, DataDir: dir, Bootstrap: bootstrap,
			Private: true, AnnounceEvery: 300 * time.Millisecond, RedialEvery: 200 * time.Millisecond, Concurrency: 2})
		if err != nil {
			stop()
			t.Fatal(err)
		}
		return n, func() { stop(); n.host.Close(); n.closeState() }
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
		}
	}

	_, stopFirst := start(boot)
	wait("the relay is in relays.json", func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "relays.json"))
		return strings.Contains(string(b), relay.host.ID().String())
	})
	stopFirst()
	seed.host.Close()

	second, stopSecond := start(boot)
	wait("connected to the relay without the seed", func() bool {
		return second.host.Network().Connectedness(relay.host.ID()) == network.Connected
	})
	wait("the server's model is known again", func() bool {
		c := second.candidates("ds")
		return len(c) == 1 && c[0] == server.host.ID()
	})
	stopSecond()

	other, stopOther := start(nil)
	defer stopOther()
	time.Sleep(time.Second) // five rounds of the loop
	if other.host.Network().Connectedness(relay.host.ID()) == network.Connected {
		t.Fatal("a node with another --bootstrap list went back to the old network")
	}
}

// TestKnownRelaysTrim: the newest stay, up to the limit, and old ones go.
func TestKnownRelaysTrim(t *testing.T) {
	t.Parallel()
	now := time.Now()
	addr := []ma.Multiaddr{ma.StringCast("/ip4/192.0.2.1/tcp/4001")}
	in := []knownRelay{
		{Info: peer.AddrInfo{ID: "old", Addrs: addr}, Seen: now.Add(-knownRelayTTL - time.Minute)},
		{Info: peer.AddrInfo{ID: "bare"}, Seen: now},
	}
	for i := range maxKnownRelays + 3 {
		in = append(in, knownRelay{Info: peer.AddrInfo{ID: peer.ID(fmt.Sprint("p", i)), Addrs: addr}, Seen: now.Add(time.Duration(i-100) * time.Minute)})
	}
	out := trimKnownRelays(in, now)
	if len(out) != maxKnownRelays || out[0].Info.ID != peer.ID(fmt.Sprint("p", maxKnownRelays+2)) {
		t.Fatalf("kept %d, first %q", len(out), string(out[0].Info.ID))
	}
	for _, k := range out {
		if k.Info.ID == "old" || k.Info.ID == "bare" {
			t.Fatalf("kept %q", string(k.Info.ID))
		}
	}
}

// TestKnownRelaysDamagedFile: the list is only a fallback, so a damaged file
// is an empty list and not a failed start.
func TestKnownRelaysDamagedFile(t *testing.T) {
	t.Parallel()
	n := &Node{cfg: Config{DataDir: dataDir(t)}}
	if err := os.WriteFile(n.knownRelaysPath(), []byte(`{"relays":[{"peer":{"ID":"x"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := n.loadKnownRelays(time.Now()); len(got) != 0 {
		t.Fatalf("loaded %v", got)
	}
	var k knownRelays
	if json.Unmarshal([]byte(`{"bootstrap":null,"relays":null}`), &k) != nil || len(trimKnownRelays(k.Relays, time.Now())) != 0 {
		t.Fatal("an empty list must load")
	}
}
