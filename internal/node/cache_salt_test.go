package node

import (
	"crypto/rand"
	"testing"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// With --cache-salt every peer gets its own prefix cache: its requests carry a
// cache_salt no other peer's do, whatever salt it sent. Only a paid peer (a
// pool) may split its own requests further, one salt per buyer.
func TestCacheSaltPerPeer(t *testing.T) {
	t.Parallel()
	poolKey, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	poolID, _ := peer.IDFromPrivateKey(poolKey)
	up, last := recordingUpstream(t)
	n := servedBy(t, up, Config{CacheSalt: true, PaidPeers: map[peer.ID]bool{poolID: true}})
	ask := func(key crypto.PrivKey, salt string) string {
		t.Helper()
		h := rawPeer(t, n, key, "")
		body := `{"model":"ds","messages":[{"role":"user","content":"hi"}]}`
		if salt != "" {
			body = `{"model":"ds","cache_salt":"` + salt + `","messages":[{"role":"user","content":"hi"}]}`
		}
		if hdr := askPeer(t, h, n, "/chat/completions", body); hdr.Status != 200 {
			t.Fatalf("%+v", hdr)
		}
		s, _ := last()["cache_salt"].(string)
		if len(s) != 32 {
			t.Fatalf("cache_salt %q", s)
		}
		return s
	}
	a, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	b, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	sa := ask(a, "")
	if ask(a, "") != sa {
		t.Error("one peer got two salts")
	}
	if ask(a, "victim-salt") != sa {
		t.Error("an unpaid peer chose its own salt")
	}
	if ask(b, "") == sa {
		t.Error("two peers share a salt")
	}
	p1, p2 := ask(poolKey, "buyer1"), ask(poolKey, "buyer2")
	if p1 == p2 || p1 == sa {
		t.Errorf("pool buyers not separated: %s %s (peer a %s)", p1, p2, sa)
	}
	if ask(poolKey, "buyer1") != p1 {
		t.Error("one buyer got two salts")
	}
}

// Off by default: no cache_salt reaches the upstream, also when a peer sends one.
func TestCacheSaltOff(t *testing.T) {
	t.Parallel()
	up, last := recordingUpstream(t)
	n := servedBy(t, up, Config{})
	h := rawPeer(t, n, nil, "")
	if hdr := askPeer(t, h, n, "/chat/completions", `{"model":"ds","cache_salt":"x","messages":[]}`); hdr.Status != 200 {
		t.Fatalf("%+v", hdr)
	}
	if _, ok := last()["cache_salt"]; ok {
		t.Errorf("cache_salt passed: %v", last())
	}
}
