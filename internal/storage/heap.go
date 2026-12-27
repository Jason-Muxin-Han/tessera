package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/Jason-Muxin-Han/tessera/internal/codec"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// RID identifies one row version: a page, a slot within that page and the
// generation of the slot. The generation is what makes a stale reference
// detectable: when a slot is reused the generation moves on, so an index
// entry or cursor that still names the old occupant no longer resolves.
type RID struct {
	Page PageID
	Slot uint16
	Gen  uint16
}

// Pack squeezes the identifier into 64 bits.
func (r RID) Pack() uint64 {
	return uint64(r.Page)<<32 | uint64(r.Slot)<<16 | uint64(r.Gen)
}

// UnpackRID reverses Pack.
func UnpackRID(u uint64) RID {
	return RID{Page: PageID(u >> 32), Slot: uint16(u >> 16), Gen: uint16(u)}
}

func (r RID) String() string { return fmt.Sprintf("(%d,%d,%d)", r.Page, r.Slot, r.Gen) }

// ErrVersionNotFound reports a row version that no longer exists.
var ErrVersionNotFound = errors.New("storage: row version not found")

// Row versions are stored as cells with a fixed 17 byte header:
//
//	xmin uint64 | xmax uint64 | flags uint8 | payload
//
// xmin is the transaction that created the version, xmax the transaction that
// deleted or superseded it (0 if none). The flags record what garbage
// collection has resolved, so that old versions stay self-describing once the
// commit records that explain them have been pruned.
const versionHeaderSize = 17

const (
	// FlagXMinCommitted marks a version whose creator is known to have
	// committed before every snapshot that can still be active.
	FlagXMinCommitted uint8 = 1 << 0
	// FlagXMaxCommitted marks a version whose deleter is known to have
	// committed before every snapshot that can still be active.
	FlagXMaxCommitted uint8 = 1 << 1
	// FlagOverflow marks a payload that references overflow pages.
	FlagOverflow uint8 = 1 << 2
)

// VersionHeader is the MVCC header of a row version.
type VersionHeader struct {
	XMin, XMax uint64
	Flags      uint8
}

// ParseVersion splits a stored cell into its MVCC header and payload.
func ParseVersion(cell []byte) (VersionHeader, []byte, error) { return parseVersion(cell) }

// PutVersionHeader rewrites the MVCC header of a stored cell in place.
func PutVersionHeader(cell []byte, h VersionHeader) { putVersionHeader(cell, h) }

func parseVersion(cell []byte) (VersionHeader, []byte, error) {
	if len(cell) < versionHeaderSize {
		return VersionHeader{}, nil, errors.New("storage: truncated row version")
	}
	h := VersionHeader{
		XMin:  binary.LittleEndian.Uint64(cell[0:]),
		XMax:  binary.LittleEndian.Uint64(cell[8:]),
		Flags: cell[16],
	}
	return h, cell[versionHeaderSize:], nil
}

func buildVersion(h VersionHeader, payload []byte) []byte {
	cell := make([]byte, versionHeaderSize+len(payload))
	binary.LittleEndian.PutUint64(cell[0:], h.XMin)
	binary.LittleEndian.PutUint64(cell[8:], h.XMax)
	cell[16] = h.Flags
	copy(cell[versionHeaderSize:], payload)
	return cell
}

func putVersionHeader(cell []byte, h VersionHeader) {
	binary.LittleEndian.PutUint64(cell[0:], h.XMin)
	binary.LittleEndian.PutUint64(cell[8:], h.XMax)
	cell[16] = h.Flags
}

// Heap is a table's row store: a chain of heap pages holding MVCC versions.
//
// Every insert appends a new version; updates append a new version and stamp
// xmax on the old one; deletes stamp xmax. Nothing is ever overwritten, which
// is why rollback needs no undo and why readers never block writers.
//
// Locking: pages are protected by the buffer pool's latches. chainMu guards
// the page chain itself: scans hold it shared, unlinking a page holds it
// exclusively. The free space map is only touched by writers, which the
// transaction manager serialises per table.
type Heap struct {
	pager   *Pager
	first   PageID
	chainMu sync.RWMutex

	mu     sync.Mutex
	fsm    map[PageID]uint16 // free bytes per page
	cursor PageID            // first page that may still have room
	tail   PageID
	pages  int
	loaded bool
}

