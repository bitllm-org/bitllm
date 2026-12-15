package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	p2pproto "github.com/libp2p/go-libp2p/core/protocol"
)

// sealedNet is a client, and a server that passes sealed requests on to
// upstream, which is a fakeTEE or something in front of one.
func sealedNet(t *testing.T, upstream string, server Config) (client, srv *Node) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server.Bootstrap, server.Upstream, server.E2EEOnly = bs, upstream+"/v1", true
	server.Models = map[string]string{labModel: labModel}
	srv = testNode(t, ctx, server)
	client = testNode(t, ctx, Config{Bootstrap: bs})
	// Registered last, so it runs first: the nodes stop before their state is
	// closed and their directories removed, as with a deferred cancel. Windows
	// does not remove a file a node still has open.
	t.Cleanup(cancel)
	sees(t, client, protocol.SealedPrefix+labModel, 1)
	return client, srv
}

// A conversation with every kind of text E2EE v2.1 seals: a system prompt, a
// question, an earlier tool call with its arguments and its result. Its
// metadata member is one no server passes on.
const (
	chatTurns = `[{"role":"system","content":"secret-sys"},{"role":"user","content":"secret-question","note":"secret-note"},` +
		`{"role":"assistant","content":null,"refusal":"secret-refusal","tool_calls":[{"id":"t0","type":"function","function":{"name":"lookup","arguments":"{\"path\":\"secret-earlier\"}"}}]},` +
		`{"role":"tool","tool_call_id":"t0","content":"secret-result"}]`
	chatTools     = `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]`
	messagesTurns = `[{"role":"user","content":"secret-question"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t0","name":"lookup","input":{"path":"secret-earlier"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":"secret-result"}]}]`
	messagesTools = `[{"name":"lookup","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
)

func sealedAsk(path string, stream, tools bool) string {
	body := map[string]any{"model": protocol.SealedPrefix + labModel, "stream": stream, "max_tokens": 64,
		"metadata": map[string]any{"user_id": "secret-u1"}, "user": "secret-user"}
	turns, defs := chatTurns, chatTools
	if path == "/v1/messages" {
		turns, defs = messagesTurns, messagesTools
		body["system"] = "secret-sys"
	}
	body["messages"] = json.RawMessage(turns)
	if tools {
		body["tools"] = json.RawMessage(defs)
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// answerOf reads what a local client got: the text, and the name and arguments
// of the tool call, from either API and in either form.
func answerOf(t *testing.T, path string, stream bool, body string) (text, tool, args string) {
	t.Helper()
	if path == "/v1/messages" {
		if !stream {
			var msg struct {
				Content []struct {
					Type, Text, Name string
					Input            json.RawMessage
				}
			}
			if err := json.Unmarshal([]byte(body), &msg); err != nil {
				t.Fatalf("answer: %v %s", err, body)
			}
			for _, c := range msg.Content {
				switch c.Type {
				case "text":
					text += c.Text
				case "tool_use":
					tool, args = c.Name, string(c.Input)
				}
			}
			return
		}
		for _, e := range events(t, body) {
			switch e["type"] {
			case "content_block_start":
				if b := e["content_block"].(map[string]any); b["type"] == "tool_use" {
					tool, _ = b["name"].(string)
				}
			case "content_block_delta":
				d := e["delta"].(map[string]any)
				s, _ := d["text"].(string)
				text += s
				s, _ = d["partial_json"].(string)
				args += s
			}
		}
		return
	}
	type turn struct {
		Content   string
		ToolCalls []struct {
			Function struct{ Name, Arguments string }
		} `json:"tool_calls"`
	}
	read := func(tn turn) {
		text += tn.Content
		for _, c := range tn.ToolCalls {
			tool += c.Function.Name
			args += c.Function.Arguments
		}
	}
	if !stream {
		var doc struct{ Choices []struct{ Message turn } }
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("answer: %v %s", err, body)
		}
		for _, c := range doc.Choices {
			read(c.Message)
		}
		return
	}
	for _, l := range strings.Split(body, "\n") {
		var doc struct{ Choices []struct{ Delta turn } }
		if json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &doc) == nil {
			for _, c := range doc.Choices {
				read(c.Delta)
			}
		}
	}
	return
}

// TestSealedV21EndToEnd: with a TEE whose keyset lists a v2.1 key, chat and
// Anthropic requests cross the serving peer with their text, their tool call
// arguments and the answer's sealed, buffered and streamed, and the header says
// which version did it.
func TestSealedV21EndToEnd(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	client, _ := sealedNet(t, tee.URL, Config{})

	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			for _, tools := range []bool{false, true} {
				name := fmt.Sprintf("%s stream=%v tools=%v", path, stream, tools)
				tee.mu.Lock()
				before := len(tee.asked)
				tee.mu.Unlock()
				w := gwPost(client, path, sealedAsk(path, stream, tools))
				if w.Code != 200 {
					t.Fatalf("%s: %d %s", name, w.Code, w.Body)
				}
				h := w.Header().Get(teeHeader)
				if !strings.HasPrefix(h, "verified; e2ee=v2.1;") || strings.Contains(h, "unsealed") {
					t.Fatalf("%s: X-BitLLM-TEE %q", name, h)
				}
				// What crossed readable is named: the names in the earlier
				// tool call always, tool definitions when tools are offered,
				// and that a stream's events are not numbered.
				want := "; readable=tool-names"
				if tools {
					want = "; readable=tool-definitions,tool-names"
				}
				if stream {
					want += "; stream=unsequenced"
				}
				if !strings.HasSuffix(h, "Z"+want) {
					t.Fatalf("%s: X-BitLLM-TEE %q, want it to end with %q", name, h, want)
				}
				text, tool, args := answerOf(t, path, stream, w.Body.String())
				if text != "you said: secret-sys | secret-question | secret-result" {
					t.Fatalf("%s: text %q: %s", name, text, w.Body)
				}
				if tools && (tool != "lookup" || args != `{"path":"secret-path"}`) {
					t.Fatalf("%s: tool call %q %q: %s", name, tool, args, w.Body)
				}
				if !tools && tool != "" {
					t.Fatalf("%s: a tool call nobody offered tools for: %s", name, w.Body)
				}
				if strings.Contains(w.Body.String(), "e2ee_mac") {
					t.Fatalf("%s: the MAC was passed on to the local client: %s", name, w.Body)
				}
				tee.mu.Lock()
				if len(tee.asked) != before+1 {
					t.Fatalf("%s: the TEE opened %d requests, refused %v", name, len(tee.asked)-before, tee.refused)
				}
				asked := tee.asked[len(tee.asked)-1]
				tee.mu.Unlock()
				// What the client put into the sealed body itself, since no
				// server can add it afterwards.
				if p, _ := asked["provider"].(map[string]any); p["aci_verified"] != true {
					t.Fatalf("%s: no provider.aci_verified: %v", name, asked)
				}
				if so, _ := asked["stream_options"].(map[string]any); stream && so["include_usage"] != true {
					t.Fatalf("%s: a stream that does not ask for usage: %v", name, asked)
				}
				for _, k := range []string{"metadata", "user"} {
					if _, has := asked[k]; has {
						t.Fatalf("%s: %s was sent, which no server passes on or which says who asks: %v", name, k, asked)
					}
				}
				// The earlier tool call reached the model whole.
				b, _ := json.Marshal(asked["messages"])
				if !strings.Contains(string(b), `{\"path\":\"secret-earlier\"}`) {
					t.Fatalf("%s: the model did not get the earlier tool call: %s", name, b)
				}
			}
		}
	}
	// Nothing the serving peer handled was readable: no message text, no tool
	// result, no tool call arguments in either direction.
	tee.mu.Lock()
	defer tee.mu.Unlock()
	if len(tee.got) != 8 || len(tee.refused) != 0 {
		t.Fatalf("the TEE got %d requests and refused %v", len(tee.got), tee.refused)
	}
	for _, b := range append(append([]string{}, tee.got...), tee.sent...) {
		if strings.Contains(b, "secret") || strings.Contains(b, "you said") {
			t.Fatalf("the server saw plaintext: %s", b)
		}
	}
	// What it could read: the names of tools.
	if !strings.Contains(tee.got[1], `"name":"lookup"`) {
		t.Fatalf("tool definitions are expected to be readable: %s", tee.got[1])
	}
	if tee, _ := client.teeStatus()[protocol.SealedPrefix+labModel].(map[string]any); tee == nil || tee["e2ee"] != "v2.1" {
		t.Fatalf("status tee: %v", client.teeStatus())
	}
}

