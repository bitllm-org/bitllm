package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Anthropic Messages for models behind a TEE.
//
// E2EE v2 and v2.1 define sealed fields for OpenAI chat completions only, and
// a TEE gateway refuses a sealed request on any other route. So for a sealed
// model the gateway turns a /v1/messages request into a chat completions
// request before sealing it, and turns the opened chat answer back into
// Messages shape for the local client. The serving peer and the TEE see a chat
// request either way. This is what lets Claude Code use a sealed model.
//
// What the encryption leaves readable stays readable here too. Under E2EE v2
// that is tool definitions and the name and arguments of each tool call. Under
// v2.1 the arguments are sealed, and only definitions and names are readable.
// Message text, tool results, the system prompt and the answer are sealed
// under both.

// messagesToChat turns an Anthropic Messages request into an OpenAI chat
// completions request for the same model.
func messagesToChat(raw []byte) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var in map[string]any
	if err := d.Decode(&in); err != nil || in == nil {
		return nil, errors.New("bad json")
	}
	out := map[string]any{}
	for _, k := range []string{"model", "max_tokens", "temperature", "top_p", "stream"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	if v, ok := in["stop_sequences"]; ok {
		out["stop"] = v
	}
	if stream, _ := in["stream"].(bool); stream {
		out["stream_options"] = map[string]any{"include_usage": true}
	}

	var msgs []any
	if sys := blocksText(in["system"]); sys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	list, ok := in["messages"].([]any)
	if !ok || len(list) == 0 {
		return nil, errors.New("messages must be a non-empty list")
	}
	var held []any // system turns waiting for the tool results that must come first
	for i, m := range list {
		msg, _ := m.(map[string]any)
		switch role, _ := msg["role"].(string); role {
		case "user":
			results, rest := userToChat(msg["content"])
			msgs = append(append(append(msgs, results...), held...), rest...)
			held = nil
		case "assistant":
			msgs = append(append(msgs, held...), assistantToChat(msg["content"]))
			held = nil
		case "system":
			// Claude Code sends its environment notes as system turns inside
			// the conversation. A tool's result has to follow the turn that
			// called it, so a note that falls between the two waits.
			note := map[string]any{"role": "system", "content": blocksText(msg["content"])}
			if last, _ := lastOf(msgs).(map[string]any); last["tool_calls"] != nil {
				held = append(held, note)
			} else {
				msgs = append(msgs, note)
			}
		default:
			return nil, fmt.Errorf("messages.%d: role must be user, assistant or system", i)
		}
	}
	msgs = append(msgs, held...)
	out["messages"] = msgs

	var tools []any
	list, _ = in["tools"].([]any)
	for _, t := range list {
		tool, _ := t.(map[string]any)
		schema, ok := tool["input_schema"]
		name, _ := tool["name"].(string)
		if !ok || name == "" {
			continue // a tool Anthropic's servers run (web search and the like): nothing here can run it
		}
		fn := map[string]any{"name": name, "parameters": schema}
		if desc, ok := tool["description"].(string); ok {
			fn["description"] = desc
		}
		tools = append(tools, map[string]any{"type": "function", "function": fn})
	}
	if len(tools) > 0 {
		out["tools"] = tools
		if choice, ok := in["tool_choice"].(map[string]any); ok {
			switch kind, _ := choice["type"].(string); kind {
			case "auto":
				out["tool_choice"] = "auto"
			case "any":
				out["tool_choice"] = "required"
			case "none":
				out["tool_choice"] = "none"
			case "tool":
				out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": choice["name"]}}
			}
			if off, _ := choice["disable_parallel_tool_use"].(bool); off {
				out["parallel_tool_calls"] = false
			}
		}
	}
	return compactJSON(out)
}

