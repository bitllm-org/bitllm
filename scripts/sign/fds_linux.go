package main

import (
	"fmt"
	"math"

	"golang.org/x/sys/unix"
)

// keepFiles stops every program started from here on from inheriting a file this
// process was itself started with. The key could be one, and a directory leads
// out of the sandbox the build runs in.
func keepFiles() error {
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("cannot keep open files from the build (Linux 5.11 or later can): %w", err)
	}
	return nil
}