// TestSealedV21TokenLimit: a server cannot lower max_tokens in a body sealed
// with v2.1, so it names its limit and the client seals the request again
// within it. The refused try never reaches the TEE, and the limit is asked for
// once.
func TestSealedV21TokenLimit(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	client, srv := sealedNet(t, tee.URL, Config{MaxTokens: 100})

	asked := func(extra string) map[string]any {
		t.Helper()
		w := gwPost(client, "/v1/chat/completions", fmt.Sprintf(`{"model":%q%s,"messages":[{"role":"user","content":"hi"}]}`, protocol.SealedPrefix+labModel, extra))
		if w.Code != 200 {
			t.Fatalf("%q: %d %s", extra, w.Code, w.Body)
		}
		tee.mu.Lock()
		defer tee.mu.Unlock()
		return tee.asked[len(tee.asked)-1]
	}
	if got := asked(""); fmt.Sprint(got["max_tokens"]) != "100" {
		t.Fatalf("no limit asked for: the TEE got max_tokens %v, want the server's 100", got["max_tokens"])
	}
	if client.teeCap(srv.host.ID()) != 100 {
		t.Fatalf("the client remembers a limit of %d", client.teeCap(srv.host.ID()))
	}
	if got := asked(`,"max_tokens":5000,"n":3`); fmt.Sprint(got["max_tokens"]) != "100" || got["n"] != nil {
		t.Fatalf("5000 asked for: the TEE got max_tokens %v n %v", got["max_tokens"], got["n"])
	}
	if got := asked(`,"max_tokens":40`); fmt.Sprint(got["max_tokens"]) != "40" {
		t.Fatalf("40 asked for: the TEE got max_tokens %v", got["max_tokens"])
	}
	if got := asked(`,"max_completion_tokens":7000`); fmt.Sprint(got["max_completion_tokens"]) != "100" || got["max_tokens"] != nil {
		t.Fatalf("max_completion_tokens 7000: the TEE got %v / %v", got["max_completion_tokens"], got["max_tokens"])
	}
	tee.mu.Lock()
	defer tee.mu.Unlock()
	if len(tee.got) != 4 || len(tee.refused) != 0 {
		t.Fatalf("the TEE got %d requests for 4 answers, and refused %v", len(tee.got), tee.refused)
	}
}