func lastOf(list []any) any {
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// userToChat turns the content of a user turn into chat messages: one "tool"
// message per tool result, which must come straight after the assistant turn
// that asked for them, and the rest as one user message.
func userToChat(content any) (results, rest []any) {
	blocks, ok := content.([]any)
	if !ok {
		s, _ := content.(string)
		return nil, []any{map[string]any{"role": "user", "content": s}}
	}
	var out, parts []any
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		switch kind, _ := block["type"].(string); kind {
		case "text":
			text, _ := block["text"].(string)
			parts = append(parts, textPart(text))
		case "image":
			parts = append(parts, imagePart(block))
		case "tool_result":
			text, images := toolResult(block["content"])
			id, _ := block["tool_use_id"].(string)
			out = append(out, map[string]any{"role": "tool", "tool_call_id": id, "content": text})
			// A chat "tool" message carries text only, so pictures a tool
			// returned follow in the user message.
			parts = append(parts, images...)
		case "document":
			src, _ := block["source"].(map[string]any)
			if kind, _ := src["type"].(string); kind == "text" {
				text, _ := src["data"].(string)
				parts = append(parts, textPart(text))
				break
			}
			parts = append(parts, textPart("[a document was attached here; this model takes text and images only]"))
		default:
			parts = append(parts, textPart("["+cleanPeerText(kind, 40)+" content omitted: this model does not take it]"))
		}
	}
	if len(parts) == 0 {
		if len(out) == 0 {
			return nil, []any{map[string]any{"role": "user", "content": ""}}
		}
		return out, nil
	}
	return out, []any{map[string]any{"role": "user", "content": joinParts(parts)}}
}

// assistantToChat turns the content of an assistant turn into one chat
// message. Thinking blocks are left out: E2EE v2 seals no field that could
// carry them back, so they would cross the serving peer in the clear, and this
// runs before the gateway knows which version the answering TEE takes.
func assistantToChat(content any) map[string]any {
	msg := map[string]any{"role": "assistant"}
	blocks, ok := content.([]any)
	if !ok {
		s, _ := content.(string)
		msg["content"] = s
		return msg
	}
	var text strings.Builder
	var calls []any
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		switch kind, _ := block["type"].(string); kind {
		case "text":
			s, _ := block["text"].(string)
			text.WriteString(s)
		case "tool_use":
			input := block["input"]
			if input == nil {
				input = map[string]any{}
			}
			args, _ := compactJSON(input)
			calls = append(calls, map[string]any{"id": block["id"], "type": "function",
				"function": map[string]any{"name": block["name"], "arguments": string(args)}})
		}
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	if text.Len() > 0 || len(calls) == 0 {
		msg["content"] = text.String()
	} else {
		msg["content"] = nil
	}
	return msg
}

// toolResult splits what a tool returned into its text and its pictures.
func toolResult(content any) (string, []any) {
	blocks, ok := content.([]any)
	if !ok {
		s, _ := content.(string)
		return s, nil
	}
	var text []string
	var images []any
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		switch kind, _ := block["type"].(string); kind {
		case "text":
			s, _ := block["text"].(string)
			text = append(text, s)
		case "image":
			images = append(images, imagePart(block))
		}
	}
	if len(images) > 0 {
		text = append(text, "[the picture this tool returned follows in the next message]")
	}
	return strings.Join(text, "\n"), images
}

// blocksText is the text of a system prompt: a string, or text blocks.
func blocksText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	blocks, _ := v.([]any)
	var text []string
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		if s, ok := block["text"].(string); ok && s != "" {
			text = append(text, s)
		}
	}
	return strings.Join(text, "\n\n")
}

func textPart(s string) any { return map[string]any{"type": "text", "text": s} }

// imagePart turns an Anthropic image block into a chat image part.
func imagePart(block map[string]any) any {
	src, _ := block["source"].(map[string]any)
	url, _ := src["url"].(string)
	if kind, _ := src["type"].(string); kind == "base64" {
		media, _ := src["media_type"].(string)
		data, _ := src["data"].(string)
		url = "data:" + media + ";base64," + data
	}
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

// joinParts is the content of a chat message made of parts: plain text when
// every part is text, which every chat template takes, else the parts.
func joinParts(parts []any) any {
	var text []string
	for _, p := range parts {
		part := p.(map[string]any)
		if part["type"] != "text" {
			return parts
		}
		text = append(text, part["text"].(string))
	}
	return strings.Join(text, "\n\n")
}

func compactJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// chatUsage is the usage a chat completions answer reports.
type chatUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Details    struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// messagesUsage is u as Anthropic counts it: cached prompt tokens apart.
func messagesUsage(u *chatUsage) map[string]any {
	if u == nil {
		return map[string]any{"input_tokens": 0, "output_tokens": 0}
	}
	cached := min(max(u.Details.Cached, 0), u.Prompt)
	return map[string]any{"input_tokens": u.Prompt - cached, "output_tokens": u.Completion,
		"cache_read_input_tokens": cached, "cache_creation_input_tokens": 0}
}

// stopReason is a chat finish_reason as Anthropic names it.
func stopReason(finish string, calledTools bool) string {
	switch {
	case finish == "length":
		return "max_tokens"
	case finish == "tool_calls", finish == "function_call", calledTools:
		return "tool_use"
	case finish == "content_filter":
		return "refusal"
	}
	return "end_turn"
}

// toolInput is the arguments of a tool call as the object Anthropic clients
// expect. Arguments that are not a JSON object become an empty one.
func toolInput(args string) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(args), &obj) != nil || obj == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(args)
}

