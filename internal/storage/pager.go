package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"sync"
	"time"
)

// Meta page layout (raw bytes, not a slotted page):
//
//	0  magic uint32
//	4  version uint32
//	8  seq uint64          - alternates between the two meta pages
//	16 checkpointLSN uint64
//	24 nextXID uint64
//	32 gcCSN uint64        - committed entries below this have been pruned
//	40 numPages uint32
//	44 stateRoot uint32    - first page of the checkpoint state chain
//	48 stateLen uint32
//	52 crc32 uint32
const (
	metaMagic      = 0x54534D54 // "TSMT"
	metaVersion    = 1
	metaFieldsSize = 52
)

// MetaInfo is the fixed part of a checkpoint, stored in a meta page.
type MetaInfo struct {
	Seq           uint64
	CheckpointLSN uint64
	NextXID       uint64
	GCCS          uint64
	NumPages      uint32
	StateRoot     PageID
	StateLen      uint32
}

// CheckpointState is the variable part of a checkpoint: the catalog, the
// commit records that have not been pruned yet and the free page list.
type CheckpointState struct {
	Catalog   []byte
	Committed map[uint64]uint64
	FreePages []PageID
}

const stateMagic = 0x54535343 // "TSSC"

// Encode serialises the state.
func (s *CheckpointState) Encode() []byte {
	buf := make([]byte, 0, 64+len(s.Catalog)+16*len(s.Committed))
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:], stateMagic)
	binary.LittleEndian.PutUint32(hdr[4:], 1)
	buf = append(buf, hdr[:]...)
	buf = binary.AppendUvarint(buf, uint64(len(s.Catalog)))
	buf = append(buf, s.Catalog...)
	buf = binary.AppendUvarint(buf, uint64(len(s.Committed)))
	for xid, csn := range s.Committed {
		buf = binary.AppendUvarint(buf, xid)
		buf = binary.AppendUvarint(buf, csn)
	}
	buf = binary.AppendUvarint(buf, uint64(len(s.FreePages)))
	for _, id := range s.FreePages {
		buf = binary.AppendUvarint(buf, uint64(id))
	}
	return buf
}

// DecodeCheckpointState parses the state blob written by Encode.
func DecodeCheckpointState(b []byte) (*CheckpointState, error) {
	if len(b) < 8 || binary.LittleEndian.Uint32(b[0:]) != stateMagic {
		return nil, errors.New("storage: corrupt checkpoint state")
	}
	if v := binary.LittleEndian.Uint32(b[4:]); v != 1 {
		return nil, fmt.Errorf("storage: unsupported checkpoint state version %d", v)
	}
	b = b[8:]
	readUvarint := func() (uint64, error) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, errors.New("storage: corrupt checkpoint state")
		}
		b = b[n:]
		return v, nil
	}
	s := &CheckpointState{Committed: map[uint64]uint64{}}
	n, err := readUvarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(b)) {
		return nil, errors.New("storage: corrupt checkpoint state")
	}
	s.Catalog = append([]byte(nil), b[:n]...)
	b = b[n:]
	count, err := readUvarint()
	if err != nil {
		return nil, err
	}
	for i := uint64(0); i < count; i++ {
		xid, err := readUvarint()
		if err != nil {
			return nil, err
		}
		csn, err := readUvarint()
		if err != nil {
			return nil, err
		}
		s.Committed[xid] = csn
	}
	count, err = readUvarint()
	if err != nil {
		return nil, err
	}
	for i := uint64(0); i < count; i++ {
		id, err := readUvarint()
		if err != nil {
			return nil, err
		}
		s.FreePages = append(s.FreePages, PageID(id))
	}
	return s, nil
}

// Options configures a Pager.
type Options struct {
	// BufferPoolPages is the number of pages cached in memory.
	BufferPoolPages int
	// Sync controls whether commits and checkpoints fsync. Turning it off
	// trades durability against a process crash for speed.
	Sync bool
	// Fault injects crashes into the write-ahead log (testing only).
	Fault *Fault
}

