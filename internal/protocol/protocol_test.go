package protocol

import (
	"strings"
	"testing"

	"github.com/bitllm-org/bitllm/internal/models"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

func TestValidModelName(t *testing.T) {
	for _, s := range []string{
		"Qwen/Qwen3.8-Flash-Next", "my-lab/new-model", "llama3:8b", "phi@v2", "a+b=c", "m",
		strings.Repeat("x", MaxModelName),
	} {
		if !ValidModelName(s) {
			t.Fatalf("rejected %q", s)
		}
	}
	for name := range models.Manifest {
		if !ValidModelName(name) {
			t.Fatalf("rejected the canonical name %q", name)
		}
	}
	for _, s := range []string{
		"", "-m", "a b", "a;b", "a'b", "a\"b", "a`b", "$m", "$(m)", "a\nb", "a\tb", "a|b", "a&b", "a>b", "a\\b", "a%b", "模型",
		strings.Repeat("x", MaxModelName+1),
	} {
		if ValidModelName(s) {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestValidAnnounceChecksEveryName(t *testing.T) {
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ok := Announce{Models: []string{"org/m:1"}, Audit: []string{"org/m:1"}, Weights: map[string]string{"org/m:1": hash}, Max: 1}
	if !ValidAnnounce(&ok) {
		t.Fatal("rejected a normal announce")
	}
	for name, a := range map[string]Announce{
		"model":   {Models: []string{"m", "a b"}, Max: 1},
		"audit":   {Models: []string{"m"}, Audit: []string{"a b"}, Max: 1},
		"weights": {Models: []string{"m"}, Weights: map[string]string{"a b": hash}, Max: 1},
	} {
		if ValidAnnounce(&a) {
			t.Fatalf("accepted a bad name in %s", name)
		}
	}
}

func TestValidAnnounce(t *testing.T) {
	ok := Announce{Models: []string{"m"}, Free: 1, Max: 2, Q: 3}
	if !ValidAnnounce(&ok) {
		t.Fatal("rejected a normal announce")
	}
	many := make([]string, MaxAnnounceModels+1)
	for i := range many {
		many[i] = "m"
	}
	for name, a := range map[string]Announce{
		"no models":  {Max: 1},
		"too many":   {Models: many, Max: 1},
		"long name":  {Models: []string{strings.Repeat("x", MaxModelName+1)}, Max: 1},
		"empty name": {Models: []string{""}, Max: 1},
		"free > max": {Models: []string{"m"}, Free: 3, Max: 2},
		"negative":   {Models: []string{"m"}, Free: -1, Max: 2},
		"huge max":   {Models: []string{"m"}, Max: MaxAnnounceSlots + 1},
		"zero slots": {Models: []string{"m"}},
		"negative q": {Models: []string{"m"}, Max: 1, Q: -1},
		"huge q":     {Models: []string{"m"}, Max: 1, Q: MaxQueueDepth*64 + 1},
		// Sealed names must be announced models, and the tee/ prefix is each
		// node's own: a name announced under it would pass for a sealed model.
		"sealed, not served": {Models: []string{"m"}, Max: 1, Sealed: []string{"other"}},
		"more sealed":        {Models: []string{"m"}, Max: 1, Sealed: []string{"m", "m"}},
		"reserved prefix":    {Models: []string{SealedPrefix + "m"}, Max: 1},
		"reserved, capitals": {Models: []string{"TEE/m"}, Max: 1},
	} {
		if ValidAnnounce(&a) {
			t.Fatalf("accepted %s", name)
		}
	}
	sealed := Announce{Models: []string{"m", "n"}, Max: 1, Sealed: []string{"n"}}
	if !ValidAnnounce(&sealed) {
		t.Fatal("rejected an announce with a sealed model")
	}
}

func TestRelayMayAnnounceNoModels(t *testing.T) {
	if a := (Announce{Relay: true, Models: []string{}, Max: 1}); !ValidAnnounce(&a) {
		t.Fatal("rejected a relay-only announce")
	}
	if a := (Announce{Relay: true, Models: []string{}}); ValidAnnounce(&a) {
		t.Fatal("accepted a relay-only announce with no slots")
	}
	if a := (Announce{Models: []string{}, Max: 1}); ValidAnnounce(&a) {
		t.Fatal("accepted an empty announce from a node that is not a relay")
	}
}

func TestAnnounceLocLimit(t *testing.T) {
	a := Announce{Models: []string{"m"}, Free: 1, Max: 1, Loc: strings.Repeat("u", MaxLocJSON)}
	if !ValidAnnounce(&a) {
		t.Fatal("a loc of MaxLocJSON bytes must pass")
	}
	a.Loc += "u"
	if ValidAnnounce(&a) {
		t.Fatal("a longer loc must be refused")
	}
}

func TestNodeName(t *testing.T) {
	for s, want := range map[string]bool{
		"lyber": true, "Ana GPU 2": true, "a.b_c-d": true, strings.Repeat("x", MaxNodeName): true,
		"": false, "x": false, " ab": false, "ab ": false, "-ab": false, "a<b>c": false, "a\nb": false,
		"nаme": false /* a Cyrillic a */, strings.Repeat("x", MaxNodeName+1): false,
	} {
		if got := ValidNodeName(s); got != want {
			t.Errorf("ValidNodeName(%q) = %v", s, got)
		}
	}
	// A name this version cannot show does not cost the node its announce,
	// unless it is too long to keep.
	a := Announce{Models: []string{"m"}, Free: 1, Max: 1, Name: "<b>bold</b>"}
	if !ValidAnnounce(&a) || a.NodeName() != "" {
		t.Fatal("a name we do not accept must be left out, and the announce kept")
	}
	if a.Name = strings.Repeat("x", MaxNameJSON+1); ValidAnnounce(&a) {
		t.Fatal("a name past MaxNameJSON must be refused")
	}
}

func TestFreeTermsDropsNonsense(t *testing.T) {
	if _, ok := (Announce{}).FreeTerms(); ok {
		t.Fatal("terms from an announce that states none")
	}
	got, ok := Announce{Terms: &Terms{Open: true, Daily: -5, New: -1, Probation: -9}}.FreeTerms()
	if !ok || got != (Terms{Open: true}) {
		t.Fatalf("got %+v %v", got, ok)
	}
}

func TestFreeTermsKeepsSensibleNumbers(t *testing.T) {
	want := Terms{Allow: true, Open: true, Daily: 1000, New: 50, Probation: 3600, Spare: true}
	a := Announce{Terms: &want}
	got, ok := a.FreeTerms()
	if !ok || got != want {
		t.Fatalf("got %+v %v, want %+v", got, ok, want)
	}
	// The caller gets a copy: changing it must not rewrite the announce.
	got.Daily = 1
	if a.Terms.Daily != 1000 {
		t.Fatal("FreeTerms returned the announce's own terms")
	}
	zero, ok := Announce{Terms: &Terms{Daily: 0, New: 0, Probation: 0}}.FreeTerms()
	if !ok || zero != (Terms{}) {
		t.Fatalf("zero limits are valid (no limit), got %+v %v", zero, ok)
	}
}

func TestAnnounceVersionLimit(t *testing.T) {
	a := Announce{Models: []string{"m"}, Max: 1, Version: strings.Repeat("v", 64)}
	if !ValidAnnounce(&a) {
		t.Fatal("a version of 64 bytes must pass")
	}
	a.Version += "v"
	if ValidAnnounce(&a) {
		t.Fatal("a version longer than 64 bytes must be refused")
	}
}

func TestAnnounceAuditAndWeightsBounds(t *testing.T) {
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// The longest lists a single model may carry are accepted.
	full := Announce{Models: []string{"m"}, Max: 1, Audit: []string{"m"}, Weights: map[string]string{"m": hash}, Sealed: []string{"m"}}
	if !ValidAnnounce(&full) {
		t.Fatal("rejected an announce with every optional field set")
	}
	full.Audit = []string{"m", "m"}
	if ValidAnnounce(&full) {
		t.Fatal("accepted more audit entries than models")
	}
	full = Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": hash, "n": hash}}
	if ValidAnnounce(&full) {
		t.Fatal("accepted more weights than models")
	}
	// Within the length bound, every weight key must still be a served model.
	unserved := Announce{Models: []string{"m", "n"}, Max: 1, Weights: map[string]string{"m": hash, "x": hash}}
	if ValidAnnounce(&unserved) {
		t.Fatal("accepted weights for an unserved model")
	}
	for name, h := range map[string]string{
		"short":     "abc",
		"uppercase": strings.ToUpper(hash),
		"non-hex":   strings.Repeat("g", 64),
		"too long":  hash + "a",
		"empty":     "",
	} {
		a := Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": h}}
		if ValidAnnounce(&a) {
			t.Fatalf("accepted a %s weight hash %q", name, h)
		}
	}
}

func TestAnnounceContextBounds(t *testing.T) {
	for _, c := range []int{1, 8192, MaxContext} {
		a := Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"m": c}}
		if !ValidAnnounce(&a) {
			t.Fatalf("rejected a context of %d tokens", c)
		}
	}
	for name, ctx := range map[string]map[string]int{
		"unknown model": {"n": 4096},
		"zero":          {"m": 0},
		"negative":      {"m": -1},
		"too long":      {"m": MaxContext + 1},
	} {
		a := Announce{Models: []string{"m"}, Max: 1, Context: ctx}
		if ValidAnnounce(&a) {
			t.Fatalf("accepted %s in context: %v", name, ctx)
		}
	}
}

func TestAnnounceNodeNameIsKept(t *testing.T) {
	named := Announce{Name: "lyber"}
	if got := named.NodeName(); got != "lyber" {
		t.Fatalf("NodeName() = %q, want %q", got, "lyber")
	}
	unnamed := Announce{Name: ""}
	if got := unnamed.NodeName(); got != "" {
		t.Fatalf("NodeName() with no name = %q", got)
	}
	a := Announce{Models: []string{"m"}, Max: 1, Name: "Ana GPU 2"}
	if !ValidAnnounce(&a) || a.NodeName() != "Ana GPU 2" {
		t.Fatalf("a valid name must be kept, got %q", a.NodeName())
	}
}

func newSigKey(t *testing.T) (crypto.PrivKey, string) {
	t.Helper()
	k, _, err := crypto.GenerateEd25519Key(nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, id.String()
}

func TestVerifySig(t *testing.T) {
	key, id := newSigKey(t)
	_, otherID := newSigKey(t)
	msg := []byte("bitllm receipt")
	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifySig(id, msg, sig) {
		t.Fatal("rejected a signature by the named peer")
	}
	if VerifySig(id, []byte("another message"), sig) {
		t.Fatal("accepted a signature over another message")
	}
	if VerifySig(otherID, msg, sig) {
		t.Fatal("accepted a signature by another peer")
	}
	if VerifySig(id, msg, sig[:len(sig)-1]) {
		t.Fatal("accepted a truncated signature")
	}
	if VerifySig(id, msg, nil) {
		t.Fatal("accepted an empty signature")
	}
	for _, bad := range []string{"", "not-a-peer-id", "Qm"} {
		if VerifySig(bad, msg, sig) {
			t.Fatalf("accepted a signature for malformed peer id %q", bad)
		}
	}
	// A peer id that does not carry its public key (an RSA key is too large
	// to inline) cannot be verified from the id alone.
	rk, rpub, err := crypto.GenerateKeyPair(crypto.RSA, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rid, err := peer.IDFromPublicKey(rpub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rid.ExtractPublicKey(); err == nil {
		t.Fatal("test setup: an RSA peer id should not carry its public key")
	}
	rsig, err := rk.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if VerifySig(rid.String(), msg, rsig) {
		t.Fatal("verified a signature against a peer id with no public key")
	}
}
