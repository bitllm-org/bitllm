package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/ghpass"
	"github.com/libp2p/go-libp2p/core/peer"
)

func passKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// A --verified-only server refuses a peer with no pass, serves one with a
// pass like a member, and counts the quota per GitHub account, so a second
// node id of the same account shares the first one's quota.
func TestVerifiedOnlyAdmit(t *testing.T) {
	t.Parallel()
	pub, priv := passKey(t)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	n := testNode(t, t.Context(), Config{Concurrency: 4, FreeDaily: 1000, VerifiedOnly: true, PassKeys: []ed25519.PublicKey{pub}})
	a, b := peer.ID("12D3KooWNodeA"), peer.ID("12D3KooWNodeB")
	sub := strings.Repeat("1f", ghpass.SubLen/2)
	pa := ghpass.Sign(priv, ghpass.Pass{Node: a.String(), Sub: sub, Exp: time.Now().Add(time.Hour).Unix()})

	if st, msg, _ := n.admitWithPass(a, "", "", "m", now, 0, 100); st != 403 || msg != msgUnverified {
		t.Fatalf("no pass: %d %q", st, msg)
	}
	// A pass for node A does not work for node B.
	if got := n.passSub(b, &pa); got != "" {
		t.Fatalf("A's pass checked out for B as %q", got)
	}
	if got := n.passSub(a, &pa); got != sub {
		t.Fatalf("A's own pass: %q", got)
	}
	st, _, adm := n.admitWithPass(a, "", sub, "m", now, 0, 600)
	if st != 0 || adm.t.key != "gh:"+sub {
		t.Fatalf("verified peer: %d key %q", st, adm.t.key)
	}
	n.done(adm.t, 1000, now)
	// Same account, new node id: the account's quota is spent, not a fresh 1000.
	if st, _, _ := n.admitWithPass(b, "", sub, "m", now, 0, 100); st != 429 {
		t.Fatalf("second node of the same account got past the shared quota: %d", st)
	}
	// Another account still has its own.
	other := strings.Repeat("3d", ghpass.SubLen/2)
	if st, _, adm := n.admitWithPass(b, "", other, "m", now, 0, 100); st != 0 {
		t.Fatalf("another account: %d", st)
	} else {
		n.done(adm.t, 100, now)
	}
	if n.refused.unverified.Load() != 1 {
		t.Fatalf("unverified refusals = %d", n.refused.unverified.Load())
	}

	// Without the flag a pass changes nothing and is not even read.
	plain := testNode(t, t.Context(), Config{Concurrency: 4, FreeDaily: 1000, PassKeys: []ed25519.PublicKey{pub}})
	if got := plain.passSub(a, &pa); got != "" {
		t.Fatalf("plain server read a pass: %q", got)
	}
}

// End to end: the client learns from the announce that the server wants a
// pass, sends it, and is served; a node with no pass is refused; a node that
// is not verified-only never receives the pass.
func TestVerifiedOnlyNetwork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub, priv := passKey(t)
	up := mockUpstream(t, "local-ds")
	defer up.Close()

	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", VerifiedOnly: true,
		PassKeys: []ed25519.PublicKey{pub}, Models: map[string]string{"deepseek-v4.1-flash": "local-ds"}})
	verified := testNode(t, ctx, Config{Bootstrap: bs})
	anon := testNode(t, ctx, Config{Bootstrap: bs})

	sub := strings.Repeat("2e", ghpass.SubLen/2)
	saved := &ghpass.Saved{Issuer: "http://127.0.0.1:1", Renew: "r",
		Pass: ghpass.Sign(priv, ghpass.Pass{Node: verified.host.ID().String(), Sub: sub, Exp: time.Now().Add(24 * time.Hour).Unix()})}
	if err := saved.Save(filepath.Join(verified.cfg.DataDir, ghpass.FileName)); err != nil {
		t.Fatal(err)
	}
	verified.passTick(ctx, time.Now())
	if verified.pass.Load() == nil {
		t.Fatal("client did not load its pass")
	}

	for _, c := range []*Node{verified, anon} {
		deadline := time.Now().Add(20 * time.Second)
		for len(c.candidates("deepseek-v4.1-flash")) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("client never discovered the server's model")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if verified.passFor(boot.host.ID()) != nil {
		t.Fatal("pass would go to a server that did not ask for it")
	}

	w := post(verified, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello world") {
		t.Fatalf("verified client: %d %s", w.Code, w.Body)
	}
	if used := server.quota.Used("gh:"+sub, time.Now()); used == 0 {
		t.Fatal("job was not charged to the GitHub account")
	}

	w = post(anon, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code == 200 || !strings.Contains(w.Body.String(), "bitllm verify") {
		t.Fatalf("anonymous client: %d %s", w.Code, w.Body)
	}
}