// CreateHeap allocates the first page of a new table.
func CreateHeap(p *Pager) (*Heap, error) {
	h, id, err := p.NewPage(PageTypeHeap)
	if err != nil {
		return nil, err
	}
	h.Release()
	return OpenHeap(p, id), nil
}

// OpenHeap attaches to an existing table. The free space map is built lazily
// on the first insert, so opening a database stays cheap.
func OpenHeap(p *Pager, first PageID) *Heap {
	return &Heap{pager: p, first: first, cursor: first, tail: InvalidPageID}
}

// FirstPage returns the page that anchors the table.
func (h *Heap) FirstPage() PageID { return h.first }

func (h *Heap) loadFSMLocked() error {
	h.fsm = make(map[PageID]uint16)
	h.pages = 0
	h.tail = InvalidPageID
	pid := h.first
	for pid != InvalidPageID {
		hd, err := h.pager.Pool.FetchShared(pid)
		if err != nil {
			return err
		}
		pg := hd.Page()
		if pg.Type() != PageTypeHeap {
			hd.Release()
			return fmt.Errorf("storage: page %d is not a heap page", pid)
		}
		h.fsm[pid] = uint16(pg.FreeSpace())
		next := pg.Next()
		hd.Release()
		h.tail = pid
		h.pages++
		pid = next
	}
	h.cursor = h.first
	h.loaded = true
	return nil
}

func (h *Heap) ensureLoaded() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.loaded {
		return nil
	}
	return h.loadFSMLocked()
}

// findPageLocked returns the first page at or after the cursor with room for
// need bytes, advancing the cursor past full pages.
func (h *Heap) findPageLocked(need int) (PageID, error) {
	pid := h.cursor
	for pid != InvalidPageID {
		if int(h.fsm[pid]) >= need {
			h.cursor = pid
			return pid, nil
		}
		hd, err := h.pager.Pool.FetchShared(pid)
		if err != nil {
			return InvalidPageID, err
		}
		next := hd.Page().Next()
		hd.Release()
		pid = next
	}
	h.cursor = InvalidPageID
	return InvalidPageID, nil
}

// appendPage adds a page to the end of the chain.
func (h *Heap) appendPage() (PageID, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.loaded {
		if err := h.loadFSMLocked(); err != nil {
			return InvalidPageID, err
		}
	}
	tail := h.tail
	hd, id, err := h.pager.NewPage(PageTypeHeap)
	if err != nil {
		return InvalidPageID, err
	}
	hd.Release()
	if tail != InvalidPageID {
		hd, err := h.pager.Pool.FetchExclusive(tail)
		if err != nil {
			return InvalidPageID, err
		}
		hd.Page().SetNext(id)
		hd.MarkDirty()
		hd.Release()
	}
	hd, err = h.pager.Pool.FetchExclusive(id)
	if err != nil {
		return InvalidPageID, err
	}
	hd.Page().SetPrev(tail)
	hd.MarkDirty()
	hd.Release()
	h.tail = id
	h.fsm[id] = uint16(PageSize - HeaderSize)
	h.pages++
	if h.cursor == InvalidPageID {
		h.cursor = id
	}
	return id, nil
}

