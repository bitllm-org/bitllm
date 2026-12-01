package aci

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/verify"
)

// The fixed inputs of spec/e2ee-v2-test-vectors.md, section "Version 2.1".
const (
	vecModel   = "demo-model"
	vecNonce   = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	vecTS      = 1750000000
	vecService = "5dfedd3b6bd47f6fa28ee15d969d5bb0ea53774d488bdaf9df1c6e0124b3ef22"
	vecClient  = "ac01b2209e86354fb853237b5de0f4fab13c7fcbf433a61c019369617fecf10b"

	vecRequestField = "50a61409b1ddd0325e9b16b700e719e9772c07000b1bd7786e907c653d20495d0606060606060606060606067c3f905a1e58cb237be461eb622de6935599cbae71e1e1"
	vecDigest       = "dc75693896a5b40b45592667704f41ff057a5063c92e3117d930b98049032da5"
	vecRequestKey   = "13be4feaeaf204c7fd3358fc9c00721881d174278128227ec674f37f7fe97b6d080808080808080808080808d4c43624763b8e0079b38271adfa9fae2e78243bb0fa918cd95421605c3b82b5bd7ac017cda0e8ac1c9836d409013e2369dd90e254dbbe44006ff09d098c5f212ff666088c3724c5c51b43e51576c633"
	vecAnswerField  = "57db4b359f23ae5e146e4e2512056704722506348c150c14753d0c933d04d4210b0b0b0b0b0b0b0b0b0b0b0b7faa9fc1dab7d51b7151db2c848775112941ae28ccdc25655e089f8e"
	vecAnswerMAC    = "139caafa035982d63cbdcce428a560af4752fcfc31bf91fb3b633ffd193e1d7e"

	vecEvent1 = `{"choices":[{"delta":{"content":"97c3b10b4d6c133a78ea5dcc1cf6421d3f81ae37b1f628ce14ca6fce7730f3330d0d0d0d0d0d0d0d0d0d0d0df4e9f89190a3ecafd2eb8d3b91503afa4780983433"},"index":0}],"e2ee_mac":"902a797ccc56ecd1574b988d207f3866072f4752cd1d748968b085eb4426fb5b","id":"chatcmpl-123"}`
	vecEvent2 = `{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"e2ee_mac":"c512289034800b6ee774ffe28f76e1156c3b3ce78d7f549f46314f8cd390843e","id":"chatcmpl-123"}`
	vecStream = "data: " + vecEvent1 + "\n\ndata: " + vecEvent2 + "\n\ndata: [DONE]\n\n"
)

func fill(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }

