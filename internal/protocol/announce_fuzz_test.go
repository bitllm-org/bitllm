package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bitllm-org/bitllm/internal/models"
)

// fzProtoValidNodeName is our own reading of the documented --name rule, kept
// separate from ValidNodeName so a bug in the product check cannot hide here.
func fzProtoValidNodeName(s string) bool {
	if len(s) < 2 || len(s) > MaxNodeName {
		return false
	}
	alnum := func(c byte) bool {
		return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
	}
	if !alnum(s[0]) || !alnum(s[len(s)-1]) {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		if c := s[i]; !alnum(c) && strings.IndexByte(" ._-", c) < 0 {
			return false
		}
	}
	return true
}

func fzProtoJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// fzProtoSeeds builds the realistic valid announces from protocol_test.go and
// one hostile announce for each bound that breaks only that bound.
func fzProtoSeeds() [][]byte {
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var seeds [][]byte
	add := func(a Announce) { seeds = append(seeds, fzProtoJSON(a)) }

	// Valid announces, including every optional field.
	add(Announce{Models: []string{"org/m:1"}, Free: 1, Max: 2, Q: 3})
	add(Announce{Version: "v0.8.21", Models: []string{"m", "n"}, Free: 1, Max: 1,
		Audit: []string{"m"}, Weights: map[string]string{"m": hash}, Loc: "u123", Q: 5,
		Sealed: []string{"n"}, Context: map[string]int{"m": 8192, "n": MaxContext},
		Name: "Ana GPU 2", Terms: &Terms{Allow: true, Open: true, Daily: 1000, New: 50, Probation: 3600, Spare: true}})
	add(Announce{Models: []string{"m"}, Max: 1, Name: "<b>bold</b>"})
	add(Announce{Relay: true, Models: []string{}, Max: 1})
	add(Announce{Relay: true, Max: 1})
	add(Announce{Models: []string{"m", "m"}, Max: 1})
	add(Announce{Models: []string{"m"}, Max: 1, Terms: &Terms{Daily: -5, New: -1, Probation: -9}})

	// Every upper bound reached exactly.
	full16 := make([]string, MaxAnnounceModels)
	for i := range full16 {
		full16[i] = fmt.Sprintf("m%d", i)
	}
	add(Announce{Models: full16, Free: MaxAnnounceSlots, Max: MaxAnnounceSlots, Q: MaxQueueDepth * 64,
		Version: strings.Repeat("v", 64), Loc: strings.Repeat("u", MaxLocJSON), Name: strings.Repeat("n", MaxNodeName)})
	add(Announce{Models: []string{strings.Repeat("x", MaxModelName)}, Max: 1})
	add(Announce{Models: []string{"m"}, Max: 1, Name: strings.Repeat("x", MaxNameJSON)})
	add(Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"m": 1}})
	add(Announce{Models: []string{"m"}, Max: 1, Audit: []string{"m"},
		Weights: map[string]string{"m": hash}, Sealed: []string{"m"}})

	// One bound broken, everything else fine.
	many17 := make([]string, MaxAnnounceModels+1)
	for i := range many17 {
		many17[i] = "m"
	}
	add(Announce{Models: many17, Max: 1})
	add(Announce{Max: 1})
	add(Announce{Models: []string{"m"}, Free: 3, Max: 2})
	add(Announce{Models: []string{"m"}, Free: -1, Max: 2})
	add(Announce{Models: []string{"m"}, Max: 0})
	add(Announce{Models: []string{"m"}, Free: 1, Max: MaxAnnounceSlots + 1})
	add(Announce{Models: []string{"m"}, Max: 1, Q: -1})
	add(Announce{Models: []string{"m"}, Max: 1, Q: MaxQueueDepth*64 + 1})
	add(Announce{Models: []string{"m"}, Max: 1, Version: strings.Repeat("v", 65)})
	add(Announce{Models: []string{"m"}, Max: 1, Loc: strings.Repeat("u", MaxLocJSON+1)})
	add(Announce{Models: []string{"m"}, Max: 1, Name: strings.Repeat("x", MaxNameJSON+1)})
	add(Announce{Models: []string{""}, Max: 1})
	add(Announce{Models: []string{"-m"}, Max: 1})
	add(Announce{Models: []string{"a b"}, Max: 1})
	add(Announce{Models: []string{strings.Repeat("x", MaxModelName+1)}, Max: 1})
	add(Announce{Models: []string{"tee/x"}, Max: 1})
	add(Announce{Models: []string{"TEE/x"}, Max: 1})
	add(Announce{Models: []string{"TeE/x"}, Max: 1})
	add(Announce{Models: []string{"m"}, Max: 1, Audit: []string{"a b"}})
	add(Announce{Models: []string{"m"}, Max: 1, Audit: []string{"other"}})
	add(Announce{Models: []string{"m"}, Max: 1, Audit: []string{"m", "m"}})
	add(Announce{Models: []string{"m"}, Max: 1, Sealed: []string{"other"}})
	add(Announce{Models: []string{"m"}, Max: 1, Sealed: []string{"m", "m"}})
	add(Announce{Models: []string{"m"}, Max: 1, Sealed: []string{"a b"}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"other": hash}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": hash, "n": hash}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": "abc"}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": strings.ToUpper(hash)}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": strings.Repeat("g", 64)}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": hash + "a"}})
	add(Announce{Models: []string{"m"}, Max: 1, Weights: map[string]string{"m": ""}})
	add(Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"n": 4096}})
	add(Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"m": 0}})
	add(Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"m": -1}})
	add(Announce{Models: []string{"m"}, Max: 1, Context: map[string]int{"m": MaxContext + 1}})

	// Raw JSON shapes a peer could send: unknown fields, a repeated key, and a
	// number too large for an int.
	seeds = append(seeds,
		[]byte(`{"models":["m"],"max":1,"unknown":{"x":1}}`),
		[]byte(`{"models":["m"],"max":1,"models":["n"]}`),
		[]byte(`{"models":["m"],"max":1e300}`),
	)
	return seeds
}

