package aci

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// lowOrderPoint is an X25519 public key whose shared secret is all zeros, which
// crypto/ecdh refuses.
func lowOrderPoint(t *testing.T) *ecdh.PublicKey {
	t.Helper()
	k, err := ecdh.X25519().NewPublicKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// v2RequestHeaders is a complete, valid set of E2EE v2 request headers for key.
func v2RequestHeaders(t *testing.T, key *ecdh.PrivateKey) map[string]string {
	t.Helper()
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"X-E2EE-Version":   "2",
		"X-Client-Pub-Key": hex.EncodeToString(client.PublicKey().Bytes()),
		"X-Model-Pub-Key":  hex.EncodeToString(key.PublicKey().Bytes()),
		"X-E2EE-Nonce":     strings.Repeat("ab", 32),
		"X-E2EE-Timestamp": "1750000000",
	}
}

func TestServiceErrorText(t *testing.T) {
	for _, code := range []ServiceError{"e2ee_header_missing", "e2ee_invalid_version", "e2ee_decryption_failed", "e2ee_body_mismatch"} {
		if got := code.Error(); got != string(code) {
			t.Errorf("%q: Error() = %q", code, got)
		}
	}
}

// TestServiceOpenHeaderChecks: Service.Open refuses a bad header before it
// looks at the body, naming the spec's error code for each check.
func TestServiceOpenHeaderChecks(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sv := Service{Key: key}
	base := v2RequestHeaders(t, key)
	with := func(k, v string) map[string]string {
		h := map[string]string{}
		for name, val := range base {
			h[name] = val
		}
		if v == "" {
			delete(h, k)
		} else {
			h[k] = v
		}
		return h
	}
	for _, name := range HeaderNames {
		if _, _, err := sv.Open(with(name, ""), []byte(`{"model":"m","messages":[]}`)); err != ServiceError("e2ee_header_missing") {
			t.Errorf("without %s: %v, want e2ee_header_missing", name, err)
		}
	}
	for name, tc := range map[string]struct {
		header, value string
		want          ServiceError
	}{
		"unknown version":       {"X-E2EE-Version", "3", "e2ee_invalid_version"},
		"version 2.10":          {"X-E2EE-Version", "2.10", "e2ee_invalid_version"},
		"nonce not hex":         {"X-E2EE-Nonce", "zz", "e2ee_invalid_nonce"},
		"short nonce":           {"X-E2EE-Nonce", strings.Repeat("ab", 31), "e2ee_invalid_nonce"},
		"timestamp not a digit": {"X-E2EE-Timestamp", "12a", "e2ee_invalid_timestamp"},
		"other model key":       {"X-Model-Pub-Key", strings.Repeat("00", 32), "e2ee_model_key_mismatch"},
		"client key not hex":    {"X-Client-Pub-Key", "zz", "e2ee_invalid_public_key"},
		"short client key":      {"X-Client-Pub-Key", strings.Repeat("ab", 16), "e2ee_invalid_public_key"},
	} {
		if _, _, err := sv.Open(with(tc.header, tc.value), []byte(`{"model":"m","messages":[]}`)); err != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	// The body is read only after the headers: a bad body is a decryption error.
	if _, _, err := sv.Open(base, []byte("not json")); err != ServiceError("e2ee_decryption_failed") {
		t.Errorf("bad body: %v, want e2ee_decryption_failed", err)
	}
	for _, raw := range []string{`{}`, `{"model":7,"messages":[]}`} {
		if _, _, err := sv.Open(base, []byte(raw)); err != ServiceError("e2ee_invalid_payload_model") {
			t.Errorf("body %s: %v, want e2ee_invalid_payload_model", raw, err)
		}
	}
}

// TestServiceOpenV2: the TEE restores a sealed v2 request, accepting the model
// key in any hex spelling, and treats a plaintext that parses as a list as
// structured content.
func TestServiceOpenV2(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sv := Service{Key: key}
	client, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Unix(1750000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"model": "m", "stream": true, "messages": []any{
		map[string]any{"role": "user", "content": "hello"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}}},
		map[string]any{"role": "assistant", "content": nil},
	}}
	if err := client.SealChat(body); err != nil {
		t.Fatal(err)
	}
	wire, err := encode(body)
	if err != nil {
		t.Fatal(err)
	}
	h := client.Headers()
	h["X-Model-Pub-Key"] = "0X" + strings.ToUpper(hex.EncodeToString(key.PublicKey().Bytes()))
	s, got, err := sv.Open(h, wire)
	if err != nil {
		t.Fatal(err)
	}
	if s.Version() != "2" || !s.stream || s.model != "m" || s.nonce != h["X-E2EE-Nonce"] || s.ts != 1750000000 {
		t.Fatalf("session %+v", s)
	}
	msgs := got["messages"].([]any)
	if c := msgs[0].(map[string]any)["content"]; c != "hello" {
		t.Fatalf("string content came out as %#v", c)
	}
	parts, ok := msgs[1].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 1 || parts[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("structured content came out as %#v", msgs[1].(map[string]any)["content"])
	}
	if c := msgs[2].(map[string]any)["content"]; c != nil {
		t.Fatalf("null content came out as %#v", c)
	}

	// A ciphertext that is no ciphertext, and a request with nothing sealed.
	base := v2RequestHeaders(t, key)
	for name, raw := range map[string]string{
		"not a ciphertext": `{"model":"m","messages":[{"role":"user","content":"zz"}]}`,
		"nothing sealed":   `{"model":"m","messages":[{"role":"user","content":null}]}`,
		"no messages":      `{"model":"m"}`,
	} {
		if _, _, err := sv.Open(base, []byte(raw)); err != ServiceError("e2ee_decryption_failed") {
			t.Errorf("%s: %v, want e2ee_decryption_failed", name, err)
		}
	}
}

