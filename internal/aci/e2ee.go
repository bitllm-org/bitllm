package aci

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// The E2EE suites this package speaks (spec/e2ee-v2.md §4 and §10.1). Both are
// X25519, HKDF-SHA256 and AES-256-GCM. A workload that lists a key under the
// second one takes E2EE v2.1, and a client that sees it there uses nothing
// else for that workload.
const (
	AlgoX25519    = "x25519-aes-256-gcm-hkdf-sha256"
	AlgoX25519V21 = "x25519-aes-256-gcm-hkdf-sha256-v2.1"
)

// HKDF labels (spec §4, §10.4) and the member that carries a v2.1 answer's MAC.
const (
	infoV2     = "aci.e2ee.v2.x25519"
	infoField  = "aci.e2ee.v2.1.x25519"
	infoReqKey = "aci.e2ee.v2.1.x25519.request-key"
	infoMAC    = "aci.e2ee.v2.1.response-mac"
	macMember  = "e2ee_mac"
)

// HeaderRequestKey is the sixth request header, which only E2EE v2.1 sends: the
// request secret and a digest of the body, sealed to the workload key.
const HeaderRequestKey = "X-E2EE-Request-Key"

// requestKeyHex is the length of a sealed request key in hex: a 32-byte
// ephemeral key, a 12-byte nonce, the 64 bytes it carries and a 16-byte tag.
const requestKeyHex = 2 * (32 + 12 + 64 + 16)

// Session seals one request to a verified workload key and opens its answer.
// Use a new Session for every request: its nonce, client key and request
// secret are single use.
type Session struct {
	model  string
	nonce  string
	ts     int64
	peer   *ecdh.PublicKey  // the key fields are sealed to: the workload's here, the client's in the TEE
	client *ecdh.PrivateKey // opens the answer
	keyHex string           // X-Model-Pub-Key
	// offersTools is whether the request gave the model tools: under v2,
	// without them, a tool call in the answer did not come from the model.
	// toolsInClear is whether anything about tools went out readable.
	offersTools, toolsInClear bool

	// E2EE v2.1 (spec §10).
	v21    bool
	secret []byte // the request secret: mixed into every field key, and the MAC key's source
	macKey []byte
	reqKey string // X-E2EE-Request-Key, once SealChat made it
	stream bool   // the request asked for a stream
	id     *string
	// finished is whether an event of the stream, under its MAC, carried a
	// finish_reason: the TEE's own word that the answer is whole.
	finished bool
	// readable names what the request left readable that can hold text of
	// the user's: see Readable.
	readable []string
	// fixed, in tests, gives the ephemeral key and AES-GCM nonce of the next
	// field, so the spec's vectors can be reproduced.
	fixed func() (*ecdh.PrivateKey, []byte)
}