// Insert stores a new row version created by transaction xmin and returns its
// identifier. The payload is the encoded row (see EncodeRow).
func (h *Heap) Insert(payload []byte, xmin uint64) (RID, error) {
	cell := buildVersion(VersionHeader{XMin: xmin}, payload)
	if len(cell) > MaxCellLen() {
		return RID{}, errors.New("storage: row is too large for a page")
	}
	if err := h.ensureLoaded(); err != nil {
		return RID{}, err
	}
	h.chainMu.RLock()
	defer h.chainMu.RUnlock()

	need := len(cell) + SlotSize
	h.mu.Lock()
	pid, err := h.findPageLocked(need)
	h.mu.Unlock()
	if err != nil {
		return RID{}, err
	}
	if pid == InvalidPageID {
		if pid, err = h.appendPage(); err != nil {
			return RID{}, err
		}
	}
	for {
		hd, err := h.pager.Pool.FetchExclusive(pid)
		if err != nil {
			return RID{}, err
		}
		pg := hd.Page()
		if pg.Type() != PageTypeHeap {
			hd.Release()
			return RID{}, fmt.Errorf("storage: page %d is not a heap page", pid)
		}
		// If the insert reuses a slot, its generation moves on so that stale
		// references to the previous occupant stop resolving.
		if s, ok := pg.findFreeSlot(); ok {
			pg.BumpGen(s)
		}
		slot, ok := pg.InsertCell(cell)
		if ok {
			rid := RID{Page: pid, Slot: uint16(slot), Gen: pg.CellGen(slot)}
			free := pg.FreeSpace()
			hd.MarkDirty()
			hd.Release()
			h.mu.Lock()
			h.fsm[pid] = uint16(free)
			h.cursor = pid
			h.mu.Unlock()
			return rid, nil
		}
		next := pg.Next()
		hd.Release()
		h.mu.Lock()
		h.fsm[pid] = 0
		h.cursor = next
		h.mu.Unlock()
		if next == InvalidPageID {
			if pid, err = h.appendPage(); err != nil {
				return RID{}, err
			}
		} else {
			pid = next
		}
	}
}

// Fetch returns a copy of the version stored at rid.
func (h *Heap) Fetch(rid RID) (VersionHeader, []byte, error) {
	hd, err := h.pager.Pool.FetchShared(rid.Page)
	if err != nil {
		return VersionHeader{}, nil, err
	}
	pg := hd.Page()
	cell := pg.Cell(int(rid.Slot))
	if pg.Type() != PageTypeHeap || cell == nil || pg.CellGen(int(rid.Slot)) != rid.Gen {
		hd.Release()
		return VersionHeader{}, nil, ErrVersionNotFound
	}
	hdr, payload, err := parseVersion(cell)
	out := append([]byte(nil), payload...)
	hd.Release()
	return hdr, out, err
}

// FetchIf returns a copy of the version at rid when pred accepts its header.
// pred runs while the page latch is held, which is where visibility has to be
// decided so that it cannot race with garbage collection.
func (h *Heap) FetchIf(rid RID, pred func(hdr VersionHeader) bool) (VersionHeader, []byte, bool, error) {
	hd, err := h.pager.Pool.FetchShared(rid.Page)
	if err != nil {
		return VersionHeader{}, nil, false, err
	}
	pg := hd.Page()
	cell := pg.Cell(int(rid.Slot))
	if pg.Type() != PageTypeHeap || cell == nil || pg.CellGen(int(rid.Slot)) != rid.Gen {
		hd.Release()
		return VersionHeader{}, nil, false, nil
	}
	hdr, payload, err := parseVersion(cell)
	if err != nil {
		hd.Release()
		return VersionHeader{}, nil, false, err
	}
	ok := pred(hdr)
	var out []byte
	if ok {
		out = append([]byte(nil), payload...)
	}
	hd.Release()
	return hdr, out, ok, nil
}

// SetHeader rewrites the MVCC header of a version in place.
func (h *Heap) SetHeader(rid RID, hdr VersionHeader) error {
	hd, err := h.pager.Pool.FetchExclusive(rid.Page)
	if err != nil {
		return err
	}
	pg := hd.Page()
	cell := pg.Cell(int(rid.Slot))
	if pg.Type() != PageTypeHeap || cell == nil || pg.CellGen(int(rid.Slot)) != rid.Gen {
		hd.Release()
		return ErrVersionNotFound
	}
	if len(cell) < versionHeaderSize {
		hd.Release()
		return errors.New("storage: truncated row version")
	}
	putVersionHeader(cell, hdr)
	hd.MarkDirty()
	hd.Release()
	return nil
}

