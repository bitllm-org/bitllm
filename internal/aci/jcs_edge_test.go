package aci

import (
	"math"
	"testing"
)

// TestCanonicalGoValues: canonical writes the Go types a body may hold besides
// JSON-decoded numbers, and refuses what is no JSON value.
func TestCanonicalGoValues(t *testing.T) {
	for name, tc := range map[string]struct {
		v    any
		want string
	}{
		"true":           {true, "true"},
		"false":          {false, "false"},
		"int":            {int(7), "7"},
		"negative int64": {int64(-8), "-8"},
		"float":          {float64(1.5), "1.5"},
		"list":           {[]any{int(1), true, nil}, "[1,true,null]"},
		"map":            {map[string]any{"b": int64(2), "a": false}, `{"a":false,"b":2}`},
	} {
		got, err := canonical(tc.v)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %s %v, want %s", name, got, err, tc.want)
		}
	}
	for name, v := range map[string]any{
		"NaN":                math.NaN(),
		"Inf":                math.Inf(1),
		"-Inf":               math.Inf(-1),
		"NaN in a list":      []any{math.NaN()},
		"NaN in a map":       map[string]any{"a": math.NaN()},
		"unsupported value":  make(chan int),
		"unsupported in map": map[string]any{"a": make(chan int)},
	} {
		if got, err := canonical(v); err == nil {
			t.Errorf("%s: written as %s, want an error", name, got)
		}
	}
}

// TestSafeNumbersNativeInts: safeNumbers checks native ints as well as decoded
// JSON numbers, at the same ±(2^53 - 1) boundary.
func TestSafeNumbersNativeInts(t *testing.T) {
	if err := safeNumbers(int(1)); err != nil {
		t.Errorf("int 1: %v", err)
	}
	if err := safeNumbers(int64(1)); err != nil {
		t.Errorf("int64 1: %v", err)
	}
	if err := safeNumbers(float64(maxSafe)); err != nil {
		t.Errorf("float64 maxSafe: %v", err)
	}
	for name, v := range map[string]any{
		"int just over":         int(maxSafe + 1),
		"int64 just over":       int64(maxSafe + 1),
		"int64 negative over":   int64(-maxSafe - 1),
		"float64 just over":     float64(maxSafe + 1),
		"float64 negative over": float64(-maxSafe - 1),
	} {
		if err := safeNumbers(v); err == nil {
			t.Errorf("%s (%v): accepted", name, v)
		}
	}
}

// TestJCSStringEscapes: only the escapes JSON requires are written, in their
// short form where one exists.
func TestJCSStringEscapes(t *testing.T) {
	got, err := canonical("a\b\f\n\r\t\"\\\x00\x1f<>&")
	if err != nil {
		t.Fatal(err)
	}
	want := "\"a\\b\\f\\n\\r\\t\\\"\\\\\\u0000\\u001f<>&\""
	if string(got) != want {
		t.Fatalf("string escapes\n got %s\nwant %s", got, want)
	}
}