// NewSession starts a request for model, sealed to the workload key v proved:
// with E2EE v2.1 when the workload's keyset lists a v2.1 key, with v2 only
// when it lists none (spec §10.1).
func NewSession(v *Verified, model string, now time.Time) (*Session, error) {
	key := v.Key
	if v.KeyV21 != nil {
		key = v.KeyV21
	}
	service, err := ecdh.X25519().NewPublicKey(key)
	if err != nil {
		return nil, err
	}
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	n := make([]byte, 32)
	rand.Read(n)
	s := &Session{model: model, nonce: hex.EncodeToString(n), ts: now.Unix(),
		peer: service, client: client, keyHex: hex.EncodeToString(key)}
	if v.KeyV21 != nil {
		secret := make([]byte, 32)
		rand.Read(secret)
		if err := s.useSecret(secret); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// useSecret makes s a v2.1 session with this request secret.
func (s *Session) useSecret(secret []byte) error {
	mac, err := hkdf.Key(sha256.New, secret, nil, infoMAC, 32)
	if err != nil {
		return err
	}
	s.v21, s.secret, s.macKey = true, secret, mac
	return nil
}

// Version is the E2EE version of this session: "2" or "2.1".
func (s *Session) Version() string {
	if s.v21 {
		return "2.1"
	}
	return "2"
}

func (s *Session) algo() string {
	if s.v21 {
		return AlgoX25519V21
	}
	return AlgoX25519
}

// Headers are the E2EE request headers (spec §3.1): five for v2, and the
// sealed request key as a sixth for v2.1 (§10.2), which exists once SealChat
// ran.
func (s *Session) Headers() map[string]string {
	h := map[string]string{
		"X-E2EE-Version":   s.Version(),
		"X-Client-Pub-Key": hex.EncodeToString(s.client.PublicKey().Bytes()),
		"X-Model-Pub-Key":  s.keyHex,
		"X-E2EE-Nonce":     s.nonce,
		"X-E2EE-Timestamp": strconv.FormatInt(s.ts, 10),
	}
	if s.v21 {
		h[HeaderRequestKey] = s.reqKey
	}
	return h
}

// HeaderNames are the request headers of E2EE v2.
var HeaderNames = []string{"X-E2EE-Version", "X-Client-Pub-Key", "X-Model-Pub-Key", "X-E2EE-Nonce", "X-E2EE-Timestamp"}

// RequestHeaders picks the E2EE headers out of what a peer sent, for a node
// that passes a sealed request on: the five of v2, or the six of v2.1. It
// returns nil unless every header of that version is there and looks right.
// A v2 request that carries a request key is refused, as the TEE would
// (spec §10.2): its sender expects a protection v2 does not give.
func RequestHeaders(h map[string]string) map[string]string {
	names := HeaderNames
	switch h["X-E2EE-Version"] {
	case "2":
		if _, has := h[HeaderRequestKey]; has {
			return nil
		}
	case "2.1":
		names = append(append([]string{}, HeaderNames...), HeaderRequestKey)
	default:
		return nil
	}
	out := make(map[string]string, len(names))
	for _, k := range names {
		v, ok := h[k]
		if !ok || !ValidHeaderValue(k, v) {
			return nil
		}
		out[k] = v
	}
	return out
}

// ValidHeaderValue reports whether v is a plausible value of the E2EE request
// header name: a version this package knows, a key in hex, 64 hex characters
// of nonce, a time in digits, or a sealed request key at its one length.
func ValidHeaderValue(name, v string) bool {
	isHex := func(s string) bool {
		return s != "" && strings.IndexFunc(s, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
		}) < 0
	}
	switch name {
	case "X-E2EE-Version":
		return v == "2" || v == "2.1"
	case "X-Client-Pub-Key", "X-Model-Pub-Key":
		return len(v) <= 200 && isHex(trim0x(v))
	case "X-E2EE-Nonce":
		return len(v) == 64 && isHex(v)
	case "X-E2EE-Timestamp":
		return v != "" && len(v) <= 20 && strings.Trim(v, "0123456789") == ""
	case HeaderRequestKey:
		return len(v) == requestKeyHex && isHex(v)
	}
	return false
}

// fieldAAD is the associated data of one sealed field (spec §6, §10.5).
func (s *Session) fieldAAD(response bool, id, field string) []byte {
	m := map[string]any{"purpose": "aci.e2ee.request.v2", "algo": s.algo(), "model": s.model,
		"field": field, "nonce": s.nonce, "ts": s.ts}
	if response {
		m["purpose"], m["id"] = "aci.e2ee.response.v2", id
	}
	if s.v21 {
		m["purpose"] = m["purpose"].(string) + ".1"
	}
	b, _ := canonical(m)
	return b
}

// fieldKDF is what the HKDF step of a field takes besides the shared secret:
// under v2.1 the request secret as salt, so that no field opens without it.
func (s *Session) fieldKDF() (salt []byte, info string) {
	if s.v21 {
		return s.secret, infoField
	}
	return nil, infoV2
}

func aead(shared, salt []byte, info string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, salt, info, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealTo encrypts plain to a public key in the wire form of spec §4: the hex
// of ephemeral key, nonce, ciphertext and tag. Every call uses a new ephemeral
// key and nonce.
func sealTo(to *ecdh.PublicKey, salt []byte, info string, plain, aad []byte, fixed func() (*ecdh.PrivateKey, []byte)) (string, error) {
	var eph *ecdh.PrivateKey
	nonce := make([]byte, 12)
	if fixed != nil {
		eph, nonce = fixed()
	} else {
		var err error
		if eph, err = ecdh.X25519().GenerateKey(rand.Reader); err != nil {
			return "", err
		}
		rand.Read(nonce)
	}
	shared, err := eph.ECDH(to)
	if err != nil {
		return "", err
	}
	a, err := aead(shared, salt, info)
	if err != nil {
		return "", err
	}
	out := append(eph.PublicKey().Bytes(), nonce...)
	return hex.EncodeToString(a.Seal(out, nonce, plain, aad)), nil
}

var errNotSealed = errors.New("not sealed")

// openWith decrypts what sealTo made. errNotSealed is a value that is no
// ciphertext at all.
func openWith(key *ecdh.PrivateKey, salt []byte, info, ct string, aad []byte) ([]byte, error) {
	b, err := hex.DecodeString(trim0x(ct))
	if err != nil || len(b) < 32+12+16 {
		return nil, errNotSealed
	}
	eph, err := ecdh.X25519().NewPublicKey(b[:32])
	if err != nil {
		return nil, err
	}
	shared, err := key.ECDH(eph)
	if err != nil {
		return nil, err
	}
	a, err := aead(shared, salt, info)
	if err != nil {
		return nil, err
	}
	return a.Open(nil, b[32:44], b[44:], aad)
}

func (s *Session) seal(field string, plain []byte) (string, error) {
	salt, info := s.fieldKDF()
	return sealTo(s.peer, salt, info, plain, s.fieldAAD(false, "", field), s.fixed)
}

func (s *Session) open(id, field, ct string) (string, error) {
	salt, info := s.fieldKDF()
	plain, err := openWith(s.client, salt, info, ct, s.fieldAAD(true, id, field))
	if err == errNotSealed {
		return "", fmt.Errorf("aci: %s is not sealed", field)
	}
	if err != nil {
		return "", fmt.Errorf("aci: %s does not open", field)
	}
	return string(plain), nil
}

// SealChat encrypts a decoded chat completions request in place. After it the
// body must go out as it is.
//
// Under E2EE v2 (spec §5) that is every message content: a string as itself, a
// structured one as its compact JSON. Tool definitions and tool calls stay
// readable.
//
// Under E2EE v2.1 (spec §10.3, §10.5) it is every message content, as the JSON
// encoding of its value, every reasoning text, and the arguments of every tool
// call. A digest of the whole body is then sealed to the workload with the
// request secret, so nothing in the body can be changed on the way, readable
// or not. Tool definitions and the names of tool calls stay readable.
//
// ToolsInClear says whether the request had anything of tools left readable.
func (s *Session) SealChat(body map[string]any) error {
	if m, _ := body["model"].(string); m != s.model {
		return errors.New("aci: request model differs from the session's")
	}
	s.offersTools = present(body["tools"]) || present(body["functions"])
	s.toolsInClear = s.offersTools
	if s.v21 {
		return s.sealChat21(body)
	}
	msgs, _ := body["messages"].([]any)
	sealed := 0
	for i, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if present(msg["tool_calls"]) || present(msg["function_call"]) {
			s.toolsInClear = true
		}
		var plain []byte
		switch c := msg["content"].(type) {
		case string:
			plain = []byte(c)
		case []any:
			b, err := compact(c)
			if err != nil {
				return err
			}
			plain = b
		default:
			continue
		}
		ct, err := s.seal("messages."+strconv.Itoa(i)+".content", plain)
		if err != nil {
			return err
		}
		msg["content"] = ct
		sealed++
	}
	if sealed == 0 {
		return errors.New("aci: nothing to seal in this request")
	}
	return nil
}

// location is one place a sealed value sits: holder[key], at a field path.
// asJSON marks a value whose plaintext is the JSON encoding of the value
// rather than the string itself.
type location struct {
	holder map[string]any
	key    string
	path   string
	asJSON bool
}

// entryIndex is the path index of an array entry: its "index" member when
// that is a non-negative safe integer by value, so 1.0 is 1, else its
// position (spec §10.5).
func entryIndex(entry map[string]any, pos int) string {
	var f float64
	switch x := entry["index"].(type) {
	case json.Number:
		v, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return strconv.Itoa(pos)
		}
		f = v
	case float64:
		f = x
	default:
		return strconv.Itoa(pos)
	}
	if f < 0 || f > maxSafe || f != math.Trunc(f) {
		return strconv.Itoa(pos)
	}
	return strconv.FormatUint(uint64(f), 10)
}