// meddler stands between a serving node and its TEE and does what a hostile
// serving peer could: change the request on its way in, or the answer on its
// way out. A nil hook passes that direction on untouched.
type meddler struct {
	*httptest.Server
	answers atomic.Int32 // answers the TEE gave to requests this relay passed on
}

func newMeddler(t *testing.T, tee *fakeTEE,
	request func(h http.Header, body []byte) []byte,
	answer func(asked http.Header, body []byte) []byte) *meddler {
	rl := &meddler{}
	rl.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/chat/completions" && request != nil {
			body = request(r.Header, body)
		}
		out, _ := http.NewRequest(r.Method, tee.URL+r.URL.RequestURI(), bytes.NewReader(body))
		out.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if r.URL.Path == "/v1/chat/completions" && resp.StatusCode == 200 {
			rl.answers.Add(1)
			if answer != nil {
				got = answer(r.Header, got)
			}
		}
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		w.Write(got)
	}))
	t.Cleanup(rl.Close)
	return rl
}

var macMember = regexp.MustCompile(`"e2ee_mac":"[0-9a-f]{64}",?`)

// TestSealedV21Tampering: what a serving peer could do to a v2.1 request or
// its answer, and that none of it gets an answer to the local client. Under
// E2EE v2 each of these worked.
func TestSealedV21Tampering(t *testing.T) {
	fakeReports(t)
	relayKey, _ := ecdh.X25519().GenerateKey(rand.Reader)
	// forge seals an answer of the relay's own to the client's key, the way
	// E2EE v2 allows: everything it needs is in the request headers.
	forge := func(h http.Header, sse bool) []byte {
		hm := map[string]string{}
		for _, k := range aci.HeaderNames {
			hm[k] = h.Get(k)
		}
		s, err := aci.SessionV2(labModel, hm)
		if err != nil {
			t.Error(err)
		}
		part := "message"
		if sse {
			part = "delta"
		}
		doc := map[string]any{"id": "r1", "choices": []any{map[string]any{"index": 0, part: map[string]any{"role": "assistant", "content": "FORGED"}, "finish_reason": "stop"}}}
		if err := (aci.Service{Key: relayKey}).Seal(s, doc); err != nil {
			t.Error(err)
		}
		b, _ := json.Marshal(doc)
		if sse {
			return []byte("data: " + string(b) + "\n\ndata: [DONE]\n\n")
		}
		return b
	}
	isSSE := func(b []byte) bool { return bytes.HasPrefix(b, []byte("data:")) }
	reencode := func(body []byte, f func(doc map[string]any)) []byte {
		var doc map[string]any
		json.Unmarshal(body, &doc)
		f(doc)
		b, _ := json.Marshal(doc)
		return b
	}

	for name, c := range map[string]struct {
		request func(h http.Header, body []byte) []byte
		answer  func(asked http.Header, body []byte) []byte
		// teeRefuses is the error the TEE itself gives, for changes to the
		// request: then no answer exists that the relay could read.
		teeRefuses string
		// streamOnly is a change that only a streamed answer can undergo.
		streamOnly bool
	}{
		// A stream cut short and closed with a [DONE] of the relay's own.
		// Dropping an event from the middle is not here: nothing in E2EE
		// v2.1 numbers the events, so nobody can tell (spec section 10.8).
		"the finish event dropped": {streamOnly: true, answer: func(_ http.Header, b []byte) []byte {
			var kept [][]byte
			for _, ev := range bytes.SplitAfter(b, []byte("\n\n")) {
				if !bytes.Contains(ev, []byte(`"finish_reason":"`)) {
					kept = append(kept, ev)
				}
			}
			return bytes.Join(kept, nil)
		}},
		"cut after the first event": {streamOnly: true, answer: func(_ http.Header, b []byte) []byte {
			return append(bytes.SplitAfter(b, []byte("\n\n"))[1], "data: [DONE]\n\n"...)
		}},
		"cut, with a last line that does not end": {streamOnly: true, answer: func(_ http.Header, b []byte) []byte {
			return append(bytes.SplitAfter(b, []byte("\n\n"))[1], "data: [DONE]"...)
		}},
		"nothing but done": {streamOnly: true, answer: func(_ http.Header, _ []byte) []byte { return []byte("data: [DONE]\n\n") }},
		"a tool call renamed": {answer: func(_ http.Header, b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"lookup"`), []byte(`"FORGED"`))
		}},
		"the MAC removed": {answer: func(_ http.Header, b []byte) []byte { return macMember.ReplaceAll(b, nil) }},
		"another MAC": {answer: func(_ http.Header, b []byte) []byte {
			macs := macMember.FindAll(b, -1)
			if len(macs) == 1 { // a buffered answer has one: use a made-up one
				return bytes.Replace(b, macs[0][12:76], bytes.Repeat([]byte("0"), 64), 1)
			}
			// A stream: the first event under the MAC of the last.
			return bytes.Replace(b, macs[0], macs[len(macs)-1], 1)
		}},
		"finish_reason changed": {answer: func(_ http.Header, b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"finish_reason":"tool_calls"`), []byte(`"finish_reason":"stop"`))
		}},
		"usage changed": {answer: func(_ http.Header, b []byte) []byte {
			return bytes.ReplaceAll(b, []byte(`"completion_tokens":3`), []byte(`"completion_tokens":0`))
		}},
		"an answer sealed by the relay, as v2": {answer: func(h http.Header, b []byte) []byte { return forge(h, isSSE(b)) }},
		"a JSON answer to a stream, a stream to a JSON request": {answer: func(_ http.Header, b []byte) []byte {
			if isSSE(b) {
				return bytes.TrimSuffix(bytes.TrimPrefix(bytes.SplitN(b, []byte("\n"), 2)[0], []byte("data: ")), []byte("\n"))
			}
			return []byte("data: " + string(b) + "\n\ndata: [DONE]\n\n")
		}},
		"the client key replaced": {teeRefuses: "e2ee_decryption_failed", request: func(h http.Header, b []byte) []byte {
			h.Set("X-Client-Pub-Key", hex.EncodeToString(relayKey.PublicKey().Bytes()))
			return b
		}},
		"sent on as v2": {teeRefuses: "e2ee_decryption_failed", request: func(h http.Header, b []byte) []byte {
			h.Set("X-E2EE-Version", "2")
			h.Del(aci.HeaderRequestKey)
			return b
		}},
		"max_tokens raised": {teeRefuses: "e2ee_body_mismatch", request: func(_ http.Header, b []byte) []byte {
			return reencode(b, func(d map[string]any) { d["max_tokens"] = 100000 })
		}},
		"the tools taken out": {teeRefuses: "e2ee_body_mismatch", request: func(_ http.Header, b []byte) []byte {
			return reencode(b, func(d map[string]any) { delete(d, "tools") })
		}},
		"the system prompt dropped": {teeRefuses: "e2ee_body_mismatch", request: func(_ http.Header, b []byte) []byte {
			return reencode(b, func(d map[string]any) { d["messages"] = d["messages"].([]any)[1:] })
		}},
		"aci_verified taken out": {teeRefuses: "e2ee_body_mismatch", request: func(_ http.Header, b []byte) []byte {
			return reencode(b, func(d map[string]any) { delete(d, "provider") })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			tee := newFakeTEE(t, labModel, true)
			rl := newMeddler(t, tee, c.request, c.answer)
			client, _ := sealedNet(t, rl.URL, Config{})
			for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
				for _, stream := range []bool{false, true} {
					if c.streamOnly && !stream {
						continue
					}
					was := rl.answers.Load()
					dropped, w := aborted(client, path, sealedAsk(path, stream, true))
					got := w.Body.String()
					if strings.Contains(got, "FORGED") {
						t.Fatalf("%s stream=%v: the relay's text reached the client: %s", path, stream, got)
					}
					if !dropped && w.Code == 200 {
						t.Fatalf("%s stream=%v: answered 200 %q, want the request refused", path, stream, got)
					}
					// A streamed answer may have begun before the change
					// shows: what came out until then is the TEE's own, and
					// the connection is then dropped.
					if !dropped && strings.Contains(got, "secret-path") {
						t.Fatalf("%s stream=%v: a tool call came out of a refused answer: %s", path, stream, got)
					}
					if c.teeRefuses != "" && rl.answers.Load() != was {
						t.Fatalf("%s stream=%v: the TEE answered a request the relay had changed", path, stream)
					}
				}
			}
			tee.mu.Lock()
			defer tee.mu.Unlock()
			if c.teeRefuses == "" {
				if len(tee.refused) != 0 {
					t.Fatalf("the TEE refused %v", tee.refused)
				}
				return
			}
			if len(tee.sent) != 0 || len(tee.refused) == 0 {
				t.Fatalf("the TEE sent %d answers and refused %v", len(tee.sent), tee.refused)
			}
			for _, why := range tee.refused {
				if why != c.teeRefuses {
					t.Fatalf("the TEE refused with %v, want %s", tee.refused, c.teeRefuses)
				}
			}
		})
	}
}

