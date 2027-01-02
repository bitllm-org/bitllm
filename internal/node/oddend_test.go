package node

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// What the model writes must not end a stream. Some servers pass tool arguments
// or JSON-mode content on as an object, not as a string.
func TestModelTextEndsNoStream(t *testing.T) {
	for _, c := range []struct{ name, line string }{
		{"args object, float count", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":{"finish_reason":"stop"}}}]},"finish_reason":null}],"usage":{"prompt_tokens":12.0,"completion_tokens":3.0}}`},
		{"args object, text parts", `data: {"choices":[{"delta":{"content":[],"tool_calls":[{"index":0,"function":{"name":"f","arguments":{"finish_reason":"stop"}}}]},"finish_reason":null}]}`},
		{"content object", `data: {"choices":[{"delta":{"content":{"finish_reason":"stop"}},"finish_reason":null}]}`},
		{"text parts with args", `data: {"choices":[{"delta":{"content":[{"type":"tool_use","input":{"finish_reason":"x"}}]},"finish_reason":null}]}`},
		{"escaped string", `data: {"choices":[{"delta":{"content":[{"text":"\"finish_reason\":\"stop\""}]},"finish_reason":null}]}`},
		{"args string", `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"finish_reason\":\"stop\"}"}}]}}],"usage":{"prompt_tokens":12.0}}`},
		{"args object, all else plain", `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"finish_reason":"stop"}}}]}}]}`},
	} {
		var m meter
		m.sseLine([]byte(c.line))
		if m.done {
			t.Errorf("%s: the stream counts as ended", c.name)
		}
	}
}

// End to end: the model server dies after such a chunk.
func TestCutStreamStaysCut(t *testing.T) {
	var ans atomic.Value
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ans.Load().(string))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	server := testNode(t, t.Context(), Config{Upstream: up.URL + "/v1", Models: map[string]string{"ds": "local-ds"}, FreeDaily: 1000})
	client := testNode(t, t.Context(), Config{})
	client.host.Peerstore().AddAddrs(server.host.ID(), server.host.Addrs(), peerstore.PermanentAddrTTL)
	client.remember(server.host.ID(), protocol.Announce{Version: "test", Models: []string{"ds"}, Free: 1, Max: 8})
	gw := gatewayOf(t, client)
	for _, l := range []string{
		`data: {"choices":[{"delta":{"content":" more"}}]}`, // control
		`data: {"choices":[{"delta":{"content":{"finish_reason":"stop"}},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":{"finish_reason":"stop"}}}]},"finish_reason":null}],"usage":{"prompt_tokens":12.0,"completion_tokens":3.0}}`,
	} {
		ans.Store(rvText + l + "\n\n")
		code, _, _, err := ask(t, gw, "/v1/chat/completions", rvStreamReq)
		if code == 200 && err == nil {
			t.Errorf("a cut stream looks whole after %s", l)
		}
	}
}

// Last events that do say the answer ended.
func TestOddEndsAreWhole(t *testing.T) {
	for _, l := range []string{
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3.0}}`,
		`data: {"type":"message_stop","usage":{"output_tokens":3.0}}`,
		`data: {"choices":[{"delta":{"content":[]},"finish_reason":"stop"}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"length"}],"usage":{"completion_tokens":"3"}}`,
	} {
		var m meter
		m.sseLine([]byte(l))
		if !m.done {
			t.Errorf("not whole: %s", l)
		}
	}
}

// The daily quota of an answer that ends that way is what it was before.
func TestOddEndKeepsQuota(t *testing.T) {
	odd := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":40.0}}`
	usage := `data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":10}}`
	for _, c := range []struct {
		lines    []string
		odd, fin bool
	}{
		{[]string{odd}, true, false},
		{[]string{odd, usage}, true, false},
		{[]string{odd, "data: [DONE]"}, false, false},
		{[]string{odd, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`, usage}, false, true},
		{[]string{`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`, odd, usage}, false, true},
	} {
		var m meter
		for _, l := range c.lines {
			m.sseLine([]byte(l))
		}
		if !m.done || m.odd != c.odd || m.final != c.fin {
			t.Errorf("%q: %+v", c.lines, m)
		}
	}
}
