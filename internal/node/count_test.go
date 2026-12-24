package node

import (
	"fmt"
	"math"
	"testing"

	"github.com/bitllm-org/bitllm/internal/receipts"
)

// Whatever counts a server states, credits stay in range, and a count that a
// receipt may carry is taken as it is.
func TestUsageCountsStayInRange(t *testing.T) {
	for _, n := range []int64{0, 1, 4 << 20, math.MaxInt64, math.MinInt64, -1} {
		for _, form := range []string{`"prompt_tokens":%d,"completion_tokens":%[1]d`, `"input_tokens":%d,"cache_read_input_tokens":%[1]d,"cache_creation_input_tokens":%[1]d,"output_tokens":%[1]d`} {
			var m meter
			m.sseLine([]byte("data: {\"usage\":{" + fmt.Sprintf(form, n) + "}}"))
			p, c := m.tokens()
			if p < 0 || c < 0 || m.credits() < 0 || m.credits() > 4*maxCount {
				t.Errorf("%d: prompt %d, completion %d, credits %d", n, p, c, m.credits())
			}
			if n >= 0 && n <= 4<<20 && c != n {
				t.Errorf("%d counted as %d", n, c)
			}
		}
	}
	if a := receipts.Price(1<<30, maxCount); a <= 0 {
		t.Errorf("amount %d", a)
	}
}

// A server's speed counts no more tokens than it wrote bytes, in every field a
// model's text comes in.
func TestSpeedCountsWhatWasWritten(t *testing.T) {
	const text = "0123456789012345678901234567890123456789"
	for _, line := range []string{
		`{"choices":[{"delta":{"content":"%s"}}]}`,
		`{"choices":[{"delta":{"reasoning":"%s"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"%s"}}]}`,
		`{"choices":[{"delta":{"tool_calls":["%s"]}}]}`,
		`{"choices":[{"text":"%s"}]}`,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"%s"}}`,
		`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"%s"}}`,
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"%s"}}`,
	} {
		for reported, want := range map[int64]int64{10: 10, 1_000_000_000: 40} {
			var m meter
			m.sseLine([]byte("data: " + fmt.Sprintf(line, text)))
			m.sseLine([]byte(fmt.Sprintf(`data: {"usage":{"prompt_tokens":1,"completion_tokens":%d}}`, reported)))
			if got := m.speedTokens(); got < want || got > want+2 {
				t.Errorf("%s: %d reported, %d count for speed, want %d", line, reported, got, want)
			}
		}
	}
	// A value of another type is no reason to skip the rest of the line.
	var m meter
	m.sseLine([]byte(`data: {"choices":[{"text":7,"delta":{"content":"hello","reasoning":{"a":1}}}]}`))
	if m.chars != 5 {
		t.Errorf("chars %d", m.chars)
	}
}
