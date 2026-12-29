package main

import (
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/node"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/tyler-smith/go-bip39"
)

// bitllm accept with no node running says the node is linked and that the
// claim is announced when the node starts. The claim must reach claims.json
// before accept returns: the command exits right after, like account link.
func TestAcceptWritesTheClaimAtOnce(t *testing.T) {
	entropy, _ := bip39.NewEntropy(128)
	want := accountFromEntropy(entropy)
	// A gateway address nobody listens on, so the link stays in claims.json.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	data := t.TempDir()
	acceptCmd([]string{inviteCodePrefix + hex.EncodeToString(entropy), "--data", data, "--gateway", addr, "--wait", "0s"}, t.TempDir())
	b, err := os.ReadFile(filepath.Join(data, "claims.json"))
	if err != nil {
		t.Fatalf("claims.json was not written before accept returned: %v", err)
	}
	var got map[string]account.Claim
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	key, err := node.LoadKey(filepath.Join(data, "identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	self, _ := peer.IDFromPrivateKey(key)
	c, ok := got[self.String()]
	if !ok || c.Owner != want || !c.Valid() {
		t.Fatalf("claims.json = %s, want a valid claim for %s to %s", b, self, want)
	}
}