// DeleteVersion removes a version and frees any overflow pages it owns.
func (h *Heap) DeleteVersion(rid RID) error {
	hd, err := h.pager.Pool.FetchExclusive(rid.Page)
	if err != nil {
		return err
	}
	pg := hd.Page()
	cell := pg.Cell(int(rid.Slot))
	if pg.Type() != PageTypeHeap || cell == nil || pg.CellGen(int(rid.Slot)) != rid.Gen {
		hd.Release()
		return ErrVersionNotFound
	}
	_, payload, err := parseVersion(cell)
	if err != nil {
		hd.Release()
		return err
	}
	refs := overflowRefs(payload)
	pg.DeleteCell(int(rid.Slot))
	free := pg.FreeSpace()
	hd.MarkDirty()
	hd.Release()

	h.mu.Lock()
	if h.fsm != nil {
		h.fsm[rid.Page] = uint16(free)
		// Space reappeared in a page the cursor may have skipped.
		h.cursor = h.first
	}
	h.mu.Unlock()
	for _, ref := range refs {
		h.freeBlob(ref)
	}
	return nil
}

// Scan visits every version in the table. The payload aliases the page and is
// only valid for the duration of the callback; the callback must not modify
// the heap.
//
// Visibility must be resolved inside the callback: it runs while the page
// latch is held, which is what keeps it consistent with garbage collection
// pruning the commit records that explain a version.
func (h *Heap) Scan(fn func(rid RID, hdr VersionHeader, payload []byte) error) error {
	h.chainMu.RLock()
	defer h.chainMu.RUnlock()
	pid := h.first
	for pid != InvalidPageID {
		hd, err := h.pager.Pool.FetchShared(pid)
		if err != nil {
			return err
		}
		pg := hd.Page()
		if pg.Type() != PageTypeHeap {
			hd.Release()
			return fmt.Errorf("storage: page %d is not a heap page", pid)
		}
		next := pg.Next()
		n := pg.SlotCount()
		for s := 0; s < n; s++ {
			cell := pg.Cell(s)
			if cell == nil {
				continue
			}
			hdr, payload, err := parseVersion(cell)
			if err != nil {
				hd.Release()
				return err
			}
			rid := RID{Page: pid, Slot: uint16(s), Gen: pg.CellGen(s)}
			if err := fn(rid, hdr, payload); err != nil {
				hd.Release()
				return err
			}
		}
		hd.Release()
		pid = next
	}
	return nil
}

// PageIDs returns the chain of heap pages.
func (h *Heap) PageIDs() ([]PageID, error) {
	h.chainMu.RLock()
	defer h.chainMu.RUnlock()
	var out []PageID
	pid := h.first
	for pid != InvalidPageID {
		hd, err := h.pager.Pool.FetchShared(pid)
		if err != nil {
			return nil, err
		}
		pg := hd.Page()
		if pg.Type() != PageTypeHeap {
			hd.Release()
			return nil, fmt.Errorf("storage: page %d is not a heap page", pid)
		}
		next := pg.Next()
		hd.Release()
		out = append(out, pid)
		pid = next
	}
	return out, nil
}

// EditPage runs fn against a heap page under its exclusive latch. It is how
// garbage collection rewrites versions in place.
func (h *Heap) EditPage(pid PageID, fn func(pg *Page) error) error {
	hd, err := h.pager.Pool.FetchExclusive(pid)
	if err != nil {
		return err
	}
	pg := hd.Page()
	if pg.Type() != PageTypeHeap {
		hd.Release()
		return fmt.Errorf("storage: page %d is not a heap page", pid)
	}
	if err := fn(pg); err != nil {
		hd.Release()
		return err
	}
	free := pg.FreeSpace()
	hd.MarkDirty()
	hd.Release()
	h.mu.Lock()
	if h.fsm != nil {
		h.fsm[pid] = uint16(free)
	}
	h.mu.Unlock()
	return nil
}

