// Package storage implements Tessera's on-disk layer: slotted pages, the
// buffer pool, the write-ahead log, B+tree indexes and the MVCC heap.
package storage

import (
	"encoding/binary"
	"hash/crc32"
)

// PageSize is the fixed size of every page in the database file.
const PageSize = 4096

// PageID identifies a page by its offset in the file (page N lives at byte
// offset N*PageSize).
type PageID uint32

const (
	// MetaPageA and MetaPageB are the two alternating meta pages. A checkpoint
	// writes the newer state to the older slot, so a torn write can never
	// destroy the last valid meta page.
	MetaPageA PageID = 0
	MetaPageB PageID = 1
	// FirstUserPage is the first page available to tables and indexes.
	FirstUserPage PageID = 2
	// InvalidPageID marks the end of page chains.
	InvalidPageID PageID = 0xFFFFFFFF
)

// PageType tags the contents of a page.
type PageType uint8

const (
	PageTypeFree PageType = iota
	PageTypeMeta
	PageTypeHeap
	PageTypeLeaf
	PageTypeInternal
	PageTypeBTreeMeta
	PageTypeState
	PageTypeOverflow
)

func (t PageType) String() string {
	switch t {
	case PageTypeFree:
		return "free"
	case PageTypeMeta:
		return "meta"
	case PageTypeHeap:
		return "heap"
	case PageTypeLeaf:
		return "leaf"
	case PageTypeInternal:
		return "internal"
	case PageTypeBTreeMeta:
		return "btree-meta"
	case PageTypeState:
		return "state"
	case PageTypeOverflow:
		return "overflow"
	}
	return "unknown"
}

