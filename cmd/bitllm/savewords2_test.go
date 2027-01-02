package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func wordFiles(t *testing.T, path string) string {
	files, _ := filepath.Glob(path + "*")
	var b strings.Builder
	for _, f := range files {
		c, _ := os.ReadFile(f)
		fmt.Fprintf(&b, "%s=%q ", filepath.Base(f), c)
	}
	return b.String()
}

// Three different codes, one after the other, within a second.
func TestSaveWordsSameSecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.words")
	for time.Now().Nanosecond() > 300e6 {
		time.Sleep(10 * time.Millisecond)
	}
	for _, w := range []string{"first", "second", "third"} {
		if err := saveWords(path, w); err != nil {
			t.Fatal(err)
		}
	}
	got := wordFiles(t, path)
	for _, w := range []string{"first", "second", "third"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q is lost: %s", w, got)
		}
	}
}

// The same code from several commands at once.
func TestSaveWordsParallelSameCode(t *testing.T) {
	failed, n := 0, 0
	for range 3 {
		dir := t.TempDir()
		dead := deadAddr(t)
		if out, err := runMain(t.Context(), t.TempDir(), "account", "--data", dir).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := runMain(ctx, dir, "accept", zeroCode, "--data", dir, "--gateway", dead, "--wait", "0s").CombinedOutput()
				mu.Lock()
				defer mu.Unlock()
				n++
				if err != nil {
					if failed++; failed <= 3 {
						t.Logf("%v: %s", err, out)
					}
				}
			}()
		}
		wg.Wait()
		cancel()
	}
	if failed > 0 {
		t.Errorf("%d of %d failed", failed, n)
	}
}

// Different codes at once: every command that says "saved" must have saved.
func TestSaveWordsParallelOtherCodes(t *testing.T) {
	lost, said := 0, 0
	for range 3 {
		dir := t.TempDir()
		dead := deadAddr(t)
		runMain(t.Context(), t.TempDir(), "account", "--data", dir).Run()
		var wg sync.WaitGroup
		ok := make([]string, 4)
		for i := range ok {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e := make([]byte, 16)
				e[0] = byte(i + 1)
				_, words, _ := parseInviteCode(inviteCodePrefix + hex.EncodeToString(e))
				out, _ := runMain(t.Context(), dir, "accept", inviteCodePrefix+hex.EncodeToString(e), "--data", dir, "--gateway", dead, "--wait", "0s").CombinedOutput()
				if strings.Contains(string(out), "Recovery words saved") {
					ok[i] = words
				}
			}()
		}
		wg.Wait()
		all := wordFiles(t, filepath.Join(dir, "account.words"))
		for _, w := range ok {
			if w != "" {
				said++
				if !strings.Contains(all, w) {
					if lost++; lost == 1 {
						t.Logf("said saved: %q; on disk: %s", w, all)
					}
				}
			}
		}
	}
	if lost > 0 {
		t.Errorf("%d of %d accounts said to be saved have no words on disk", lost, said)
	}
}

// Same words, read-only directory.
func TestSaveWordsReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.words")
	if err := saveWords(path, "one"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("a mode does not make a folder read only")
	}
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	if err := saveWords(path, "one"); err != nil {
		t.Error(err)
	}
	if err := saveWords(path, "two"); err == nil && os.Getuid() != 0 {
		t.Error("no error")
	}
	if b, _ := os.ReadFile(path); string(b) != "one\n" {
		t.Errorf("%q", b)
	}
}