type chatToolCall struct {
	Index    *int    `json:"index"`
	ID       *string `json:"id"`
	Function struct {
		Name      *string `json:"name"`
		Arguments *string `json:"arguments"`
	} `json:"function"`
}

// chatDoc is a chat completion, or one streamed chunk of it.
type chatDoc struct {
	ID      string `json:"id"`
	Choices []struct {
		Message *chatTurn `json:"message"`
		Delta   *chatTurn `json:"delta"`
		Finish  *string   `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage      `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type chatTurn struct {
	Content          *string        `json:"content"`
	Reasoning        *string        `json:"reasoning"`
	ReasoningContent *string        `json:"reasoning_content"`
	ToolCalls        []chatToolCall `json:"tool_calls"`
}

func (t *chatTurn) thinking() string {
	switch {
	case t.ReasoningContent != nil && *t.ReasoningContent != "":
		return *t.ReasoningContent
	case t.Reasoning != nil:
		return *t.Reasoning
	}
	return ""
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// messagesWriter turns a chat completions answer into Anthropic Messages
// shape on its way to the local client. It takes the answer as the gateway
// writes it: a buffered one whole, a streamed one in SSE lines.
type messagesWriter struct {
	http.ResponseWriter
	stream bool
	model  string

	buf     []byte
	started bool        // message_start went out
	ended   bool        // message_stop went out
	open    string      // kind of the content block being written: "", thinking, text or tool
	index   int         // its index; the next block gets index+1
	tool    int         // key of the tool call the open block carries
	toolID  string      // and its id
	called  map[int]int // tool call key -> the index of its block
	finish  string
	usage   *chatUsage
	werr    error // a write failed, or the answer was bad: nothing more is written
	bad     error // the answer cannot be given as a message; the gateway drops the connection
}

// badMessage marks a write that failed because of the answer, not the client.
type badMessage struct{ error }

func (b badMessage) Unwrap() error { return b.error }

// refuse stops an answer that cannot be turned into a message.
func (m *messagesWriter) refuse(err error) error {
	m.bad, m.werr = err, badMessage{err}
	return m.werr
}

func (m *messagesWriter) Write(b []byte) (int, error) {
	if m.werr != nil {
		return 0, m.werr
	}
	if !m.stream {
		out, err := chatToMessage(b, m.model)
		if err != nil {
			return 0, m.refuse(err)
		}
		if _, err := m.ResponseWriter.Write(out); err != nil {
			m.werr = err
			return 0, err
		}
		return len(b), nil
	}
	m.buf = append(m.buf, b...)
	for {
		i := bytes.IndexByte(m.buf, '\n')
		if i < 0 {
			break
		}
		m.line(m.buf[:i])
		m.buf = m.buf[i+1:]
		if m.werr != nil {
			return 0, m.werr
		}
	}
	return len(b), nil
}

func (m *messagesWriter) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// end closes a streamed answer whose chat stream ended without its [DONE]
// line, so the local client still gets a whole message.
func (m *messagesWriter) end() {
	if m.stream && m.started && !m.ended && m.werr == nil {
		m.stop()
		m.Flush()
	}
}

func (m *messagesWriter) event(name string, v map[string]any) {
	if m.werr != nil {
		return
	}
	v["type"] = name
	b, err := compactJSON(v)
	if err == nil {
		_, err = fmt.Fprintf(m.ResponseWriter, "event: %s\ndata: %s\n\n", name, b)
	}
	m.werr = err
}

// line takes one line of the chat stream.
func (m *messagesWriter) line(line []byte) {
	// The lines come from OpenSSELine, in its one form. Read nothing else as
	// data: a line this reader took and that one did not check would be text
	// that never went through the TEE.
	data, ok := bytes.CutPrefix(bytes.TrimSuffix(line, []byte("\r")), []byte("data:"))
	if !ok || m.ended {
		return
	}
	data = bytes.TrimSpace(data)
	if string(data) == "[DONE]" {
		m.start("")
		m.stop()
		return
	}
	var doc chatDoc
	if json.Unmarshal(data, &doc) != nil {
		return
	}
	if len(doc.Error) > 0 && string(doc.Error) != "null" {
		var e struct{ Message string }
		json.Unmarshal(doc.Error, &e)
		if e.Message == "" {
			e.Message = "the model server reported an error"
		}
		m.event("error", map[string]any{"error": map[string]string{"type": "api_error", "message": cleanPeerText(e.Message, maxPeerText)}})
		m.ended = true
		return
	}
	m.start(doc.ID)
	if doc.Usage != nil {
		m.usage = doc.Usage
	}
	if len(doc.Choices) == 0 {
		return
	}
	c := doc.Choices[0]
	if d := c.Delta; d != nil {
		if s := d.thinking(); s != "" {
			m.block("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
			m.delta(map[string]any{"type": "thinking_delta", "thinking": s})
		}
		if s := str(d.Content); s != "" {
			m.block("text", map[string]any{"type": "text", "text": ""})
			m.delta(map[string]any{"type": "text_delta", "text": s})
		}
		for _, call := range d.ToolCalls {
			// A call is told from the last one by its index, or by a new id
			// from a server that sends no index. Its first piece opens a
			// block; later ones add arguments, whatever else they repeat.
			key := m.tool
			switch id := str(call.ID); {
			case call.Index != nil:
				key = *call.Index
			case id != "" && id != m.toolID || m.called == nil:
				key = -1 - len(m.called)
			}
			at, known := m.called[key]
			switch {
			case !known:
				if m.called == nil {
					m.called = map[int]int{}
				}
				m.close()
				m.tool, m.toolID = key, str(call.ID)
				m.block("tool", map[string]any{"type": "tool_use", "id": str(call.ID), "name": str(call.Function.Name), "input": map[string]any{}})
				m.called[key] = m.index
			case m.open != "tool" || at != m.index:
				// A block is closed once another starts, so a late piece
				// has nowhere to go. Better no answer than a wrong call.
				m.refuse(errors.New("the answer's tool calls came in pieces out of order"))
				return
			}
			if s := str(call.Function.Arguments); s != "" {
				m.delta(map[string]any{"type": "input_json_delta", "partial_json": s})
			}
		}
	}
	if c.Finish != nil && *c.Finish != "" {
		m.finish = *c.Finish
	}
}

func (m *messagesWriter) start(id string) {
	if m.started {
		return
	}
	m.started, m.index = true, -1
	if id == "" {
		id = "msg_bitllm"
	}
	m.event("message_start", map[string]any{"message": map[string]any{"id": id, "type": "message", "role": "assistant",
		"model": m.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": messagesUsage(nil)}})
}

// block makes kind the open content block, closing another kind first.
func (m *messagesWriter) block(kind string, start map[string]any) {
	if m.open == kind && kind != "tool" {
		return
	}
	m.close()
	m.open = kind
	m.index++
	m.event("content_block_start", map[string]any{"index": m.index, "content_block": start})
}

func (m *messagesWriter) delta(d map[string]any) {
	m.event("content_block_delta", map[string]any{"index": m.index, "delta": d})
}

func (m *messagesWriter) close() {
	if m.open == "" {
		return
	}
	m.open = ""
	m.event("content_block_stop", map[string]any{"index": m.index})
}

func (m *messagesWriter) stop() {
	m.close()
	m.ended = true
	m.event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stopReason(m.finish, len(m.called) > 0), "stop_sequence": nil},
		"usage": messagesUsage(m.usage)})
	m.event("message_stop", map[string]any{})
}

// chatToMessage turns a buffered chat completion into an Anthropic message.
func chatToMessage(body []byte, model string) ([]byte, error) {
	var doc chatDoc
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Choices) == 0 || doc.Choices[0].Message == nil {
		return nil, errors.New("the answer is not a chat completion")
	}
	c := doc.Choices[0]
	content := []any{}
	if s := c.Message.thinking(); s != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": s, "signature": ""})
	}
	if s := str(c.Message.Content); s != "" {
		content = append(content, map[string]any{"type": "text", "text": s})
	}
	for _, call := range c.Message.ToolCalls {
		content = append(content, map[string]any{"type": "tool_use", "id": str(call.ID), "name": str(call.Function.Name),
			"input": toolInput(str(call.Function.Arguments))})
	}
	id := doc.ID
	if id == "" {
		id = "msg_bitllm"
	}
	return compactJSON(map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": content,
		"stop_reason": stopReason(str(c.Finish), len(c.Message.ToolCalls) > 0), "stop_sequence": nil, "usage": messagesUsage(doc.Usage)})
}
