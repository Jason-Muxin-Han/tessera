//go:build !unix

package storage

import "os"

// lockFile is a no-op on platforms whose standard library exposes no file
// locking primitive. Opening one database file from two processes is unsafe
// there.
func lockFile(f *os.File, path string) error { return nil }