// oldServer is a serving peer whose bitllm predates E2EE v2.1. Its two
// functions are the ones v0.7.0 shipped: it passes on five headers and takes a
// value only if it is short hex, so the version "2.1" does not pass, and it
// refuses the request as one that is not sealed.
func oldServer(t *testing.T, client *Node, tee *fakeTEE) (id peer.ID, requests *[]map[string]string) {
	validV070 := func(v string) bool {
		if len(v) == 0 || len(v) > 200 {
			return false
		}
		return strings.IndexFunc(strings.TrimPrefix(v, "0x"), func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
		}) < 0
	}
	sealedV070 := func(h map[string]string) map[string]string {
		out := map[string]string{}
		for _, k := range aci.HeaderNames {
			v, ok := h[k]
			if !ok || !validV070(v) {
				return nil
			}
			out[k] = v
		}
		return out
	}
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	var mu sync.Mutex
	var got []map[string]string
	h.SetStreamHandler(p2pproto.ID(protocol.ACIProto), func(s network.Stream) {
		defer s.Close()
		var req struct{ Nonce string }
		line, _ := bufio.NewReader(s).ReadBytes('\n')
		json.Unmarshal(line, &req)
		resp, err := http.Get(tee.URL + "/v1/aci/attestation?nonce=" + req.Nonce)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		fmt.Fprint(s, "{\"status\":200}\n")
		io.Copy(s, resp.Body)
	})
	h.SetStreamHandler(p2pproto.ID(protocol.InferProto2), func(s network.Stream) {
		defer s.Close()
		var req inferReq
		line, _ := bufio.NewReaderSize(s, 1<<20).ReadBytes('\n')
		json.Unmarshal(line, &req)
		mu.Lock()
		got = append(got, req.Headers)
		mu.Unlock()
		sealed := sealedV070(req.Headers)
		if sealed == nil {
			sayHdr(s, inferHdr{Status: 403, Error: msgSealedOnly})
			return
		}
		// A v2 request, which this old server would pass on. A client that
		// saw a v2.1 key must never send one.
		hr, _ := http.NewRequest("POST", tee.URL+"/v1/chat/completions", bytes.NewReader(req.Body))
		for k, v := range sealed {
			hr.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		sayHdr(s, inferHdr{Status: resp.StatusCode})
		io.Copy(s, resp.Body)
	})
	if err := client.host.Connect(context.Background(), peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()}); err != nil {
		t.Fatal(err)
	}
	client.remember(h.ID(), protocol.Announce{Version: "v0.7.0", Models: []string{labModel}, Sealed: []string{labModel}, Free: 1, Max: 1})
	return h.ID(), &got
}