// toolCallLocations lists the arguments of the tool calls in a message or a
// delta, which sits at prefix.
func toolCallLocations(turn map[string]any, prefix string) ([]location, error) {
	if turn["tool_calls"] == nil {
		return nil, nil
	}
	calls, ok := turn["tool_calls"].([]any)
	if !ok {
		return nil, fmt.Errorf("aci: %s.tool_calls is not a list", prefix)
	}
	var out []location
	for pos, c := range calls {
		call, _ := c.(map[string]any)
		fn, ok := call["function"].(map[string]any)
		if !ok {
			continue
		}
		out = append(out, location{fn, "arguments",
			prefix + ".tool_calls." + entryIndex(call, pos) + ".function.arguments", false})
	}
	return out, nil
}

// requestLocations lists what E2EE v2.1 seals in a chat request (spec §5,
// §10.5), with whole message contents.
func requestLocations(body map[string]any) ([]location, error) {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return nil, errors.New("aci: the request has no list of messages")
	}
	var out []location
	for i, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		prefix := "messages." + strconv.Itoa(i)
		out = append(out,
			location{msg, "content", prefix + ".content", true},
			location{msg, "reasoning", prefix + ".reasoning", false},
			location{msg, "reasoning_content", prefix + ".reasoning_content", false})
		calls, err := toolCallLocations(msg, prefix)
		if err != nil {
			return nil, err
		}
		out = append(out, calls...)
	}
	return out, nil
}

