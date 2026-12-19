package node

// Fuzz tests for what a peer may send in an inference request and what it hears
// back about an upstream failure (boundary_request.go).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// FuzzLimitPeerRequest

// fzNodePaths is the order pathIndex selects from.
var fzNodePaths = [3]string{"/chat/completions", "/completions", "/messages"}

// fzNodePartKeys are the keys a cleaned part may carry, by type, from reading
// limitPart and partKeys; "type" is in every row because each part has one.
var fzNodePartKeys = map[string]map[string]bool{
	"text":              fzNodeKeySet("text", "cache_control"),
	"input_text":        fzNodeKeySet("text"),
	"output_text":       fzNodeKeySet("text"),
	"refusal":           fzNodeKeySet("refusal"),
	"thinking":          fzNodeKeySet("thinking", "signature"),
	"redacted_thinking": fzNodeKeySet("data"),
	"tool_use":          fzNodeKeySet("id", "name", "input", "cache_control"),
	"image_url":         fzNodeKeySet("image_url", "detail"),
	"input_image":       fzNodeKeySet("image_url", "detail"),
	"image":             fzNodeKeySet("source", "cache_control"),
	"tool_result":       fzNodeKeySet("tool_use_id", "is_error", "cache_control", "content"),
}

func fzNodeKeySet(keys ...string) map[string]bool {
	out := make(map[string]bool, len(keys)+1)
	out["type"] = true
	for _, k := range keys {
		out[k] = true
	}
	return out
}

func fzNodeDataURL(s string) bool {
	return len(s) >= 5 && strings.EqualFold(s[:5], "data:")
}

// fzNodeCheckContent checks one content value after limitPeerRequest: a list of
// parts, or a bare part that limitContent would have wrapped into a list.
func fzNodeCheckContent(t *testing.T, where string, content any) {
	t.Helper()
	switch c := content.(type) {
	case []any:
		for i, p := range c {
			fzNodeCheckPart(t, fmt.Sprintf("%s[%d]", where, i), p)
		}
	case map[string]any:
		// A bare part should have become a one-element list, but if the product
		// ever leaves one here it must still be a legal part.
		fzNodeCheckPart(t, where, c)
	}
}

// fzNodeCheckPart checks a content part: it is a string or an object whose type
// this server takes, with only the keys its type allows; images are inline; and
// tool_result content is walked too.
func fzNodeCheckPart(t *testing.T, where string, p any) {
	t.Helper()
	switch x := p.(type) {
	case string:
		return
	case map[string]any:
		typ, ok := x["type"].(string)
		if !ok {
			t.Errorf("%s: part has no string type: %v", where, x)
			return
		}
		allowed, ok := fzNodePartKeys[typ]
		if !ok {
			t.Errorf("%s: part type %q is not one this server takes: %v", where, typ, x)
			return
		}
		for k := range x {
			if !allowed[k] {
				t.Errorf("%s: part of type %q has key %q outside its allowed keys: %v", where, typ, k, x)
			}
		}
		switch typ {
		case "image_url", "input_image":
			v, ok := x["image_url"]
			if !ok {
				t.Errorf("%s: image_url part has no image_url: %v", where, x)
				return
			}
			switch u := v.(type) {
			case string:
				if !fzNodeDataURL(u) {
					t.Errorf("%s: image_url is not a data: URL: %q", where, u)
				}
			case map[string]any:
				for k := range u {
					if k != "url" && k != "detail" {
						t.Errorf("%s: image_url object has key %q: %v", where, k, u)
					}
				}
				s, _ := u["url"].(string)
				if _, ok := u["url"].(string); !ok || !fzNodeDataURL(s) {
					t.Errorf("%s: image_url object url is not a data: URL: %v", where, u)
				}
			default:
				t.Errorf("%s: image_url is %T, not a string or object", where, v)
			}
		case "image":
			src, ok := x["source"].(map[string]any)
			if !ok {
				t.Errorf("%s: image part has no source object: %v", where, x)
				return
			}
			for k := range src {
				if k != "type" && k != "media_type" && k != "data" {
					t.Errorf("%s: image source has key %q: %v", where, k, src)
				}
			}
			if src["type"] != "base64" {
				t.Errorf("%s: image source type is %v, not base64: %v", where, src["type"], src)
			}
			if _, ok := src["data"].(string); !ok {
				t.Errorf("%s: image source has no string data: %v", where, src)
			}
		case "tool_result":
			if inner, ok := x["content"]; ok {
				fzNodeCheckContent(t, where+".content", inner)
			}
		}
	default:
		t.Errorf("%s: part is a %T, not a string or object: %v", where, p, p)
	}
}

