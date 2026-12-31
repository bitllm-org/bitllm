package node

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
)

func quotaOf(lines string, bodyLen int64) (int64, *meter) {
	var m meter
	pipeLines(io.Discard, nil, strings.NewReader(lines), &m, 0)
	return quotaCredits(&m, bodyLen, true), &m
}

// Sealed text is hex of key, nonce, tag and text, so its length says little
// about the tokens in it. A peer that leaves a sealed stream early.
func TestQuotaOfASealedStreamLeftEarly(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	cl, _ := ecdh.X25519().GenerateKey(rand.Reader)
	hdr := map[string]string{"X-E2EE-Version": "2", "X-Client-Pub-Key": hex.EncodeToString(cl.PublicKey().Bytes()),
		"X-Model-Pub-Key": hex.EncodeToString(key.PublicKey().Bytes()), "X-E2EE-Nonce": strings.Repeat("ab", 32),
		"X-E2EE-Timestamp": fmt.Sprint(time.Now().Unix())}
	for _, c := range []struct{ field, usage string }{
		{"content", ""}, {"reasoning_content", ""},
		{"content", `,"usage":{"prompt_tokens":5,"completion_tokens":%d}`}, {"reasoning_content", `,"usage":{"prompt_tokens":5,"completion_tokens":%d}`},
	} {
		t.Run(fmt.Sprintf("%s usage=%v", c.field, c.usage != ""), func(t *testing.T) {
			up := modelServer(t, func(w http.ResponseWriter, r *http.Request) {
				s, err := aci.SessionV2("ds", hdr)
				if err != nil {
					t.Error(err)
					return
				}
				for i := range 100 { // one token of four bytes an event
					doc := map[string]any{"id": "r1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{c.field: "abcd"}}}}
					if err := (aci.Service{Key: key}).Seal(s, doc); err != nil {
						t.Error(err)
					}
					b, _ := json.Marshal(doc)
					u := ""
					if c.usage != "" {
						u = fmt.Sprintf(c.usage, i+1)
					}
					fmt.Fprintf(w, "data: %s%s}\n\n", b[:len(b)-1], u)
				}
				fmt.Fprint(w, ": all\n\n")
				w.(http.Flusher).Flush()
				for range 100 {
					time.Sleep(50 * time.Millisecond)
					if _, err := fmt.Fprint(w, ": wait\n\n"); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			})
			cfg := Config{FreeDaily: 1 << 40, E2EEOnly: true, Upstream: up.URL + "/v1", Models: map[string]string{"ds": "ds"}}
			n := testNode(t, t.Context(), cfg)
			h := rawPeer(t, n, nil, "")
			s := openInfer(t, h, n, protocol.InferProto2, inferReq{Path: "/chat/completions", Headers: hdr,
				Body: json.RawMessage(`{"model":"ds","stream":true,"messages":[{"role":"user","content":"00"}]}`)}, true)
			buf, got := make([]byte, 32<<10), ""
			s.SetReadDeadline(time.Now().Add(20 * time.Second))
			for !strings.Contains(got, ": all") {
				k, err := s.Read(buf)
				got += string(buf[:k])
				if err != nil {
					t.Fatalf("%v after %.300q", err, got)
				}
			}
			s.Reset()
			eventually(t, 15*time.Second, "slot kept", n.Idle)
			u := n.quota.Used("node:"+h.ID().String(), time.Now())
			t.Logf("100 tokens sent, %d credits counted", u)
			if u > 200 {
				t.Errorf("100 tokens of text went out sealed, %d credits counted", u)
			}
		})
	}
}

// What a stream left early, or a whole one, counts for the quota.
func TestQuotaOfOddStreams(t *testing.T) {
	rep := func(s string, n int) string { return strings.Repeat("data: "+s+"\n\n", n) }
	for _, c := range []struct {
		name, lines string
		body        int64
		lo, hi      int64
	}{
		{"tool name repeated in every chunk, 100 tokens",
			rep(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"mcp__some_server__a_long_tool_name_here","arguments":"abcd"}}]}}]}`, 100), 0, 90, 200},
		{"message_start says 0 input, 400000-byte prompt",
			"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n" + rep(`{"type":"content_block_delta","delta":{"text":"abcd"}}`, 100), 400000, 25000, 25200},
		{"same without early usage", rep(`{"type":"content_block_delta","delta":{"text":"abcd"}}`, 100), 400000, 25000, 25200},
		{"usage 1 early, all text and finish_reason, left before last usage",
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":0}}\n\n" + rep(`{"choices":[{"delta":{"content":"abcd"}}]}`, 1000) + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n", 16, 990, 1100},
		{"usage in every chunk, 16-byte tokens",
			rep(`{"choices":[{"delta":{"content":"                "}}],"usage":{"prompt_tokens":4,"completion_tokens":100}}`, 100), 16, 90, 410},
		{"escapes", rep(`{"choices":[{"delta":{"content":"\u0061\u0062\u0063\u0064"}}]}`, 100), 0, 90, 110},
		{"both reasoning fields", rep(`{"choices":[{"delta":{"reasoning":"abcd","reasoning_content":"abcd"}}]}`, 100), 0, 90, 110},
		{"odd types", rep(`{"choices":[{"delta":{"content":null,"reasoning":{"a":"bbbbbbbbbb"},"reasoning_content":7,"tool_calls":"xxxxxxxxxxxxxxxxxx"},"text":[1,2]}]}`, 100), 0, 0, 0},
		{"whole, usage exact", rep(`{"choices":[{"delta":{"content":"abcdabcdabcd"}}]}`, 100) + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":7}}\n\ndata: [DONE]\n\n", 4000, 17, 17},
	} {
		if q, _ := quotaOf(c.lines, c.body); q < c.lo || q > c.hi {
			t.Errorf("%s: %d credits, want %d to %d", c.name, q, c.lo, c.hi)
		} else {
			t.Logf("ok %s: %d", c.name, q)
		}
	}
}
