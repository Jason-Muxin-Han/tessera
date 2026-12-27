package storage

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand"
	"os"
	"sync"
)

// The write-ahead log is a sequence of self-describing records:
//
//	magic uint32 | lsn uint64 | type uint8 | length uint32 | crc32 uint32 | payload
//
// The CRC covers the LSN, type, length and payload. Because records are only
// ever appended, a torn write can only affect the tail, so recovery stops at
// the first record that fails validation.
const (
	walMagic      = 0x5453574C // "TSWL"
	walHeaderSize = 21
)

// RecordType identifies the kind of a WAL record.
type RecordType uint8

const (
	// RecBegin marks the start of a transaction. It is what lets recovery
	// learn the highest transaction id in use, so ids are never reused.
	RecBegin RecordType = 1
	// RecCommit durably records that a transaction committed, with the commit
	// sequence number that orders it against other commits.
	RecCommit RecordType = 2
	// RecAbort records an explicit rollback.
	RecAbort RecordType = 3
	// RecPageImage carries a full page image. Tessera uses physical redo with
	// page images, which is idempotent and needs no undo because MVCC hides
	// uncommitted versions.
	RecPageImage RecordType = 4
	// RecCheckpoint is a marker written at the start of a checkpoint.
	RecCheckpoint RecordType = 5
	// RecBatchBegin opens a group of page images that recovery applies as a
	// unit. Its payload is the number of images that follow.
	RecBatchBegin RecordType = 6
	// RecBatchEnd closes the group. Its payload repeats the image count, so a
	// batch that lost records to a torn write is recognised and discarded.
	RecBatchEnd RecordType = 7
)

// Record is a decoded WAL record.
type Record struct {
	LSN    uint64
	Type   RecordType
	XID    uint64
	CSN    uint64
	PageID PageID
	Image  []byte
	// Count is the number of page images announced by a batch record.
	Count uint32
}

// ErrSimulatedCrash is returned by WAL operations once a fault injector has
// tripped. Tests use it to model a process that dies mid-write.
var ErrSimulatedCrash = errors.New("storage: simulated crash")

// Fault injects crashes into the WAL for durability testing.
type Fault struct {
	mu      sync.Mutex
	after   int
	ops     int
	torn    bool
	rng     *rand.Rand
	tripped bool
}

// NewFault returns a fault injector that allows the first after records to be
// written and then crashes. With torn set, the crashing record is written only
// partially, modelling a write that was interrupted.
func NewFault(after int, torn bool, seed int64) *Fault {
	return &Fault{after: after, torn: torn, rng: rand.New(rand.NewSource(seed))}
}

func (f *Fault) beforeWrite(n int) (prefix int, crash bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tripped {
		return 0, true
	}
	f.ops++
	if f.ops <= f.after {
		return 0, false
	}
	f.tripped = true
	if !f.torn {
		return 0, true
	}
	// Anywhere from a header fragment to one byte short of the full record.
	return 1 + f.rng.Intn(n-1), true
}

// WAL is an append-only log of records with monotonic LSNs.
type WAL struct {
	// barrier is held shared by every append and exclusively while a
	// checkpoint captures the state it is about to make durable, so that no
	// record can slip in between the capture and the truncation.
	barrier sync.RWMutex
	mu      sync.Mutex
	file    *os.File
	path    string
	nextLSN uint64
	size    int64
	fsync   bool
	fault   *Fault
}

// OpenWAL opens or creates a log whose next record will carry startLSN.
func OpenWAL(path string, startLSN uint64, fsync bool, fault *Fault) (*WAL, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, err
	}
	return &WAL{file: f, path: path, nextLSN: startLSN, size: st.Size(), fsync: fsync, fault: fault}, nil
}

func (w *WAL) append(typ RecordType, payload []byte) (uint64, error) {
	w.barrier.RLock()
	defer w.barrier.RUnlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return 0, errors.New("storage: write-ahead log is closed")
	}
	lsn := w.nextLSN
	buf := make([]byte, walHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:], walMagic)
	binary.LittleEndian.PutUint64(buf[4:], lsn)
	buf[12] = byte(typ)
	binary.LittleEndian.PutUint32(buf[13:], uint32(len(payload)))
	crc := crc32.Update(0, crcTable, buf[4:17])
	crc = crc32.Update(crc, crcTable, payload)
	binary.LittleEndian.PutUint32(buf[17:], crc)
	copy(buf[walHeaderSize:], payload)

	if w.fault != nil {
		if prefix, crash := w.fault.beforeWrite(len(buf)); crash {
			if prefix > 0 {
				w.file.Write(buf[:prefix])
			}
			return 0, ErrSimulatedCrash
		}
	}
	n, err := w.file.Write(buf)
	w.size += int64(n)
	if err != nil {
		return 0, err
	}
	w.nextLSN++
	return lsn, nil
}