// fzNodeOnePromptShape is the /completions prompt contract: a string, a list of
// exactly one string, or a non-empty list of non-negative whole numbers.
func fzNodeOnePromptShape(v any) bool {
	switch p := v.(type) {
	case string:
		return true
	case []any:
		if len(p) == 0 {
			return false
		}
		if _, ok := p[0].(string); ok {
			return len(p) == 1
		}
		for _, e := range p {
			f, ok := e.(float64)
			if !ok || f < 0 || f != math.Trunc(f) {
				return false
			}
		}
		return true
	}
	return false
}

// fzNodeMessagesShape is the messages contract: a list of objects that each
// have a content field, which only an assistant turn that calls tools may omit.
func fzNodeMessagesShape(v any) bool {
	list, ok := v.([]any)
	if !ok {
		return false
	}
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return false
		}
		_, content := m["content"]
		calls := m["tool_calls"] != nil || m["function_call"] != nil
		if !content && (m["role"] != "assistant" || !calls) {
			return false
		}
	}
	return true
}

// FuzzLimitPeerRequest: what a peer's request keeps after the allow-list,
// kwargs cap, media rewrite and single-prompt check, and that a second pass
// has nothing left to do.
func FuzzLimitPeerRequest(f *testing.F) {
	old := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(old)

	const inline = "data:image/png;base64,AAAA"
	add := func(path uint8, raw string) { f.Add([]byte(raw), path) }

	// TestPeerFieldAllowList bodies, with the operator field and junk fields.
	junk := `"model":"ds","prompt_embeds":"x","guided_regex":"x","extra_body":{},"n":8,"repetition_penalty":1.1`
	add(0, `{`+junk+`,"messages":[],"add_generation_prompt":false,"continue_final_message":true,"prompt_logprobs":8,"return_token_ids":true,"logit_bias":{}}`)
	add(1, `{`+junk+`,"prompt":"hi","suffix":"x","echo":true,"system":"x"}`)
	add(2, `{`+junk+`,"messages":[],"system":"s","top_k":3,"thinking":{},"prompt_logprobs":8}`)
	// The 200 hostile field names of TestPeerFieldAllowList: control bytes and
	// long names stay out of the log and are all dropped.
	var manyFields []string
	for i := range 200 {
		manyFields = append(manyFields, fmt.Sprintf(`"field\u001b[31m%d%s":1`, i, strings.Repeat("x", 500)))
	}
	add(0, `{"model":"ds","messages":[],`+strings.Join(manyFields, ",")+`}`)

	// TestTemplateKwargs: scalars kept, lists and null dropped, denied names in
	// two cases dropped, a non-object value removed.
	add(0, `{"model":"ds","messages":[],"chat_template_kwargs":{"thinking":false,"budget":3,"mode":"fast","tools":[1],"nested":{"a":1},"none":null,"long":"`+
		strings.Repeat("x", 500)+`","chat_template":"{{1}}","Chat_Template":"{{2}}","tokenize":true}}`)
	add(0, `{"model":"ds","messages":[],"chat_template_kwargs":"x"}`)
	// More scalar entries than maxKwargs, and a key at maxKwargText.
	var manyKw strings.Builder
	for i := range maxKwargs + 4 {
		if i > 0 {
			manyKw.WriteByte(',')
		}
		fmt.Fprintf(&manyKw, `"k%d":%d`, i, i)
	}
	add(0, `{"model":"ds","messages":[],"chat_template_kwargs":{`+manyKw.String()+`}}`)
	add(0, `{"model":"ds","messages":[],"chat_template_kwargs":{"`+strings.Repeat("k", maxKwargText)+`":1,"`+
		strings.Repeat("k", maxKwargText+1)+`":1}}`)

	// TestPeerMedia: every part, on its path, plus media hidden deeper.
	for _, c := range []struct {
		path uint8
		part string
	}{
		{0, `{"type":"image_url","image_url":{"url":"` + inline + `","detail":"low"}}`},
		{0, `{"type":"input_image","image_url":"` + inline + `"}`},
		{2, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}`},
		{2, `{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}`},
		{0, `{"type":"image_url","image_url":{"url":"http://remote.test/a"}}`},
		{0, `{"type":"input_image","image_url":"http://remote.test/a"}`},
		{0, `{"type":"image_url","image_url":{"url":"file:///etc/remote.test"}}`},
		{2, `{"type":"image","source":{"type":"url","url":"http://remote.test/a"}}`},
		{0, `{"type":"video_url","video_url":{"url":"data:video/mp4;base64,remote.test"}}`},
		{0, `{"type":"audio_url","audio_url":{"url":"http://remote.test/a"}}`},
		{0, `{"type":"input_audio","input_audio":{"data":"remote.test","format":"wav"}}`},
		{0, `{"type":"file","file":{"file_id":"remote.test"}}`},
		{0, `{"image_url":{"url":"http://remote.test/a"}}`},
		{0, `{"type":"text","text":"hi","uuid":"x","image_url":{"url":"http://remote.test/a"}}`},
		{0, `{"type":"image_embeds","image_embeds":"remote.test"}`},
		{2, `{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"url","url":"http://remote.test/a"}}]}`},
		{0, `[{"type":"image_url","image_url":{"url":"http://remote.test/a"}}]`},
		// Media deeper than one level: tool_result in tool_result, with a bare
		// part as nested content, with only text, and with a scalar content.
		{2, `{"type":"tool_result","tool_use_id":"t","content":[{"type":"tool_result","tool_use_id":"t2","content":[` +
			`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},` +
			`{"type":"image_url","image_url":"http://remote.test/a"},` +
			`{"type":"text","text":"look"}]}]}`},
		{2, `{"type":"tool_result","tool_use_id":"t","content":{"type":"image_url","image_url":{"url":"http://remote.test/a"}}}`},
		{2, `{"type":"tool_result","tool_use_id":"t","content":"plain"}`},
		{2, `{"type":"tool_result","tool_use_id":"t","content":7}`},
		{0, `{"type":"text","text":"no type","cache_control":{"type":"ephemeral"}}`},
		{0, `{"type":"input_text","text":"a","image_url":"http://remote.test/a"}`},
		{0, `{"type":"output_text","text":"a","image_url":"http://remote.test/a"}`},
		{0, `{"type":"refusal","refusal":"no","image_url":"http://remote.test/a"}`},
		{0, `{"type":"thinking","thinking":"t","signature":"s","image_url":"http://remote.test/a"}`},
		{0, `{"type":"redacted_thinking","data":"d","image_url":"http://remote.test/a"}`},
		{0, `{"type":"tool_use","id":"i","name":"n","input":{},"cache_control":{},"image_url":"http://remote.test/a"}`},
	} {
		body := `{"model":"ds","max_tokens":4,"messages":[{"role":"user","content":[{"type":"text","text":"look"},` + c.part + `]}]}`
		add(c.path, body)
	}
	// System blocks and bare-part content get the same walk.
	add(2, `{"model":"ds","messages":[],"system":[{"type":"image","source":{"type":"url","url":"http://remote.test/a"}}]}`)
	add(2, `{"model":"ds","messages":[],"system":{"type":"image","source":{"type":"url","url":"http://remote.test/a"}}}`)
	add(2, `{"model":"ds","messages":[],"system":{"text":"bare text"}}`)
	add(2, `{"model":"ds","messages":[],"system":"plain"}`)
	add(0, `{"model":"ds","messages":[{"role":"user","content":{"type":"image","source":{"type":"url","url":"http://remote.test/a"}}}]}`)
	add(0, `{"model":"ds","messages":[{"role":"user","content":1}]}`)
	add(0, `{"model":"ds","messages":[{"role":"user","content":[[{"type":"image_url","image_url":"http://remote.test/a"}]]}]}`)

	// TestOnePrompt bodies.
	for _, prompt := range []string{
		`"one"`, `["one"]`, `[1,2,3]`, `["one","two"]`, `[[1,2],[3]]`, `[1,"two"]`, `[1.5]`, `[]`,
		`{"a":1}`, `7`, `null`, `[0,0]`, `[-1]`, `[1e2]`,
	} {
		add(1, `{"model":"ds","prompt":`+prompt+`}`)
	}
	add(1, `{"model":"ds"}`)

	// "messages" in shapes the media walk cannot read is refused; an assistant
	// turn that only calls tools may leave content out.
	add(0, `{"messages":"hello"}`)
	add(0, `{"messages":[1,"x",{"type":"image_url","image_url":"http://remote.test/a"}]}`)
	add(2, `{"messages":{"role":"user","content":"hi"}}`)
	add(0, `{"model":"ds"}`)
	add(0, `{"messages":[{"role":"user"}]}`)
	add(0, `{"messages":[{"role":"user","tool_calls":[{}]}]}`)
	add(0, `{"messages":[{"role":"assistant"}]}`)
	add(0, `{"messages":[{"role":"assistant","tool_calls":[{}]}]}`)
	add(0, `{"messages":[{"role":"assistant","content":null,"function_call":{}}]}`)

	f.Fuzz(func(t *testing.T, raw []byte, pathIndex uint8) {
		body, pe := decodeRequest(raw)
		if pe != nil {
			t.Skip("not a JSON object")
		}
		path := fzNodePaths[int(pathIndex)%len(fzNodePaths)]
		before := make(map[string]bool, len(body))
		for k := range body {
			before[k] = true
		}
		wantRefusal := ""
		if path == "/completions" {
			if !fzNodeOnePromptShape(body["prompt"]) {
				wantRefusal = msgOnePrompt
			}
		} else if !fzNodeMessagesShape(body["messages"]) {
			wantRefusal = msgBadMessages
		}
		n := &Node{cfg: Config{PeerFields: []string{"repetition_penalty"}}}
		dropped, _, pe := n.limitPeerRequest(path, body)
		if pe != nil {
			if wantRefusal == "" || pe.status != 400 || pe.msg != wantRefusal {
				t.Fatalf("%s: refused with %+v (%q), want %q", path, pe, pe.msg, wantRefusal)
			}
			return
		}
		if wantRefusal != "" {
			t.Fatalf("%s: passed, want the refusal %q: %s", path, wantRefusal, raw)
		}

		out, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal after limitPeerRequest: %v", err)
		}

		// Every top-level key left is allowed, and every key taken out is named.
		droppedSet := make(map[string]bool, len(dropped))
		for _, d := range dropped {
			droppedSet[d] = true
		}
		for k := range body {
			if k != "repetition_penalty" && !peerFields[path][k] {
				t.Errorf("%s: key %q left in the body is not allowed", path, k)
			}
		}
		for k := range before {
			if _, still := body[k]; !still && !droppedSet[k] {
				t.Errorf("%s: key %q was removed but is not named in dropped %v", path, k, dropped)
			}
		}

		// chat_template_kwargs, if left, is a small object of scalars.
		if v, ok := body["chat_template_kwargs"]; ok {
			kw, ok := v.(map[string]any)
			if !ok {
				t.Errorf("%s: chat_template_kwargs left as %T", path, v)
			} else {
				if len(kw) > maxKwargs {
					t.Errorf("%s: %d chat_template_kwargs entries, max %d", path, len(kw), maxKwargs)
				}
				for k, e := range kw {
					if len(k) > maxKwargText {
						t.Errorf("%s: chat_template_kwargs key %d bytes, max %d", path, len(k), maxKwargText)
					}
					switch strings.ToLower(k) {
					case "chat_template", "tokenize":
						t.Errorf("%s: chat_template_kwargs kept denied key %q", path, k)
					}
					switch x := e.(type) {
					case bool, float64:
					case string:
						if len(x) > maxKwargText {
							t.Errorf("%s: chat_template_kwargs[%q] string is %d bytes, max %d", path, k, len(x), maxKwargText)
						}
					default:
						t.Errorf("%s: chat_template_kwargs[%q] is %T, not a scalar", path, k, e)
					}
				}
			}
		}

		if path == "/completions" {
			if !fzNodeOnePromptShape(body["prompt"]) {
				t.Errorf("%s: prompt left as %#v", path, body["prompt"])
			}
		} else {
			// Media in system and in the content of every message object.
			if sys, ok := body["system"]; ok {
				fzNodeCheckContent(t, "system", sys)
			}
			if !fzNodeMessagesShape(body["messages"]) {
				t.Fatalf("%s: messages left as %#v", path, body["messages"])
			}
			for i, m := range body["messages"].([]any) {
				fzNodeCheckContent(t, fmt.Sprintf("messages[%d].content", i), m.(map[string]any)["content"])
			}
		}

		// A second pass has nothing to drop, replace or change.
		dropped2, replaced2, pe2 := n.limitPeerRequest(path, body)
		if pe2 != nil || len(dropped2) != 0 || replaced2 != 0 {
			t.Errorf("%s: second pass did work: dropped=%v replaced=%d pe=%+v", path, dropped2, replaced2, pe2)
		}
		out2, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal after second limitPeerRequest: %v", err)
		}
		if !bytes.Equal(out, out2) {
			t.Errorf("%s: second pass changed the JSON:\n  %s\n  %s", path, out, out2)
		}
	})
}

// ---------------------------------------------------------------------------
// FuzzReadInferRequest

// fzNodeChunkReader hands out at most n bytes per Read.
type fzNodeChunkReader struct {
	b []byte
	n int
}

func (r *fzNodeChunkReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	k := min(r.n, len(p), len(r.b))
	copy(p[:k], r.b[:k])
	r.b = r.b[k:]
	return k, nil
}

// fzNodeReadOnce reads data through a fresh gate and hold. maxRead <= 0 reads
// as much as the caller's buffer takes per Read.
func fzNodeReadOnce(data []byte, maxRead int, budget int64) (inferReq, *requestGate, *bodyHold, error) {
	g := &requestGate{budget: budget}
	h := &bodyHold{gate: g}
	var r io.Reader
	if maxRead <= 0 {
		r = bytes.NewReader(data)
	} else {
		r = &fzNodeChunkReader{b: data, n: maxRead}
	}
	req, err := readInferRequest(r, h)
	return req, g, h, err
}

func fzNodeErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fzNodeNeededHold is the buffer size readLine must grow to for data: to the
// first newline (including it), or, with no newline, to the size after which
// the next read finds the end. It is the capacity the byte budget must cover.
func fzNodeNeededHold(data []byte) int64 {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		need := int64(firstReadBuf)
		for need < int64(i+1) && need < maxRequest {
			need = min(2*need, maxRequest)
		}
		return need
	}
	need := int64(firstReadBuf)
	for need <= int64(len(data)) && need < maxRequest {
		need = min(2*need, maxRequest)
	}
	return need
}

// FuzzReadInferRequest: reading one request line from a peer's stream under a
// byte budget, whatever chunk sizes the stream hands us.
func FuzzReadInferRequest(f *testing.F) {
	line := func(path, extra string) string {
		return `{"path":"` + path + `","body":{"model":"ds","messages":[]}` + extra + "}\n"
	}
	bigBody := `{"model":"ds","messages":[{"role":"user","content":"` + strings.Repeat("x", 5000) + `"}]}`
	add := func(data string, chunk uint8, kiB uint16) { f.Add([]byte(data), chunk, kiB) }

	// One valid request per path.
	add(line("/chat/completions", ""), 0, 4096)
	add(`{"path":"/completions","body":{"model":"ds","prompt":"hi"}}`+"\n", 7, 4096)
	add(`{"path":"/messages","body":{"model":"ds","messages":[],"system":"s"}}`+"\n", 255, 4096)
	// With E2EE headers and queue fields.
	add(`{"job":"j1","path":"/chat/completions","body":{"model":"ds","messages":[]},"wait_ms":100,"progress":true,"headers":{"x-bitllm-e2ee":"v2","x-accept":"json"}}`+"\n", 3, 4096)
	// A job id at maxJobID and one byte over it (dropped).
	add(`{"job":"`+strings.Repeat("a", maxJobID)+`","path":"/chat/completions","body":{}}`+"\n", 5, 4096)
	add(`{"job":"`+strings.Repeat("a", maxJobID+1)+`","path":"/chat/completions","body":{}}`+"\n", 5, 4096)
	// Unknown path.
	add(`{"path":"/models","body":{}}`+"\n", 2, 4096)
	// No newline: the stream ends before the request does.
	add(`{"path":"/messages","body":{}}`, 4, 4096)
	// Two lines: only the first is the request.
	add(`{"path":"/completions","body":{"model":"ds","prompt":"a"}}`+"\n"+`{"path":"/messages","body":{}}`+"\n", 6, 4096)
	// A body larger than firstReadBuf, read in small and in large chunks.
	add(`{"path":"/chat/completions","body":`+bigBody+`}`+"\n", 255, 4096)
	add(`{"path":"/chat/completions","body":`+bigBody+`}`+"\n", 0, 4096)
	// Budgets too small for the line: smaller than the first buffer, and enough
	// for the first buffer but not for the next growth.
	add(`{"path":"/chat/completions","body":{}}`+"\n", 9, 3)
	add(`{"path":"/chat/completions","body":{}}`+"\n", 9, 0)
	add(`{"path":"/chat/completions","body":`+bigBody+`}`+"\n", 12, 10)

	f.Fuzz(func(t *testing.T, data []byte, chunk uint8, budgetKiB uint16) {
		budget := int64(budgetKiB) << 10
		req, g, h, err := fzNodeReadOnce(data, int(chunk)+1, budget)
		held := g.bytes
		h.release()
		if g.bytes != 0 || h.n != 0 {
			t.Errorf("after release the gate holds %d bytes (hold %d), want 0", g.bytes, h.n)
		}

		// A budget that cannot cover the buffer readLine must grow to has to
		// answer errBodyBudget.
		available := budget - budget/4 // a bodyHold's default share for a stranger
		if available < fzNodeNeededHold(data) && !errors.Is(err, errBodyBudget) {
			t.Errorf("budget %d (available %d, need %d): err = %v, want %v", budget, available, fzNodeNeededHold(data), err, errBodyBudget)
		}

		if err == nil {
			if !inferPaths[req.Path] {
				t.Errorf("success with path %q outside inferPaths", req.Path)
			}
			if len(req.Job) > maxJobID {
				t.Errorf("success with job id of %d bytes, max %d", len(req.Job), maxJobID)
			}
			if len(req.Body) > 0 && !json.Valid(req.Body) {
				t.Errorf("success with body that is not valid JSON: %q", req.Body)
			}
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				t.Fatalf("success on input with no newline: %q", data)
			}
			if held != int64(len(req.Body)) {
				t.Errorf("gate holds %d bytes, body is %d bytes", held, len(req.Body))
			}
			var want inferReq
			if err := json.Unmarshal(data[:i+1], &want); err != nil {
				t.Fatalf("our json.Unmarshal of the first line failed: %v", err)
			}
			if len(want.Job) > maxJobID {
				want.Job = ""
			}
			if !reflect.DeepEqual(req, want) {
				t.Errorf("request %+v, want first line alone %+v", req, want)
			}
		}

		// The same bytes read with a large buffer must give the same result.
		req2, g2, h2, err2 := fzNodeReadOnce(data, 0, budget)
		h2.release()
		if g2.bytes != 0 || h2.n != 0 {
			t.Errorf("second read: after release the gate holds %d bytes (hold %d), want 0", g2.bytes, h2.n)
		}
		if fzNodeErrText(err) != fzNodeErrText(err2) {
			t.Errorf("error depends on chunk size: %q vs %q", fzNodeErrText(err), fzNodeErrText(err2))
		}
		if !reflect.DeepEqual(req, req2) {
			t.Errorf("request depends on chunk size: %+v vs %+v", req, req2)
		}
	})
}

// ---------------------------------------------------------------------------
// FuzzCleanUpstreamMsg

func fzNodeWordByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func fzNodeLetter(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func fzNodeSchemeByte(c byte) bool {
	return fzNodeLetter(c) || '0' <= c && c <= '9' || c == '+' || c == '.' || c == '-'
}

// fzNodeURLStopByte reports whether a byte ends a URL's host as the cleaner
// sees it: whitespace, a quote, angle brackets or a backslash.
func fzNodeURLStopByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\f', '\r', '"', '\'', '<', '>', '\\':
		return true
	}
	return false
}

// fzNodeHasSchemeURL scans for "scheme://host": letters/digits/+.- before
// "://" with at least one letter, and at least one byte after it that is not a
// stop byte. With allowEnd, a hit that runs to the end of s is not reported.
func fzNodeHasSchemeURL(s string, allowEnd bool) bool {
	for i := 0; i+3 < len(s); i++ {
		if s[i] != ':' || s[i+1] != '/' || s[i+2] != '/' {
			continue
		}
		j := i
		letter := false
		for j > 0 && fzNodeSchemeByte(s[j-1]) {
			j--
			if fzNodeLetter(s[j]) {
				letter = true
			}
		}
		if !letter || fzNodeURLStopByte(s[i+3]) {
			continue
		}
		k := i + 3
		for k < len(s) && !fzNodeURLStopByte(s[k]) {
			k++
		}
		if !allowEnd || k != len(s) {
			return true
		}
	}
	return false
}

// fzNodeHasIPv4 scans for four dotted 1-3 digit octets bounded by non-word bytes.
// With allowEnd, a hit that ends at the end of s is not reported.
func fzNodeHasIPv4(s string, allowEnd bool) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		if i > 0 && fzNodeWordByte(s[i-1]) {
			continue
		}
		j := i
		octets := 0
		for octets < 4 {
			n := 0
			for n < 3 && j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
				n++
			}
			if n == 0 {
				break
			}
			octets++
			if octets == 4 {
				break
			}
			if j >= len(s) || s[j] != '.' {
				break
			}
			j++
		}
		if octets == 4 && (j == len(s) || !fzNodeWordByte(s[j])) {
			if !allowEnd || j != len(s) {
				return true
			}
		}
	}
	return false
}

// fzNodeHasLocalhost scans for the whole word localhost, any ASCII case. With
// allowEnd, a word that reaches the end of s is not reported.
func fzNodeHasLocalhost(s string, allowEnd bool) bool {
	const word = "localhost"
	for i := 0; i+len(word) <= len(s); i++ {
		if i > 0 && fzNodeWordByte(s[i-1]) {
			continue
		}
		ok := true
		for k := range len(word) {
			c := s[i+k]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != word[k] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if i+len(word) == len(s) || !fzNodeWordByte(s[i+len(word)]) {
			if !allowEnd || i+len(word) != len(s) {
				return true
			}
		}
	}
	return false
}

// FuzzCleanUpstreamMsg: an upstream's refusal as a peer may read it: capped,
// UTF-8 if it was, free of URLs and hosts, and stable when cleaned again.
func FuzzCleanUpstreamMsg(f *testing.F) {
	for _, seed := range []string{
		`{"error":"bad org/model at http://10.0.0.5:8000/v1/x see /opt/models/secret and C:\models\x or 10.0.0.5:9000"}`,
		`traceback at /opt/models/secret key sk-abc`,
		strings.Repeat("too long ", 400),
		`dial tcp 127.0.0.1:1234: connect: connection refused`,
		`upstream [::1]:8000 said http://[::1]:8000/v1/chat is down; fe80::1 unreachable`,
		`/v1/a,b)c]/secret?key=sk-abc`,
		`X-Forwarded-For: 2001:db8::1 and 10.1.2.3:443; host localhost:8080`,
		`C:\models\x missing, \\server\share\file unreadable, /var/run/x.sock gone`,
		`LocalHost and LOCALHOST and localhostx and xlocalhost and localhost_x`,
		strings.Repeat("x", 1100),
		strings.Repeat("é", 600),
		strings.Repeat("€", 400),
		strings.Repeat("a", 1023) + "é",
		strings.Repeat("a", 1022) + "€",
		// A word split by the cap becomes a whole word at the cut.
		strings.Repeat(" ", 1016) + "1.2.3.25a",
		strings.Repeat(" ", 1015) + "localhostx",
		// An address in the middle of a long message is still removed.
		strings.Repeat("x", 100) + " http://10.0.0.5:8000/v1 refused by localhost " + strings.Repeat("y", 1100),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, msg string) {
		out := cleanUpstreamMsg(msg)
		if len(out) > maxPeerErrMsg {
			t.Errorf("cleaned message is %d bytes, max %d", len(out), maxPeerErrMsg)
		}
		if !utf8.ValidString(msg) {
			return // the host properties below are stated for valid text
		}
		// A URL goes as a whole, whatever its host and path hold: "]", "," and
		// ")" end a path but not a URL, so what follows them must go too.
		tail := strings.Map(func(r rune) rune {
			if r < utf8.RuneSelf && fzNodeURLStopByte(byte(r)) {
				return -1
			}
			return r
		}, msg)
		if got := cleanUpstreamMsg("see http://h" + tail + " now"); got != "see [removed] now" {
			t.Errorf("part of the URL http://h%s is left: %q", tail, got)
		}
		if !utf8.ValidString(out) {
			t.Errorf("valid UTF-8 became invalid: %q", out)
		}
		// The cleaner cuts only a message over maxPeerErrMsg bytes, and trimming
		// an incomplete rune at the cut drops at most utf8.UTFMax-1 bytes, so a
		// cut result always lands in the last utf8.UTFMax bytes. Only there can
		// the cut itself expose a whole word, so only there is a hit ending at
		// the very end allowed; every earlier hit is still a failure.
		cut := len(out) > maxPeerErrMsg-utf8.UTFMax
		if fzNodeHasSchemeURL(out, cut) {
			t.Errorf("a scheme://host is left: %q", out)
		}
		if fzNodeHasIPv4(out, cut) {
			t.Errorf("a dotted IPv4 address is left: %q", out)
		}
		if fzNodeHasLocalhost(out, cut) {
			t.Errorf("localhost is left standing on its own: %q", out)
		}
		if !cut {
			if again := cleanUpstreamMsg(out); again != out {
				t.Errorf("clean is not idempotent: %q then %q", out, again)
			}
		}
	})
}
