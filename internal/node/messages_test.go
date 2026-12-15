package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
)

// A Claude Code shaped request: system blocks, a tool call and its result
// (with a picture), thinking from an earlier turn, and tools of both kinds.
const messagesRequest = `{
 "model": "phala/deepseek-v4.1-flash-1017-uncensored", "max_tokens": 4096, "stream": true,
 "temperature": 0.5, "stop_sequences": ["STOP"], "metadata": {"user_id": "u-123"},
 "thinking": {"type": "enabled", "budget_tokens": 2000},
 "system": [{"type": "text", "text": "You are a coding agent.", "cache_control": {"type": "ephemeral"}}, {"type": "text", "text": "Be brief."}],
 "messages": [
  {"role": "user", "content": [{"type": "text", "text": "<reminder>"}, {"type": "text", "text": "read a.txt"}]},
  {"role": "system", "content": [{"type": "text", "text": "# Environment", "cache_control": {"type": "ephemeral"}}]},
  {"role": "assistant", "content": [
    {"type": "thinking", "thinking": "private-thought", "signature": ""},
    {"type": "text", "text": "Reading."},
    {"type": "tool_use", "id": "call_1", "name": "Read", "input": {"path": "a.txt", "limit": 10}}]},
  {"role": "user", "content": [
    {"type": "tool_result", "tool_use_id": "call_1", "content": [{"type": "text", "text": "file-body"}, {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "QUJD"}}]},
    {"type": "text", "text": "now <fix> it"}]},
  {"role": "assistant", "content": [{"type": "tool_use", "id": "call_2", "name": "Bash", "input": {"command": "ls"}}]},
  {"role": "system", "content": "a note that arrives before the result"},
  {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_2", "content": "a.txt", "is_error": false}, {"type": "text", "text": "thanks"}]}
 ],
 "tools": [
  {"name": "Read", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}},
  {"type": "web_search_20250305", "name": "web_search"}],
 "tool_choice": {"type": "any", "disable_parallel_tool_use": true}
}`

