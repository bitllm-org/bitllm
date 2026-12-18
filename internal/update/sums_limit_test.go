package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sumsBody returns a checksum file of exactly n bytes made of valid lines,
// padded with newlines when it ends mid-line.
func sumsBody(n int) string {
	line := strings.Repeat("a", 64) + "  bitllm-linux-amd64\n"
	var b strings.Builder
	for b.Len()+len(line) <= n {
		b.WriteString(line)
	}
	if b.Len() < n {
		b.WriteString(strings.Repeat("\n", n-b.Len()))
	}
	return b.String()
}

// A checksum file exactly at the size limit is accepted.
func TestGetSumsAtLimit(t *testing.T) {
	want := sumsBody(maxSumsSize)
	if len(want) != maxSumsSize {
		t.Fatalf("test body is %d bytes, want %d", len(want), maxSumsSize)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Write([]byte(want))
	}))
	defer srv.Close()
	body, _, err := getSums(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("getSums rejected a file of %d bytes: %v", maxSumsSize, err)
	}
	if string(body) != want {
		t.Errorf("getSums returned %d bytes, want %d", len(body), len(want))
	}
}

// A checksum file over the size limit is an error, not a truncated file.
func TestGetSumsOverLimit(t *testing.T) {
	big := sumsBody(maxSumsSize + 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Write([]byte(big))
	}))
	defer srv.Close()
	body, _, err := getSums(context.Background(), srv.Client(), srv.URL)
	if err == nil {
		t.Fatal("getSums accepted a file over the size limit")
	}
	if len(body) != 0 {
		t.Errorf("body = %d bytes, want none", len(body))
	}
	if !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v, want a size error", err)
	}
}
