// Package ghpass is the GitHub pass: a short-lived signed statement from a
// pass issuer that one node id belongs to someone who signed in with a GitHub
// account old enough to be costly to fake.
//
// Node ids are free, so a free daily quota per node id is no bound at all. A
// server started with --verified-only serves only nodes that show a pass, and
// counts its quota per GitHub account (the pass's opaque Sub), so rotating
// node ids buys nothing. The issuer never hands the GitHub id or login to
// servers: Sub is a keyed hash only the issuer can link back.
package ghpass

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Pass binds a node id to one GitHub account until Exp.
type Pass struct {
	Node string `json:"node"` // libp2p peer id the pass is for; a server checks it against the stream's remote
	Sub  string `json:"sub"`  // opaque per-account id: SubLen hex chars
	Exp  int64  `json:"exp"`  // unix seconds
	Sig  string `json:"sig"`  // base64 ed25519 over Message(), by an issuer key
}

// SubLen is the length of Sub in hex characters (16 bytes).
const SubLen = 32

// MaxTTL is the longest validity a server accepts, so a ban at the issuer
// takes effect within it whatever the issuer signs.
const MaxTTL = 48 * time.Hour

// maxNode bounds the node id a stranger can make us carry.
const maxNode = 128

// Message is the signed byte string. Changing it invalidates every pass.
func (p Pass) Message() []byte {
	return fmt.Appendf(nil, "bitllm github pass v1\n%s\n%s\n%d\n", p.Node, p.Sub, p.Exp)
}

// Sign returns p signed with key.
func Sign(key ed25519.PrivateKey, p Pass) Pass {
	p.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, p.Message()))
	return p
}

// Errors a server reports; ErrExpired tells a client to renew.
var (
	ErrShape   = errors.New("malformed pass")
	ErrNode    = errors.New("pass is for another node")
	ErrExpired = errors.New("pass expired")
	ErrSig     = errors.New("pass not signed by a known issuer")
)

// Verify checks that p is a pass for node, valid at now, signed by one of keys.
func (p *Pass) Verify(node string, now time.Time, keys []ed25519.PublicKey) error {
	if p == nil || len(p.Node) > maxNode || len(p.Sub) != SubLen || len(p.Sig) > 128 {
		return ErrShape
	}
	if _, err := hex.DecodeString(p.Sub); err != nil {
		return ErrShape
	}
	if p.Node != node {
		return ErrNode
	}
	t := now.Unix()
	if p.Exp <= t {
		return ErrExpired
	}
	if p.Exp > t+int64(MaxTTL/time.Second) {
		return ErrShape
	}
	sig, err := base64.StdEncoding.DecodeString(p.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrShape
	}
	msg := p.Message()
	for _, k := range keys {
		if ed25519.Verify(k, msg, sig) {
			return nil
		}
	}
	return ErrSig
}

// DefaultIssuer is where `bitllm verify` and renewal go unless told otherwise.
const DefaultIssuer = "https://pass.bitllm.org"

// IssuerKeys are the issuer public keys every release trusts. A server can add
// one with --pass-issuer-key. Empty until the first issuer is deployed.
var IssuerKeys = []ed25519.PublicKey{}

// ParseKey reads a base64 ed25519 public key.
func ParseKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("want a base64 ed25519 public key (32 bytes)")
	}
	return ed25519.PublicKey(b), nil
}