func (s *Session) sealChat21(body map[string]any) error {
	// What v2.1 does not seal and a request can still carry (spec §10.5,
	// §10.8). A predicted output is the user's own text, and a legacy
	// function call carries arguments: neither may go out readable.
	if present(body["prediction"]) {
		return errors.New("aci: a predicted output (prediction) is not sealed by E2EE v2.1; leave it out")
	}
	s.stream, _ = body["stream"].(bool)
	locs, err := requestLocations(body)
	if err != nil {
		return err
	}
	names := false
	for _, m := range body["messages"].([]any) {
		msg, _ := m.(map[string]any)
		if present(msg["function_call"]) {
			return errors.New("aci: a legacy function_call is not sealed by E2EE v2.1; send it as tool_calls")
		}
		if present(msg["tool_calls"]) {
			names = true
		}
	}
	if left := Unsealed(body); len(left) > 0 {
		return fmt.Errorf("aci: %s is not sealed by E2EE v2.1; leave it out", left[0])
	}
	s.readable = nil
	for _, r := range []struct {
		name string
		has  bool
	}{{"tool-definitions", s.offersTools}, {"tool-names", names}, {"response_format", present(body["response_format"])}, {"stop", present(body["stop"])}} {
		if r.has {
			s.readable = append(s.readable, r.name)
		}
	}
	s.toolsInClear = s.offersTools || names
	sealed := 0
	for _, l := range locs {
		var plain []byte
		switch v := l.holder[l.key].(type) {
		case nil:
			continue
		case string:
			plain = []byte(v)
			if l.asJSON {
				plain, err = compact(v)
			}
		case []any:
			if !l.asJSON {
				return fmt.Errorf("aci: %s is not text, so it cannot be sealed", l.path)
			}
			plain, err = compact(v)
		default:
			return fmt.Errorf("aci: %s is not text, so it cannot be sealed", l.path)
		}
		if err != nil {
			return err
		}
		ct, err := s.seal(l.path, plain)
		if err != nil {
			return err
		}
		l.holder[l.key] = ct
		sealed++
	}
	if sealed == 0 {
		return errors.New("aci: nothing to seal in this request")
	}
	// The request key: the secret and a digest of the body as it now is,
	// sealed to the workload and bound to the client key the answer is
	// sealed to (spec §10.3).
	if err := safeNumbers(body); err != nil {
		return fmt.Errorf("aci: this request cannot be sealed: %w", err)
	}
	jcs, err := canonical(body)
	if err != nil {
		return fmt.Errorf("aci: this request cannot be sealed: %w", err)
	}
	digest := sha256.Sum256(jcs)
	s.reqKey, err = sealTo(s.peer, nil, infoReqKey, append(append([]byte{}, s.secret...), digest[:]...), s.requestKeyAAD(), s.fixed)
	return err
}