// Recovered describes what Open found on disk.
type Recovered struct {
	State    *CheckpointState
	NextXID  uint64
	GCCS     uint64
	MaxCSN   uint64
	Replayed int
	// Discarded counts batches of page images that were incomplete, which is
	// what a crash in the middle of an append leaves behind.
	Discarded int
	LastLSN   uint64
	Created   bool
}

// Pager ties together the disk file, the buffer pool, the write-ahead log and
// page allocation, and owns the checkpoint protocol.
type Pager struct {
	Disk *DiskManager
	Pool *BufferPool
	WAL  *WAL

	path    string
	walPath string
	opts    Options

	mu         sync.Mutex
	numPages   uint32
	freePages  []PageID
	statePages []PageID
	meta       MetaInfo
	closed     bool
}

// WALPath returns the log path used for a database file.
func WALPath(path string) string { return path + "-wal" }

// Open opens or creates a database file and recovers it to a consistent
// state, replaying the write-ahead log.
func Open(path string, opts Options) (*Pager, *Recovered, error) {
	if opts.BufferPoolPages <= 0 {
		opts.BufferPoolPages = 4096
	}
	disk, err := OpenDisk(path)
	if err != nil {
		return nil, nil, err
	}
	p := &Pager{Disk: disk, path: path, walPath: WALPath(path), opts: opts}
	rec := &Recovered{State: &CheckpointState{Committed: map[uint64]uint64{}}}

	metaA, okA := p.readMeta(MetaPageA)
	metaB, okB := p.readMeta(MetaPageB)
	switch {
	case okA && okB:
		if metaA.Seq >= metaB.Seq {
			p.meta = metaA
		} else {
			p.meta = metaB
		}
	case okA:
		p.meta = metaA
	case okB:
		p.meta = metaB
	default:
		// A brand new database.
		rec.Created = true
		p.numPages = uint32(FirstUserPage)
		p.meta = MetaInfo{}
	}

	if !rec.Created {
		blob, err := p.readState(p.meta.StateRoot, p.meta.StateLen)
		if err != nil {
			disk.Close()
			return nil, nil, err
		}
		st, err := DecodeCheckpointState(blob)
		if err != nil {
			disk.Close()
			return nil, nil, err
		}
		rec.State = st
		p.numPages = p.meta.NumPages
		p.statePages = p.stateChain(p.meta.StateRoot)
		rec.NextXID = p.meta.NextXID
		rec.GCCS = p.meta.GCCS
		for _, csn := range st.Committed {
			if csn > rec.MaxCSN {
				rec.MaxCSN = csn
			}
		}
	}

	// Replay the log. Records at or below the checkpoint LSN are already
	// reflected in the data file. A brand new database file may sit next to a
	// stale log from an earlier incarnation, which must not be replayed.
	//
	// Page images arrive in batches, and a batch is applied only when it is
	// complete: a crash in the middle of an append can leave a prefix of a
	// transaction's pages behind, and applying half of them would leave page
	// chains pointing at pages that were never written.
	var maxXID uint64
	if !rec.Created {
		var pending []Record
		var batchCount uint32
		inBatch := false
		apply := func(r Record) error {
			if r.LSN <= p.meta.CheckpointLSN || r.PageID < FirstUserPage {
				return nil
			}
			if err := p.applyImage(r); err != nil {
				return err
			}
			rec.Replayed++
			return nil
		}
		_, err = ReadWAL(p.walPath, func(r Record) error {
			rec.LastLSN = r.LSN
			switch r.Type {
			case RecBegin, RecAbort:
				if r.XID > maxXID {
					maxXID = r.XID
				}
			case RecCommit:
				if r.XID > maxXID {
					maxXID = r.XID
				}
				if r.CSN > rec.MaxCSN {
					rec.MaxCSN = r.CSN
				}
				rec.State.Committed[r.XID] = r.CSN
			case RecBatchBegin:
				if inBatch {
					rec.Discarded++
				}
				pending = pending[:0]
				batchCount = r.Count
				inBatch = true
			case RecBatchEnd:
				if inBatch && r.Count == batchCount && uint32(len(pending)) == batchCount {
					for _, img := range pending {
						if err := apply(img); err != nil {
							return err
						}
					}
				} else {
					rec.Discarded++
				}
				pending = pending[:0]
				inBatch = false
			case RecPageImage:
				if inBatch {
					pending = append(pending, r)
					return nil
				}
				// An image written before batches existed stands on its own.
				if err := apply(r); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			disk.Close()
			return nil, nil, fmt.Errorf("storage: replaying write-ahead log: %w", err)
		}
		if inBatch {
			rec.Discarded++
		}
	}
	if maxXID+1 > rec.NextXID {
		rec.NextXID = maxXID + 1
	}
	// The file may be longer than the last checkpoint knew about, for instance
	// when a crash interrupted a checkpoint that had already extended it.
	if size, err := disk.Size(); err == nil && size > p.numPages {
		p.numPages = size
	}
	if err := p.rebuildFreeList(); err != nil {
		disk.Close()
		return nil, nil, err
	}
	if err := disk.Sync(); err != nil {
		disk.Close()
		return nil, nil, err
	}

	wal, err := OpenWAL(p.walPath, rec.LastLSN+1, opts.Sync, opts.Fault)
	if err != nil {
		disk.Close()
		return nil, nil, err
	}
	p.WAL = wal
	p.Pool = NewBufferPool(disk, wal, opts.BufferPoolPages)

	if rec.Created {
		// Establish an initial checkpoint state so that the meta page never
		// points at a state chain that does not exist.
		if err := wal.Reset(1); err != nil {
			wal.Close()
			disk.Close()
			return nil, nil, err
		}
		rec.NextXID = 1
		if err := p.PersistState(rec.NextXID, 0, rec.State); err != nil {
			wal.Close()
			disk.Close()
			return nil, nil, err
		}
	}
	return p, rec, nil
}

// rebuildFreeList derives the free page list from the pages themselves: a page
// whose type is free can be handed out again. Deriving it beats trusting the
// list saved in the checkpoint state, because a crash can leave that list
// naming pages which have since been allocated.
func (p *Pager) rebuildFreeList() error {
	free := make([]PageID, 0)
	var buf [PageSize]byte
	for id := PageID(FirstUserPage); uint32(id) < p.numPages; id++ {
		exists, err := p.Disk.ReadPage(id, buf[:])
		if err != nil {
			return err
		}
		if !exists {
			free = append(free, id)
			continue
		}
		pg := &Page{}
		pg.Load(buf[:])
		if pg.IsZero() {
			// Never written: nothing can refer to it.
			free = append(free, id)
			continue
		}
		if !pg.VerifyChecksum() {
			// A corrupt page stays out of the free list: handing it out would
			// destroy whatever it still holds.
			continue
		}
		if pg.Type() == PageTypeFree {
			free = append(free, id)
		}
	}
	p.mu.Lock()
	p.freePages = free
	p.mu.Unlock()
	return nil
}

// applyImage redoes one page image, unless the data file already holds a
// version at least as new.
func (p *Pager) applyImage(r Record) error {
	var buf [PageSize]byte
	exists, err := p.Disk.ReadPage(r.PageID, buf[:])
	if err != nil {
		return err
	}
	if exists && binary.LittleEndian.Uint64(buf[hdrLSN:]) >= r.LSN {
		return nil
	}
	pg := &Page{}
	pg.Load(r.Image)
	pg.Seal()
	if err := p.Disk.WritePage(r.PageID, pg.Bytes()); err != nil {
		return err
	}
	p.mu.Lock()
	if uint32(r.PageID)+1 > p.numPages {
		p.numPages = uint32(r.PageID) + 1
	}
	p.mu.Unlock()
	return nil
}

func (p *Pager) readMeta(id PageID) (MetaInfo, bool) {
	pg := &Page{}
	exists, err := p.Disk.ReadPage(id, pg.buf[:])
	if err != nil || !exists {
		return MetaInfo{}, false
	}
	b := pg.buf[:]
	if binary.LittleEndian.Uint32(b[0:]) != metaMagic {
		return MetaInfo{}, false
	}
	if binary.LittleEndian.Uint32(b[4:]) != metaVersion {
		return MetaInfo{}, false
	}
	if crc32.Checksum(b[:metaFieldsSize], crcTable) != binary.LittleEndian.Uint32(b[metaFieldsSize:]) {
		return MetaInfo{}, false
	}
	return MetaInfo{
		Seq:           binary.LittleEndian.Uint64(b[8:]),
		CheckpointLSN: binary.LittleEndian.Uint64(b[16:]),
		NextXID:       binary.LittleEndian.Uint64(b[24:]),
		GCCS:          binary.LittleEndian.Uint64(b[32:]),
		NumPages:      binary.LittleEndian.Uint32(b[40:]),
		StateRoot:     PageID(binary.LittleEndian.Uint32(b[44:])),
		StateLen:      binary.LittleEndian.Uint32(b[48:]),
	}, true
}

func (p *Pager) writeMeta(m MetaInfo) error {
	id := MetaPageA
	if m.Seq%2 == 1 {
		id = MetaPageB
	}
	b := make([]byte, PageSize)
	binary.LittleEndian.PutUint32(b[0:], metaMagic)
	binary.LittleEndian.PutUint32(b[4:], metaVersion)
	binary.LittleEndian.PutUint64(b[8:], m.Seq)
	binary.LittleEndian.PutUint64(b[16:], m.CheckpointLSN)
	binary.LittleEndian.PutUint64(b[24:], m.NextXID)
	binary.LittleEndian.PutUint64(b[32:], m.GCCS)
	binary.LittleEndian.PutUint32(b[40:], m.NumPages)
	binary.LittleEndian.PutUint32(b[44:], uint32(m.StateRoot))
	binary.LittleEndian.PutUint32(b[48:], m.StateLen)
	binary.LittleEndian.PutUint32(b[metaFieldsSize:], crc32.Checksum(b[:metaFieldsSize], crcTable))
	if err := p.Disk.WritePage(id, b); err != nil {
		return err
	}
	return p.Disk.Sync()
}

func (p *Pager) readState(root PageID, length uint32) ([]byte, error) {
	if root < FirstUserPage {
		return nil, errors.New("storage: checkpoint state root is invalid")
	}
	blob := make([]byte, 0, length)
	id := root
	for id != InvalidPageID && len(blob) < int(length) {
		pg := &Page{}
		exists, err := p.Disk.ReadPage(id, pg.buf[:])
		if err != nil {
			return nil, err
		}
		if !exists || pg.Type() != PageTypeState || !pg.VerifyChecksum() {
			return nil, fmt.Errorf("storage: corrupt checkpoint state page %d", id)
		}
		n := int(pg.Aux())
		if n < 0 || HeaderSize+n > PageSize {
			return nil, fmt.Errorf("storage: corrupt checkpoint state page %d", id)
		}
		blob = append(blob, pg.buf[HeaderSize:HeaderSize+n]...)
		id = pg.Next()
	}
	if len(blob) != int(length) {
		return nil, errors.New("storage: checkpoint state is truncated")
	}
	return blob, nil
}

func (p *Pager) stateChain(root PageID) []PageID {
	var out []PageID
	id := root
	for id != InvalidPageID && id >= FirstUserPage && len(out) < 1<<20 {
		pg := &Page{}
		exists, err := p.Disk.ReadPage(id, pg.buf[:])
		if err != nil || !exists || pg.Type() != PageTypeState {
			break
		}
		out = append(out, id)
		id = pg.Next()
	}
	return out
}

// writeStateLocked writes the state blob to a fresh page chain and syncs it.
func (p *Pager) writeStateLocked(blob []byte) ([]PageID, error) {
	chunk := PageSize - HeaderSize
	var pages []PageID
	for off := 0; off < len(blob) || len(pages) == 0; off += chunk {
		id := p.allocateLocked()
		p.Pool.DropPage(id)
		pages = append(pages, id)
	}
	for i, id := range pages {
		pg := NewPage(id, PageTypeState)
		start := i * chunk
		end := start + chunk
		if end > len(blob) {
			end = len(blob)
		}
		part := blob[start:end]
		copy(pg.buf[HeaderSize:], part)
		pg.SetAux(uint32(len(part)))
		if i+1 < len(pages) {
			pg.SetNext(pages[i+1])
		}
		// State pages are written straight to the data file, ahead of the log
		// images of the page they replace. Stamping them with the next LSN
		// stops recovery from overwriting them with an older image.
		pg.SetLSN(p.WAL.NextLSN())
		pg.Seal()
		if err := p.Disk.WritePage(id, pg.Bytes()); err != nil {
			return nil, err
		}
	}
	if err := p.Disk.Sync(); err != nil {
		return nil, err
	}
	return pages, nil
}

func (p *Pager) allocateLocked() PageID {
	if n := len(p.freePages); n > 0 {
		id := p.freePages[n-1]
		p.freePages = p.freePages[:n-1]
		return id
	}
	id := PageID(p.numPages)
	p.numPages++
	return id
}

// AllocatePage returns a page id, preferring previously freed pages.
func (p *Pager) AllocatePage() PageID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allocateLocked()
}

// FreePage returns a page to the free list. The page is rewritten as a free
// page, so that recovery can rebuild the free list from page types alone; that
// image joins the batch which also carries the change that unlinked it.
func (p *Pager) FreePage(id PageID) {
	if id < FirstUserPage {
		return
	}
	p.Pool.DropPage(id)
	if h, err := p.Pool.NewPage(id, PageTypeFree); err == nil {
		h.Release()
	}
	p.mu.Lock()
	p.freePages = append(p.freePages, id)
	p.mu.Unlock()
}

// NewPage allocates a page and initialises it with the given type.
func (p *Pager) NewPage(typ PageType) (*Handle, PageID, error) {
	id := p.AllocatePage()
	h, err := p.Pool.NewPage(id, typ)
	if err != nil {
		return nil, 0, err
	}
	return h, id, nil
}

// NumPages returns the number of pages in the database file.
func (p *Pager) NumPages() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.numPages
}

