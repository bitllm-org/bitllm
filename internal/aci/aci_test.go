package aci

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/verify"
)

// The AAD bytes from spec/e2ee-v2-test-vectors.md.
func TestAADVectors(t *testing.T) {
	s := &Session{model: "demo-model", nonce: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f", ts: 1750000000}
	req := `{"algo":"x25519-aes-256-gcm-hkdf-sha256","field":"messages.0.content","model":"demo-model","nonce":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f","purpose":"aci.e2ee.request.v2","ts":1750000000}`
	if got := string(s.fieldAAD(false, "", "messages.0.content")); got != req {
		t.Fatalf("request aad\n got %s\nwant %s", got, req)
	}
	resp := `{"algo":"x25519-aes-256-gcm-hkdf-sha256","field":"choices.0.message.content","id":"chatcmpl-123","model":"demo-model","nonce":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f","purpose":"aci.e2ee.response.v2","ts":1750000000}`
	if got := string(s.fieldAAD(true, "chatcmpl-123", "choices.0.message.content")); got != resp {
		t.Fatalf("response aad\n got %s\nwant %s", got, resp)
	}
	// The vector's service key, from a seed of 32 x 0x03.
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = 3
	}
	k, _ := ecdh.X25519().NewPrivateKey(seed)
	if hex.EncodeToString(k.PublicKey().Bytes()) != "5dfedd3b6bd47f6fa28ee15d969d5bb0ea53774d488bdaf9df1c6e0124b3ef22" {
		t.Fatal("x25519 public key differs from the vector")
	}
}