// fzProtoCheckAccepted checks every documented bound of an announce that
// ValidAnnounce accepted, without trusting ValidAnnounce for any of them. A
// peer gossips these bytes, so a bound that slips through grows every node's
// gossip state.
func fzProtoCheckAccepted(t *testing.T, a *Announce) {
	t.Helper()
	if len(a.Models) == 0 && !a.Relay {
		t.Fatalf("accepted %d models from a node that is not a relay", len(a.Models))
	}
	if len(a.Models) > MaxAnnounceModels {
		t.Fatalf("accepted %d models, max %d", len(a.Models), MaxAnnounceModels)
	}
	if a.Free < 0 || a.Free > a.Max || a.Max < 1 || a.Max > MaxAnnounceSlots {
		t.Fatalf("accepted free=%d max=%d", a.Free, a.Max)
	}
	if a.Q < 0 || a.Q > MaxQueueDepth*64 {
		t.Fatalf("accepted q=%d", a.Q)
	}
	if len(a.Version) > 64 || len(a.Loc) > MaxLocJSON || len(a.Name) > MaxNameJSON {
		t.Fatalf("accepted version=%d bytes, loc=%d bytes, name=%d bytes", len(a.Version), len(a.Loc), len(a.Name))
	}
	served := make(map[string]bool, len(a.Models))
	for _, m := range a.Models {
		if !ValidModelName(m) {
			t.Fatalf("accepted model name %q", m)
		}
		if len(m) >= len(SealedPrefix) && strings.EqualFold(m[:len(SealedPrefix)], SealedPrefix) {
			t.Fatalf("accepted model name %q under the sealed prefix", m)
		}
		served[m] = true
	}
	if len(a.Audit) > len(a.Models) || len(a.Sealed) > len(a.Models) || len(a.Weights) > len(a.Models) {
		t.Fatalf("accepted audit=%d sealed=%d weights=%d for %d models",
			len(a.Audit), len(a.Sealed), len(a.Weights), len(a.Models))
	}
	for _, m := range a.Audit {
		if !served[m] {
			t.Fatalf("accepted audit entry %q for an unannounced model", m)
		}
	}
	for _, m := range a.Sealed {
		if !served[m] {
			t.Fatalf("accepted sealed entry %q for an unannounced model", m)
		}
	}
	for m, h := range a.Weights {
		if !served[m] {
			t.Fatalf("accepted weights for unannounced model %q", m)
		}
		if !models.ValidHash(h) {
			t.Fatalf("accepted weight hash %q for %q", h, m)
		}
	}
	for m, c := range a.Context {
		if !served[m] {
			t.Fatalf("accepted context for unannounced model %q", m)
		}
		if c < 1 || c > MaxContext {
			t.Fatalf("accepted context %d for %q", c, m)
		}
	}
	// The accepted bytes survive a marshal/unmarshal round trip unchanged.
	b1, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal accepted announce: %v", err)
	}
	var back Announce
	if err := json.Unmarshal(b1, &back); err != nil {
		t.Fatalf("unmarshal accepted announce: %v", err)
	}
	if !ValidAnnounce(&back) {
		t.Fatalf("announce became invalid after a JSON round trip: %s", b1)
	}
	b2, err := json.Marshal(&back)
	if err != nil {
		t.Fatalf("marshal round-tripped announce: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("round trip changed the bytes:\n first %s\nsecond %s", b1, b2)
	}
}

