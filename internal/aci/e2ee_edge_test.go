package aci

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// TestNewSession: a verified key must be an X25519 public key, and a v2 session
// carries the five headers of its version.
func TestNewSession(t *testing.T) {
	for _, key := range [][]byte{nil, {1, 2, 3}} {
		if _, err := NewSession(&Verified{Key: key}, "m", time.Now()); err == nil {
			t.Errorf("v2 key %x: accepted", key)
		}
		if _, err := NewSession(&Verified{KeyV21: key}, "m", time.Now()); err == nil {
			t.Errorf("v2.1 key %x: accepted", key)
		}
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Unix(1750000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	h := s.Headers()
	if s.Version() != "2" || len(h) != 5 || h["X-E2EE-Version"] != "2" || h["X-E2EE-Timestamp"] != "1750000000" ||
		h["X-Model-Pub-Key"] != hex.EncodeToString(key.PublicKey().Bytes()) || len(h["X-E2EE-Nonce"]) != 64 || len(h["X-Client-Pub-Key"]) != 64 {
		t.Fatalf("v2 session headers %v", h)
	}
	if !s.Finished() || s.ToolsInClear() || s.Readable() != nil {
		t.Fatalf("a new v2 session: finished %v tools %v readable %v", s.Finished(), s.ToolsInClear(), s.Readable())
	}
}

// TestValidHeaderValue: the shape each E2EE header value must have.
func TestValidHeaderValue(t *testing.T) {
	for name, tc := range map[string]struct {
		header, value string
		ok            bool
	}{
		"version 2":             {"X-E2EE-Version", "2", true},
		"version 2.1":           {"X-E2EE-Version", "2.1", true},
		"version 3":             {"X-E2EE-Version", "3", false},
		"empty version":         {"X-E2EE-Version", "", false},
		"client key":            {"X-Client-Pub-Key", strings.Repeat("Ab", 32), true},
		"client key with 0x":    {"X-Client-Pub-Key", "0x" + strings.Repeat("ab", 32), true},
		"client key empty":      {"X-Client-Pub-Key", "", false},
		"client key not hex":    {"X-Client-Pub-Key", "zz", false},
		"client key too long":   {"X-Client-Pub-Key", strings.Repeat("a", 201), false},
		"client key at limit":   {"X-Client-Pub-Key", strings.Repeat("a", 200), true},
		"model key":             {"X-Model-Pub-Key", strings.Repeat("CD", 32), true},
		"model key empty":       {"X-Model-Pub-Key", "0x", false},
		"nonce lowercase":       {"X-E2EE-Nonce", strings.Repeat("0f", 32), true},
		"nonce uppercase":       {"X-E2EE-Nonce", strings.Repeat("0F", 32), true},
		"short nonce":           {"X-E2EE-Nonce", strings.Repeat("0f", 31), false},
		"nonce not hex":         {"X-E2EE-Nonce", strings.Repeat("0f", 31) + "zz", false},
		"timestamp zero":        {"X-E2EE-Timestamp", "0", true},
		"timestamp 20 digits":   {"X-E2EE-Timestamp", strings.Repeat("9", 20), true},
		"timestamp 21 digits":   {"X-E2EE-Timestamp", strings.Repeat("9", 21), false},
		"timestamp signed":      {"X-E2EE-Timestamp", "-1", false},
		"timestamp not digits":  {"X-E2EE-Timestamp", "12a", false},
		"timestamp empty":       {"X-E2EE-Timestamp", "", false},
		"request key":           {HeaderRequestKey, strings.Repeat("ab", 124), true},
		"request key not hex":   {HeaderRequestKey, strings.Repeat("ab", 123) + "zz", false},
		"request key too short": {HeaderRequestKey, strings.Repeat("a", 247), false},
		"unknown header":        {"X-Other", "anything", false},
	} {
		if got := ValidHeaderValue(tc.header, tc.value); got != tc.ok {
			t.Errorf("%s (%s %q): %v, want %v", name, tc.header, tc.value, got, tc.ok)
		}
	}
}

// TestSealToOpenWith: the wire form round trips, a leading 0x is accepted, and
// what is not a ciphertext or does not open is an error.
func TestSealToOpenWith(t *testing.T) {
	if _, err := sealTo(lowOrderPoint(t), nil, infoV2, []byte("x"), nil, nil); err == nil {
		t.Fatal("sealing to a low-order point succeeded")
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := sealTo(key.PublicKey(), nil, infoV2, []byte("hello"), []byte("aad"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := openWith(key, nil, infoV2, ct, []byte("aad")); err != nil || string(got) != "hello" {
		t.Fatalf("round trip: %q %v", got, err)
	}
	if got, err := openWith(key, nil, infoV2, "0x"+ct, []byte("aad")); err != nil || string(got) != "hello" {
		t.Fatalf("0x-prefixed ciphertext: %q %v", got, err)
	}
	for _, bad := range []string{"", "zz", "00", "0x00"} {
		if _, err := openWith(key, nil, infoV2, bad, nil); err != errNotSealed {
			t.Errorf("ciphertext %q: %v, want errNotSealed", bad, err)
		}
	}
	if _, err := openWith(key, nil, infoV2, ct, []byte("other")); err == nil {
		t.Fatal("ciphertext opened under another AAD")
	}
	// A low-order ephemeral key cannot be used.
	if _, err := openWith(key, nil, infoV2, strings.Repeat("00", 60), nil); err == nil || err == errNotSealed {
		t.Fatalf("low-order ephemeral key: %v, want an ECDH error", err)
	}
}

// TestSealChatV2Checks: under v2 SealChat seals the message contents it finds,
// skips a message that is not an object, and refuses a body with nothing to
// seal or a content it cannot encode.
func TestSealChatV2Checks(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sv := service{key}
	newClient := func() *Session {
		s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// A model that differs from the session's is refused, and the body is
	// left as it was.
	s := newClient()
	body := map[string]any{"model": "other", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if err := s.SealChat(body); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Errorf("another model: %v", err)
	}
	if c := body["messages"].([]any)[0].(map[string]any)["content"]; c != "hi" {
		t.Errorf("refused request was changed: %v", c)
	}

	// A message that is not an object is skipped, not sealed.
	s = newClient()
	body = map[string]any{"model": "m", "messages": []any{"junk", map[string]any{"role": "user", "content": "hi"}}}
	if err := s.SealChat(body); err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	if msgs[0] != "junk" {
		t.Errorf("non-object message changed: %v", msgs[0])
	}
	if got := sv.open(t, s, "messages.1.content", msgs[1].(map[string]any)["content"].(string)); got != "hi" {
		t.Errorf("sealed content opened to %q", got)
	}

	// A content whose parts cannot be encoded as JSON is an error.
	s = newClient()
	bad := map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": []any{func() {}}}}}
	if err := s.SealChat(bad); err == nil {
		t.Error("unencodable content accepted")
	}

	// Nothing sealed is an error.
	for name, none := range map[string]map[string]any{
		"no messages":    {"model": "m"},
		"empty messages": {"model": "m", "messages": []any{}},
		"null content":   {"model": "m", "messages": []any{map[string]any{"role": "assistant", "content": nil}}},
	} {
		s = newClient()
		if err := s.SealChat(none); err == nil || !strings.Contains(err.Error(), "nothing to seal") {
			t.Errorf("%s: %v", name, err)
		}
	}

	// An error sealing one field is returned.
	lo := &Session{model: "m", peer: lowOrderPoint(t), nonce: vecNonce, ts: vecTS}
	if err := lo.SealChat(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}); err == nil {
		t.Fatal("sealing to a low-order point succeeded")
	}
}

// TestSealChatV21Errors: a request with a value JCS cannot write, or a content
// its parts cannot encode, or a field that cannot be sealed, is refused.
func TestSealChatV21Errors(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	newClient := func() *Session {
		s, err := NewSession(&Verified{KeyV21: key.PublicKey().Bytes()}, "m", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// A member JCS cannot write cannot be digested with the request key.
	s := newClient()
	body := map[string]any{"model": "m", "extra": func() {}, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if err := s.SealChat(body); err == nil || !strings.Contains(err.Error(), "cannot be sealed") {
		t.Errorf("uncanonicalizable request: %v", err)
	}
	// Parts that cannot be encoded are refused.
	s = newClient()
	body = map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": []any{func() {}}}}}
	if err := s.SealChat(body); err == nil {
		t.Error("unencodable parts accepted")
	}
	// An error sealing one field is returned.
	lo := &Session{model: "m", peer: lowOrderPoint(t), nonce: vecNonce, ts: vecTS}
	if err := lo.useSecret(fill(7, 32)); err != nil {
		t.Fatal(err)
	}
	if err := lo.SealChat(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}); err == nil {
		t.Fatal("sealing to a low-order point succeeded")
	}
}

// TestEntryIndex: the path index of an array entry is its "index" member when
// that is a non-negative safe integer by value, else its position.
func TestEntryIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		entry map[string]any
		pos   int
		want  string
	}{
		"float integer":    {map[string]any{"index": float64(1)}, 7, "1"},
		"float zero":       {map[string]any{"index": float64(0)}, 3, "0"},
		"float negative":   {map[string]any{"index": float64(-1)}, 3, "3"},
		"float fraction":   {map[string]any{"index": 1.5}, 3, "3"},
		"float past 2^53":  {map[string]any{"index": float64(maxSafe + 1)}, 3, "3"},
		"number integer":   {map[string]any{"index": json.Number("5")}, 0, "5"},
		"number float":     {map[string]any{"index": json.Number("1.0")}, 2, "1"},
		"number max safe":  {map[string]any{"index": json.Number("9007199254740991")}, 0, "9007199254740991"},
		"number over safe": {map[string]any{"index": json.Number("9007199254740992")}, 4, "4"},
		"number negative":  {map[string]any{"index": json.Number("-1")}, 4, "4"},
		"number too large": {map[string]any{"index": json.Number("1e400")}, 2, "2"},
		"number not a num": {map[string]any{"index": json.Number("abc")}, 2, "2"},
		"string index":     {map[string]any{"index": "5"}, 2, "2"},
		"nil index":        {map[string]any{"index": nil}, 2, "2"},
		"no index":         {map[string]any{}, 2, "2"},
	} {
		if got := entryIndex(tc.entry, tc.pos); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// TestRequestLocations: requestLocations skips a message that is not an object,
// refuses a request with no list of messages, and refuses tool_calls that are
// not a list.
func TestRequestLocations(t *testing.T) {
	locs, err := requestLocations(map[string]any{"messages": []any{"junk"}})
	if err != nil || len(locs) != 0 {
		t.Fatalf("non-object message: %v %v", locs, err)
	}
	if _, err := requestLocations(map[string]any{}); err == nil || !strings.Contains(err.Error(), "no list of messages") {
		t.Fatalf("no messages: %v", err)
	}
	calls := map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": map[string]any{}}}}
	if _, err := requestLocations(calls); err == nil || !strings.Contains(err.Error(), "tool_calls is not a list") {
		t.Fatalf("tool_calls as an object: %v", err)
	}
}

// TestAnswerLocations: an answer's sealed locations: a choice that is not an
// object adds none, and data, choices or tool_calls of the wrong shape are
// refused.
func TestAnswerLocations(t *testing.T) {
	locs, err := answerLocations(map[string]any{"choices": []any{"junk"}})
	if err != nil || len(locs) != 0 {
		t.Fatalf("non-object choice: %v %v", locs, err)
	}
	for name, doc := range map[string]map[string]any{
		"choices not list":    {"choices": map[string]any{"0": map[string]any{}}},
		"data not list":       {"data": map[string]any{}, "choices": []any{}},
		"tool_calls not list": {"choices": []any{map[string]any{"index": 0, "message": map[string]any{"tool_calls": map[string]any{}}}}},
	} {
		if _, err := answerLocations(doc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestUnsealedNonObjectMembers: Unsealed names a tool call or function that is
// not an object, like any other place a member would cross readable.
func TestUnsealedNonObjectMembers(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"tool call": {`{"messages":[{"role":"assistant","content":null,"tool_calls":["oops"]}]}`, "messages.0.tool_calls.0"},
		"function":  {`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"t","function":"shell"}]}]}`, "messages.0.tool_calls.0.function"},
		"message":   {`{"messages":["junk"]}`, "messages.0"},
	} {
		got := Unsealed(mustDecode(t, tc.body))
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: %v, want [%s]", name, got, tc.want)
		}
	}
	if got := Unsealed(mustDecode(t, `{"messages":[{"role":"user","content":"hi"}]}`)); len(got) != 0 {
		t.Errorf("a clean request: %v", got)
	}
}

// TestPresent: null, an empty string, an empty list and an empty object hold
// nothing; any other value does.
func TestPresent(t *testing.T) {
	for _, v := range []any{nil, "", []any{}, map[string]any{}} {
		if present(v) {
			t.Errorf("%#v: present", v)
		}
	}
	for _, v := range []any{"x", []any{1}, map[string]any{"a": 1}, false, 0, json.Number("0")} {
		if !present(v) {
			t.Errorf("%#v: not present", v)
		}
	}
}

// TestOpenChatV2Edges: v2 OpenChat refuses a member that differs from choices
// only in case, skips a choice that is not an object, reads the choice index
// from either a float or a number, and refuses content that is not a string.
func TestOpenChatV2Edges(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sv := service{key}
	newClient := func() *Session {
		s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	s := newClient()
	if err := s.OpenChat(map[string]any{"id": "r", "Choices": []any{}, "choices": []any{}}); err == nil || !strings.Contains(err.Error(), "beside") {
		t.Errorf("capital choices: %v", err)
	}
	if err := s.OpenChat(mustDecode(t, `{"id":"r","choices":["junk"]}`)); err != nil {
		t.Errorf("non-object choice: %v", err)
	}

	// The index is a float64 when the document was built in Go.
	s = newClient()
	ct := sv.seal(s, "r", "choices.2.message.content", "hello")
	doc := map[string]any{"id": "r", "choices": []any{
		map[string]any{"index": float64(2), "message": map[string]any{"content": ct}},
	}}
	if err := s.OpenChat(doc); err != nil {
		t.Fatal(err)
	}
	if got := doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "hello" {
		t.Fatalf("float index: content %#v", got)
	}

	// A json.Number that is not an integer falls back to the position.
	s = newClient()
	ct = sv.seal(s, "r", "choices.0.message.content", "hi")
	doc = mustDecode(t, `{"id":"r","choices":[{"index":1.5,"message":{"content":"`+ct+`"}}]}`)
	if err := s.OpenChat(doc); err != nil {
		t.Fatal(err)
	}
	if got := doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "hi" {
		t.Fatalf("fractional index: content %#v", got)
	}

	// A content field that is not a string is not sealed.
	s = newClient()
	if _, err := s.OpenBody([]byte(`{"id":"r","choices":[{"index":0,"message":{"content":42}}]}`)); err == nil || !strings.Contains(err.Error(), "not sealed") {
		t.Errorf("numeric content: %v", err)
	}
}

// TestOpenChatV21Checks: a v2.1 answer that cannot be canonicalized for its MAC
// check, and a sealed logprobs field that does not hold JSON, are refused.
func TestOpenChatV21Checks(t *testing.T) {
	p := exchange(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	doc := map[string]any{"id": "r", "bad": func() {}, macMember: strings.Repeat("ab", 32)}
	if err := p.client.OpenChat(doc); err == nil || !strings.Contains(err.Error(), "cannot be checked") {
		t.Errorf("uncanonicalizable answer: %v", err)
	}

	// The TEE seals logprobs as the JSON of their value; a sealed field that
	// is not JSON does not open to a value.
	ct := p.sv.SealField(p.tee, "r", "choices.0.logprobs", "not json")
	doc = mustDecode(t, `{"id":"r","choices":[{"index":0,"logprobs":"`+ct+`","message":{"content":null}}]}`)
	mac, err := p.tee.mac(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc[macMember] = mac
	if out, err := p.open(doc); err == nil || !strings.Contains(err.Error(), "does not hold JSON") {
		t.Errorf("logprobs that are not JSON: %v %s", err, out)
	}
}

// TestOpenBodyAndCompact: a body that is not JSON is refused, and compact
// writes one line with < > & as they are.
func TestOpenBodyAndCompact(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenBody([]byte("not json")); err == nil || !strings.Contains(err.Error(), "bad answer") {
		t.Errorf("bad answer: %v", err)
	}
	if _, err := compact(func() {}); err == nil {
		t.Error("compact of a func succeeded")
	}
	got, err := compact(map[string]any{"s": "a<b>&c"})
	if err != nil || string(got) != `{"s":"a<b>&c"}` {
		t.Errorf("compact: %s %v", got, err)
	}
	// canonical refuses NaN and infinity: they are not JSON numbers.
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got, err := canonical(v); err == nil {
			t.Errorf("canonical(%v) = %s", v, got)
		}
	}
}