func TestMessagesToChat(t *testing.T) {
	t.Parallel()
	raw, err := messagesToChat([]byte(messagesRequest))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private-thought") || strings.Contains(string(raw), "u-123") || strings.Contains(string(raw), "budget_tokens") {
		t.Fatalf("thinking, metadata or the thinking budget crossed: %s", raw)
	}
	if !strings.Contains(string(raw), "now <fix> it") {
		t.Fatalf("text was HTML-escaped: %s", raw)
	}
	var got struct {
		Model         string
		MaxTokens     int `json:"max_tokens"`
		Stream        bool
		Stop          []string
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		Messages []struct {
			Role       string
			Content    any
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string
				Type     string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		Tools []struct {
			Type     string
			Function struct {
				Name, Description string
				Parameters        map[string]any
			}
		}
		ToolChoice        any   `json:"tool_choice"`
		ParallelToolCalls *bool `json:"parallel_tool_calls"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != teeModel || got.MaxTokens != 4096 || !got.Stream || !got.StreamOptions.IncludeUsage || len(got.Stop) != 1 || got.Stop[0] != "STOP" {
		t.Fatalf("top-level fields: %s", raw)
	}
	type want struct {
		role, content, callID, call string
	}
	wants := []want{
		{"system", "You are a coding agent.\n\nBe brief.", "", ""},
		{"user", "<reminder>\n\nread a.txt", "", ""},
		{"system", "# Environment", "", ""},
		{"assistant", "Reading.", "", `Read {"limit":10,"path":"a.txt"}`},
		{"tool", "file-body\n[the picture this tool returned follows in the next message]", "call_1", ""},
		{"user", "", "", ""}, // parts: the picture, then the text
		{"assistant", "<nil>", "", `Bash {"command":"ls"}`},
		{"tool", "a.txt", "call_2", ""},
		{"system", "a note that arrives before the result", "", ""}, // after the result it would have split from its call
		{"user", "thanks", "", ""},
	}
	if len(got.Messages) != len(wants) {
		t.Fatalf("%d messages, want %d: %s", len(got.Messages), len(wants), raw)
	}
	for i, w := range wants {
		m := got.Messages[i]
		call := ""
		if len(m.ToolCalls) == 1 {
			call = m.ToolCalls[0].Function.Name + " " + m.ToolCalls[0].Function.Arguments
			if m.ToolCalls[0].Type != "function" || m.ToolCalls[0].ID == "" {
				t.Fatalf("message %d: tool call %+v", i, m.ToolCalls[0])
			}
		}
		if m.Role != w.role || m.ToolCallID != w.callID || call != w.call {
			t.Fatalf("message %d: %+v, want %+v", i, m, w)
		}
		if i == 5 {
			parts, _ := m.Content.([]any)
			if len(parts) != 2 {
				t.Fatalf("message 5 parts: %v", m.Content)
			}
			img, _ := parts[0].(map[string]any)["image_url"].(map[string]any)
			if img["url"] != "data:image/png;base64,QUJD" || parts[1].(map[string]any)["text"] != "now <fix> it" {
				t.Fatalf("message 5 parts: %v", parts)
			}
			continue
		}
		if c := fmt.Sprint(m.Content); c != w.content {
			t.Fatalf("message %d content %q, want %q", i, c, w.content)
		}
	}
	if len(got.Tools) != 1 || got.Tools[0].Type != "function" || got.Tools[0].Function.Name != "Read" ||
		got.Tools[0].Function.Description != "Read a file" || got.Tools[0].Function.Parameters["type"] != "object" {
		t.Fatalf("tools: %+v", got.Tools)
	}
	if got.ToolChoice != "required" || got.ParallelToolCalls == nil || *got.ParallelToolCalls {
		t.Fatalf("tool choice %v, parallel %v", got.ToolChoice, got.ParallelToolCalls)
	}

	for _, bad := range []string{`[]`, `{"model":"m"}`, `{"model":"m","messages":[]}`, `{"model":"m","messages":[{"role":"tool","content":"x"}]}`} {
		if _, err := messagesToChat([]byte(bad)); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
}

// events reads an Anthropic SSE stream into its events, checking that each
// "event:" line names the type its data carries.
func events(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range strings.Split(strings.TrimSpace(s), "\n\n") {
		name, data, ok := strings.Cut(ev, "\n")
		if !ok || !strings.HasPrefix(name, "event: ") || !strings.HasPrefix(data, "data: ") {
			t.Fatalf("not an event: %q", ev)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &doc); err != nil {
			t.Fatalf("event data: %v in %q", err, ev)
		}
		if doc["type"] != strings.TrimPrefix(name, "event: ") {
			t.Fatalf("event %q carries type %v", name, doc["type"])
		}
		out = append(out, doc)
	}
	return out
}

// A chat stream as an SGLang server sends it: reasoning, then text, then two
// tool calls in pieces, the finish, the usage, [DONE].
const sglangToolStream = `data: {"id":"req_1","choices":[{"index":0,"delta":{"reasoning_content":null,"role":"assistant","content":""},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"reasoning_content":"Let me "},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"reasoning_content":"think."},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"reasoning_content":null,"content":"I'll "},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"reasoning_content":null,"content":"check."},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"id":"call_a","index":0,"type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"id":null,"index":0,"type":"function","function":{"name":null,"arguments":"{\"city\": "}}]},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"id":null,"index":0,"type":"function","function":{"name":null,"arguments":"\"Paris\"}"}}]},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"id":"call_b","index":1,"type":"function","function":{"name":"get_weather","arguments":"{\"city\": \"Rome\"}"}}]},"finish_reason":null}]}

