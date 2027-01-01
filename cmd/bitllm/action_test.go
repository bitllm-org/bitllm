package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The word of a command counts wherever it stands among the flags, and a second
// word is an error before anything is done.
func TestActionAmongFlags(t *testing.T) {
	var mu sync.Mutex
	got := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got += r.Method + string(b)
		mu.Unlock()
		io.WriteString(w, `{"on":false,"upstream":true,"changed":true}`)
	}))
	defer srv.Close()
	gw := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct {
		args []string
		want string
		code int
	}{
		{[]string{"--gateway", gw, "off"}, `POST{"on":false}`, 0},
		{[]string{"off", "--gateway", gw}, `POST{"on":false}`, 0},
		{[]string{"--json", "on", "--gateway", gw}, `POST{"on":true}`, 0},
		{[]string{"", "--gateway", gw, "on"}, `POST{"on":true}`, 0},
		{[]string{"--gateway", gw}, "GET", 0},
		{[]string{"--gateway", gw, "off", "now"}, "", 2},
		{[]string{"--gateway", gw, "stop"}, "", 2},
	} {
		mu.Lock()
		got = ""
		mu.Unlock()
		cmd := runMain(t.Context(), t.TempDir(), append([]string{"share"}, c.args...)...)
		out, _ := cmd.CombinedOutput()
		mu.Lock()
		sent := got
		mu.Unlock()
		if sent != c.want || cmd.ProcessState.ExitCode() != c.code {
			t.Errorf("share %q: sent %q, want %q; exit %d, want %d: %s", c.args, sent, c.want, cmd.ProcessState.ExitCode(), c.code, out)
		}
	}

	dir := t.TempDir()
	out, err := runMain(t.Context(), dir, "account", "--data", dir, "--gateway", deadAddr(t), "--name", "a", "new").CombinedOutput()
	if b, _ := os.ReadFile(filepath.Join(dir, "claims.json")); err != nil || !strings.Contains(string(b), `"a"`) {
		t.Errorf("account with the word last: %v: %s", err, out)
	}
	other := filepath.Join(t.TempDir(), "x")
	cmd := runMain(t.Context(), dir, "account", "new", "--gateway", deadAddr(t), "--data", other, "--name", "two", "words")
	cmd.Run()
	if _, err := os.Stat(other); err == nil || cmd.ProcessState.ExitCode() != 2 {
		t.Errorf("a stray word: exit %d, folder made: %v", cmd.ProcessState.ExitCode(), err == nil)
	}
}
