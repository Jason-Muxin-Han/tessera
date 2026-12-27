package storage

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// DiskManager performs raw page I/O against the database file. It owns no
// state beyond the file handle; page accounting lives in the Pager.
type DiskManager struct {
	mu   sync.Mutex
	file *os.File
	path string
}

// OpenDisk opens (creating if necessary) a database file. The file size must
// be a multiple of the page size, which rules out truncated or foreign files.
func OpenDisk(path string) (*DiskManager, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size()%PageSize != 0 {
		f.Close()
		return nil, fmt.Errorf("storage: database file %s has size %d, not a multiple of the page size", path, st.Size())
	}
	if err := lockFile(f, path); err != nil {
		f.Close()
		return nil, err
	}
	return &DiskManager{file: f, path: path}, nil
}

// ReadPage fills buf with the contents of a page. It reports whether the page
// exists in the file; a page beyond the end of the file reads as zeroes.
func (d *DiskManager) ReadPage(id PageID, buf []byte) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.file.ReadAt(buf, int64(id)*PageSize)
	if err == io.EOF {
		if n == 0 {
			clear(buf)
			return false, nil
		}
		return false, io.ErrUnexpectedEOF
	}
	if err != nil {
		return false, err
	}
	if n != PageSize {
		return false, io.ErrUnexpectedEOF
	}
	return true, nil
}

// WritePage writes a page image at its offset, extending the file if needed.
func (d *DiskManager) WritePage(id PageID, buf []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(buf) != PageSize {
		return fmt.Errorf("storage: page image has %d bytes, want %d", len(buf), PageSize)
	}
	_, err := d.file.WriteAt(buf, int64(id)*PageSize)
	return err
}

// Sync flushes the operating system's buffers for the file.
func (d *DiskManager) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.file.Sync()
}

// Truncate shrinks the file to the given number of pages.
func (d *DiskManager) Truncate(pages uint32) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.file.Truncate(int64(pages) * PageSize)
}

// Size returns the file size in pages.
func (d *DiskManager) Size() (uint32, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, err := d.file.Stat()
	if err != nil {
		return 0, err
	}
	return uint32(st.Size() / PageSize), nil
}

// Close closes the file.
func (d *DiskManager) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file == nil {
		return nil
	}
	err := d.file.Close()
	d.file = nil
	return err
}