// FreePages returns the number of pages on the free list.
func (p *Pager) FreePages() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.freePages)
}

// CheckpointLSN returns the LSN up to which the data file is current.
func (p *Pager) CheckpointLSN() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta.CheckpointLSN
}

// LogDirtyPages appends page images for every page modified since its last
// image; the transaction manager calls it before writing a commit record.
func (p *Pager) LogDirtyPages() error { return p.Pool.LogDirtyPages() }

// StateFunc captures the state a checkpoint makes durable. The pager calls it
// with appends frozen, so that the state matches the log it is about to
// truncate.
type StateFunc func() (st *CheckpointState, nextXID, gcCSN uint64, err error)

// Checkpoint makes the current state durable and resets the log.
//
// The order matters. Page images are logged in a batch and written to the data
// file only while a page still equals its logged image, so the data file never
// runs ahead of the log. Once no page differs from the data file, appends are
// frozen, the state chain and the meta page are written, and only then is the
// log truncated. A crash at any point leaves either the old meta page with a
// complete log, or the new meta page with a complete data file.
func (p *Pager) Checkpoint(state StateFunc) error {
	const rounds = 16
	for round := 0; round < rounds; round++ {
		if err := p.Pool.LogDirtyPages(); err != nil {
			return err
		}
		if err := p.Pool.WriteLogged(); err != nil {
			return err
		}
		unfreeze := p.WAL.FreezeAppends()
		if p.Pool.AnyDirty() {
			// A writer modified a page after its image was taken, so the data
			// file is not current for it yet. Go around again.
			unfreeze()
			continue
		}
		err := p.finishCheckpoint(state)
		unfreeze()
		return err
	}
	// Writers are too busy for the checkpoint to converge. Leaving the log in
	// place is safe: the next checkpoint simply has more to do.
	return nil
}

