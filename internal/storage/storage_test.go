package storage

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func readFileBytes(path string) ([]byte, error)  { return os.ReadFile(path) }
func writeFileBytes(path string, b []byte) error { return os.WriteFile(path, b, 0o644) }

func TestPageInsertDeleteCompact(t *testing.T) {
	p := NewPage(7, PageTypeHeap)
	var slots []int
	for i := 0; i < 200; i++ {
		cell := bytes.Repeat([]byte{byte(i)}, 12)
		s, ok := p.InsertCell(cell)
		if !ok {
			t.Fatalf("insert %d failed", i)
		}
		slots = append(slots, s)
		if !bytes.Equal(p.Cell(s), cell) {
			t.Fatalf("cell %d reads back wrong", s)
		}
	}
	// Delete every other cell, then make sure the survivors survive compaction.
	for i, s := range slots {
		if i%2 == 0 {
			if !p.DeleteCell(s) {
				t.Fatalf("delete %d failed", s)
			}
		}
	}
	p.Compact()
	for i, s := range slots {
		cell := p.Cell(s)
		if i%2 == 0 {
			if cell != nil {
				t.Fatalf("slot %d should be empty", s)
			}
			continue
		}
		if !bytes.Equal(cell, bytes.Repeat([]byte{byte(i)}, 12)) {
			t.Fatalf("cell %d corrupted by compaction", s)
		}
	}
	// Freed slots are reused and keep their identity.
	s, ok := p.InsertCell([]byte("reused"))
	if !ok {
		t.Fatal("insert into freed slot failed")
	}
	if s != slots[0] {
		t.Fatalf("expected the lowest free slot %d to be reused, got %d", slots[0], s)
	}
	if got := p.BumpGen(s); got != 1 {
		t.Fatalf("generation after reuse = %d, want 1", got)
	}
}

func TestPageOrderedInsert(t *testing.T) {
	p := NewPage(3, PageTypeLeaf)
	rng := rand.New(rand.NewSource(5))
	var keys [][]byte
	for i := 0; i < 60; i++ {
		k := make([]byte, 1+rng.Intn(20))
		rng.Read(k)
		keys = append(keys, k)
	}
	less := func(a, b []byte) bool { return bytes.Compare(a, b) < 0 }
	for _, k := range keys {
		if !p.InsertOrdered(k, less) {
			t.Fatalf("ordered insert of %x failed", k)
		}
	}
	for i := 1; i < p.SlotCount(); i++ {
		if bytes.Compare(p.Cell(i-1), p.Cell(i)) > 0 {
			t.Fatalf("cells out of order at %d", i)
		}
	}
	// Delete from the middle; the array must stay dense and sorted.
	for p.SlotCount() > 0 {
		idx := rng.Intn(p.SlotCount())
		p.DeleteSlot(idx)
		for i := 1; i < p.SlotCount(); i++ {
			if bytes.Compare(p.Cell(i-1), p.Cell(i)) > 0 {
				t.Fatalf("order broken after delete at %d", i)
			}
		}
	}
	if p.LiveBytes() != 0 {
		t.Fatalf("empty page reports %d live bytes", p.LiveBytes())
	}
}

func TestPageChecksum(t *testing.T) {
	p := NewPage(11, PageTypeHeap)
	p.InsertCell([]byte("hello"))
	if p.VerifyChecksum() {
		t.Fatal("fresh page should not verify: the checksum was never sealed")
	}
	p.Seal()
	if !p.VerifyChecksum() {
		t.Fatal("sealed page does not verify")
	}
	p.buf[100] ^= 0xFF
	if p.VerifyChecksum() {
		t.Fatal("corrupted page still verifies")
	}
}

func TestPageFillLimit(t *testing.T) {
	p := NewPage(1, PageTypeHeap)
	big := bytes.Repeat([]byte("x"), 1000)
	n := 0
	for {
		if _, ok := p.InsertCell(big); !ok {
			break
		}
		n++
	}
	if n != 4 {
		t.Fatalf("page holds %d cells of 1000 bytes, want 4", n)
	}
	if _, ok := p.InsertCell(bytes.Repeat([]byte("y"), MaxCellLen()+1)); ok {
		t.Fatal("oversized cell was accepted")
	}
}

func TestWALRoundTripAndTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.wal")
	w, err := OpenWAL(path, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	img := bytes.Repeat([]byte{0xAB}, PageSize)
	if _, err := w.AppendBegin(3); err != nil {
		t.Fatal(err)
	}
	lsn, err := w.LogPage(9, img)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendCommit(3, 17); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	var recs []Record
	last, err := ReadWAL(path, func(r Record) error {
		recs = append(recs, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 || last != 3 {
		t.Fatalf("read %d records, last LSN %d", len(recs), last)
	}
	if recs[1].Type != RecPageImage || recs[1].PageID != 9 || !bytes.Equal(recs[1].Image, img) || recs[1].LSN != lsn {
		t.Fatalf("page image record mismatch: %+v", recs[1])
	}
	if recs[2].Type != RecCommit || recs[2].XID != 3 || recs[2].CSN != 17 {
		t.Fatalf("commit record mismatch: %+v", recs[2])
	}

	// Chop the tail at every byte offset; reading must stop cleanly.
	raw, err := readFileBytes(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(raw); cut++ {
		if err := writeFileBytes(path, raw[:cut]); err != nil {
			t.Fatal(err)
		}
		var n int
		if _, err := ReadWAL(path, func(r Record) error { n++; return nil }); err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		// Record boundaries: Begin (21+8), PageImage (21+4+PageSize), Commit (21+16).
		want := 0
		for _, end := range []int{29, 29 + 25 + PageSize, 29 + 25 + PageSize + 37} {
			if cut >= end {
				want++
			}
		}
		if n != want {
			t.Fatalf("cut at %d: read %d records, want %d", cut, n, want)
		}
	}
}

func TestWALFaultInjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.wal")
	fault := NewFault(2, true, 42)
	w, err := OpenWAL(path, 1, false, fault)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendBegin(1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendBegin(2); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendBegin(3); err != ErrSimulatedCrash {
		t.Fatalf("expected simulated crash, got %v", err)
	}
	if _, err := w.AppendBegin(4); err != ErrSimulatedCrash {
		t.Fatalf("expected the log to stay dead, got %v", err)
	}
	w.Close()
	var n int
	if _, err := ReadWAL(path, func(r Record) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("recovered %d records, want 2", n)
	}
}

func TestBufferPoolEviction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.db")
	p, rec, err := Open(path, Options{BufferPoolPages: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !rec.Created {
		t.Fatal("expected a fresh database")
	}
	var ids []PageID
	for i := 0; i < 64; i++ {
		h, id, err := p.NewPage(PageTypeHeap)
		if err != nil {
			t.Fatalf("new page %d: %v", i, err)
		}
		pg := h.Page()
		if _, ok := pg.InsertCell([]byte(fmt.Sprintf("page-%d", i))); !ok {
			t.Fatalf("insert into page %d", i)
		}
		h.MarkDirty()
		h.Release()
		ids = append(ids, id)
	}
	if st := p.Pool.Stats(); st.Evictions == 0 {
		t.Fatal("expected evictions with an 8 page pool")
	}
	// Every page must read back, which means evicted pages were written
	// through the log and the data file.
	for i, id := range ids {
		h, err := p.Pool.FetchShared(id)
		if err != nil {
			t.Fatalf("fetch page %d: %v", id, err)
		}
		cell := h.Page().Cell(0)
		if string(cell) != fmt.Sprintf("page-%d", i) {
			t.Fatalf("page %d holds %q", id, cell)
		}
		h.Release()
	}
}

func TestPagerRecoveryAfterCrash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crash.db")
	p, _, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatal(err)
	}
	h, id, err := p.NewPage(PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	h.Page().InsertCell([]byte("durable"))
	h.MarkDirty()
	h.Release()
	if _, err := p.WAL.AppendBegin(1); err != nil {
		t.Fatal(err)
	}
	if err := p.LogDirtyPages(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.WAL.AppendCommit(1, 1); err != nil {
		t.Fatal(err)
	}
	// Crash: nothing is flushed to the data file.
	p.Abort()

	p2, rec, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer p2.Close()
	if rec.Replayed == 0 {
		t.Fatal("expected the log to be replayed")
	}
	if rec.State.Committed[1] != 1 {
		t.Fatalf("commit record lost: %v", rec.State.Committed)
	}
	if rec.NextXID < 2 {
		t.Fatalf("next xid = %d, want >= 2", rec.NextXID)
	}
	h2, err := p2.Pool.FetchShared(id)
	if err != nil {
		t.Fatalf("fetch recovered page: %v", err)
	}
	if got := string(h2.Page().Cell(0)); got != "durable" {
		t.Fatalf("recovered page holds %q", got)
	}
	h2.Release()
}

func TestPagerCheckpointAndState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ckpt.db")
	p, _, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatal(err)
	}
	h, id, err := p.NewPage(PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	h.Page().InsertCell([]byte("before"))
	h.MarkDirty()
	h.Release()
	st := &CheckpointState{
		Catalog:   []byte(`{"tables":1}`),
		Committed: map[uint64]uint64{1: 1, 2: 2},
	}
	if err := p.Checkpoint(func() (*CheckpointState, uint64, uint64, error) { return st, 3, 1, nil }); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if p.WAL.Size() != 0 {
		t.Fatalf("log not truncated: %d bytes", p.WAL.Size())
	}
	// Modify after the checkpoint, then crash.
	h, err = p.Pool.FetchExclusive(id)
	if err != nil {
		t.Fatal(err)
	}
	h.Page().DeleteCell(0)
	if _, ok := h.Page().InsertCell([]byte("after")); !ok {
		t.Fatal("insert failed")
	}
	h.MarkDirty()
	h.Release()
	if err := p.LogDirtyPages(); err != nil {
		t.Fatal(err)
	}
	p.Abort()

	p2, rec, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer p2.Close()
	if string(rec.State.Catalog) != `{"tables":1}` {
		t.Fatalf("catalog = %q", rec.State.Catalog)
	}
	if rec.State.Committed[2] != 2 || rec.NextXID != 3 || rec.GCCS != 1 {
		t.Fatalf("transaction state lost: %+v", rec)
	}
	h2, err := p2.Pool.FetchShared(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(h2.Page().Cell(0)); got != "after" {
		t.Fatalf("post-checkpoint change lost: %q", got)
	}
	h2.Release()
}

func TestCheckpointStateEncoding(t *testing.T) {
	st := &CheckpointState{
		Catalog:   []byte("catalog-bytes"),
		Committed: map[uint64]uint64{5: 9, 300: 1 << 40},
		FreePages: []PageID{2, 3, 1 << 31},
	}
	got, err := DecodeCheckpointState(st.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Catalog) != "catalog-bytes" || len(got.Committed) != 2 || got.Committed[300] != 1<<40 || len(got.FreePages) != 3 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestFreePageReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "free.db")
	p, _, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	h, id, err := p.NewPage(PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	first := id
	p.FreePage(id)
	if p.FreePages() != 1 {
		t.Fatalf("free list holds %d pages", p.FreePages())
	}
	h2, id2, err := p.NewPage(PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	h2.Release()
	if id2 != first {
		t.Fatalf("freed page %d was not reused (got %d)", first, id2)
	}
}

// fixedState returns a checkpoint state callback for tests that do not care
// about the catalog or the commit table.
func fixedState(nextXID, gcCSN uint64) StateFunc {
	return func() (*CheckpointState, uint64, uint64, error) {
		return &CheckpointState{Committed: map[uint64]uint64{}}, nextXID, gcCSN, nil
	}
}
