package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Words already there are kept under another name, also when they cannot be
// read, and the same words are not written again.
func TestSaveWordsKeepsWhatIsThere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.words")
	prev := func() []string { p, _ := filepath.Glob(path + ".prev-*"); return p }
	if err := saveWords(path, "one"); err != nil || len(prev()) != 0 {
		t.Fatal(err, prev())
	}
	before, _ := os.Stat(path)
	if err := saveWords(path, "one"); err != nil || len(prev()) != 0 {
		t.Fatal(err, prev())
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Error("the same words were written again")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o200); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveWords(path, "two"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "two\n" {
		t.Errorf("words: %q", b)
	}
	if p := prev(); len(p) != 1 {
		t.Fatalf("kept: %v", p)
	}
	os.Chmod(prev()[0], 0o600)
	if b, _ := os.ReadFile(prev()[0]); string(b) != "one\n" {
		t.Errorf("kept words: %q", b)
	}
}