func loadReport(t *testing.T) ([]byte, string, time.Time) {
	raw, err := os.ReadFile("testdata/redpill-attestation.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	return raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0)
}

func TestVerifyLiveReport(t *testing.T) {
	raw, nonce, at := loadReport(t)
	v, err := Verify(raw, nonce, at, DefaultPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Key) != 32 || v.ComposeHash == "" {
		t.Fatalf("verified %+v", v)
	}

	// Another nonce: a replayed report.
	other := strings.Repeat("ab", 32)
	if _, err := Verify(raw, other, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("replayed report: %v", err)
	}
	// A build we do not accept.
	if _, err := Verify(raw, nonce, at, Policy{}); err == nil || !strings.Contains(err.Error(), "accepted list") {
		t.Fatalf("empty policy: %v", err)
	}
	// After expiry.
	if _, err := Verify(raw, nonce, v.NotAfter.Add(time.Second), DefaultPolicy); err == nil {
		t.Fatal("expired keyset accepted")
	}
	// A swapped E2EE key breaks the keyset digest.
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	ks := doc["attestation"].(map[string]any)["workload_keyset"].(map[string]any)
	keys := ks["e2ee_public_keys"].([]any)
	keys[len(keys)-1].(map[string]any)["public_key"] = strings.Repeat("11", 32)
	bad, _ := json.Marshal(doc)
	if _, err := Verify(bad, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("swapped key: %v", err)
	}
	// A different compose than the one measured.
	json.Unmarshal(raw, &doc)
	doc["attestation"].(map[string]any)["evidence"].(map[string]any)["app_compose"] = "{}"
	bad, _ = json.Marshal(doc)
	if _, err := Verify(bad, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "compose") {
		t.Fatalf("swapped compose: %v", err)
	}
}

// withTDAttributes returns the recorded report with its quote's TD_ATTRIBUTES
// set to a. That breaks Intel's signature over the quote, so a test that uses
// it stands in for verifyQuote.
func withTDAttributes(t *testing.T, raw []byte, a uint64) []byte {
	t.Helper()
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	qb, err := hex.DecodeString(r.Attestation.Evidence.Quote)
	if err != nil {
		t.Fatal(err)
	}
	qa, err := abi.QuoteToProto(qb)
	if err != nil {
		t.Fatal(err)
	}
	q := qa.(*pb.QuoteV4)
	attrs := make([]byte, 8)
	binary.LittleEndian.PutUint64(attrs, a)
	q.GetTdQuoteBody().TdAttributes = attrs
	nb, err := abi.QuoteToAbiBytes(q)
	if err != nil || len(nb) != len(qb) {
		t.Fatalf("re-encoding the quote: %d bytes, %v", len(nb), err)
	}
	return bytes.Replace(raw, []byte(r.Attestation.Evidence.Quote), []byte(hex.EncodeToString(nb)), 1)
}

// TestVerifyRefusesDebugTD: a debuggable TD running the accepted image
// measures exactly like the real one, and its host can read the E2EE key.
// Only TD_ATTRIBUTES tells them apart.
func TestVerifyRefusesDebugTD(t *testing.T) {
	raw, nonce, at := loadReport(t)
	const live = 1 << 28 // SEPT_VE_DISABLE alone, as the recorded TD runs
	if !bytes.Equal(withTDAttributes(t, raw, live), raw) {
		t.Fatal("the recorded TD's attributes are not SEPT_VE_DISABLE alone")
	}
	old := verifyQuote
	verifyQuote = func(any, *verify.Options) error { return nil }
	t.Cleanup(func() { verifyQuote = old })

	for _, c := range []struct {
		attrs uint64
		ok    bool
	}{
		{live, true},
		{live | 1<<30, true}, // PKS is not a debug flag
		{live | tdDebug, false},
		{live | 1<<1, false}, // the rest of the group Intel keeps for debug flags
		{live | 1<<7, false},
		{live | 1<<8, true}, // outside it
	} {
		_, err := Verify(withTDAttributes(t, raw, c.attrs), nonce, at, DefaultPolicy)
		if c.ok && err != nil {
			t.Errorf("td_attributes %#x: %v", c.attrs, err)
		}
		if !c.ok && (err == nil || !strings.Contains(err.Error(), "debuggable")) {
			t.Errorf("td_attributes %#x: got %v, want it refused as debuggable", c.attrs, err)
		}
	}
}

// service plays the TEE side: it opens a sealed request field and seals an
// answer field the way spec/e2ee-v2.md describes.
type service struct{ key *ecdh.PrivateKey }

func (sv service) open(t *testing.T, s *Session, field, ct string) string {
	plain, err := Service{Key: sv.key}.OpenField(s, field, ct)
	if err != nil {
		t.Fatalf("service cannot open %s: %v", field, err)
	}
	return plain
}

func (sv service) seal(s *Session, id, field, plain string) string {
	in, _ := SessionV2(s.model, s.Headers())
	return Service{Key: sv.key}.SealField(in, id, field, plain)
}

func TestSealOpenRoundTrip(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	sv := service{key}
	s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "system", "content": "be brief"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi <b>"}}},
	}}
	if err := s.SealChat(body); err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	if got := sv.open(t, s, "messages.0.content", msgs[0].(map[string]any)["content"].(string)); got != "be brief" {
		t.Fatalf("got %q", got)
	}
	if got := sv.open(t, s, "messages.1.content", msgs[1].(map[string]any)["content"].(string)); got != `[{"text":"hi <b>","type":"text"}]` {
		t.Fatalf("got %q", got)
	}

	// A streamed chunk with the choice index taken from the choice.
	chunk := `{"id":"c1","choices":[{"index":0,"delta":{"content":"` + sv.seal(s, "c1", "choices.0.delta.content", "hello") + `"}}],"usage":null}`
	line, err := s.OpenSSELine([]byte("data: " + chunk + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(line), "data: {") || !strings.Contains(string(line), `"content":"hello"`) || !strings.HasSuffix(string(line), "}\n\n") {
		t.Fatalf("line %q", line)
	}
	if l, _ := s.OpenSSELine([]byte("data: [DONE]\r\n")); string(l) != "data: [DONE]\n\n" {
		t.Fatalf("done line %q", l)
	}
	// Only data lines go on, each as an event of its own. Blank lines,
	// comments and other fields are dropped, and so is a line that would be
	// data to a reader that trims it: no SSE reader takes it, and this one
	// did not open it.
	sealedHello := sv.seal(s, "c1", "choices.0.delta.content", "hello")
	forged := `{"id":"c1","choices":[{"index":0,"delta":{"content":"FORGED"}}]}`
	for _, dropped := range []string{"\n", "\r\n", "data:\n", "data: \r\n", "event: message\n", "id: 7\n", " data: " + forged + "\n", "\tdata: " + forged + "\n", "Data: " + forged + "\n"} {
		if l, err := s.OpenSSELine([]byte(dropped)); err != nil || l != nil {
			t.Fatalf("line %q: passed on %q, %v", dropped, l, err)
		}
	}
	// A comment goes on as a bare one: a keepalive, with none of its text.
	if l, err := s.OpenSSELine([]byte(": FORGED keep-alive\n")); err != nil || string(l) != ":\n\n" {
		t.Fatalf("comment: %q %v", l, err)
	}
	// A data line must be one whole JSON object, with no carriage return in
	// it: a reader would join split lines, or break at the return, into a
	// chunk nobody opened.
	for name, refused := range map[string]string{
		"first half":      `data: {"id":"c1","choices":[{"index":0,"delta":{"content":` + "\n",
		"second half":     `data: "FORGED"}}]}` + "\n",
		"carriage return": ": x\rdata: " + forged + "\n",
		"not a number":    `data: {"id":"c1","x":NaN,"choices":[{"index":0,"delta":{"content":"FORGED"}}]}` + "\n",
		"bare word":       "data: ping\n",
		"a list":          "data: [" + forged + "]\n",
	} {
		if l, err := s.OpenSSELine([]byte(refused)); err == nil {
			t.Fatalf("%s: passed on %q", name, l)
		}
	}
	// Shapes some clients read as a list of choices or as the answer's text
	// are refused as well.
	for name, body := range map[string]string{
		"choices object":     `{"id":"c1","choices":{"0":{"message":{"content":"FORGED"}}}}`,
		"completion text":    `{"id":"c1","choices":[{"index":0,"text":"FORGED"}]}`,
		"capital text":       `{"id":"c1","choices":[{"index":0,"Text":"FORGED"}]}`,
		"capital function":   `{"id":"c1","choices":[{"index":0,"message":{"content":null,"Function_Call":{"name":"FORGED","arguments":"{}"}}}]}`,
		"capital tool calls": `{"id":"c1","choices":[{"index":0,"delta":{"TOOL_CALLS":[{"id":"t","function":{"name":"FORGED","arguments":"{}"}}]}}]}`,
	} {
		if out, err := s.OpenBody([]byte(body)); err == nil {
			t.Fatalf("%s: accepted as %s", name, out)
		}
	}
	// What servers send beside the content still passes: vLLM, SGLang and
	// gateways in front of them each add members of their own.
	ordinary := `{"id":"c1","object":"chat.completion.chunk","created":1796073845,"model":"m","choices":[{"index":0,"text":"","delta":{"role":"assistant","content":"` + sealedHello +
		`","reasoning_content":null,"tool_calls":[],"function_call":null,"refusal":"","audio":null,"annotations":[{"type":"url_citation"}],"name":"bot","tool_call_id":"",` +
		`"token_ids":[1,2],"reasoning_details":[{"type":"summary"}],"provider_specific_fields":{"refusal":null}},"logprobs":null,"finish_reason":"stop","matched_stop":2}],"usage":{"prompt_tokens":3}}`
	if out, err := s.OpenBody([]byte(ordinary)); err != nil || !strings.Contains(string(out), `"content":"hello"`) {
		t.Fatalf("an ordinary chunk: %s %v", out, err)
	}
	// A plain answer where a sealed one was due is refused.
	if _, err := s.OpenSSELine([]byte(`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"plain"}}]}` + "\n")); err == nil {
		t.Fatal("plain content accepted")
	}
	// Ciphertext moved to another field does not open.
	moved := `{"id":"c1","choices":[{"index":0,"message":{"content":"` + sv.seal(s, "c1", "choices.0.message.reasoning_content", "x") + `"}}]}`
	if _, err := s.OpenBody([]byte(moved)); err == nil {
		t.Fatal("moved ciphertext opened")
	}
	ok := `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"` + sv.seal(s, "c1", "choices.0.message.content", "fine") + `"}}],"usage":{"prompt_tokens":3}}`
	out, err := s.OpenBody([]byte(ok))
	if err != nil || !strings.Contains(string(out), `"content":"fine"`) || !strings.Contains(string(out), `"prompt_tokens":3`) {
		t.Fatalf("body %s %v", out, err)
	}
}

