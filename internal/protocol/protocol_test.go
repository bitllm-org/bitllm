package protocol

import (
	"strings"
	"testing"

	"github.com/bitllm-org/bitllm/internal/models"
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
