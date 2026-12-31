package node

import (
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
// Where no lock can be had there is a warning and no protection.
func OneNode(dir string, wait time.Duration) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "node.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		noLock(dir, err)
		return nil
	}
	for end, said := time.Now().Add(wait), false; ; time.Sleep(100 * time.Millisecond) {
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
	}
	if err != nil {
		noLock(dir, err)
	}
	lockFiles = append(lockFiles, f)
	return nil
}

func noLock(dir string, err error) {
	log.Printf("WARNING: cannot lock %s (%v): make sure that only one node uses it", dir, err)
}
