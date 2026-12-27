//go:build unix

package storage

import (
	"fmt"
	"os"
	"syscall"
)

// lockFile takes an exclusive advisory lock on the database file, so that a
// second opener — in this process or in another one — fails instead of
// corrupting the file by writing pages from an independent buffer pool.
//
// The lock is tied to the file descriptor: closing the file releases it, which
// is what makes Abort (the crash model used by the durability tests) safe.
func lockFile(f *os.File, path string) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("storage: database %s is already open elsewhere: %w", path, err)
	}
	return nil
}