// UnlinkPage removes an empty page from the chain and frees it. The first page
// of the table is never unlinked, so the table's anchor stays valid.
func (h *Heap) UnlinkPage(pid PageID) error {
	if pid == h.first {
		return nil
	}
	h.chainMu.Lock()
	defer h.chainMu.Unlock()
	hd, err := h.pager.Pool.FetchExclusive(pid)
	if err != nil {
		return err
	}
	pg := hd.Page()
	if pg.Type() != PageTypeHeap {
		hd.Release()
		return fmt.Errorf("storage: page %d is not a heap page", pid)
	}
	if pg.LiveCells() != 0 {
		hd.Release()
		return errors.New("storage: cannot unlink a page that still holds versions")
	}
	prev, next := pg.Prev(), pg.Next()
	hd.Release()

	if prev != InvalidPageID {
		hd, err := h.pager.Pool.FetchExclusive(prev)
		if err != nil {
			return err
		}
		hd.Page().SetNext(next)
		hd.MarkDirty()
		hd.Release()
	}
	if next != InvalidPageID {
		hd, err := h.pager.Pool.FetchExclusive(next)
		if err != nil {
			return err
		}
		hd.Page().SetPrev(prev)
		hd.MarkDirty()
		hd.Release()
	}
	h.mu.Lock()
	delete(h.fsm, pid)
	if h.tail == pid {
		h.tail = prev
	}
	if h.cursor == pid {
		h.cursor = prev
	}
	h.pages--
	h.mu.Unlock()
	h.pager.FreePage(pid)
	return nil
}

// PageCount returns the number of pages in the table.
func (h *Heap) PageCount() (int, error) {
	if err := h.ensureLoaded(); err != nil {
		return 0, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pages, nil
}

// ---- row encoding with overflow ----

func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// overflowRefs lists the first page of every overflow chain in a payload.
func overflowRefs(payload []byte) []PageID {
	var refs []PageID
	for len(payload) > 0 {
		if payload[0] == codec.TagOverflow {
			if len(payload) < 2 {
				return refs
			}
			_, n := binary.Uvarint(payload[2:])
			if n <= 0 {
				return refs
			}
			payload = payload[2+n:]
			first, n := binary.Uvarint(payload)
			if n <= 0 {
				return refs
			}
			payload = payload[n:]
			refs = append(refs, PageID(first))
			continue
		}
		_, n, err := codec.DecodeValue(payload)
		if err != nil {
			return refs
		}
		payload = payload[n:]
	}
	return refs
}

// EncodeRow encodes a row for storage. Rows that do not fit in a page move
// their widest TEXT and BLOB columns into overflow page chains.
func (h *Heap) EncodeRow(vals []types.Value) ([]byte, error) {
	maxPayload := MaxCellLen() - versionHeaderSize
	buf := codec.EncodeTuple(nil, vals)
	if len(buf) <= maxPayload {
		return buf, nil
	}
	type candidate struct {
		idx, size int
	}
	var cands []candidate
	for i, v := range vals {
		if v.T == types.TypeString || v.T == types.TypeBytes {
			cands = append(cands, candidate{i, len(codec.AppendValue(nil, v))})
		}
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].size > cands[b].size })

	overflow := map[int]PageID{}
	size := len(buf)
	var written []PageID
	for _, c := range cands {
		if size <= maxPayload {
			break
		}
		v := vals[c.idx]
		data := []byte(v.S)
		if v.T == types.TypeBytes {
			data = v.B
		}
		first, err := h.writeBlob(data)
		if err != nil {
			for _, p := range written {
				h.freeBlob(p)
			}
			return nil, err
		}
		written = append(written, first)
		overflow[c.idx] = first
		refSize := 2 + uvarintLen(uint64(len(data))) + uvarintLen(uint64(first))
		size = size - c.size + refSize
	}
	if size > maxPayload {
		for _, p := range written {
			h.freeBlob(p)
		}
		return nil, errors.New("storage: row is too large")
	}

	out := make([]byte, 0, size)
	for i, v := range vals {
		first, ok := overflow[i]
		if !ok {
			out = codec.AppendValue(out, v)
			continue
		}
		n := len(v.S)
		if v.T == types.TypeBytes {
			n = len(v.B)
		}
		out = append(out, codec.TagOverflow, byte(v.T))
		out = binary.AppendUvarint(out, uint64(n))
		out = binary.AppendUvarint(out, uint64(first))
	}
	return out, nil
}

