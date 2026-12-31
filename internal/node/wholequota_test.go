package node

import (
	"io"
	"strings"
	"testing"
)

// A whole answer with a usage counts exactly by it, wherever the usage came and
// whether or not a last event follows the finish. One left early does not.
func TestQuotaOfWholeAndLeftStreams(t *testing.T) {
	rep := func(s string, n int) string { return strings.Repeat("data: "+s+"\n\n", n) }
	const (
		text   = `{"choices":[{"delta":{"content":"                "}}],"usage":{"prompt_tokens":40,"completion_tokens":100}}`
		finish = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
		start  = `{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`
		sealed = `{"choices":[{"delta":{"content":"` // 100 bytes of text make 320 characters
	)
	for name, c := range map[string]struct {
		lines               string
		sealed, whole, left bool
		want                int64
	}{
		"whole, finish without usage or DONE":    {rep(text, 100) + rep(finish, 1), false, true, false, 110},
		"the same, left after the finish":        {rep(text, 100) + rep(finish, 1), false, false, true, 410},
		"left after a first usage of 0":          {rep(start, 1), false, false, true, 1000},
		"our server broke off":                   {rep(text, 100), false, false, false, 110},
		"sealed, our server broke off":           {rep(sealed+strings.Repeat("0", 320)+`"}}]}`, 4), true, false, false, 100},
		"sealed, left early":                     {rep(sealed+strings.Repeat("0", 320)+`"}}]}`, 4), true, false, true, 1100},
		"sealed reasoning, our server broke off": {rep(`{"choices":[{"delta":{"reasoning_content":"`+strings.Repeat("0", 320)+`"}}]}`, 4), true, false, false, 0},
		"sealed calls in one event, left early":  {rep(`{"choices":[{"delta":{"tool_calls":[`+strings.Repeat(`{"function":{"arguments":"`+strings.Repeat("0", 200)+`"}},`, 3)+`{}]}}]}`, 1), true, false, true, 1030},
		"finish with an empty usage, left then":  {rep(`{"choices":[{"delta":{"content":"abcdabcd"}}]}`, 100) + rep(`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{}}`, 1), false, false, true, 1200},
		"whole, a prompt of 0 is taken as said":  {rep(start, 1) + rep(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`, 1), false, true, false, 5},
	} {
		m := meter{sealed: c.sealed}
		pipeLines(io.Discard, nil, strings.NewReader(c.lines), &m, 0)
		m.whole = c.whole
		if got := quotaCredits(&m, 16000, c.whole || c.left); got != c.want {
			t.Errorf("%s: %d credits, want %d", name, got, c.want)
		}
	}
}