// newV21Client makes a v2.1 client session and the service holding its key.
func newV21Client(t *testing.T) (*Session, Service) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewSession(&Verified{KeyV21: key.PublicKey().Bytes()}, "m", time.Unix(1750000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	return c, Service{Key: key}
}

// v21Request re-seals the request key for body as the client c would, and
// returns the headers and wire body to send.
func v21Request(t *testing.T, c *Session, body map[string]any) (map[string]string, []byte) {
	t.Helper()
	jcs, err := canonical(body)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(jcs)
	rk, err := sealTo(c.peer, nil, infoReqKey, append(append([]byte{}, c.secret...), digest[:]...), c.requestKeyAAD(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := encode(body)
	if err != nil {
		t.Fatal(err)
	}
	h := c.Headers()
	h[HeaderRequestKey] = rk
	return h, wire
}

// TestServiceOpenV21FieldChecks: the TEE opens v2.1 request fields and refuses
// contents that are not the JSON of a string or of a list of parts.
func TestServiceOpenV21FieldChecks(t *testing.T) {
	// A sealed content that is the JSON of a string or of a list is restored.
	c, sv := newV21Client(t)
	strCT, err := c.seal("messages.0.content", []byte(`"hello"`))
	if err != nil {
		t.Fatal(err)
	}
	listCT, err := c.seal("messages.1.content", []byte(`[{"type":"text","text":"hi"}]`))
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "user", "content": strCT},
		map[string]any{"role": "user", "content": listCT},
	}}
	h, wire := v21Request(t, c, body)
	_, got, err := sv.Open(h, wire)
	if err != nil {
		t.Fatal(err)
	}
	msgs := got["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != "hello" {
		t.Fatalf("string content came out as %#v", msgs[0].(map[string]any)["content"])
	}
	parts, ok := msgs[1].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 1 || parts[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("parts came out as %#v", msgs[1].(map[string]any)["content"])
	}

	// A sealed content that is not the JSON of a string or a list is refused.
	for name, plain := range map[string]string{"not JSON": "not json", "a number": "42", "null": "null"} {
		c, sv := newV21Client(t)
		ct, err := c.seal("messages.0.content", []byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": ct}}}
		h, wire := v21Request(t, c, body)
		if _, _, err := sv.Open(h, wire); err != ServiceError("e2ee_decryption_failed") {
			t.Errorf("%s: %v, want e2ee_decryption_failed", name, err)
		}
	}
}

// TestServiceOpenV21ShapeAndDigestErrors: the TEE refuses a v2.1 request whose
// fields cannot be located or opened, that has nothing sealed, or whose number
// is not I-JSON.
func TestServiceOpenV21ShapeAndDigestErrors(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"no messages":       {"model": "m"},
		"messages not list": {"model": "m", "messages": "hi"},
		"nothing sealed":    {"model": "m", "messages": []any{map[string]any{"role": "assistant"}}},
		"bad ciphertext":    {"model": "m", "messages": []any{map[string]any{"role": "user", "content": "zz"}}},
	} {
		c, sv := newV21Client(t)
		h, wire := v21Request(t, c, body)
		if _, _, err := sv.Open(h, wire); err != ServiceError("e2ee_decryption_failed") {
			t.Errorf("%s: %v, want e2ee_decryption_failed", name, err)
		}
	}
	// An integer past 2^53 has no I-JSON value: the body cannot be what was
	// sealed, whether or not its digest matches.
	c, sv := newV21Client(t)
	ct, err := c.seal("messages.0.content", []byte(`"hi"`))
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"model": "m", "seed": json.Number("9007199254740993"),
		"messages": []any{map[string]any{"role": "user", "content": ct}}}
	h, wire := v21Request(t, c, body)
	if _, _, err := sv.Open(h, wire); err != ServiceError("e2ee_body_mismatch") {
		t.Errorf("integer past 2^53: %v, want e2ee_body_mismatch", err)
	}
	// A number that does not fit a double cannot be canonicalized either.
	c, sv = newV21Client(t)
	h, _ = v21Request(t, c, map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": "x"}}})
	raw := []byte(`{"model":"m","seed":1e400,"messages":[{"role":"user","content":"x"}]}`)
	if _, _, err := sv.Open(h, raw); err != ServiceError("e2ee_body_mismatch") {
		t.Errorf("number past a double: %v, want e2ee_body_mismatch", err)
	}
}