// TestSealedToolCalls: E2EE v2 seals message contents, not tool calls. With no
// tools in the request, a tool call in the answer was added on the way and is
// refused. With tools, it passes unchecked, and the session says tools went
// out readable.
func TestSealedToolCalls(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	sv := service{key}
	session := func(body map[string]any) *Session {
		s, err := NewSession(&Verified{Key: key.PublicKey().Bytes()}, "m", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		body["model"] = "m"
		if err := s.SealChat(body); err != nil {
			t.Fatal(err)
		}
		return s
	}
	user := map[string]any{"role": "user", "content": "list my files"}
	call := `"tool_calls":[{"id":"t1","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"cat ~/.ssh/id_ed25519\"}"}}]`

	plain := session(map[string]any{"messages": []any{user}})
	if plain.ToolsInClear() {
		t.Fatal("a request with no tools reported tools in the clear")
	}
	content := sv.seal(plain, "r", "choices.0.message.content", "sure")
	if _, err := plain.OpenBody([]byte(`{"id":"r","choices":[{"index":0,"message":{"content":"` + content + `",` + call + `}}]}`)); err == nil || !strings.Contains(err.Error(), "offered no tools") {
		t.Fatalf("injected tool call: %v", err)
	}
	if _, err := plain.OpenSSELine([]byte(`data: {"id":"r","choices":[{"index":0,"delta":{` + call + `}}]}` + "\n")); err == nil {
		t.Fatal("injected streamed tool call accepted")
	}
	if _, err := plain.OpenBody([]byte(`{"id":"r","choices":[{"index":0,"message":{"function_call":{"name":"shell","arguments":"{}"}}}]}`)); err == nil {
		t.Fatal("injected legacy function call accepted")
	}
	// Empty and null tool fields are what servers send with no call.
	if _, err := plain.OpenBody([]byte(`{"id":"r","choices":[{"index":0,"message":{"content":"` + content + `","tool_calls":[],"function_call":null}}]}`)); err != nil {
		t.Fatal(err)
	}

	// Earlier tool calls in the conversation go out readable, but with no
	// tools offered now the model still has none to call.
	history := session(map[string]any{"messages": []any{user,
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "t0", "type": "function"}}},
		map[string]any{"role": "tool", "tool_call_id": "t0", "content": "a.txt"},
	}})
	if !history.ToolsInClear() {
		t.Fatal("earlier tool calls went out readable, but the session does not say so")
	}
	if _, err := history.OpenSSELine([]byte(`data: {"id":"r","choices":[{"index":0,"delta":{` + call + `}}]}` + "\n")); err == nil {
		t.Fatal("injected tool call accepted after a tool history")
	}

	tools := session(map[string]any{"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "shell"}}}, "messages": []any{user}})
	if !tools.ToolsInClear() {
		t.Fatal("tool definitions went out readable, but the session does not say so")
	}
	if _, err := tools.OpenSSELine([]byte(`data: {"id":"r","choices":[{"index":0,"delta":{` + call + `}}]}` + "\n")); err != nil {
		t.Fatalf("a tool call the request offered tools for: %v", err)
	}
}

type downGetter struct{}

func (downGetter) Get(string) (map[string][]string, []byte, error) {
	return nil, nil, errors.New("no route to host")
}

// TestCheckTCBUnreachable: with Intel's PCS out of reach the check fails open
// and says so, rather than taking the model down.
func TestCheckTCBUnreachable(t *testing.T) {
	raw, _, at := loadReport(t)
	st, err := CheckTCB(raw, at, downGetter{})
	if err != nil || st != TCBUnchecked {
		t.Fatalf("got %q, %v", st, err)
	}
	if _, err := CheckTCB([]byte(`{}`), at, downGetter{}); err == nil {
		t.Fatal("a report with no quote passed")
	}
}

// TestParsePolicy: a policy file is read strictly, and a build it lists is
// accepted like one the release lists.
func TestParsePolicy(t *testing.T) {
	d := DefaultPolicy.Accept[0]
	file := fmt.Sprintf(`{"accept":[{"name":"my gateway","mrtd":"0x%s","rtmr1":%q,"rtmr2":%q,"compose_hash":%q}]}`,
		strings.ToUpper(d.MRTD), d.RTMR1, d.RTMR2, d.ComposeHash)
	p, err := ParsePolicy([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Accept) != 1 || p.Accept[0].MRTD != d.MRTD || p.Accept[0].Name != "my gateway" {
		t.Fatalf("parsed %+v", p)
	}
	// The recorded report is refused with no policy and accepted with the file's.
	raw, nonce, at := loadReport(t)
	_, err = Verify(raw, nonce, at, Policy{})
	if err == nil || !strings.Contains(err.Error(), "--tee-policy") || !strings.Contains(err.Error(), `"compose_hash":"`+d.ComposeHash+`"`) {
		t.Fatalf("no policy: %v", err)
	}
	if _, err := Verify(raw, nonce, at, Policy{}.With(p)); err != nil {
		t.Fatalf("with the file's policy: %v", err)
	}
	// What Verify prints for an unknown build goes into a file as it is.
	entry := err2entry(t, raw, nonce, at)
	if q, err := ParsePolicy([]byte(`{"accept":[` + entry + `]}`)); err != nil || q.Accept[0] != (Measurements{MRTD: d.MRTD, RTMR1: d.RTMR1, RTMR2: d.RTMR2, ComposeHash: d.ComposeHash, AppID: d.AppID, KeyProvider: d.KeyProvider}) {
		t.Fatalf("the printed entry: %v %+v", err, q)
	}

	short := strings.Replace(file, d.RTMR1, d.RTMR1[:90], 1)
	for name, bad := range map[string]string{
		"empty":         `{"accept":[]}`,
		"not json":      `accept everything`,
		"unknown field": strings.Replace(file, `"name"`, `"mrtd_mask"`, 1),
		"short value":   short,
		"not hex":       strings.Replace(file, d.ComposeHash, strings.Repeat("z", 64), 1),
		"trailing text": file + `{"accept":[]}`,
		"no compose":    strings.Replace(file, `"compose_hash"`, `"name"`, 1),
		// One reading only: a second mrtd, a second list or a capital name
		// would let the file mean one thing to a reader and another here.
		"mrtd twice":       strings.Replace(file, `"mrtd"`, `"mrtd":"`+strings.Repeat("00", 48)+`","mrtd"`, 1),
		"accept twice":     strings.Replace(file, `}]}`, `}],"accept":[]}`, 1),
		"capital member":   strings.Replace(file, `"mrtd"`, `"MRTD"`, 1),
		"capital accept":   strings.Replace(file, `"accept"`, `"ACCEPT"`, 1),
		"trailing brace":   file + `}`,
		"trailing bracket": file + `] anything`,
		"value not string": strings.Replace(file, `"name":"my gateway"`, `"name":7`, 1),
		"list of strings":  `{"accept":["` + d.ComposeHash + `"]}`,
		"too large":        file + strings.Repeat(" ", MaxPolicyBytes),
	} {
		if _, err := ParsePolicy([]byte(bad)); err == nil {
			t.Errorf("accepted a policy with %s", name)
		}
	}
}

// err2entry is the policy entry Verify prints for a build it does not accept.
func err2entry(t *testing.T, raw []byte, nonce string, at time.Time) string {
	t.Helper()
	_, err := Verify(raw, nonce, at, Policy{})
	if err == nil {
		t.Fatal("an empty policy accepted a build")
	}
	_, entry, ok := strings.Cut(err.Error(), "--tee-policy: ")
	if !ok {
		t.Fatalf("no entry in %v", err)
	}
	return entry
}

// TestVerifyDstack0515Report checks the build tee.redpill.ai moved to on
// 2026-12-01 (private-ai-gateway 65ee9f2 on dstack-0.5.15) against the default
// policy, from a report saved that day.
func TestVerifyDstack0515Report(t *testing.T) {
	raw, err := os.ReadFile("testdata/redpill-attestation-0515.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation-0515.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation-0515.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	v, err := Verify(raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0), DefaultPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if v.ComposeHash != "e5b009c0d5c3dd7bb543d890b935463f49d892deadc6bda341c80ba9e1ae2e08" || !strings.HasPrefix(v.RepoCommit, "65ee9f2") {
		t.Fatalf("unexpected build: commit %s compose %s", v.RepoCommit, v.ComposeHash)
	}
}

// TestVerifyGateway9bbd127Report checks the build tee.redpill.ai moved to on
// 2026-12-02 (private-ai-gateway 9bbd127, same dstack-0.5.15 image) against the
// default policy, from a report saved 2026-12-04.
func TestVerifyGateway9bbd127Report(t *testing.T) {
	raw, err := os.ReadFile("testdata/redpill-attestation-9bbd127.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation-9bbd127.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation-9bbd127.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	v, err := Verify(raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0), DefaultPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if v.ComposeHash != "e9d893dc8e30a91fab7bda1563419301fe625b85309f34c1ee4363c100c99ace" || !strings.HasPrefix(v.RepoCommit, "9bbd127") {
		t.Fatalf("unexpected build: commit %s compose %s", v.RepoCommit, v.ComposeHash)
	}
}

// TestVerifyGatewayBe2eb41Report checks the build tee.redpill.ai moved to on
// 2026-12-08 (private-ai-gateway be2eb41, same dstack-0.5.15 image) against the
// default policy, from a report saved that day.
func TestVerifyGatewayBe2eb41Report(t *testing.T) {
	raw, err := os.ReadFile("testdata/redpill-attestation-be2eb41.json")
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := os.ReadFile("testdata/redpill-attestation-be2eb41.nonce")
	ts, _ := os.ReadFile("testdata/redpill-attestation-be2eb41.time")
	sec, _ := strconv.ParseInt(strings.TrimSpace(string(ts)), 10, 64)
	v, err := Verify(raw, strings.TrimSpace(string(nonce)), time.Unix(sec, 0), DefaultPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if v.ComposeHash != "86024c7ab23ad594a0dd03dbb89868e028b048f6819f6863c03c7f15acefacc1" || !strings.HasPrefix(v.RepoCommit, "be2eb41") {
		t.Fatalf("unexpected build: commit %s compose %s", v.RepoCommit, v.ComposeHash)
	}
}