func seedKey(t *testing.T, b byte) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().NewPrivateKey(fill(b, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// fixedRandom hands out the vectors' ephemeral keys and AES-GCM nonces in
// order, as (seed byte, nonce byte) pairs.
func fixedRandom(t *testing.T, pairs ...[2]byte) func() (*ecdh.PrivateKey, []byte) {
	return func() (*ecdh.PrivateKey, []byte) {
		if len(pairs) == 0 {
			t.Fatal("more fields sealed than the vector has")
		}
		p := pairs[0]
		pairs = pairs[1:]
		return seedKey(t, p[0]), fill(p[1], 12)
	}
}

// vecSession is the client's session of the vectors.
func vecSession(t *testing.T, stream bool) *Session {
	t.Helper()
	service := seedKey(t, 3).PublicKey()
	s := &Session{model: vecModel, nonce: vecNonce, ts: vecTS, peer: service, client: seedKey(t, 4),
		keyHex: hex.EncodeToString(service.Bytes()), stream: stream}
	if err := s.useSecret(fill(0x0a, 32)); err != nil {
		t.Fatal(err)
	}
	return s
}

func mustDecode(t *testing.T, s string) map[string]any {
	t.Helper()
	doc, err := decode([]byte(s), true)
	if err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return doc
}

// TestV21RequestVectors reproduces the request side of the v2.1 vectors byte
// for byte: the sealed field, the body's JCS form and digest, and the sealed
// request key. The TEE side then opens what the client made.
func TestV21RequestVectors(t *testing.T) {
	if got := hex.EncodeToString(seedKey(t, 3).PublicKey().Bytes()); got != vecService {
		t.Fatalf("service key %s", got)
	}
	s := vecSession(t, false)
	if got := s.Headers()["X-Client-Pub-Key"]; got != vecClient {
		t.Fatalf("client key %s", got)
	}
	if got, want := string(s.fieldAAD(false, "", "messages.0.content")), `{"algo":"x25519-aes-256-gcm-hkdf-sha256-v2.1","field":"messages.0.content","model":"demo-model","nonce":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f","purpose":"aci.e2ee.request.v2.1","ts":1750000000}`; got != want {
		t.Fatalf("request field aad\n got %s\nwant %s", got, want)
	}
	if got, want := string(s.requestKeyAAD()), `{"algo":"x25519-aes-256-gcm-hkdf-sha256-v2.1","client_pub_key":"ac01b2209e86354fb853237b5de0f4fab13c7fcbf433a61c019369617fecf10b","model":"demo-model","nonce":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f","purpose":"aci.e2ee.request-key.v2.1","ts":1750000000}`; got != want {
		t.Fatalf("request key aad\n got %s\nwant %s", got, want)
	}

	s.fixed = fixedRandom(t, [2]byte{5, 6}, [2]byte{7, 8})
	body := mustDecode(t, `{"model":"demo-model","temperature":0.7,"messages":[{"role":"user","content":"hello"}]}`)
	if err := s.SealChat(body); err != nil {
		t.Fatal(err)
	}
	if got := body["messages"].([]any)[0].(map[string]any)["content"]; got != vecRequestField {
		t.Fatalf("request field\n got %s\nwant %s", got, vecRequestField)
	}
	jcs, err := canonical(body)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"messages":[{"content":"` + vecRequestField + `","role":"user"}],"model":"demo-model","temperature":0.7}`; string(jcs) != want {
		t.Fatalf("body jcs\n got %s\nwant %s", jcs, want)
	}
	if sum := sha256.Sum256(jcs); hex.EncodeToString(sum[:]) != vecDigest {
		t.Fatalf("body digest %x", sum)
	}
	h := s.Headers()
	if h[HeaderRequestKey] != vecRequestKey {
		t.Fatalf("request key\n got %s\nwant %s", h[HeaderRequestKey], vecRequestKey)
	}
	if h["X-E2EE-Version"] != "2.1" || h["X-Model-Pub-Key"] != vecService || len(h) != 6 {
		t.Fatalf("headers %v", h)
	}
	if got := RequestHeaders(h); len(got) != 6 {
		t.Fatalf("a relay would not pass these headers on: %v", h)
	}

	// The TEE opens it, from the body as the vector prints it.
	wire := `{"model":"demo-model","temperature":0.7,"messages":[{"role":"user","content":"` + vecRequestField + `"}]}`
	in, restored, err := Service{Key: seedKey(t, 3)}.Open(h, []byte(wire))
	if err != nil {
		t.Fatal(err)
	}
	if got := restored["messages"].([]any)[0].(map[string]any)["content"]; got != "hello" {
		t.Fatalf("the TEE read %q", got)
	}
	if !bytes.Equal(in.secret, fill(0x0a, 32)) || in.stream {
		t.Fatal("the TEE's session differs from the client's")
	}
}

// TestV21AnswerVectors reproduces the buffered answer of the vectors: the
// sealed field and the MAC, made by the TEE side and opened by the client.
func TestV21AnswerVectors(t *testing.T) {
	client := vecSession(t, false)
	if got, want := string(client.fieldAAD(true, "chatcmpl-123", "choices.0.message.content")), `{"algo":"x25519-aes-256-gcm-hkdf-sha256-v2.1","field":"choices.0.message.content","id":"chatcmpl-123","model":"demo-model","nonce":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f","purpose":"aci.e2ee.response.v2.1","ts":1750000000}`; got != want {
		t.Fatalf("response field aad\n got %s\nwant %s", got, want)
	}
	// The TEE's view of the same request: fields go to the client's key.
	tee := vecSession(t, false)
	tee.peer, tee.client = seedKey(t, 4).PublicKey(), nil
	tee.fixed = fixedRandom(t, [2]byte{9, 0x0b})
	doc := mustDecode(t, `{"id":"chatcmpl-123","choices":[{"index":0,"message":{"role":"assistant","content":"plain-answer"}}]}`)
	if err := (Service{Key: seedKey(t, 3)}).Seal(tee, doc); err != nil {
		t.Fatal(err)
	}
	if doc[macMember] != vecAnswerMAC {
		t.Fatalf("mac %v, want %s", doc[macMember], vecAnswerMAC)
	}
	mac := doc[macMember]
	delete(doc, macMember)
	jcs, _ := canonical(doc)
	want := `{"choices":[{"index":0,"message":{"content":"` + vecAnswerField + `","role":"assistant"}}],"id":"chatcmpl-123"}`
	if string(jcs) != want {
		t.Fatalf("answer jcs\n got %s\nwant %s", jcs, want)
	}
	doc[macMember] = mac
	wire, _ := encode(doc)
	out, err := client.OpenBody(wire)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"choices":[{"index":0,"message":{"content":"plain-answer","role":"assistant"}}],"id":"chatcmpl-123"}` {
		t.Fatalf("opened %s", out)
	}
}

// openStream feeds a stream to a new client session of the vectors, line by
// line, and returns what it passed on.
func openStream(t *testing.T, stream string) (string, error) {
	t.Helper()
	s := vecSession(t, true)
	var out strings.Builder
	for _, line := range strings.SplitAfter(stream, "\n") {
		if line == "" {
			continue
		}
		b, err := s.OpenSSELine([]byte(line))
		if err != nil {
			return out.String(), err
		}
		out.Write(b)
	}
	return out.String(), nil
}

// TestV21StreamVectors: the vectors' stream opens to Hello, a finish event and
// [DONE], with no e2ee_mac left, and the TEE side makes its first event byte
// for byte. Each stream the spec says a client must reject is rejected.
func TestV21StreamVectors(t *testing.T) {
	out, err := openStream(t, vecStream)
	if err != nil {
		t.Fatal(err)
	}
	want := `data: {"choices":[{"delta":{"content":"Hello"},"index":0}],"id":"chatcmpl-123"}` + "\n\n" +
		`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"chatcmpl-123"}` + "\n\n" +
		"data: [DONE]\n\n"
	if out != want {
		t.Fatalf("opened stream\n got %q\nwant %q", out, want)
	}

	tee := vecSession(t, true)
	tee.peer, tee.client = seedKey(t, 4).PublicKey(), nil
	tee.fixed = fixedRandom(t, [2]byte{0x0c, 0x0d})
	sv := Service{Key: seedKey(t, 3)}
	for i, ev := range []struct{ plain, wire string }{
		{`{"id":"chatcmpl-123","choices":[{"index":0,"delta":{"content":"Hello"}}]}`, vecEvent1},
		{`{"id":"chatcmpl-123","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, vecEvent2},
	} {
		doc := mustDecode(t, ev.plain)
		if err := sv.Seal(tee, doc); err != nil {
			t.Fatal(err)
		}
		if got, _ := canonical(doc); string(got) != ev.wire {
			t.Fatalf("event %d\n got %s\nwant %s", i+1, got, ev.wire)
		}
	}

	// "Streams a client must reject", in the spec's order.
	otherID := strings.Replace(strings.Replace(vecEvent2, "chatcmpl-123", "chatcmpl-124", 1),
		"c512289034800b6ee774ffe28f76e1156c3b3ce78d7f549f46314f8cd390843e", "f7e12cef22bb7334f112385f17352dacfeca09cf5d3bac59d7cc06f18b13a328", 1)
	noMAC := strings.Replace(vecEvent1, `"e2ee_mac":"902a797ccc56ecd1574b988d207f3866072f4752cd1d748968b085eb4426fb5b",`, "", 1)
	buffered := `{"choices":[{"index":0,"message":{"content":"` + vecAnswerField + `","role":"assistant"}}],"e2ee_mac":"` + vecAnswerMAC + `","id":"chatcmpl-123"}`
	for name, c := range map[string]struct{ stream, why string }{
		"finish_reason changed": {strings.Replace(vecStream, `"finish_reason":"stop"`, `"finish_reason":"length"`, 1), "does not match its e2ee_mac"},
		"another id":            {"data: " + vecEvent1 + "\n\ndata: " + otherID + "\n\ndata: [DONE]\n\n", "id of another answer"},
		"no mac":                {"data: " + noMAC + "\n\ndata: " + vecEvent2 + "\n\ndata: [DONE]\n\n", "no e2ee_mac"},
		"an id line":            {"id: 1\n" + vecStream, "neither data nor a comment"},
		"a buffered answer":     {buffered, "neither data nor a comment"},
	} {
		out, err := openStream(t, c.stream)
		if err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: got %v, want it refused (%s); passed on %q", name, err, c.why, out)
		}
	}
	// The event with the other id is a good one by itself: only its place in
	// this stream is wrong.
	if out, err := openStream(t, "data: "+otherID+"\n\n"); err != nil || !strings.Contains(out, "chatcmpl-124") {
		t.Fatalf("the other-id event alone: %q %v", out, err)
	}
	// The buffered answer is refused however a stream session reads it, and a
	// stream is refused by a session that asked for one JSON answer.
	if _, err := vecSession(t, true).OpenBody([]byte(buffered)); err == nil || !strings.Contains(err.Error(), "asked for a stream") {
		t.Fatalf("a buffered answer to a stream request: %v", err)
	}
	if _, err := vecSession(t, false).OpenSSELine([]byte("data: " + vecEvent1 + "\n")); err == nil || !strings.Contains(err.Error(), "asked for one JSON answer") {
		t.Fatalf("a stream to a buffered request: %v", err)
	}
	// Other lines a v2 session drops are refused here.
	for _, line := range []string{"event: message\n", " data: " + vecEvent1 + "\n", "data:\n", "data: ping\n", "retry: 5\n", "data: " + vecEvent1 + "{}\n"} {
		if out, err := vecSession(t, true).OpenSSELine([]byte(line)); err == nil {
			t.Errorf("line %q passed on as %q", line, out)
		}
	}
	// A [DONE] line is not the TEE's word that the answer is whole: anyone
	// can write one. Without a finish event under the MAC before it, the
	// stream is refused, whether it is cut after the first event or empty.
	for name, cut := range map[string]string{
		"cut after the first event": "data: " + vecEvent1 + "\n\ndata: [DONE]\n\n",
		"nothing but done":          "data: [DONE]\n\n",
	} {
		if out, err := openStream(t, cut); err == nil || !strings.Contains(err.Error(), "never said the answer was finished") {
			t.Errorf("%s: %v, passed on %q", name, err, out)
		}
	}
	if s := vecSession(t, true); s.Finished() {
		t.Fatal("a stream nobody has read yet counts as finished")
	}
	// Blank lines and comments pass: the first as nothing, the second bare.
	s := vecSession(t, true)
	for line, want := range map[string]string{"\n": "", "\r\n": "", ": keep-alive\n": ":\n\n"} {
		if out, err := s.OpenSSELine([]byte(line)); err != nil || string(out) != want {
			t.Errorf("line %q: %q %v", line, out, err)
		}
	}
}

