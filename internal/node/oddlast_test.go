package node

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// A peer's stream ends at finish_reason with no [DONE], as real servers do.
// The last event may carry a usage count written as 12.0 or its text as a
// list of parts: TestOwnOddLastEventWithoutDone shows the gateway accepts both
// as whole answers from our own model server. A peer's server must pass them
// on as whole too; they are not cut streams.
func TestPeerOddLastEvent(t *testing.T) {
	var ans atomic.Value
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ans.Load().(string))
	})
	server := testNode(t, t.Context(), Config{Upstream: up.URL + "/v1",
		Models: map[string]string{"ds": "local-ds"}, FreeDaily: 1000})
	client := testNode(t, t.Context(), Config{})
	client.host.Peerstore().AddAddrs(server.host.ID(), server.host.Addrs(), peerstore.PermanentAddrTTL)
	client.remember(server.host.ID(), protocol.Announce{Version: "test", Models: []string{"ds"}, Free: 1, Max: 8})

	gw := gatewayOf(t, client)
	for _, last := range []string{
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n", // control: an ordinary last event
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12.0,"completion_tokens":3.0}}` + "\n\n",
		`data: {"choices":[{"delta":{"content":[{"type":"text","text":"x"}]},"finish_reason":"stop"}]}` + "\n\n",
	} {
		want := rvText + last
		ans.Store(want)
		code, _, body, err := ask(t, gw, "/v1/chat/completions", rvStreamReq)
		if code != 200 || err != nil || body != want {
			t.Errorf("a whole answer from a peer was treated as cut: %d %v %q", code, err, body)
		}
	}
}

// Such a line changes no count, and one that is no JSON ends nothing.
func TestOddLastEventCountsAsBefore(t *testing.T) {
	for line, done := range map[string]bool{
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12.0,"completion_tokens":3.0}}`: true,
		`data: {"choices":[{"delta":{"content":[{"text":"x"}]},"finish_reason":"stop"}]}`:                                true,
		`data: {"choices":[{"delta":{"content":[{"text":"x"}]},"finish_reason":null}]}`:                                  false,
		`data: {"choices":[{"delta":{"content":["\"finish_reason\":\"stop\""]}}]}`:                                       false,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12.0,`:                          false,
	} {
		m := meter{chars: 40}
		m.sseLine([]byte(line))
		if m.done != done || m.chars != 40 || m.reported || m.prompt != 0 || m.completion != 0 {
			t.Errorf("%s: %+v", line, m)
		}
	}
}