// TestSealedV21OldServer: a serving peer on a bitllm from before v2.1 drops
// the request key. The client says the server must update, and sends nothing
// in a weaker form: not as v2, not in the clear.
func TestSealedV21OldServer(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := testNode(t, ctx, Config{})
	_, requests := oldServer(t, client, tee)

	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			w := gwPost(client, path, sealedAsk(path, stream, true))
			if w.Code == 200 || !strings.Contains(w.Body.String(), "too old") || !strings.Contains(w.Body.String(), "must update bitllm") {
				t.Fatalf("%s stream=%v: %d %s", path, stream, w.Code, w.Body)
			}
			if w.Header().Get(teeHeader) != "" {
				t.Fatalf("%s stream=%v: X-BitLLM-TEE %q on a request nobody answered", path, stream, w.Header().Get(teeHeader))
			}
		}
	}
	if len(*requests) == 0 {
		t.Fatal("the old server was never asked")
	}
	for _, h := range *requests {
		if h["X-E2EE-Version"] != "2.1" || h[aci.HeaderRequestKey] == "" {
			t.Fatalf("the client sent a request that is not v2.1: %v", h)
		}
	}
	tee.mu.Lock()
	defer tee.mu.Unlock()
	if len(tee.got) != 0 {
		t.Fatalf("the TEE got %d requests through a server that cannot carry v2.1", len(tee.got))
	}
}

