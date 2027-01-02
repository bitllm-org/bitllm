package node

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// An own server's answer is whole when a line names its end in any dialect, and
// not when the model wrote such a key.
func TestOwnStreamEndIsNotTheModels(t *testing.T) {
	var ans atomic.Value
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ans.Load().(string))
	})
	n := servedBy(t, up, Config{})
	for line, whole := range map[string]bool{
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`:                                                    true,
		`{"choices":[{"delta":{},"finish_reason":"stop","score":NaN}]}`:                                        true,
		`{"choices":{"0":{"finish_reason":"stop"}}}`:                                                           true,
		`{"data":{"choices":[{"finish_reason":"length"}]}}`:                                                    true,
		`{"finish_reason":"stop"}`:                                                                             true,
		`{'choices':[{"finish_reason":"stop"}]}`:                                                               true, // not JSON
		`{"choices":[{"delta":{"tool_calls":[{"function":{"parameters":{"finish_reason":"stop"}}}]}}]}`:        false,
		`{"choices":[{"delta":{"reasoning":{"finish_reason":"stop"}},"finish_reason":null}]}`:                  false,
		`{"choices":[{"delta":{"reasoning_content":{"finish_reason":"stop"}},"finish_reason":null}]}`:          false,
		`{"choices":[{"delta":{"content":"x","parsed":{"finish_reason":"stop"}},"finish_reason":null}]}`:       false,
		`{"choices":[{"delta":{"content":"x"},"finish_reason":null}]}`:                                         false,
		`{"choices":[{"delta":{"content":"\"finish_reason\":\"stop\""},"finish_reason":null}]}`:                false,
		`{"choices":[{"delta":{"content":{"finish_reason":"stop"}},"finish_reason":null}]}`:                    false,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"finish_reason":"stop"}}}]}}]}`:         false,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"a":[{"finish_reason":"stop"}]}}}]}}]}`: false,
	} {
		ans.Store(rvText + "data: " + line + "\n\n")
		code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq)
		if !strings.Contains(body, "hello") {
			t.Fatalf("no answer at all: %d %v %q", code, err, body)
		}
		if got := code == 200 && err == nil; got != whole {
			t.Errorf("%s: whole %v, want %v (%d, %v, %q)", line, got, whole, code, err, body)
		}
	}
	// Cut in the middle of a line.
	for _, line := range []string{
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"finish_reason":"stop","no`,
		`{"choices":[{"delta":{"content":{"finish_reason":"stop"`,
	} {
		ans.Store(rvText + "data: " + line)
		if code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq); code == 200 && err == nil || !strings.Contains(body, "hello") {
			t.Errorf("cut at %s: %d %v %q", line, code, err, body)
		}
	}
	// A stream may end its lines with CR alone; then all of it is one line here.
	ans.Store(strings.ReplaceAll(rvText+rvStop, "\n", "\r"))
	if code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq); code != 200 || err != nil {
		t.Errorf("CR line ends: %d %v %q", code, err, body)
	}
}