func (s *Session) requestKeyAAD() []byte {
	b, _ := canonical(map[string]any{"purpose": "aci.e2ee.request-key.v2.1", "algo": AlgoX25519V21, "model": s.model,
		"client_pub_key": s.clientKeyHex(), "nonce": s.nonce, "ts": s.ts})
	return b
}

// clientKeyHex is the key answers are sealed to, as X-Client-Pub-Key names it.
func (s *Session) clientKeyHex() string {
	if s.client != nil {
		return hex.EncodeToString(s.client.PublicKey().Bytes())
	}
	return hex.EncodeToString(s.peer.Bytes()) // in the TEE
}

// ToolsInClear reports whether the sealed request left anything of tools
// readable to the peer that passes it to the TEE. Under E2EE v2 that is tool
// definitions and earlier tool calls whole, and the tool calls in the answer
// are not authenticated. Under v2.1 it is tool definitions and the names of
// tool calls: their arguments are sealed, and nothing can be changed.
func (s *Session) ToolsInClear() bool { return s.toolsInClear }

// Readable lists, for a v2.1 request, the parts that crossed readable and can
// hold text the user wrote: "tool-definitions", "tool-names",
// "response_format" and "stop". E2EE v2.1 seals none of them (spec §10.8). A
// peer on the way can read them and cannot change them. Other readable
// members (roles, the model, sampling settings) are not listed: they hold no
// text.
func (s *Session) Readable() []string { return s.readable }

// Finished reports whether the answer is known to be whole. A buffered answer
// that opened is. A v2.1 stream is once the TEE said so in an event under its
// MAC. A v2 stream cannot say: nothing in it is authenticated.
func (s *Session) Finished() bool { return !s.v21 || !s.stream || s.finished }

// What E2EE v2.1 lets a message, a tool call and its function carry: every
// member listed is sealed, or holds no text of the user's beyond a name.
// Anything else would cross readable, so SealChat refuses it.
var (
	messageMembers  = map[string]bool{"role": true, "content": true, "name": true, "tool_calls": true, "tool_call_id": true, "reasoning": true, "reasoning_content": true}
	toolCallMembers = map[string]bool{"id": true, "type": true, "index": true, "function": true}
	functionMembers = map[string]bool{"name": true, "arguments": true}
)

// Unsealed lists the members of a chat request's messages that E2EE v2.1 would
// leave readable, as paths like "messages.2.refusal". A caller drops them
// before SealChat, which refuses a request that still has one.
func Unsealed(body map[string]any) []string {
	var out []string
	msgs, _ := body["messages"].([]any)
	for i, m := range msgs {
		at := "messages." + strconv.Itoa(i)
		msg, ok := m.(map[string]any)
		if !ok {
			out = append(out, at)
			continue
		}
		for k := range msg {
			if !messageMembers[k] {
				out = append(out, at+"."+k)
			}
		}
		calls, _ := msg["tool_calls"].([]any)
		for t, c := range calls {
			ct := at + ".tool_calls." + strconv.Itoa(t)
			call, ok := c.(map[string]any)
			if !ok {
				out = append(out, ct)
				continue
			}
			for k := range call {
				if !toolCallMembers[k] {
					out = append(out, ct+"."+k)
				}
			}
			if call["function"] == nil {
				continue
			}
			fn, ok := call["function"].(map[string]any)
			if !ok {
				out = append(out, ct+".function")
				continue
			}
			for k := range fn {
				if !functionMembers[k] {
					out = append(out, ct+".function."+k)
				}
			}
		}
	}
	return out
}