data: {"id":"req_1","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null},"finish_reason":"tool_calls"}]}

data: {"id":"req_1","choices":[],"usage":{"prompt_tokens":300,"completion_tokens":49,"prompt_tokens_details":{"cached_tokens":256}}}

data: [DONE]

`

func TestMessagesStream(t *testing.T) {
	t.Parallel()
	// The stream arrives in arbitrary pieces; the events must not depend on where it is cut.
	for _, step := range []int{1, 7, 64, len(sglangToolStream)} {
		rec := httptest.NewRecorder()
		m := &messagesWriter{ResponseWriter: rec, stream: true, model: teeModel}
		for i := 0; i < len(sglangToolStream); i += step {
			if _, err := m.Write([]byte(sglangToolStream[i:min(i+step, len(sglangToolStream))])); err != nil {
				t.Fatal(err)
			}
		}
		m.end() // nothing more: [DONE] already closed the message
		evs := events(t, rec.Body.String())
		var kinds []string
		var thinking, text string
		args := map[float64]string{}
		for _, e := range evs {
			kind := e["type"].(string)
			switch kind {
			case "content_block_start":
				b := e["content_block"].(map[string]any)
				kind += ":" + b["type"].(string)
				if b["type"] == "tool_use" {
					kind += ":" + b["id"].(string) + ":" + b["name"].(string)
				}
			case "content_block_delta":
				d := e["delta"].(map[string]any)
				switch d["type"] {
				case "thinking_delta":
					thinking += d["thinking"].(string)
				case "text_delta":
					text += d["text"].(string)
				case "input_json_delta":
					args[e["index"].(float64)] += d["partial_json"].(string)
				}
				continue
			}
			kinds = append(kinds, kind)
		}
		want := "message_start content_block_start:thinking content_block_stop content_block_start:text content_block_stop " +
			"content_block_start:tool_use:call_a:get_weather content_block_stop content_block_start:tool_use:call_b:get_weather content_block_stop " +
			"message_delta message_stop"
		if got := strings.Join(kinds, " "); got != want {
			t.Fatalf("step %d: events\n got %s\nwant %s", step, got, want)
		}
		if thinking != "Let me think." || text != "I'll check." || args[2] != `{"city": "Paris"}` || args[3] != `{"city": "Rome"}` {
			t.Fatalf("step %d: thinking %q text %q args %v", step, thinking, text, args)
		}
		start := evs[0]["message"].(map[string]any)
		if start["id"] != "req_1" || start["model"] != teeModel || start["role"] != "assistant" {
			t.Fatalf("message_start: %v", start)
		}
		end := evs[len(evs)-2]
		usage := end["usage"].(map[string]any)
		if end["delta"].(map[string]any)["stop_reason"] != "tool_use" || usage["input_tokens"] != 44.0 ||
			usage["cache_read_input_tokens"] != 256.0 || usage["output_tokens"] != 49.0 {
			t.Fatalf("message_delta: %v", end)
		}
	}

	// Other servers repeat the id and name on every piece, or send no index
	// at all: each call is still one block. Pieces of an earlier call after a
	// later one started have nowhere to go, and the answer is refused.
	piece := func(call string) string {
		return `data: {"id":"r","choices":[{"index":0,"delta":{"tool_calls":[` + call + `]},"finish_reason":null}]}` + "\n\n"
	}
	for name, c := range map[string]struct {
		in   string
		want []string // arguments per tool block; nil: refused
	}{
		"id and name repeated": {piece(`{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":"}}`) + piece(`{"index":0,"id":"a","function":{"name":"f","arguments":"1}"}}`), []string{`{"x":1}`}},
		"no index":             {piece(`{"id":"a","function":{"name":"f","arguments":"{\"x\":"}}`) + piece(`{"function":{"arguments":"1}"}}`) + piece(`{"id":"b","function":{"name":"g","arguments":"{}"}}`), []string{`{"x":1}`, `{}`}},
		"two calls in a piece": {piece(`{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}},{"index":1,"id":"b","function":{"name":"g","arguments":"{}"}}`), []string{`{}`, `{}`}},
		"interleaved":          {piece(`{"index":0,"id":"a","function":{"name":"f","arguments":"{"}}`) + piece(`{"index":1,"id":"b","function":{"name":"g","arguments":"{"}}`) + piece(`{"index":0,"function":{"arguments":"}"}}`), nil},
	} {
		rec := httptest.NewRecorder()
		m := &messagesWriter{ResponseWriter: rec, stream: true, model: teeModel}
		_, err := m.Write([]byte(c.in + "data: [DONE]\n\n"))
		if c.want == nil {
			if err == nil || m.bad == nil {
				t.Fatalf("%s: accepted: %s", name, rec.Body)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var args []string
		starts := 0
		for _, e := range events(t, rec.Body.String()) {
			switch e["type"] {
			case "content_block_start":
				b := e["content_block"].(map[string]any)
				if b["id"] == "" || b["name"] == "" {
					t.Fatalf("%s: a tool block without id or name: %v", name, b)
				}
				starts++
				args = append(args, "")
			case "content_block_delta":
				args[len(args)-1] += e["delta"].(map[string]any)["partial_json"].(string)
			}
		}
		if starts != len(c.want) || fmt.Sprint(args) != fmt.Sprint(c.want) {
			t.Fatalf("%s: %d blocks with arguments %q, want %q", name, starts, args, c.want)
		}
	}

	// A stream that ends without [DONE] is still closed as a whole message.
	rec := httptest.NewRecorder()
	m := &messagesWriter{ResponseWriter: rec, stream: true, model: teeModel}
	m.Write([]byte("data: {\"id\":\"r\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"length\"}]}\n\n"))
	m.end()
	m.end()
	evs := events(t, rec.Body.String())
	if n := len(evs); n != 6 || evs[n-1]["type"] != "message_stop" || evs[n-2]["delta"].(map[string]any)["stop_reason"] != "max_tokens" {
		t.Fatalf("cut stream: %v", evs)
	}

	// An error event from the model server reaches the client as an Anthropic error.
	rec = httptest.NewRecorder()
	m = &messagesWriter{ResponseWriter: rec, stream: true, model: teeModel}
	m.Write([]byte("data: {\"error\":{\"message\":\"out of memory\"}}\n\ndata: [DONE]\n\n"))
	evs = events(t, rec.Body.String())
	if len(evs) != 1 || evs[0]["type"] != "error" || evs[0]["error"].(map[string]any)["message"] != "out of memory" {
		t.Fatalf("error stream: %v", evs)
	}
}

func TestChatToMessage(t *testing.T) {
	t.Parallel()
	out, err := chatToMessage([]byte(`{"id":"req_9","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant",
		"content":"On it.","reasoning_content":"hmm","tool_calls":[
		 {"id":"c1","type":"function","function":{"name":"Bash","arguments":"{\"command\": \"ls <dir>\"}"}},
		 {"id":"c2","type":"function","function":{"name":"Bash","arguments":"not json"}}]}}],
		"usage":{"prompt_tokens":10,"completion_tokens":4}}`), teeModel)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ID, Type, Role, Model string
		StopReason            string `json:"stop_reason"`
		Content               []struct {
			Type, Text, Thinking, ID, Name string
			Input                          map[string]any
		}
		Usage map[string]float64
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "req_9" || got.Type != "message" || got.Role != "assistant" || got.Model != teeModel || got.StopReason != "tool_use" ||
		got.Usage["input_tokens"] != 10 || got.Usage["output_tokens"] != 4 {
		t.Fatalf("message: %s", out)
	}
	c := got.Content
	if len(c) != 4 || c[0].Type != "thinking" || c[0].Thinking != "hmm" || c[1].Text != "On it." ||
		c[2].Type != "tool_use" || c[2].ID != "c1" || c[2].Input["command"] != "ls <dir>" ||
		c[3].Input == nil || len(c[3].Input) != 0 {
		t.Fatalf("content: %s", out)
	}
	if out, _ := chatToMessage([]byte(`{"id":"r","choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`), "m"); !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("plain answer: %s", out)
	}
	if _, err := chatToMessage([]byte(`{"error":"x"}`), "m"); err == nil {
		t.Fatal("a non-answer was accepted")
	}
}

