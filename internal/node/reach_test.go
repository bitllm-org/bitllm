package node

import (
	"strings"
	"testing"

	ma "github.com/multiformats/go-multiaddr"
)

func TestReachWarning(t *testing.T) {
	const (
		lan   = "/ip4/192.168.1.5/tcp/4002"
		relay = "/ip4/8.8.8.8/tcp/4001/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM/p2p-circuit"
		own   = "/ip4/8.8.4.4/tcp/4002"
	)
	for _, c := range []struct {
		name  string
		addrs []string
		warn  bool
	}{
		{"only a relay", []string{lan, relay}, true},
		{"announced", []string{lan, relay, own}, false},
		{"announced by name", []string{lan, relay, "/dns4/gpu.bitllm.org/tcp/443/wss"}, false},
		{"no relay yet", []string{lan}, false},
	} {
		var addrs []ma.Multiaddr
		for _, a := range c.addrs {
			addrs = append(addrs, ma.StringCast(a))
		}
		got := reachWarning(addrs, "4002")
		if (got != "") != c.warn {
			t.Errorf("%s: %q", c.name, got)
		}
		if c.warn && !strings.Contains(got, "--announce /ip4/PUBLIC_IP/udp/4002/quic-v1") {
			t.Errorf("%s does not say what to do: %q", c.name, got)
		}
	}
}

func TestListenPort(t *testing.T) {
	ws, quic, tcp := ma.StringCast("/ip4/127.0.0.1/tcp/9000/ws"), ma.StringCast("/ip4/0.0.0.0/udp/4002/quic-v1"), ma.StringCast("/ip4/0.0.0.0/tcp/4002")
	if p := listenPort([]ma.Multiaddr{ws, quic, tcp}); p != "4002" {
		t.Errorf("port %s", p)
	}
	if p := listenPort(nil); p != "4001" {
		t.Errorf("default port %s", p)
	}
}