// present reports whether a decoded JSON value holds anything. Null, an empty
// string, an empty array and an empty object do not: servers send those when
// there is no tool call.
func present(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// choiceFields are the generated-content fields a v2 service seals.
var choiceFields = map[string][]string{
	"message": {"content", "reasoning", "reasoning_content"},
	"delta":   {"content", "reasoning", "reasoning_content"},
}

// OpenChat decrypts a chat completion, or one streamed chunk of it, in place.
//
// Under E2EE v2.1 it first checks the object's MAC, which only the TEE that
// opened the request can make (spec §10.6): after that every member, readable
// or sealed, is known to be the TEE's, and nothing was added, removed or
// changed on the way. Then every sealed field is opened, and one that came in
// the clear is refused.
//
// Under E2EE v2 there is no such MAC. What this checks then is that the
// answer's text crossed the relay unreadable. A content field in the clear is
// refused, since whoever passed it on could read it. So is a member whose name
// differs from a content field's or a tool call's only in case, or content
// that is not a string: a client that reads names loosely (Go's decoder does)
// would take those for the answer. A tool call is refused when the request
// offered no tools. What v2 does not check is who sealed the answer. A field
// is sealed to the client's public key, which travels in a request header, so
// a relay can seal text of its own and it will open here: a v2 answer is
// private, not proven to be the model's.
func (s *Session) OpenChat(doc map[string]any) error {
	if s.v21 {
		return s.openChat21(doc)
	}
	if err := exactNames(doc, "choices"); err != nil {
		return err
	}
	id, _ := doc["id"].(string)
	choices, ok := doc["choices"].([]any)
	if !ok && doc["choices"] != nil {
		// An object keyed "0" reads like a list to some clients.
		return errors.New("aci: the answer's choices are not a list")
	}
	for pos, c := range choices {
		ch, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if err := exactNames(ch, "message", "delta", "text"); err != nil {
			return err
		}
		if present(ch["text"]) {
			return fmt.Errorf("aci: choices.%d.text is not sealed", pos)
		}
		idx := pos
		if n, ok := ch["index"].(json.Number); ok {
			if v, err := n.Int64(); err == nil {
				idx = int(v)
			}
		} else if f, ok := ch["index"].(float64); ok {
			idx = int(f)
		}
		for part, fields := range choiceFields {
			obj, ok := ch[part].(map[string]any)
			if !ok {
				continue
			}
			if err := exactNames(obj, append([]string{"tool_calls", "function_call"}, fields...)...); err != nil {
				return err
			}
			if !s.offersTools && (present(obj["tool_calls"]) || present(obj["function_call"])) {
				// The model had no tool to call, so this one was added on
				// the way.
				return fmt.Errorf("aci: choices.%d.%s has a tool call, but the request offered no tools", idx, part)
			}
			for _, f := range fields {
				path := "choices." + strconv.Itoa(idx) + "." + part + "." + f
				v, ok := obj[f].(string)
				if !ok && obj[f] != nil {
					return fmt.Errorf("aci: %s is not sealed", path)
				}
				if v == "" {
					continue
				}
				plain, err := s.open(id, path, v)
				if err != nil {
					return err
				}
				obj[f] = plain
			}
		}
	}
	return nil
}

// answerLocations lists what E2EE v2.1 seals in a chat completion or one
// streamed chunk of it (spec §5, §10.5). A choices, data or tool_calls member
// that is there and is no list is refused (§10.6).
func answerLocations(doc map[string]any) ([]location, error) {
	if d := doc["data"]; d != nil {
		if _, ok := d.([]any); !ok {
			return nil, errors.New("aci: the answer's data is not a list")
		}
	}
	if doc["choices"] == nil {
		return nil, nil
	}
	choices, ok := doc["choices"].([]any)
	if !ok {
		return nil, errors.New("aci: the answer's choices are not a list")
	}
	var out []location
	for pos, c := range choices {
		ch, ok := c.(map[string]any)
		if !ok {
			continue
		}
		prefix := "choices." + entryIndex(ch, pos)
		out = append(out, location{ch, "logprobs", prefix + ".logprobs", true})
		for _, part := range []string{"message", "delta"} {
			turn, ok := ch[part].(map[string]any)
			if !ok {
				continue
			}
			at := prefix + "." + part
			for _, f := range []string{"content", "reasoning", "reasoning_content", "refusal"} {
				out = append(out, location{turn, f, at + "." + f, false})
			}
			if audio, ok := turn["audio"].(map[string]any); ok {
				out = append(out, location{audio, "data", at + ".audio.data", false})
			}
			calls, err := toolCallLocations(turn, at)
			if err != nil {
				return nil, err
			}
			out = append(out, calls...)
		}
	}
	return out, nil
}

// mac is the E2EE v2.1 MAC of an answer object without its e2ee_mac member.
func (s *Session) mac(doc map[string]any) (string, error) {
	jcs, err := canonical(doc)
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, s.macKey)
	h.Write(jcs)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Session) openChat21(doc map[string]any) error {
	got, ok := doc[macMember].(string)
	if !ok {
		return errors.New("aci: the answer has no e2ee_mac, so nothing shows the TEE wrote it")
	}
	delete(doc, macMember)
	want, err := s.mac(doc)
	if err != nil {
		return fmt.Errorf("aci: the answer cannot be checked: %w", err)
	}
	// The MAC is lowercase hex (spec §10.6), so comparing the text is exact.
	if !hmac.Equal([]byte(got), []byte(want)) {
		return errors.New("aci: the answer does not match its e2ee_mac: it was changed on the way, or the TEE did not write it")
	}
	locs, err := answerLocations(doc)
	if err != nil {
		return err
	}
	id, _ := doc["id"].(string)
	choices, _ := doc["choices"].([]any)
	for _, c := range choices {
		// This is a chat answer: a completion's text has no place in it, and
		// the TEE would not have sealed it.
		ch, _ := c.(map[string]any)
		if present(ch["text"]) {
			return errors.New("aci: the answer carries a completion text, which is not sealed")
		}
		if reason, _ := ch["finish_reason"].(string); reason != "" {
			s.finished = true
		}
	}
	for _, l := range locs {
		v, isText := l.holder[l.key].(string)
		if !isText && l.holder[l.key] != nil {
			return fmt.Errorf("aci: %s is not sealed", l.path)
		}
		if v == "" {
			continue // null or empty: nothing to read, and the MAC covers it
		}
		plain, err := s.open(id, l.path, v)
		if err != nil {
			return err
		}
		if !l.asJSON {
			l.holder[l.key] = plain
			continue
		}
		d := json.NewDecoder(strings.NewReader(plain))
		d.UseNumber()
		var val any
		if err := d.Decode(&val); err != nil {
			return fmt.Errorf("aci: %s does not hold JSON", l.path)
		}
		l.holder[l.key] = val
	}
	return nil
}

