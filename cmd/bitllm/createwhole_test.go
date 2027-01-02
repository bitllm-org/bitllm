package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// Where there are no hard links a file is still never written over.
func TestCreateWholeNeverWritesOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.words")
	var wg sync.WaitGroup
	var made atomic.Int32
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := createWhole(path, "words\n"); err == nil {
				made.Add(1)
			} else if !errors.Is(err, os.ErrExist) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if b, _ := os.ReadFile(path); made.Load() != 1 || string(b) != "words\n" {
		t.Errorf("%d made it, file %q", made.Load(), b)
	}
}