// TestCheckSealedBody: a server refuses a v2.1 request it would have had to
// change, says why, and passes what the client's own preparation produces.
func TestCheckSealedBody(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := testNode(t, ctx, Config{MaxTokens: 100})
	const path = "/chat/completions"
	decoded := func(s string) map[string]any {
		body, pe := decodeRequest([]byte(s))
		if pe != nil {
			t.Fatalf("%s: %v", s, pe)
		}
		return body
	}
	const ok = `"model":"m","max_tokens":50,"messages":[{"role":"user","content":"abcd"}]`
	if pe := n.checkSealedBody(path, decoded(`{`+ok+`,"provider":{"aci_verified":true},"stream":true,"stream_options":{"include_usage":true}}`)); pe != nil {
		t.Fatalf("a request nothing is wrong with: %v", pe)
	}
	for name, c := range map[string]struct {
		body, why string
		limit     int
	}{
		"a field servers drop":      {`{` + ok + `,"metadata":{"a":1}}`, `"metadata"`, 0},
		"a nested template option":  {`{` + ok + `,"chat_template_kwargs":{"x":{"deep":1}}}`, `chat_template_kwargs.x`, 0},
		"another provider":          {`{` + ok + `,"provider":{"aci_verified":true,"order":["x"]}}`, "provider", 0},
		"aci_verified false":        {`{` + ok + `,"provider":{"aci_verified":false}}`, "provider", 0},
		"more than one choice":      {`{` + ok + `,"n":2}`, `"n"`, 0},
		"over the token limit":      {`{"model":"m","max_tokens":101,"messages":[]}`, "at most 100 new tokens", 100},
		"no token limit named":      {`{"model":"m","messages":[]}`, "at most 100 new tokens", 100},
		"a limit that is no number": {`{"model":"m","max_tokens":"9","messages":[]}`, "at most 100 new tokens", 100},
		"a stream without usage":    {`{` + ok + `,"stream":true}`, "include_usage", 0},
		"usage turned off":          {`{` + ok + `,"stream":true,"stream_options":{"include_usage":false}}`, "include_usage", 0},
		"a remote image":            {`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.org/a.png"}}]}]}`, "inline images", 0},
	} {
		pe := n.checkSealedBody(path, decoded(c.body))
		if pe == nil || pe.status != 400 || !strings.Contains(pe.msg, c.why) || pe.maxTokens != c.limit {
			t.Errorf("%s: %+v, want a 400 naming %s and limit %d", name, pe, c.why, c.limit)
		}
	}

	// Whatever a local client sends, what prepareSealed makes of it passes
	// the check of a server with default settings, once the server's limit
	// is known. The body is read the way a server reads it.
	for _, in := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","stream":true,"n":4,"best_of":2,"max_tokens":999999,"max_completion_tokens":"x","metadata":{},"provider":{"order":["evil"]},"store":true,"user":"u1","messages":[{"role":"user","content":"hi","note":"x"},{"role":"assistant","content":null,"refusal":"no","tool_calls":[{"id":"t","type":"function","extra":1,"function":{"name":"f","arguments":"{}","strict":true}}]}]}`,
		`{"model":"m","stream":true,"stream_options":{"include_usage":false},"chat_template_kwargs":{"enable_thinking":false,"n":1,"deep":{"a":1},"long":"` + strings.Repeat("x", 200) + `"},"messages":[]}`,
		`{"model":"m","stream_options":"junk","stream":true,"temperature":0.7,"tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`,
	} {
		d := json.NewDecoder(strings.NewReader(in))
		d.UseNumber()
		var doc map[string]any
		if err := d.Decode(&doc); err != nil {
			t.Fatal(err)
		}
		prepareSealed(doc, 100)
		wire, _ := json.Marshal(doc)
		if pe := n.checkSealedBody(path, decoded(string(wire))); pe != nil {
			t.Errorf("prepared %s\n as %s\n refused: %v", in, wire, pe)
		}
		if !bytes.Contains(wire, []byte(`"provider":{"aci_verified":true}`)) {
			t.Errorf("prepared without aci_verified: %s", wire)
		}
		// And nothing is left that sealing would refuse as readable.
		if left := aci.Unsealed(doc); len(left) > 0 || doc["user"] != nil {
			t.Errorf("prepared with %v and user %v left in: %s", left, doc["user"], wire)
		}
	}

	// A v2 request is still fixed by the server rather than refused.
	body := decoded(`{` + ok + `,"metadata":{"a":1},"n":3}`)
	if dropped, _, pe := n.limitPeerRequest(path, body); pe != nil || len(dropped) != 2 {
		t.Fatalf("v2: dropped %v, %v", dropped, pe)
	}
}