// TestServiceSealV2: under v2 the answer's fields are sealed at the choice's
// index, whether it is decoded as a float or as a json.Number, and an error
// sealing one is returned.
func TestServiceSealV2(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sv := Service{Key: key}
	client, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Unix(1750000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	tee, err := SessionV2("m", client.Headers())
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"id": "r", "choices": []any{
		map[string]any{"index": float64(4), "message": map[string]any{"content": "hi"}},
	}}
	if err := sv.Seal(tee, doc); err != nil {
		t.Fatal(err)
	}
	ct := doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if got, err := client.open("r", "choices.4.message.content", ct); err != nil || got != "hi" {
		t.Fatalf("sealed at the choice's index: %q %v", got, err)
	}
	// A number index that is not an integer falls back to the position.
	doc = map[string]any{"id": "r", "choices": []any{
		map[string]any{"index": json.Number("1.5"), "message": map[string]any{"content": "hi"}},
	}}
	if err := sv.Seal(tee, doc); err != nil {
		t.Fatal(err)
	}
	ct = doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if got, err := client.open("r", "choices.0.message.content", ct); err != nil || got != "hi" {
		t.Fatalf("a fractional index falls back to the position: %q %v", got, err)
	}
	// Sealing to a low-order point fails and is reported.
	tee.peer = lowOrderPoint(t)
	doc = map[string]any{"id": "r", "choices": []any{
		map[string]any{"index": 0, "message": map[string]any{"content": "hi"}},
	}}
	if err := sv.Seal(tee, doc); err == nil {
		t.Fatal("sealing to a low-order point succeeded")
	}
}