// finishCheckpoint writes the state chain and the meta page and truncates the
// log. Appends must be frozen.
func (p *Pager) finishCheckpoint(state StateFunc) error {
	if err := p.Disk.Sync(); err != nil {
		return err
	}
	if err := p.WAL.Sync(); err != nil {
		return err
	}
	checkpointLSN := p.WAL.NextLSN() - 1
	st, nextXID, gcCSN, err := state()
	if err != nil {
		return err
	}

	p.mu.Lock()
	st.FreePages = append([]PageID(nil), p.freePages...)
	blob := st.Encode()
	pages, err := p.writeStateLocked(blob)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	old := p.statePages
	p.statePages = pages
	meta := MetaInfo{
		Seq:           p.meta.Seq + 1,
		CheckpointLSN: checkpointLSN,
		NextXID:       nextXID,
		GCCS:          gcCSN,
		NumPages:      p.numPages,
		StateRoot:     pages[0],
		StateLen:      uint32(len(blob)),
	}
	p.mu.Unlock()

	if err := p.writeMeta(meta); err != nil {
		return err
	}
	p.mu.Lock()
	p.meta = meta
	p.mu.Unlock()

	if err := p.WAL.Reset(checkpointLSN + 1); err != nil {
		return err
	}
	for _, id := range old {
		p.FreePage(id)
	}
	return nil
}

