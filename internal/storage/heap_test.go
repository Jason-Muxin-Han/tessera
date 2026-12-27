package storage

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

func openTestPager(t *testing.T, name string) *Pager {
	t.Helper()
	p, _, err := Open(filepath.Join(t.TempDir(), name), Options{BufferPoolPages: 64})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func TestHeapVersions(t *testing.T) {
	p := openTestPager(t, "heap.db")
	heap, err := CreateHeap(p)
	if err != nil {
		t.Fatal(err)
	}
	const n = 2000
	rows := make([][]types.Value, n)
	rids := make([]RID, n)
	for i := 0; i < n; i++ {
		rows[i] = []types.Value{
			types.Int(int64(i)),
			types.Str(fmt.Sprintf("row-%d", i)),
			types.Float(float64(i) / 3),
			types.Null(),
		}
		payload, err := heap.EncodeRow(rows[i])
		if err != nil {
			t.Fatal(err)
		}
		rid, err := heap.Insert(payload, uint64(i%7+1))
		if err != nil {
			t.Fatal(err)
		}
		rids[i] = rid
	}
	pages, err := heap.PageCount()
	if err != nil {
		t.Fatal(err)
	}
	if pages < 5 {
		t.Fatalf("expected several heap pages, got %d", pages)
	}

	for i, rid := range rids {
		hdr, payload, err := heap.Fetch(rid)
		if err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		if hdr.XMin != uint64(i%7+1) || hdr.XMax != 0 || hdr.Flags != 0 {
			t.Fatalf("row %d header = %+v", i, hdr)
		}
		got, err := heap.DecodeRow(payload)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(rows[i]) {
			t.Fatalf("row %d has %d columns", i, len(got))
		}
		for j := range got {
			if types.Compare(got[j], rows[i][j]) != 0 || got[j].T != rows[i][j].T {
				t.Fatalf("row %d column %d = %v, want %v", i, j, got[j], rows[i][j])
			}
		}
	}

	seen := 0
	if err := heap.Scan(func(rid RID, hdr VersionHeader, payload []byte) error {
		seen++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen != n {
		t.Fatalf("scan saw %d versions, want %d", seen, n)
	}

	// Stamp xmax, then delete a version.
	if err := heap.SetHeader(rids[0], VersionHeader{XMin: 1, XMax: 99, Flags: FlagXMaxCommitted}); err != nil {
		t.Fatal(err)
	}
	hdr, _, err := heap.Fetch(rids[0])
	if err != nil || hdr.XMax != 99 || hdr.Flags != FlagXMaxCommitted {
		t.Fatalf("header after update = %+v (err %v)", hdr, err)
	}
	if err := heap.DeleteVersion(rids[1]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := heap.Fetch(rids[1]); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("deleted version still resolves: %v", err)
	}
}

func TestHeapStaleRIDDoesNotResolve(t *testing.T) {
	p := openTestPager(t, "gen.db")
	heap, err := CreateHeap(p)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the first page, then free a slot and make sure a reused slot is not
	// reachable through the old identifier.
	var rids []RID
	for i := 0; i < 40; i++ {
		payload, err := heap.EncodeRow([]types.Value{types.Int(int64(i))})
		if err != nil {
			t.Fatal(err)
		}
		rid, err := heap.Insert(payload, 1)
		if err != nil {
			t.Fatal(err)
		}
		rids = append(rids, rid)
	}
	victim := rids[17]
	if err := heap.DeleteVersion(victim); err != nil {
		t.Fatal(err)
	}
	payload, err := heap.EncodeRow([]types.Value{types.Int(-1)})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := heap.Insert(payload, 2)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Page != victim.Page || fresh.Slot != victim.Slot {
		t.Fatalf("expected the freed slot to be reused: fresh=%v victim=%v", fresh, victim)
	}
	if fresh.Gen == victim.Gen {
		t.Fatal("reusing a slot must bump its generation")
	}
	if _, _, err := heap.Fetch(victim); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("stale rid resolved: %v", err)
	}
	if _, _, err := heap.Fetch(fresh); err != nil {
		t.Fatalf("fresh rid does not resolve: %v", err)
	}
}

func TestHeapOverflow(t *testing.T) {
	p := openTestPager(t, "overflow.db")
	heap, err := CreateHeap(p)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(3))
	big := make([]byte, 200*1024)
	rng.Read(big)
	row := []types.Value{
		types.Int(1),
		types.Str(strings.Repeat("long text ", 2000)), // 20 KB
		types.Bytes(big), // 200 KB
		types.Str("tail"),
	}
	payload, err := heap.EncodeRow(row)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) > 512 {
		t.Fatalf("payload of %d bytes should have moved its wide columns to overflow pages", len(payload))
	}
	rid, err := heap.Insert(payload, 5)
	if err != nil {
		t.Fatal(err)
	}
	_, stored, err := heap.Fetch(rid)
	if err != nil {
		t.Fatal(err)
	}
	got, err := heap.DecodeRow(stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[1].S != row[1].S || !bytes.Equal(got[2].B, big) || got[3].S != "tail" {
		t.Fatal("overflow round trip mismatch")
	}

	freeBefore := p.FreePages()
	if err := heap.DeleteVersion(rid); err != nil {
		t.Fatal(err)
	}
	if p.FreePages()-freeBefore < 40 {
		t.Fatalf("deleting the version freed %d pages, expected the overflow chain", p.FreePages()-freeBefore)
	}

	// A row whose overflow references alone exceed a page cannot be stored.
	huge := make([]types.Value, 0, 1000)
	for i := 0; i < 1000; i++ {
		huge = append(huge, types.Str(strings.Repeat("x", 3000)))
	}
	if _, err := heap.EncodeRow(huge); err == nil {
		t.Fatal("expected an error for an unstashable row")
	}
}

func TestHeapUnlinkEmptyPage(t *testing.T) {
	p := openTestPager(t, "unlink.db")
	heap, err := CreateHeap(p)
	if err != nil {
		t.Fatal(err)
	}
	var rids []RID
	for i := 0; i < 600; i++ {
		payload, err := heap.EncodeRow([]types.Value{types.Int(int64(i)), types.Str(strings.Repeat("p", 40))})
		if err != nil {
			t.Fatal(err)
		}
		rid, err := heap.Insert(payload, 1)
		if err != nil {
			t.Fatal(err)
		}
		rids = append(rids, rid)
	}
	ids, err := heap.PageIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) < 4 {
		t.Fatalf("expected several pages, got %d", len(ids))
	}
	// Empty the second page completely and unlink it.
	target := ids[1]
	for _, rid := range rids {
		if rid.Page == target {
			if err := heap.DeleteVersion(rid); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := heap.UnlinkPage(target); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	after, err := heap.PageIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(ids)-1 {
		t.Fatalf("chain has %d pages after unlinking, want %d", len(after), len(ids)-1)
	}
	for _, id := range after {
		if id == target {
			t.Fatal("unlinked page is still in the chain")
		}
	}
	// The first page is never unlinked.
	if err := heap.UnlinkPage(heap.FirstPage()); err != nil {
		t.Fatal(err)
	}
	if again, _ := heap.PageIDs(); len(again) != len(after) {
		t.Fatal("the anchor page was unlinked")
	}
	// Remaining versions still resolve.
	remaining := 0
	if err := heap.Scan(func(rid RID, hdr VersionHeader, payload []byte) error {
		remaining++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if remaining == 0 {
		t.Fatal("scan found no versions after unlinking")
	}
}

func TestHeapSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reopen.db")
	p, _, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatal(err)
	}
	heap, err := CreateHeap(p)
	if err != nil {
		t.Fatal(err)
	}
	first := heap.FirstPage()
	const n = 3000
	for i := 0; i < n; i++ {
		payload, err := heap.EncodeRow([]types.Value{types.Int(int64(i)), types.Str(strings.Repeat("z", 30))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := heap.Insert(payload, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Checkpoint(fixedState(2, 0)); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	p2, _, err := Open(path, Options{BufferPoolPages: 16})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	heap2 := OpenHeap(p2, first)
	count := 0
	if err := heap2.Scan(func(rid RID, hdr VersionHeader, payload []byte) error {
		count++
		row, err := heap2.DecodeRow(payload)
		if err != nil {
			return err
		}
		if row[0].I != int64(count-1) {
			return fmt.Errorf("row %d has id %d", count-1, row[0].I)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != n {
		t.Fatalf("after reopen the heap holds %d versions, want %d", count, n)
	}
	// The free space map is rebuilt lazily and still finds room.
	payload, err := heap2.EncodeRow([]types.Value{types.Int(n)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := heap2.Insert(payload, 2); err != nil {
		t.Fatal(err)
	}
}
