package node

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The last event says finish_reason, but one number in it is written as 12.0,
// or its text is a list of parts. From a server that leaves out [DONE], this
// is still a whole answer: the gateway passed it on before.
func TestOwnOddLastEventWithoutDone(t *testing.T) {
	var ans atomic.Value
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, ans.Load().(string)) })
	n := servedBy(t, up, Config{})
	for _, last := range []string{
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12.0,"completion_tokens":3.0}}` + "\n\n",
		`data: {"choices":[{"delta":{"content":[{"type":"text","text":"x"}]},"finish_reason":"stop"}]}` + "\n\n",
	} {
		ans.Store(rvText + last)
		if code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq); code != 200 || err != nil || body != rvText+last {
			t.Errorf("a whole answer reached the caller as an error: %d %v %q", code, err, body)
		}
	}
}

// Python servers write a log probability of minus infinity as -Infinity, which
// Python clients read and Go's json.Valid refuses.
func TestOwnPythonInfinity(t *testing.T) {
	const doc = `{"choices":[{"message":{"content":"x"},"logprobs":{"content":[{"token":"x","logprob":-Infinity}]},"finish_reason":"stop"}]}`
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, doc) })
	n := servedBy(t, up, Config{})
	if code, body, err := rvAsk(t, n, "/chat/completions", `{"model":"ds","logprobs":true,"messages":[]}`); code != 200 || err != nil || body != doc {
		t.Fatalf("%d %v %q", code, err, body)
	}
}

// Clients that leave at the end, over and over, leave no goroutine behind
// on their own node, also when the server never closes its stream.
func TestNoGoroutineLeak(t *testing.T) {
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rvText+rvStop)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	})
	boot := testNode(t, t.Context(), Config{})
	servedBy(t, up, Config{Bootstrap: boot.Addrs()[:1], Concurrency: 40})
	client := testNode(t, t.Context(), Config{Bootstrap: boot.Addrs()[:1]})
	sees(t, client, "ds", 1)
	count := func() int {
		b := make([]byte, 4<<20)
		return strings.Count(string(b[:runtime.Stack(b, true)]), "inferSealed")
	}
	for range 15 {
		rvLeave(t, client, "/v1/chat/completions", rvStreamReq, `"stop"`)
	}
	eventually(t, 12*time.Second, "requests still run", func() bool { return count() == 0 })
}