// Header layout. All header fields are little-endian.
const (
	hdrType      = 0  // uint8
	hdrFlags     = 1  // uint8
	hdrSlotCount = 2  // uint16
	hdrReserved0 = 4  // uint16: unused
	hdrCellEnd   = 6  // uint16: lowest occupied cell byte
	hdrPageID    = 8  // uint32
	hdrLSN       = 12 // uint64: LSN of the last WAL image of this page
	hdrNext      = 20 // uint32: heap chain / leaf chain / overflow chain
	hdrPrev      = 24 // uint32
	hdrAux       = 28 // uint32: type specific (leftmost child, root, bytes used)
	hdrChecksum  = 32 // uint32: CRC32C of the page with this field zeroed
	hdrHint      = 36 // uint32: lowest possibly-free slot
	HeaderSize   = 40
	// SlotSize is the size of one slot directory entry: offset, length, generation.
	SlotSize = 6
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Page is an in-memory page image. It is not safe for concurrent use; the
// buffer pool hands out pages protected by a per-frame latch.
type Page struct {
	ID  PageID
	buf [PageSize]byte
}

// NewPage returns an initialised, empty page.
func NewPage(id PageID, typ PageType) *Page {
	p := &Page{ID: id}
	p.SetType(typ)
	p.SetPageID(id)
	p.setCellEnd(PageSize)
	p.SetNext(InvalidPageID)
	p.SetPrev(InvalidPageID)
	p.SetHint(0xFFFFFFFF)
	return p
}

// Reset clears the page and reinitialises its header, keeping the page id.
func (p *Page) Reset(typ PageType) {
	id := p.ID
	clear(p.buf[:])
	p.SetType(typ)
	p.SetPageID(id)
	p.setCellEnd(PageSize)
	p.SetNext(InvalidPageID)
	p.SetPrev(InvalidPageID)
	p.SetAux(0)
	p.SetHint(0xFFFFFFFF)
}

// Bytes exposes the raw page image.
func (p *Page) Bytes() []byte { return p.buf[:] }

// Load replaces the page contents with b (which must be exactly PageSize).
func (p *Page) Load(b []byte) {
	copy(p.buf[:], b)
	p.ID = PageID(binary.LittleEndian.Uint32(p.buf[hdrPageID:]))
}

func (p *Page) Type() PageType     { return PageType(p.buf[hdrType]) }
func (p *Page) SetType(t PageType) { p.buf[hdrType] = byte(t) }
func (p *Page) Flags() uint8       { return p.buf[hdrFlags] }
func (p *Page) SetFlags(f uint8)   { p.buf[hdrFlags] = f }

func (p *Page) SlotCount() int { return int(binary.LittleEndian.Uint16(p.buf[hdrSlotCount:])) }
func (p *Page) setSlotCount(n int) {
	binary.LittleEndian.PutUint16(p.buf[hdrSlotCount:], uint16(n))
}

// CellStart is the end of the slot directory, derived from the slot count so
// that it can never drift out of sync with it.
func (p *Page) CellStart() int { return HeaderSize + p.SlotCount()*SlotSize }

func (p *Page) CellEnd() int { return int(binary.LittleEndian.Uint16(p.buf[hdrCellEnd:])) }
func (p *Page) setCellEnd(v int) {
	binary.LittleEndian.PutUint16(p.buf[hdrCellEnd:], uint16(v))
}

// FreeSpace is the number of contiguous free bytes between the slot array and
// the cell area, without compacting.
func (p *Page) FreeSpace() int { return p.CellEnd() - p.CellStart() }

func (p *Page) PageID() PageID { return PageID(binary.LittleEndian.Uint32(p.buf[hdrPageID:])) }
func (p *Page) SetPageID(id PageID) {
	binary.LittleEndian.PutUint32(p.buf[hdrPageID:], uint32(id))
}

func (p *Page) LSN() uint64       { return binary.LittleEndian.Uint64(p.buf[hdrLSN:]) }
func (p *Page) SetLSN(lsn uint64) { binary.LittleEndian.PutUint64(p.buf[hdrLSN:], lsn) }

func (p *Page) Next() PageID      { return PageID(binary.LittleEndian.Uint32(p.buf[hdrNext:])) }
func (p *Page) SetNext(id PageID) { binary.LittleEndian.PutUint32(p.buf[hdrNext:], uint32(id)) }

func (p *Page) Prev() PageID      { return PageID(binary.LittleEndian.Uint32(p.buf[hdrPrev:])) }
func (p *Page) SetPrev(id PageID) { binary.LittleEndian.PutUint32(p.buf[hdrPrev:], uint32(id)) }

func (p *Page) Aux() uint32     { return binary.LittleEndian.Uint32(p.buf[hdrAux:]) }
func (p *Page) SetAux(v uint32) { binary.LittleEndian.PutUint32(p.buf[hdrAux:], v) }

func (p *Page) hint() int     { return int(binary.LittleEndian.Uint32(p.buf[hdrHint:])) }
func (p *Page) SetHint(v int) { binary.LittleEndian.PutUint32(p.buf[hdrHint:], uint32(v)) }

// ---- slot directory ----

func slotOffset(slot int) int { return HeaderSize + slot*SlotSize }

func (p *Page) slotOff(slot int) int {
	return int(binary.LittleEndian.Uint16(p.buf[slotOffset(slot):]))
}

func (p *Page) slotLen(slot int) int {
	return int(binary.LittleEndian.Uint16(p.buf[slotOffset(slot)+2:]))
}

func (p *Page) setSlot(slot, off, length int) {
	o := slotOffset(slot)
	binary.LittleEndian.PutUint16(p.buf[o:], uint16(off))
	binary.LittleEndian.PutUint16(p.buf[o+2:], uint16(length))
}

func (p *Page) copySlot(from, to int) {
	copy(p.buf[slotOffset(to):slotOffset(to)+SlotSize], p.buf[slotOffset(from):slotOffset(from)+SlotSize])
}

// Cell returns the bytes of the cell stored in slot, or nil if the slot is
// free. The returned slice aliases the page buffer and is only valid while the
// page latch is held.
func (p *Page) Cell(slot int) []byte {
	if slot < 0 || slot >= p.SlotCount() {
		return nil
	}
	n := p.slotLen(slot)
	if n == 0 {
		return nil
	}
	off := p.slotOff(slot)
	return p.buf[off : off+n]
}

// CellGen returns the generation counter of a slot. Together with the page id
// and slot number it forms the RID; a slot that is reused bumps its generation
// so stale references can be detected.
func (p *Page) CellGen(slot int) uint16 {
	if slot < 0 || slot >= p.SlotCount() {
		return 0
	}
	return binary.LittleEndian.Uint16(p.buf[slotOffset(slot)+4:])
}

func (p *Page) setCellGen(slot int, gen uint16) {
	binary.LittleEndian.PutUint16(p.buf[slotOffset(slot)+4:], gen)
}

// IsFreeSlot reports whether slot exists and holds no cell.
func (p *Page) IsFreeSlot(slot int) bool {
	return slot >= 0 && slot < p.SlotCount() && p.slotLen(slot) == 0
}

// findFreeSlot returns the lowest free slot at or after the hint.
func (p *Page) findFreeSlot() (int, bool) {
	n := p.SlotCount()
	for s := p.hint(); s < n; s++ {
		if p.slotLen(s) == 0 {
			return s, true
		}
	}
	return 0, false
}

// MaxCellLen is the largest cell a page can hold (assuming no other cells).
func MaxCellLen() int { return PageSize - HeaderSize - SlotSize }

// InsertCell stores cell in the page, reusing a free slot when one exists, and
// returns the slot number. It returns false when the cell does not fit even
// after compaction. A reused slot keeps its generation counter; the caller is
// responsible for bumping it.
func (p *Page) InsertCell(cell []byte) (int, bool) {
	n := len(cell)
	if n == 0 || n > MaxCellLen() {
		return -1, false
	}
	slot, reused := p.findFreeSlot()
	need := n
	if !reused {
		need += SlotSize
	}
	if p.FreeSpace() < need {
		p.Compact()
		if p.FreeSpace() < need {
			return -1, false
		}
	}
	if !reused {
		slot = p.SlotCount()
		p.setSlotCount(slot + 1)
		p.setCellGen(slot, 0)
	}
	off := p.CellEnd() - n
	copy(p.buf[off:], cell)
	p.setCellEnd(off)
	p.setSlot(slot, off, n)
	if reused {
		// The slot at the hint is taken again; anything below it is full.
		if slot == p.hint() {
			p.SetHint(slot + 1)
		}
	} else {
		// The scan found no free slot, so every existing slot is full.
		p.SetHint(p.SlotCount())
	}
	return slot, true
}

// DeleteCell empties a slot, keeping the slot number stable so that other
// RIDs on the page do not change. The cell bytes are reclaimed by Compact.
func (p *Page) DeleteCell(slot int) bool {
	if slot < 0 || slot >= p.SlotCount() || p.slotLen(slot) == 0 {
		return false
	}
	p.setSlot(slot, 0, 0)
	if slot < p.hint() {
		p.SetHint(slot)
	}
	return true
}

// BumpGen increments the generation of a slot (called before it is reused).
func (p *Page) BumpGen(slot int) uint16 {
	g := p.CellGen(slot) + 1
	p.setCellGen(slot, g)
	return g
}

// InsertOrdered inserts cell so that the cells stay sorted according to less
// (which must report whether its first argument sorts strictly before the
// second). Equal cells are inserted after existing ones. Used by B+tree pages,
// whose slot numbers carry no identity and therefore stay dense.
func (p *Page) InsertOrdered(cell []byte, less func(a, b []byte) bool) bool {
	n := len(cell)
	if n == 0 || n > MaxCellLen() {
		return false
	}
	if p.FreeSpace() < n+SlotSize {
		p.Compact()
		if p.FreeSpace() < n+SlotSize {
			return false
		}
	}
	count := p.SlotCount()
	lo, hi := 0, count
	for lo < hi {
		mid := (lo + hi) / 2
		if less(cell, p.Cell(mid)) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	for s := count; s > lo; s-- {
		p.copySlot(s-1, s)
	}
	p.setSlotCount(count + 1)
	off := p.CellEnd() - n
	copy(p.buf[off:], cell)
	p.setCellEnd(off)
	p.setSlot(lo, off, n)
	return true
}

// DeleteSlot removes a slot from a dense slot array, shifting later slots
// down. Only valid for pages whose slot numbers carry no identity.
func (p *Page) DeleteSlot(slot int) {
	count := p.SlotCount()
	if slot < 0 || slot >= count {
		return
	}
	for s := slot; s < count-1; s++ {
		p.copySlot(s+1, s)
	}
	p.setSlotCount(count - 1)
	p.setSlot(count-1, 0, 0)
	if p.SlotCount() == 0 {
		p.SetHint(0xFFFFFFFF)
	}
}

// Compact rewrites the cell area, reclaiming the bytes of deleted cells.
func (p *Page) Compact() {
	count := p.SlotCount()
	var tmp [PageSize]byte
	newEnd := PageSize
	for s := 0; s < count; s++ {
		n := p.slotLen(s)
		if n == 0 {
			continue
		}
		off := p.slotOff(s)
		newEnd -= n
		copy(tmp[newEnd:], p.buf[off:off+n])
		p.setSlot(s, newEnd, n)
	}
	copy(p.buf[newEnd:], tmp[newEnd:])
	p.setCellEnd(newEnd)
}

// LiveCells counts the slots that hold a cell.
func (p *Page) LiveCells() int {
	n := 0
	for s := 0; s < p.SlotCount(); s++ {
		if p.slotLen(s) != 0 {
			n++
		}
	}
	return n
}

// LiveBytes is the number of bytes the page occupies after compaction: live
// cells plus slot directory entries.
func (p *Page) LiveBytes() int {
	total := 0
	count := p.SlotCount()
	for s := 0; s < count; s++ {
		total += p.slotLen(s)
	}
	return total + count*SlotSize
}

// Capacity is the total number of bytes available to cells and slots.
func (p *Page) Capacity() int { return PageSize - HeaderSize }

// ---- checksum ----

// ComputeChecksum returns the CRC32C of the page with the checksum field
// zeroed.
func (p *Page) ComputeChecksum() uint32 {
	crc := crc32.Update(0, crcTable, p.buf[:hdrChecksum])
	var zero [4]byte
	crc = crc32.Update(crc, crcTable, zero[:])
	return crc32.Update(crc, crcTable, p.buf[hdrChecksum+4:])
}

// Seal stores a fresh checksum, preparing the page for a disk write.
func (p *Page) Seal() {
	binary.LittleEndian.PutUint32(p.buf[hdrChecksum:], p.ComputeChecksum())
}

// VerifyChecksum reports whether the stored checksum matches the contents.
func (p *Page) VerifyChecksum() bool {
	return binary.LittleEndian.Uint32(p.buf[hdrChecksum:]) == p.ComputeChecksum()
}

// IsZero reports whether the page image is all zero bytes (an unwritten page).
func (p *Page) IsZero() bool {
	for _, b := range p.buf {
		if b != 0 {
			return false
		}
	}
	return true
}