// pair is a client session and the TEE that answers it, with real randomness.
type pair struct {
	t      *testing.T
	sv     Service
	client *Session
	tee    *Session
	wire   []byte // the sealed request body
	asked  map[string]any
}

// exchange seals body as a v2.1 client would and has the TEE open it.
func exchange(t *testing.T, body string) *pair {
	t.Helper()
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	p := &pair{t: t, sv: Service{Key: key}}
	var err error
	p.client, err = NewSession(&Verified{KeyV21: key.PublicKey().Bytes()}, "m", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	doc := mustDecode(t, body)
	if err := p.client.SealChat(doc); err != nil {
		t.Fatal(err)
	}
	p.wire, _ = encode(doc)
	p.tee, p.asked, err = p.sv.Open(p.client.Headers(), p.wire)
	if err != nil {
		t.Fatalf("the TEE refused the request: %v", err)
	}
	return p
}

// answer has the TEE seal doc and returns it as it crosses the relay.
func (p *pair) answer(doc string) map[string]any {
	p.t.Helper()
	d := mustDecode(p.t, doc)
	if err := p.sv.Seal(p.tee, d); err != nil {
		p.t.Fatal(err)
	}
	return d
}

func (p *pair) open(d map[string]any) (string, error) {
	b, _ := encode(d)
	out, err := p.client.OpenBody(b)
	return string(out), err
}

// TestV21SealsMoreThanV2: tool call arguments, reasoning, refusals and
// logprobs cross sealed in both directions, text that looks like a list stays
// text, and a tool call's index is read by its value.
func TestV21SealsMoreThanV2(t *testing.T) {
	p := exchange(t, `{"model":"m","tools":[{"type":"function","function":{"name":"shell"}}],"messages":[
		{"role":"system","content":"[\"not\",\"parts\"]"},
		{"role":"user","content":[{"type":"text","text":"secret-question <b>"}]},
		{"role":"assistant","content":null,"reasoning":"secret-thought","reasoning_content":"secret-thought-2",
		 "tool_calls":[{"id":"t1","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"secret-cmd\"}"}},
		               {"index":5.0,"id":"t2","type":"function","function":{"name":"shell","arguments":""}}]},
		{"role":"tool","tool_call_id":"t1","content":"secret-result"}]}`)
	for _, secret := range []string{"secret", "not", "parts"} {
		if bytes.Contains(p.wire, []byte(secret)) {
			t.Fatalf("the relay could read %q: %s", secret, p.wire)
		}
	}
	// What stays readable: the tool definition and the names of the calls.
	if !bytes.Contains(p.wire, []byte(`"name":"shell"`)) || !p.client.ToolsInClear() {
		t.Fatal("tool names are readable under v2.1, and the session must say so")
	}
	if p.client.Version() != "2.1" {
		t.Fatalf("version %s", p.client.Version())
	}
	msgs := p.asked["messages"].([]any)
	at := func(i int) map[string]any { return msgs[i].(map[string]any) }
	if at(0)["content"] != `["not","parts"]` {
		t.Fatalf("text that looks like a list came out as %#v", at(0)["content"])
	}
	if parts, ok := at(1)["content"].([]any); !ok || parts[0].(map[string]any)["text"] != "secret-question <b>" {
		t.Fatalf("parts came out as %#v", at(1)["content"])
	}
	calls := at(2)["tool_calls"].([]any)
	if at(2)["reasoning"] != "secret-thought" || at(2)["reasoning_content"] != "secret-thought-2" ||
		calls[0].(map[string]any)["function"].(map[string]any)["arguments"] != `{"cmd":"secret-cmd"}` ||
		calls[1].(map[string]any)["function"].(map[string]any)["arguments"] != "" || at(3)["content"] != "secret-result" {
		t.Fatalf("the TEE read %v", p.asked)
	}
	// The second call was sealed at its index, 5, not at its place, 1.
	sealedArgs := mustDecode(t, string(p.wire))["messages"].([]any)[2].(map[string]any)["tool_calls"].([]any)[1].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if _, err := p.sv.OpenField(p.tee, "messages.2.tool_calls.5.function.arguments", sealedArgs); err != nil {
		t.Fatalf("a tool call with index 5.0 is not sealed at path 5: %v", err)
	}

	sealed := p.answer(`{"id":"r","created":1796073845,"choices":[{"index":0,"finish_reason":"tool_calls","logprobs":{"content":[{"token":"secret-token","logprob":-0.25}]},
		"message":{"role":"assistant","content":"secret-answer","reasoning_content":"secret-why","refusal":"secret-refusal","audio":{"data":"secret-audio"},
		"tool_calls":[{"id":"t9","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"secret-next\"}"}}]}}],
		"usage":{"prompt_tokens":5,"completion_tokens":3,"cost":0.00012}}`)
	wire, _ := encode(sealed)
	if bytes.Contains(wire, []byte("secret")) {
		t.Fatalf("the relay could read the answer: %s", wire)
	}
	out, err := p.open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"content":"secret-answer"`, `"reasoning_content":"secret-why"`, `"refusal":"secret-refusal"`, `"data":"secret-audio"`,
		`"arguments":"{\"cmd\":\"secret-next\"}"`, `"logprobs":{"content":[{"logprob":-0.25,"token":"secret-token"}]}`, `"cost":0.00012`, `"completion_tokens":3`} {
		if !strings.Contains(out, want) {
			t.Errorf("the opened answer lacks %s: %s", want, out)
		}
	}
	if strings.Contains(out, macMember) {
		t.Fatalf("e2ee_mac was passed on: %s", out)
	}

	// What stayed readable and can hold the user's text is named.
	if got := strings.Join(p.client.Readable(), ","); got != "tool-definitions,tool-names" {
		t.Fatalf("readable %q", got)
	}
	named := exchange(t, `{"model":"m","stop":["END"],"response_format":{"type":"json_schema","json_schema":{"name":"x"}},"messages":[{"role":"user","content":"hi"}]}`)
	if got := strings.Join(named.client.Readable(), ","); got != "response_format,stop" {
		t.Fatalf("readable %q", got)
	}

	// With no tools in the request an answer's tool call still passes: under
	// v2.1 only the TEE can have written it.
	bare := exchange(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if bare.client.ToolsInClear() {
		t.Fatal("nothing of tools went out, and the session says something did")
	}
	if _, err := bare.open(bare.answer(`{"id":"r","choices":[{"index":0,"message":{"content":null,"tool_calls":[{"id":"t","type":"function","function":{"name":"x","arguments":"{}"}}]}}]}`)); err != nil {
		t.Fatalf("a tool call the TEE wrote: %v", err)
	}
}

// TestV21RefusesWhatCannotBeSealed: a request part that v2.1 would leave
// readable though it carries the user's text is not sent at all.
func TestV21RefusesWhatCannotBeSealed(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	for name, body := range map[string]string{
		"arguments as an object": `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"function":{"name":"x","arguments":{"cmd":"secret"}}}]}]}`,
		"legacy function call":   `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"function_call":{"name":"x","arguments":"secret"}}]}`,
		"predicted output":       `{"model":"m","prediction":{"type":"content","content":"secret"},"messages":[{"role":"user","content":"hi"}]}`,
		"content as an object":   `{"model":"m","messages":[{"role":"user","content":{"text":"secret"}}]}`,
		"an earlier refusal":     `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"refusal":"secret"}]}`,
		"a member nobody knows":  `{"model":"m","messages":[{"role":"user","content":"hi","note":"secret"}]}`,
		"reasoning details":      `{"model":"m","messages":[{"role":"assistant","content":"x","reasoning_details":[{"text":"secret"}]}]}`,
		"a custom tool call":     `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"t","type":"custom","custom":{"input":"secret"}}]}]}`,
		"a function member":      `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"t","function":{"name":"x","arguments":"{}","note":"secret"}}]}]}`,
		"a message that is text": `{"model":"m","messages":[{"role":"user","content":"hi"},"secret"]}`,
		"reasoning as a list":    `{"model":"m","messages":[{"role":"assistant","content":"x","reasoning":["secret"]}]}`,
		"an integer past 2^53":   `{"model":"m","seed":9007199254740993,"messages":[{"role":"user","content":"hi"}]}`,
		"one written as a float": `{"model":"m","seed":1e19,"messages":[{"role":"user","content":"hi"}]}`,
		"nothing to seal":        `{"model":"m","messages":[{"role":"assistant","content":null}]}`,
		"no messages":            `{"model":"m"}`,
	} {
		s, _ := NewSession(&Verified{KeyV21: key.PublicKey().Bytes()}, "m", time.Now())
		if err := s.SealChat(mustDecode(t, body)); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
}

// TestV21Tampering: what a relay between the client and the TEE can try, and
// that each try is refused, by the TEE for a request and by the client for an
// answer.
func TestV21Tampering(t *testing.T) {
	const ask = `{"model":"m","max_tokens":64,"tools":[{"type":"function","function":{"name":"read"}}],"messages":[{"role":"system","content":"be kind"},{"role":"user","content":"hi"}]}`
	p := exchange(t, ask)
	h := p.client.Headers()

	// The request. A body that says the same in another order and spacing
	// still passes: the digest covers what it says.
	var loose map[string]any
	json.Unmarshal(p.wire, &loose)
	respaced, _ := json.MarshalIndent(loose, "", "  ")
	if _, _, err := p.sv.Open(h, respaced); err != nil {
		t.Fatalf("a re-serialized body: %v", err)
	}
	edit := func(f func(doc map[string]any)) []byte {
		doc := mustDecode(t, string(p.wire))
		f(doc)
		b, _ := encode(doc)
		return b
	}
	for name, body := range map[string][]byte{
		"max_tokens raised": edit(func(d map[string]any) { d["max_tokens"] = json.Number("9000") }),
		"a member added":    edit(func(d map[string]any) { d["temperature"] = json.Number("2") }),
		"tools removed":     edit(func(d map[string]any) { delete(d, "tools") }),
		"a tool renamed": edit(func(d map[string]any) {
			d["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["name"] = "exec"
		}),
		"a role changed":    edit(func(d map[string]any) { d["messages"].([]any)[0].(map[string]any)["role"] = "user" }),
		"a message dropped": edit(func(d map[string]any) { d["messages"] = d["messages"].([]any)[1:] }),
		"messages swapped": edit(func(d map[string]any) {
			m := d["messages"].([]any)
			m[0], m[1] = m[1], m[0]
		}),
		"a message repeated": edit(func(d map[string]any) { d["messages"] = append(d["messages"].([]any), d["messages"].([]any)[1]) }),
	} {
		if _, _, err := p.sv.Open(h, body); err != ServiceError("e2ee_body_mismatch") {
			t.Errorf("request, %s: %v, want e2ee_body_mismatch", name, err)
		}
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
	relayKey, _ := ecdh.X25519().GenerateKey(rand.Reader)
	other := exchange(t, ask)
	for name, c := range map[string]struct {
		h    map[string]string
		want ServiceError
	}{
		// The relay's own key in place of the client's, to read the answer.
		"client key replaced": {with("X-Client-Pub-Key", hex.EncodeToString(relayKey.PublicKey().Bytes())), "e2ee_decryption_failed"},
		"another nonce":       {with("X-E2EE-Nonce", strings.Repeat("ab", 32)), "e2ee_decryption_failed"},
		"another time":        {with("X-E2EE-Timestamp", "1750000000"), "e2ee_decryption_failed"},
		// The request key of another request of the same client.
		"another request's key": {with(HeaderRequestKey, other.client.Headers()[HeaderRequestKey]), "e2ee_decryption_failed"},
		"no request key":        {with(HeaderRequestKey, ""), "e2ee_header_missing"},
		// A downgrade that keeps the request key.
		"sent as v2 with the key": {with("X-E2EE-Version", "2"), "e2ee_invalid_version"},
	} {
		if _, _, err := p.sv.Open(c.h, p.wire); err != c.want {
			t.Errorf("request, %s: %v, want %s", name, err, c.want)
		}
	}
	asV2 := with(HeaderRequestKey, "")
	asV2["X-E2EE-Version"] = "2"
	if _, _, err := p.sv.Open(asV2, p.wire); err != ServiceError("e2ee_decryption_failed") {
		t.Errorf("request, sent as v2: %v: fields sealed under v2.1 must not open under v2", err)
	}

	// The answer.
	const reply = `{"id":"r","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"ok","tool_calls":[{"id":"t","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.txt\"}"}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`
	if _, err := p.open(p.answer(reply)); err != nil {
		t.Fatalf("an answer nobody touched: %v", err)
	}
	fn := func(d map[string]any) map[string]any {
		return d["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	}
	for name, f := range map[string]func(d map[string]any){
		"a tool call renamed": func(d map[string]any) { fn(d)["name"] = "delete" },
		"a tool call removed": func(d map[string]any) {
			delete(d["choices"].([]any)[0].(map[string]any)["message"].(map[string]any), "tool_calls")
		},
		"finish_reason changed": func(d map[string]any) { d["choices"].([]any)[0].(map[string]any)["finish_reason"] = "stop" },
		"usage changed":         func(d map[string]any) { d["usage"].(map[string]any)["completion_tokens"] = json.Number("1") },
		"a member added":        func(d map[string]any) { d["system_fingerprint"] = "x" },
		"no mac":                func(d map[string]any) { delete(d, macMember) },
		"a mac in capitals":     func(d map[string]any) { d[macMember] = strings.ToUpper(d[macMember].(string)) },
		"a mac of zeros":        func(d map[string]any) { d[macMember] = strings.Repeat("0", 64) },
		"a mac that is no text": func(d map[string]any) { d[macMember] = true },
		// Arguments of another answer to the same client, with that answer's MAC.
		"arguments swapped": func(d map[string]any) {
			fn(d)["arguments"] = fn(other.answer(reply))["arguments"]
		},
	} {
		d := p.answer(reply)
		f(d)
		if out, err := p.open(d); err == nil {
			t.Errorf("answer, %s: accepted as %s", name, out)
		}
	}
	// A whole answer the TEE made for another request does not pass either.
	if out, err := p.open(other.answer(reply)); err == nil {
		t.Errorf("another request's answer: accepted as %s", out)
	}
	// A relay that seals text of its own to the client's key, as E2EE v2 let
	// it: the headers give it all it needs for that, and nothing for the MAC.
	forger, err := SessionV2("m", h)
	if err != nil {
		t.Fatal(err)
	}
	forged := mustDecode(t, `{"id":"r","choices":[{"index":0,"message":{"role":"assistant","content":"FORGED"}}]}`)
	if err := (Service{Key: relayKey}).Seal(forger, forged); err != nil {
		t.Fatal(err)
	}
	if out, err := p.open(forged); err == nil || !strings.Contains(err.Error(), "no e2ee_mac") {
		t.Errorf("a v2-sealed answer: %v %s", err, out)
	}
	forged[macMember] = strings.Repeat("ab", 32)
	if out, err := p.open(forged); err == nil {
		t.Errorf("a v2-sealed answer with a made-up mac: accepted as %s", out)
	}
	// An answer in the clear that carries a good MAC cannot exist without the
	// TEE, and one the TEE left unsealed is still refused.
	clear := mustDecode(t, `{"id":"r","choices":[{"index":0,"message":{"role":"assistant","content":"plain"}}]}`)
	clear[macMember], _ = p.tee.mac(clear)
	if out, err := p.open(clear); err == nil || !strings.Contains(err.Error(), "not sealed") {
		t.Errorf("plain content under a good mac: %v %s", err, out)
	}
	// The MAC covers what a number is worth, not how it is spelled. A relay
	// that respells one gets the TEE's own value passed on, in one spelling.
	respelled := p.answer(`{"id":"r","created":7,"choices":[{"index":0,"message":{"content":"ok"}}],"usage":{"prompt_tokens":5}}`)
	respelled["created"] = json.Number("7.0000000000000000001")
	respelled["choices"].([]any)[0].(map[string]any)["index"] = json.Number("0.0")
	respelled["usage"].(map[string]any)["prompt_tokens"] = json.Number("5e0")
	if out, err := p.open(respelled); err != nil || !strings.Contains(out, `"created":7,`) || !strings.Contains(out, `"index":0,`) || !strings.Contains(out, `"prompt_tokens":5}`) {
		t.Errorf("respelled numbers: %v %s", err, out)
	}
	// An event with no choices at all is fine: a usage report, say.
	bare := mustDecode(t, `{"id":"r","usage":{"prompt_tokens":1}}`)
	bare[macMember], _ = p.tee.mac(bare)
	if out, err := p.open(bare); err != nil || !strings.Contains(out, "prompt_tokens") {
		t.Errorf("an answer without choices: %v %s", err, out)
	}
	for name, doc := range map[string]string{
		"choices as an object":    `{"id":"r","choices":{"0":{"message":{"content":"x"}}}}`,
		"data as an object":       `{"id":"r","data":{},"choices":[]}`,
		"tool_calls as an object": `{"id":"r","choices":[{"index":0,"message":{"tool_calls":{"0":{}}}}]}`,
		"content as parts":        `{"id":"r","choices":[{"index":0,"message":{"content":[{"type":"text","text":"x"}]}}]}`,
		"arguments as an object":  `{"id":"r","choices":[{"index":0,"message":{"tool_calls":[{"function":{"name":"x","arguments":{}}}]}}]}`,
		"logprobs in the clear":   `{"id":"r","choices":[{"index":0,"logprobs":{"content":[]},"message":{"content":null}}]}`,
		"a completion text":       `{"id":"r","choices":[{"index":0,"text":"plain"}]}`,
	} {
		d := mustDecode(t, doc)
		d[macMember], _ = p.tee.mac(d)
		if out, err := p.open(d); err == nil {
			t.Errorf("answer, %s: accepted as %s", name, out)
		}
	}
}

// TestV21NeverFallsBack: with a v2.1 key in the keyset the session is v2.1,
// whatever else the keyset lists, and a server that only speaks v2 gets a
// request it refuses rather than a v2 one.
func TestV21NeverFallsBack(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	pub := key.PublicKey().Bytes()
	s, err := NewSession(&Verified{Key: pub, KeyV21: pub}, "m", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body := mustDecode(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if err := s.SealChat(body); err != nil {
		t.Fatal(err)
	}
	if h := s.Headers(); h["X-E2EE-Version"] != "2.1" || !ValidHeaderValue(HeaderRequestKey, h[HeaderRequestKey]) {
		t.Fatalf("headers %v", h)
	}
	wire, _ := encode(body)
	if _, _, err := (Service{Key: key, V2Only: true}).Open(s.Headers(), wire); err != ServiceError("e2ee_invalid_version") {
		t.Fatalf("a v2-only TEE: %v", err)
	}
	// A v2 answer to it, from that server or from anyone, is refused.
	old, _ := SessionV2("m", s.Headers())
	doc := mustDecode(t, `{"id":"r","choices":[{"index":0,"message":{"content":"old"}}]}`)
	(Service{Key: key}).Seal(old, doc)
	b, _ := encode(doc)
	if out, err := s.OpenBody(b); err == nil {
		t.Fatalf("a v2 answer to a v2.1 request: accepted as %s", out)
	}
	// With no v2.1 key the session is v2, as before.
	v2, _ := NewSession(&Verified{Key: pub}, "m", time.Now())
	if v2.Version() != "2" || len(v2.Headers()) != 5 {
		t.Fatalf("a v2 keyset gave version %s, headers %v", v2.Version(), v2.Headers())
	}
}

// TestRequestHeaders: what a relaying node passes on to its TEE.
func TestRequestHeaders(t *testing.T) {
	v2 := map[string]string{"X-E2EE-Version": "2", "X-Client-Pub-Key": strings.Repeat("ab", 32), "X-Model-Pub-Key": "0x" + strings.Repeat("cd", 32),
		"X-E2EE-Nonce": strings.Repeat("0F", 32), "X-E2EE-Timestamp": "1750000000"}
	key := strings.Repeat("e", requestKeyHex)
	with := func(base map[string]string, k, v string) map[string]string {
		out := map[string]string{"X-Other": "dropped"}
		for name, val := range base {
			out[name] = val
		}
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
		return out
	}
	v21 := with(with(v2, "X-E2EE-Version", "2.1"), HeaderRequestKey, key)
	if got := RequestHeaders(with(v2, "", "")); len(got) != 5 || got["X-Other"] != "" {
		t.Fatalf("v2: %v", got)
	}
	if got := RequestHeaders(v21); len(got) != 6 || got[HeaderRequestKey] != key {
		t.Fatalf("v2.1: %v", got)
	}
	if requestKeyHex != 248 {
		t.Fatalf("a sealed request key is %d hex characters, want 248", requestKeyHex)
	}
	for name, h := range map[string]map[string]string{
		"nothing":                         {},
		"v2 with a request key":           with(v2, HeaderRequestKey, key),
		"v2.1 without a request key":      with(v21, HeaderRequestKey, ""),
		"v2.1 with a short key":           with(v21, HeaderRequestKey, key[:200]),
		"v2.1 with a long key":            with(v21, HeaderRequestKey, key+"ee"),
		"v2.1 with a key that is not hex": with(v21, HeaderRequestKey, key[:247]+"\n"),
		"version 3":                       with(v2, "X-E2EE-Version", "3"),
		"version 2.10":                    with(v21, "X-E2EE-Version", "2.10"),
		"no version":                      with(v2, "X-E2EE-Version", ""),
		"no nonce":                        with(v2, "X-E2EE-Nonce", ""),
		"a short nonce":                   with(v2, "X-E2EE-Nonce", "abcd"),
		"a time that is not a number":     with(v2, "X-E2EE-Timestamp", "12a"),
		"a key with a line break":         with(v2, "X-Client-Pub-Key", "ab\r\nX-Evil: 1"),
	} {
		if got := RequestHeaders(h); got != nil {
			t.Errorf("%s: passed on %v", name, got)
		}
	}
}

// TestCanonicalJSON: RFC 8785 number forms and member order, which the body
// digest and the answer MAC both rest on.
func TestCanonicalJSON(t *testing.T) {
	for in, want := range map[string]string{
		"0": "0", "-0": "0", "-0.0": "0", "1": "1", "-1": "-1", "1.0": "1", "1e0": "1", "100": "100", "1e2": "100",
		"0.7": "0.7", "-0.25": "-0.25", "0.00012": "0.00012", "0.000001": "0.000001", "1e-7": "1e-7", "0.0000001": "1e-7",
		"1.5e-7": "1.5e-7", "1e21": "1e+21", "1e20": "100000000000000000000", "1E+2": "100",
		"5e-324": "5e-324", "1.7976931348623157e308": "1.7976931348623157e+308", "9007199254740991": "9007199254740991",
		"-9007199254740991": "-9007199254740991", "333333333.3333333": "333333333.3333333", "1424953923781206.2": "1424953923781206.2",
		"9.999999999999997e22": "9.999999999999997e+22", "1e23": "1e+23", "4.5": "4.5", "0.002": "0.002", "2.5e-5": "0.000025",
		"123.456e3": "123456", "1.0E-5": "0.00001", "1796073845": "1796073845",
		// Beyond 2^53 a number is written as the double it reads as, which is
		// what the other side's JCS does too. A request never carries one.
		"9007199254740993": "9007199254740992", "18446744073709551615": "18446744073709552000", "123456789012345680000": "123456789012345680000",
		"1e400": "",
	} {
		got, err := canonical(json.Number(in))
		if want == "" {
			if err == nil {
				t.Errorf("number %s: written as %s, want it refused", in, got)
			}
			continue
		}
		if err != nil || string(got) != want {
			t.Errorf("number %s: %s %v, want %s", in, got, err, want)
		}
	}
	for in, safe := range map[string]bool{"9007199254740991": true, "-9007199254740991": true, "0.7": true, "1e-7": true, "1.5e300": false,
		"9007199254740992": false, "-9007199254740993": false, "1e19": false, "10000000000000000000.0": false, "18446744073709551616": false, "1e400": false} {
		if err := safeNumbers(map[string]any{"a": []any{json.Number(in)}}); (err == nil) != safe {
			t.Errorf("number %s in a request: %v, want safe=%v", in, err, safe)
		}
	}
	// The member order of RFC 8785 §3.2.3: by UTF-16 code unit, so the emoji
	// (a surrogate pair, D83D DE00) sorts before U+FB33.
	doc := mustDecode(t, `{"\u20ac":"Euro Sign","\r":"Carriage Return","\ufb33":"Hebrew Letter Dalet With Dagesh","1":"One","\ud83d\ude00":"Emoji: Grinning Face","\u0080":"Control","\u00f6":"Latin Small Letter O With Diaeresis"}`)
	got, err := canonical(doc)
	want := "{\"\\r\":\"Carriage Return\",\"1\":\"One\",\"\u0080\":\"Control\",\"\u00f6\":\"Latin Small Letter O With Diaeresis\",\"\u20ac\":\"Euro Sign\",\"\U0001F600\":\"Emoji: Grinning Face\",\"\ufb33\":\"Hebrew Letter Dalet With Dagesh\"}"
	if err != nil || string(got) != want {
		t.Fatalf("member order\n got %s\nwant %s (%v)", got, want, err)
	}
	// Strings: only what JSON must escape is escaped.
	got, _ = canonical(mustDecode(t, `{"s":"\u003c\/tag\u003e \"q\" \\ \u0007 \u2028 é 中"}`))
	if want := "{\"s\":\"</tag> \\\"q\\\" \\\\ \\u0007 \u2028 é 中\"}"; string(got) != want {
		t.Fatalf("string\n got %s\nwant %s", got, want)
	}
}

// withKeyset returns the recorded report with its keyset changed by f, and the
// digest, report data and quote made to match. That breaks Intel's signature
// over the quote, so the test stands in for verifyQuote.
func withKeyset(t *testing.T, raw []byte, nonce string, f func(ks map[string]any)) []byte {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var doc map[string]any
	if err := d.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	att := doc["attestation"].(map[string]any)
	ks := att["workload_keyset"].(map[string]any)
	f(ks)
	jcs, err := canonical(ks)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(jcs)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	doc["workload_keyset_digest"] = digest
	rd := sha256.Sum256([]byte(`{"keyset_digest":"` + digest + `","nonce":"` + nonce + `","purpose":"aci.report_data.v1"}`))
	att["report_data"] = hex.EncodeToString(rd[:])
	ev := att["evidence"].(map[string]any)
	qb, _ := hex.DecodeString(ev["quote"].(string))
	qa, err := abi.QuoteToProto(qb)
	if err != nil {
		t.Fatal(err)
	}
	q := qa.(*pb.QuoteV4)
	q.GetTdQuoteBody().ReportData = append(rd[:], make([]byte, 32)...)
	nb, err := abi.QuoteToAbiBytes(q)
	if err != nil {
		t.Fatal(err)
	}
	ev["quote"] = hex.EncodeToString(nb)
	out, _ := json.Marshal(doc)
	return out
}

// TestVerifyPicksV21: a keyset that lists a v2.1 key gives that key, whatever
// the unsigned service_capabilities say, and a keyset without one stays v2.
func TestVerifyPicksV21(t *testing.T) {
	raw, nonce, at := loadReport(t)
	old := verifyQuote
	verifyQuote = func(any, *verify.Options) error { return nil }
	defer func() { verifyQuote = old }()

	v, err := Verify(raw, nonce, at, DefaultPolicy)
	if err != nil || v.KeyV21 != nil || v.E2EE() != "v2" {
		t.Fatalf("the recorded v2 report: %+v %v", v, err)
	}
	k21 := strings.Repeat("21", 32)
	add := func(algo, key string) func(ks map[string]any) {
		return func(ks map[string]any) {
			ks["e2ee_public_keys"] = append(ks["e2ee_public_keys"].([]any), map[string]any{"key_id": "k", "algo": algo, "public_key": key})
		}
	}
	both := withKeyset(t, raw, nonce, add(AlgoX25519V21, "0x"+k21))
	v, err = Verify(both, nonce, at, DefaultPolicy)
	if err != nil || hex.EncodeToString(v.KeyV21) != k21 || len(v.Key) != 32 || v.E2EE() != "v2.1" {
		t.Fatalf("a keyset with a v2.1 key: %+v %v", v, err)
	}
	// The capabilities are not covered by the quote: a relay can strip "2.1"
	// from them, or all of them, and the client still uses v2.1.
	var doc map[string]any
	json.Unmarshal(both, &doc)
	delete(doc, "service_capabilities")
	stripped, _ := json.Marshal(doc)
	if v, err = Verify(stripped, nonce, at, DefaultPolicy); err != nil || v.E2EE() != "v2.1" {
		t.Fatalf("capabilities stripped: %+v %v", v, err)
	}
	// Only a v2.1 key: still good.
	only := withKeyset(t, raw, nonce, func(ks map[string]any) {
		ks["e2ee_public_keys"] = []any{map[string]any{"key_id": "k", "algo": AlgoX25519V21, "public_key": k21}}
	})
	if v, err = Verify(only, nonce, at, DefaultPolicy); err != nil || v.Key != nil || v.E2EE() != "v2.1" {
		t.Fatalf("only a v2.1 key: %+v %v", v, err)
	}
	// A v2.1 key that is no key is an error, not a reason to use v2.
	if _, err := Verify(withKeyset(t, raw, nonce, add(AlgoX25519V21, "zz")), nonce, at, DefaultPolicy); err == nil {
		t.Fatal("a malformed v2.1 key was skipped")
	}
	// The keyset cannot be changed without the quote: the same report with
	// the v2.1 key taken out again no longer matches its digest.
	json.Unmarshal(both, &doc)
	ks := doc["attestation"].(map[string]any)["workload_keyset"].(map[string]any)
	keys := ks["e2ee_public_keys"].([]any)
	ks["e2ee_public_keys"] = keys[:len(keys)-1]
	cut, _ := json.Marshal(doc)
	if _, err := Verify(cut, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("a v2.1 key removed on the way: %v", err)
	}
}