// exactNames refuses an object with a member that is one of names in another
// letter case.
func exactNames(obj map[string]any, names ...string) error {
	for k := range obj {
		for _, name := range names {
			if k != name && strings.EqualFold(k, name) {
				return fmt.Errorf("aci: the answer has a member %q beside %q", k, name)
			}
		}
	}
	return nil
}

// OpenSSELine decrypts one line of a streamed chat completion, and returns
// what to pass on: for a data line, the opened chunk as one event of its own;
// for a comment, a bare comment, so the caller still sees a keepalive; for
// anything else, nothing. Only text this function read goes on, in one fixed
// form, because an SSE reader and this one must not disagree about what a line
// says. A data line that is not one whole JSON object is refused: split over
// several lines, a reader would join it back into a chunk nobody opened. So is
// a carriage return inside a line, which ends a line for an SSE reader.
//
// Under E2EE v2, other fields and lines that only look like data (a leading
// space) carry nothing a chat stream needs, and are dropped. Under v2.1 they
// are refused (spec §10.6): the stream holds data lines, comments and the
// blank lines between events, nothing else. Every event must also carry the id
// of the first one, and the request must have asked for a stream.
func (s *Session) OpenSSELine(line []byte) ([]byte, error) {
	if s.v21 && !s.stream {
		return nil, errors.New("aci: the request asked for one JSON answer, and a stream came back")
	}
	t := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	if bytes.IndexByte(t, '\r') >= 0 {
		return nil, errors.New("aci: a carriage return inside a line of the answer")
	}
	if s.v21 && len(t) == 0 {
		return nil, nil
	}
	if bytes.HasPrefix(t, []byte(":")) {
		return []byte(":\n\n"), nil
	}
	payload, ok := bytes.CutPrefix(t, []byte("data:"))
	if !ok {
		if s.v21 {
			return nil, errors.New("aci: a line of the answer is neither data nor a comment")
		}
		return nil, nil
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 && !s.v21 {
		return nil, nil
	}
	if string(payload) == "[DONE]" {
		if !s.Finished() {
			// The line itself proves nothing: anyone can write it. Only an
			// event under the MAC says the answer is whole.
			return nil, errors.New("aci: the stream says it is done, but the TEE never said the answer was finished: part of it is missing")
		}
		return []byte("data: [DONE]\n\n"), nil
	}
	doc, err := decode(payload, s.v21)
	if err != nil {
		return nil, errors.New("aci: a data line of the answer is not one JSON object")
	}
	if err := s.OpenChat(doc); err != nil {
		return nil, err
	}
	if s.v21 {
		// Checked after the MAC, so the id is one the TEE wrote.
		id, _ := doc["id"].(string)
		if s.id == nil {
			s.id = &id
		} else if *s.id != id {
			return nil, errors.New("aci: an event of the answer carries the id of another answer")
		}
	}
	b, err := s.render(doc)
	if err != nil {
		return nil, err
	}
	return append(append([]byte("data: "), b...), '\n', '\n'), nil
}

// render writes an opened answer for the local client. Under v2.1 it is the
// canonical form the MAC was checked over. The MAC covers what a number is
// worth, not how it is spelled, so a peer on the way can respell one (7 as
// 7.0000000000000000001, or 0 as 0.0) and a reader that is exact about
// spelling would then see something else than the TEE wrote. Written from the
// value, there is one spelling.
func (s *Session) render(doc map[string]any) ([]byte, error) {
	if s.v21 {
		return canonical(doc)
	}
	return encode(doc)
}

// OpenBody decrypts a buffered chat completion.
func (s *Session) OpenBody(body []byte) ([]byte, error) {
	if s.v21 && s.stream {
		return nil, errors.New("aci: the request asked for a stream, and one JSON answer came back")
	}
	doc, err := decode(body, s.v21)
	if err != nil {
		return nil, fmt.Errorf("aci: bad answer: %w", err)
	}
	if err := s.OpenChat(doc); err != nil {
		return nil, err
	}
	return s.render(doc)
}

// decode reads one JSON object. With whole set, anything after it is an error.
func decode(b []byte, whole bool) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil || doc == nil {
		return nil, errors.New("not a JSON object")
	}
	if whole {
		if _, err := d.Token(); err != io.EOF {
			return nil, errors.New("text after the JSON object")
		}
	}
	return doc, nil
}

func encode(doc map[string]any) ([]byte, error) { return compact(doc) }

// compact is the JSON of v on one line, with < > & as they are.
func compact(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