// TestSealedMessagesEndToEnd: an Anthropic request for a sealed model crosses
// the serving peer as a sealed chat request, and comes back as a message.
func TestSealedMessagesEndToEnd(t *testing.T) {
	fakeReports(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up, seen := teeUpstream(t)
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", E2EEOnly: true, Models: map[string]string{teeModel: teeModel}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	deadline := time.Now().Add(20 * time.Second)
	for len(client.candidates(protocol.SealedPrefix+teeModel)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client never discovered the server's model")
		}
		time.Sleep(100 * time.Millisecond)
	}

	for _, stream := range []bool{false, true} {
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"model":%q,"stream":%v,"max_tokens":64,"system":[{"type":"text","text":"secret-sys"}],"messages":[{"role":"user","content":[{"type":"text","text":"secret-question"}]}]}`, teeModel, stream)
		client.Gateway().ServeHTTP(w, gwReq("POST", "/v1/messages", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("stream=%v: %d %s", stream, w.Code, w.Body)
		}
		if h := w.Header().Get("X-BitLLM-TEE"); !strings.HasPrefix(h, "verified;") {
			t.Fatalf("stream=%v: X-BitLLM-TEE %q", stream, h)
		}
		var text, stop string
		var in, out float64
		if stream {
			for _, e := range events(t, w.Body.String()) {
				switch e["type"] {
				case "content_block_delta":
					s, _ := e["delta"].(map[string]any)["text"].(string)
					text += s
				case "message_delta":
					stop, _ = e["delta"].(map[string]any)["stop_reason"].(string)
					u := e["usage"].(map[string]any)
					in, out = u["input_tokens"].(float64), u["output_tokens"].(float64)
				}
			}
		} else {
			var msg struct {
				Type       string
				StopReason string `json:"stop_reason"`
				Content    []struct{ Type, Text string }
				Usage      map[string]float64
			}
			if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil || msg.Type != "message" || len(msg.Content) != 1 {
				t.Fatalf("answer: %v %s", err, w.Body)
			}
			text, stop, in, out = msg.Content[0].Text, msg.StopReason, msg.Usage["input_tokens"], msg.Usage["output_tokens"]
		}
		if text != "you said: secret-sys | secret-question" || stop != "end_turn" || in != 5 || out != 3 {
			t.Fatalf("stream=%v: text %q stop %q usage %v/%v: %s", stream, text, stop, in, out, w.Body)
		}
	}
	if len(*seen) != 2 {
		t.Fatalf("upstream got %d requests", len(*seen))
	}
	for _, b := range *seen {
		if strings.Contains(b, "secret") {
			t.Fatalf("the server saw plaintext: %s", b)
		}
	}

	// A request that cannot be turned into chat is refused in Anthropic's error shape.
	w := httptest.NewRecorder()
	client.Gateway().ServeHTTP(w, gwReq("POST", "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[]}`, teeModel))))
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"type":"error"`) {
		t.Fatalf("bad request: %d %s", w.Code, w.Body)
	}
}
