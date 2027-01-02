package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// errLocked: another process holds the lock.
var errLocked = errors.New("locked")

// lockFiles keeps the locked file open: a file nobody refers to is closed, and
// its lock is gone.
var lockFiles []*os.File

// OneNode makes this process the only node on a data directory until it ends:
// two would share one identity and write over each other's files. It waits
// for a node that is just stopping, which first ends its requests. The system drops the lock when the
// process ends, however it ends, and also when it restarts into another binary.
// Where no lock can be had there is a warning and no protection. When ctx ends
// the wait ends with its error.
func OneNode(ctx context.Context, dir string, wait time.Duration) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "node.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		noLock(dir, err)
		return nil
	}
	for end, said := time.Now().Add(wait), false; ; {
		if err = tryLock(f); !errors.Is(err, errLocked) {
			break
		}
		if !said && wait > 0 {
			said = true
			log.Printf("another node is running on %s: waiting up to %s for it to stop", dir, wait)
		}
		if time.Now().After(end) {
			f.Close()
			return fmt.Errorf("a node is already running on %s: stop it first, or use that one (bitllm models shows what it can reach). A second node needs its own --data, --gateway and --port", dir)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil {
		noLock(dir, err)
	}
	lockFiles = append(lockFiles, f)
	return nil
}

// ErrNodeRunning: a node has the data directory, so its files are not ours to write.
var ErrNodeRunning = errors.New("a node is running on this data directory")

// WithoutNode runs write while no node can start on the data directory, or
// returns ErrNodeRunning. A node keeps its files in memory and would write over
// the change. A node that starts meanwhile waits for write to end, and so does
// another command. Where no lock can be had write just runs.
func WithoutNode(dir string, write func() error) error {
	f, err := os.OpenFile(filepath.Join(dir, "node.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return write()
	}
	defer f.Close()
	for end := time.Now().Add(commandWait); errors.Is(tryLock(f), errLocked); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			return ErrNodeRunning
		}
	}
	return write()
}

// commandWait is ample for another command's write, which is all that holds the
// lock besides a node.
const commandWait = 3 * time.Second

func noLock(dir string, err error) {
	log.Printf("WARNING: cannot lock %s (%v): make sure that only one node uses it", dir, err)
}