// TestServiceSealV21Checks: what Seal refuses before or while sealing a v2.1
// answer.
func TestServiceSealV21Checks(t *testing.T) {
	p := exchange(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	for name, raw := range map[string]string{
		"choices not a list":    `{"id":"r","choices":{"0":{"message":{"content":"x"}}}}`,
		"data not a list":       `{"id":"r","data":{},"choices":[]}`,
		"tool calls not a list": `{"id":"r","choices":[{"index":0,"message":{"tool_calls":{"0":{}}}}]}`,
	} {
		if err := p.sv.Seal(p.tee, mustDecode(t, raw)); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
	// logprobs are JSON, never a string.
	doc := mustDecode(t, `{"id":"r","choices":[{"index":0,"logprobs":"x","message":{"content":null}}]}`)
	if err := p.sv.Seal(p.tee, doc); err != ServiceError("e2ee_encryption_failed") {
		t.Errorf("logprobs as a string: %v, want e2ee_encryption_failed", err)
	}
	// Message content is text, not a list of parts.
	doc = mustDecode(t, `{"id":"r","choices":[{"index":0,"message":{"content":[{"type":"text","text":"x"}]}}]}`)
	if err := p.sv.Seal(p.tee, doc); err != ServiceError("e2ee_encryption_failed") {
		t.Errorf("content as parts: %v, want e2ee_encryption_failed", err)
	}
	if got := strings.Join(p.client.Readable(), ","); got != "" {
		t.Errorf("readable %q, want none", got)
	}

	// A value that cannot be encoded as JSON is an error.
	doc = map[string]any{"id": "r", "choices": []any{
		map[string]any{"index": json.Number("0"), "logprobs": map[string]any{"bad": func() {}}},
	}}
	if err := p.sv.Seal(p.tee, doc); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("unencodable logprobs: %v", err)
	}
	// So is a member that cannot be canonicalized for the MAC.
	doc = map[string]any{"id": "r", "bad": func() {}, "choices": []any{
		map[string]any{"index": json.Number("0"), "message": map[string]any{"content": "hi"}},
	}}
	if err := p.sv.Seal(p.tee, doc); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("uncanonicalizable answer: %v", err)
	}
	// An error sealing one field is returned.
	low := exchange(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	low.tee.peer = lowOrderPoint(t)
	for name, raw := range map[string]string{
		"text field": `{"id":"r","choices":[{"index":0,"message":{"content":"hi"}}]}`,
		"json field": `{"id":"r","choices":[{"index":0,"logprobs":{"content":[]},"message":{"content":null}}]}`,
	} {
		if err := low.sv.Seal(low.tee, mustDecode(t, raw)); err == nil {
			t.Errorf("%s sealed to a low-order point", name)
		}
	}
}

// TestServiceSealV21EmptyDelta: an empty delta content carries nothing and is
// dropped before the MAC, while an empty message content is still sealed.
func TestServiceSealV21EmptyDelta(t *testing.T) {
	p := exchange(t, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	doc := p.answer(`{"id":"r","choices":[{"index":0,"delta":{"content":"","reasoning_content":"why"}}]}`)
	delta := doc["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if _, has := delta["content"]; has {
		t.Fatalf("empty delta content kept: %v", delta)
	}
	wire, err := encode(doc)
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.client.OpenSSELine(append([]byte("data: "), append(wire, '\n')...))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"content"`) || !strings.Contains(string(out), `"reasoning_content":"why"`) {
		t.Fatalf("opened event %s", out)
	}
	// A message's empty content is sealed like any other.
	doc = p.answer(`{"id":"r","choices":[{"index":0,"message":{"content":""}}]}`)
	if ct, _ := doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string); ct == "" {
		t.Fatal("empty message content was not sealed")
	}
}

// TestSessionV2: what anyone holding a request's headers can build, and what a
// bad header gives.
func TestSessionV2(t *testing.T) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h := v2RequestHeaders(t, key)
	s, err := SessionV2("m", h)
	if err != nil {
		t.Fatal(err)
	}
	if s.Version() != "2" || s.model != "m" || s.nonce != h["X-E2EE-Nonce"] || s.ts != 1750000000 || s.keyHex != h["X-Model-Pub-Key"] {
		t.Fatalf("session %+v", s)
	}
	with := func(k, v string) map[string]string {
		out := map[string]string{}
		for name, val := range h {
			out[name] = val
		}
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
		return out
	}
	for name, bad := range map[string]map[string]string{
		"client key not hex":   with("X-Client-Pub-Key", "zz"),
		"short client key":     with("X-Client-Pub-Key", strings.Repeat("ab", 16)),
		"timestamp not number": with("X-E2EE-Timestamp", "12a"),
		"no headers":           {},
	} {
		if _, err := SessionV2("m", bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
