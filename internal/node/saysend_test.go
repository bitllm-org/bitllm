package node

import (
	"fmt"
	"net/http"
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
		`{"choices":[{"delta":{"content":"x"},"finish_reason":null}]}`:                                         false,
		`{"choices":[{"delta":{"content":"\"finish_reason\":\"stop\""},"finish_reason":null}]}`:                false,
		`{"choices":[{"delta":{"content":{"finish_reason":"stop"}},"finish_reason":null}]}`:                    false,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"finish_reason":"stop"}}}]}}]}`:         false,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":{"a":[{"finish_reason":"stop"}]}}}]}}]}`: false,
	} {
		ans.Store(rvText + "data: " + line + "\n\n")
		code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq)
		if got := code == 200 && err == nil; got != whole {
			t.Errorf("%s: whole %v, want %v (%d, %v, %q)", line, got, whole, code, err, body)
		}
	}
}