// DecodeRow decodes a payload produced by EncodeRow, fetching any overflow
// chains.
func (h *Heap) DecodeRow(payload []byte) ([]types.Value, error) {
	var out []types.Value
	for len(payload) > 0 {
		if payload[0] == codec.TagOverflow {
			if len(payload) < 2 {
				return nil, errors.New("storage: truncated overflow reference")
			}
			typ := types.Type(payload[1])
			length, n := binary.Uvarint(payload[2:])
			if n <= 0 {
				return nil, errors.New("storage: truncated overflow reference")
			}
			payload = payload[2+n:]
			first, n := binary.Uvarint(payload)
			if n <= 0 {
				return nil, errors.New("storage: truncated overflow reference")
			}
			payload = payload[n:]
			data, err := h.readBlob(PageID(first), int(length))
			if err != nil {
				return nil, err
			}
			switch typ {
			case types.TypeString:
				out = append(out, types.Str(string(data)))
			case types.TypeBytes:
				out = append(out, types.Bytes(data))
			default:
				return nil, errors.New("storage: overflow column has an unsupported type")
			}
			continue
		}
		v, n, err := codec.DecodeValue(payload)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		payload = payload[n:]
	}
	return out, nil
}

func (h *Heap) writeBlob(data []byte) (PageID, error) {
	chunk := PageSize - HeaderSize
	first := InvalidPageID
	prev := InvalidPageID
	for off := 0; ; off += chunk {
		hd, id, err := h.pager.NewPage(PageTypeOverflow)
		if err != nil {
			return InvalidPageID, err
		}
		pg := hd.Page()
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		part := data[off:end]
		copy(pg.buf[HeaderSize:], part)
		pg.SetAux(uint32(len(part)))
		pg.SetPrev(prev)
		hd.MarkDirty()
		hd.Release()
		if prev != InvalidPageID {
			hd, err := h.pager.Pool.FetchExclusive(prev)
			if err != nil {
				return InvalidPageID, err
			}
			hd.Page().SetNext(id)
			hd.MarkDirty()
			hd.Release()
		}
		if first == InvalidPageID {
			first = id
		}
		prev = id
		if end == len(data) {
			break
		}
	}
	return first, nil
}

func (h *Heap) readBlob(first PageID, length int) ([]byte, error) {
	if length < 0 || length > 1<<30 {
		return nil, errors.New("storage: invalid overflow length")
	}
	out := make([]byte, 0, length)
	id := first
	for id != InvalidPageID && len(out) < length {
		hd, err := h.pager.Pool.FetchShared(id)
		if err != nil {
			return nil, err
		}
		pg := hd.Page()
		if pg.Type() != PageTypeOverflow {
			hd.Release()
			return nil, fmt.Errorf("storage: page %d is not an overflow page", id)
		}
		n := int(pg.Aux())
		if n < 0 || HeaderSize+n > PageSize {
			hd.Release()
			return nil, fmt.Errorf("storage: corrupt overflow page %d", id)
		}
		out = append(out, pg.buf[HeaderSize:HeaderSize+n]...)
		next := pg.Next()
		hd.Release()
		id = next
	}
	if len(out) != length {
		return nil, errors.New("storage: overflow chain is truncated")
	}
	return out, nil
}

func (h *Heap) freeBlob(first PageID) {
	id := first
	for id != InvalidPageID {
		hd, err := h.pager.Pool.FetchExclusive(id)
		if err != nil {
			return
		}
		pg := hd.Page()
		if pg.Type() != PageTypeOverflow {
			hd.Release()
			return
		}
		next := pg.Next()
		pg.Reset(PageTypeFree)
		hd.MarkDirty()
		hd.Release()
		h.pager.FreePage(id)
		id = next
	}
}

// Drop frees every page of the table. The heap must not be used afterwards.
func (h *Heap) Drop() error {
	ids, err := h.PageIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		hd, err := h.pager.Pool.FetchExclusive(id)
		if err != nil {
			return err
		}
		pg := hd.Page()
		for s := 0; s < pg.SlotCount(); s++ {
			if cell := pg.Cell(s); cell != nil {
				if _, payload, err := parseVersion(cell); err == nil {
					for _, ref := range overflowRefs(payload) {
						h.freeBlob(ref)
					}
				}
			}
		}
		pg.Reset(PageTypeFree)
		hd.MarkDirty()
		hd.Release()
		h.pager.FreePage(id)
	}
	return nil
}