// PersistState writes the catalog and transaction state durably without
// truncating the log. DDL uses it so that schema changes survive a crash as
// soon as their transaction commits.
func (p *Pager) PersistState(nextXID, gcCSN uint64, st *CheckpointState) error {
	// The state describes pages; their images have to reach the log first, or
	// a crash could leave a catalog that refers to pages only the log holds.
	if err := p.Pool.LogDirtyPages(); err != nil {
		return err
	}
	p.mu.Lock()
	st.FreePages = append([]PageID(nil), p.freePages...)
	blob := st.Encode()
	pages, err := p.writeStateLocked(blob)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	old := p.statePages
	p.statePages = pages
	meta := p.meta
	meta.Seq++
	meta.NextXID = nextXID
	meta.GCCS = gcCSN
	meta.NumPages = p.numPages
	meta.StateRoot = pages[0]
	meta.StateLen = uint32(len(blob))
	p.mu.Unlock()

	if err := p.writeMeta(meta); err != nil {
		return err
	}
	p.mu.Lock()
	p.meta = meta
	p.mu.Unlock()
	for _, id := range old {
		p.FreePage(id)
	}
	return nil
}

// Close flushes everything and closes the underlying files.
func (p *Pager) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	if err := p.Pool.FlushAllBounded(30 * time.Second); err != nil {
		p.WAL.Close()
		p.Disk.Close()
		return err
	}
	err1 := p.WAL.Close()
	err2 := p.Disk.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// Abort closes the files without flushing, modelling a crash.
func (p *Pager) Abort() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	p.Pool.Abort()
	p.WAL.Close()
	p.Disk.Close()
}

// Remove deletes the database file and its log.
func Remove(path string) error {
	err1 := os.Remove(path)
	err2 := os.Remove(WALPath(path))
	if err1 != nil && !os.IsNotExist(err1) {
		return err1
	}
	if err2 != nil && !os.IsNotExist(err2) {
		return err2
	}
	return nil
}