func u64(v uint64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return b[:]
}

// AppendBegin logs the start of a transaction.
func (w *WAL) AppendBegin(xid uint64) (uint64, error) { return w.append(RecBegin, u64(xid)) }

// AppendCommit logs a commit together with its commit sequence number.
func (w *WAL) AppendCommit(xid, csn uint64) (uint64, error) {
	p := make([]byte, 16)
	binary.LittleEndian.PutUint64(p[0:], xid)
	binary.LittleEndian.PutUint64(p[8:], csn)
	return w.append(RecCommit, p)
}

// AppendAbort logs a rollback.
func (w *WAL) AppendAbort(xid uint64) (uint64, error) { return w.append(RecAbort, u64(xid)) }

// AppendCheckpoint logs a checkpoint marker.
func (w *WAL) AppendCheckpoint() (uint64, error) { return w.append(RecCheckpoint, nil) }

func u32(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

// AppendBatchBegin opens a batch of count page images.
func (w *WAL) AppendBatchBegin(count uint32) (uint64, error) {
	return w.append(RecBatchBegin, u32(count))
}

// AppendBatchEnd closes a batch of count page images.
func (w *WAL) AppendBatchEnd(count uint32) (uint64, error) {
	return w.append(RecBatchEnd, u32(count))
}

// FreezeAppends blocks new records and returns the function that releases the
// block. It must not be held across an append.
func (w *WAL) FreezeAppends() func() {
	w.barrier.Lock()
	return w.barrier.Unlock
}

// LogPage appends a full page image and returns its LSN.
func (w *WAL) LogPage(id PageID, image []byte) (uint64, error) {
	if len(image) != PageSize {
		return 0, fmt.Errorf("storage: page image has %d bytes, want %d", len(image), PageSize)
	}
	p := make([]byte, 4+PageSize)
	binary.LittleEndian.PutUint32(p[0:], uint32(id))
	copy(p[4:], image)
	return w.append(RecPageImage, p)
}

// Sync makes every appended record durable.
func (w *WAL) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil || !w.fsync {
		return nil
	}
	return w.file.Sync()
}

// NextLSN returns the LSN the next record will receive.
func (w *WAL) NextLSN() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nextLSN
}

// Size returns the log size in bytes.
func (w *WAL) Size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.size
}

// Reset truncates the log. It is only called once a checkpoint has made
// everything before startLSN redundant.
func (w *WAL) Reset(startLSN uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return errors.New("storage: write-ahead log is closed")
	}
	if err := w.file.Truncate(0); err != nil {
		return err
	}
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if w.fsync {
		if err := w.file.Sync(); err != nil {
			return err
		}
	}
	w.size = 0
	if startLSN > w.nextLSN {
		w.nextLSN = startLSN
	}
	return nil
}

// Close closes the log file.
func (w *WAL) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// ReadWAL walks the log, calling fn for each valid record, and returns the
// highest LSN seen. Scanning stops silently at the first record that fails
// validation: that can only be a torn tail. A missing log is not an error.
func ReadWAL(path string, fn func(Record) error) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var last uint64
	var hdr [walHeaderSize]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return last, nil // clean end of log or torn header
		}
		if binary.LittleEndian.Uint32(hdr[0:]) != walMagic {
			return last, nil
		}
		lsn := binary.LittleEndian.Uint64(hdr[4:])
		typ := RecordType(hdr[12])
		length := binary.LittleEndian.Uint32(hdr[13:])
		want := binary.LittleEndian.Uint32(hdr[17:])
		if length > 64<<20 {
			return last, nil
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return last, nil // torn payload
		}
		crc := crc32.Update(0, crcTable, hdr[4:17])
		crc = crc32.Update(crc, crcTable, payload)
		if crc != want {
			return last, nil
		}
		rec := Record{LSN: lsn, Type: typ}
		switch typ {
		case RecBegin, RecAbort:
			if len(payload) != 8 {
				return last, nil
			}
			rec.XID = binary.LittleEndian.Uint64(payload)
		case RecCommit:
			if len(payload) != 16 {
				return last, nil
			}
			rec.XID = binary.LittleEndian.Uint64(payload[0:])
			rec.CSN = binary.LittleEndian.Uint64(payload[8:])
		case RecPageImage:
			if len(payload) != 4+PageSize {
				return last, nil
			}
			rec.PageID = PageID(binary.LittleEndian.Uint32(payload))
			rec.Image = payload[4:]
		case RecCheckpoint:
		case RecBatchBegin, RecBatchEnd:
			if len(payload) != 4 {
				return last, nil
			}
			rec.Count = binary.LittleEndian.Uint32(payload)
		default:
			return last, nil
		}
		if err := fn(rec); err != nil {
			return last, err
		}
		if lsn > last {
			last = lsn
		}
	}
}