// FuzzValidAnnounce checks what a stranger's announce may claim once
// ValidAnnounce accepts it. Anyone can gossip any JSON, so an accepted announce
// must stay inside every documented bound and survive a JSON round trip.
func FuzzValidAnnounce(f *testing.F) {
	for _, s := range fzProtoSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var a Announce
		if json.Unmarshal(data, &a) != nil {
			return
		}
		ok := ValidAnnounce(&a)

		// NodeName either returns a name that passes our own check, or "" for
		// a name ValidNodeName would not accept.
		got := a.NodeName()
		if got != "" {
			if !fzProtoValidNodeName(got) {
				t.Fatalf("NodeName() returned %q, which is not a valid node name", got)
			}
			if got != a.Name {
				t.Fatalf("NodeName() = %q, announce name is %q", got, a.Name)
			}
		} else if fzProtoValidNodeName(a.Name) {
			t.Fatalf("NodeName() dropped the valid name %q", a.Name)
		}

		// FreeTerms drops nonsense numbers and hands back a copy.
		terms, hasTerms := a.FreeTerms()
		if hasTerms != (a.Terms != nil) {
			t.Fatalf("FreeTerms ok=%v with terms=%v", hasTerms, a.Terms != nil)
		}
		if hasTerms {
			if terms.Daily < 0 || terms.New < 0 || terms.Probation < 0 {
				t.Fatalf("FreeTerms returned negative numbers: %+v", terms)
			}
			if terms.Allow != a.Terms.Allow || terms.Open != a.Terms.Open || terms.Spare != a.Terms.Spare {
				t.Fatalf("FreeTerms changed a flag: %+v from %+v", terms, *a.Terms)
			}
			if terms.Daily != max(a.Terms.Daily, 0) || terms.New != max(a.Terms.New, 0) ||
				terms.Probation != max(a.Terms.Probation, 0) {
				t.Fatalf("FreeTerms did not drop nonsense numbers: %+v from %+v", terms, *a.Terms)
			}
			before := *a.Terms
			terms.Daily, terms.New, terms.Probation = 1, 2, 3
			if *a.Terms != before {
				t.Fatalf("FreeTerms returned the announce's own terms")
			}
		}

		if ok {
			fzProtoCheckAccepted(t, &a)
		}
	})
}
