package storage

import (
	"bytes"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/codec"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

type modelEntry struct {
	key []byte
	rid uint64
}

func randomKey(rng *rand.Rand) []byte {
	switch rng.Intn(4) {
	case 0:
		return codec.AppendKey(nil, types.Int(rng.Int63n(100000)))
	case 1:
		b := make([]byte, rng.Intn(12))
		for i := range b {
			b[i] = byte('a' + rng.Intn(4))
		}
		return codec.AppendKey(nil, types.Str(string(b)))
	case 2:
		return codec.AppendKeyTuple(nil, []types.Value{
			types.Int(int64(rng.Intn(50))),
			types.Str(fmt.Sprintf("k%02d", rng.Intn(200))),
		})
	default:
		// Wide keys force deep splits.
		b := make([]byte, 60+rng.Intn(300))
		for i := range b {
			b[i] = byte('a' + rng.Intn(6))
		}
		return codec.AppendKey(nil, types.Str(string(b)))
	}
}

func sortedModel(m map[string]map[uint64]bool) []modelEntry {
	var out []modelEntry
	for k, rids := range m {
		for rid := range rids {
			out = append(out, modelEntry{key: []byte(k), rid: rid})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].key, out[j].key); c != 0 {
			return c < 0
		}
		return out[i].rid < out[j].rid
	})
	return out
}

func checkTreeShape(t *testing.T, tree *BTree) {
	t.Helper()
	root, height, err := tree.Root()
	if err != nil {
		t.Fatalf("root: %v", err)
	}
	var walk func(id PageID, depth int)
	walk = func(id PageID, depth int) {
		h, err := tree.pager.Pool.FetchShared(id)
		if err != nil {
			t.Fatalf("fetch %d: %v", id, err)
		}
		pg := h.Page()
		typ := pg.Type()
		n := pg.SlotCount()
		var children []PageID
		switch typ {
		case PageTypeLeaf:
			if depth != 1 {
				t.Errorf("leaf %d at depth %d, want 1", id, depth)
			}
			for i := 1; i < n; i++ {
				if bytes.Compare(pg.Cell(i-1), pg.Cell(i)) >= 0 {
					t.Errorf("leaf %d is not sorted", id)
				}
			}
		case PageTypeInternal:
			if depth < 2 {
				t.Errorf("internal node %d at depth %d", id, depth)
			}
			children = append(children, PageID(pg.Aux()))
			for i := 0; i < n; i++ {
				children = append(children, internalChild(pg.Cell(i)))
				if i > 0 && bytes.Compare(internalKey(pg.Cell(i-1)), internalKey(pg.Cell(i))) >= 0 {
					t.Errorf("internal node %d is not sorted", id)
				}
			}
			if n == 0 && id != root {
				t.Errorf("internal node %d has no cells", id)
			}
		default:
			t.Errorf("page %d has type %s", id, typ)
		}
		h.Release()
		for _, c := range children {
			walk(c, depth-1)
		}
	}
	walk(root, height)
}

func TestBTreeRandomized(t *testing.T) {
	p, _, err := Open(filepath.Join(t.TempDir(), "btree.db"), Options{BufferPoolPages: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tree, err := CreateBTree(p)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(20240607))
	model := map[string]map[uint64]bool{}

	insert := func(key []byte, rid uint64) {
		ks := string(key)
		if model[ks] == nil {
			model[ks] = map[uint64]bool{}
		}
		if model[ks][rid] {
			return
		}
		if err := tree.Insert(key, rid); err != nil {
			t.Fatalf("insert: %v", err)
		}
		model[ks][rid] = true
	}
	remove := func(key []byte, rid uint64) {
		ks := string(key)
		if !model[ks][rid] {
			return
		}
		ok, err := tree.Delete(key, rid)
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		if !ok {
			t.Fatalf("delete reported a missing entry for %x/%d", key, rid)
		}
		delete(model[ks], rid)
		if len(model[ks]) == 0 {
			delete(model, ks)
		}
	}

	const ops = 30000
	for i := 0; i < ops; i++ {
		key := randomKey(rng)
		rid := uint64(rng.Intn(6))
		switch n := rng.Intn(10); {
		case n < 6:
			insert(key, rid)
		case n < 9:
			remove(key, rid)
		default:
			// A burst of duplicates under one key.
			for j := 0; j < 5; j++ {
				insert(key, uint64(100+j))
			}
		}
		if i%5000 == 0 || i == ops-1 {
			want := sortedModel(model)
			var got []modelEntry
			if err := tree.Scan(Bounds{}, false, func(k []byte, rid uint64) (bool, error) {
				got = append(got, modelEntry{key: append([]byte(nil), k...), rid: rid})
				return true, nil
			}); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(got) != len(want) {
				t.Fatalf("after %d ops: %d entries, want %d", i, len(got), len(want))
			}
			for j := range want {
				if !bytes.Equal(got[j].key, want[j].key) || got[j].rid != want[j].rid {
					t.Fatalf("after %d ops: entry %d mismatch: got %x/%d want %x/%d",
						i, j, got[j].key, got[j].rid, want[j].key, want[j].rid)
				}
			}
			checkTreeShape(t, tree)
		}
	}

	// Reverse scan must be the exact mirror.
	want := sortedModel(model)
	var rev []modelEntry
	if err := tree.Scan(Bounds{}, true, func(k []byte, rid uint64) (bool, error) {
		rev = append(rev, modelEntry{key: append([]byte(nil), k...), rid: rid})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rev) != len(want) {
		t.Fatalf("reverse scan returned %d entries, want %d", len(rev), len(want))
	}
	for i := range want {
		j := len(want) - 1 - i
		if !bytes.Equal(rev[i].key, want[j].key) || rev[i].rid != want[j].rid {
			t.Fatalf("reverse scan mismatch at %d", i)
		}
	}

	// Bounded scans, forwards and backwards, with every inclusivity combination.
	for i := 0; i < 400; i++ {
		lo, hi := randomKey(rng), randomKey(rng)
		if bytes.Compare(lo, hi) > 0 {
			lo, hi = hi, lo
		}
		loIncl, hiIncl := rng.Intn(2) == 0, rng.Intn(2) == 0
		var expect []modelEntry
		for _, e := range want {
			c := bytes.Compare(e.key, lo)
			if c < 0 || (c == 0 && !loIncl) {
				continue
			}
			c = bytes.Compare(e.key, hi)
			if c > 0 || (c == 0 && !hiIncl) {
				continue
			}
			expect = append(expect, e)
		}
		for _, reverse := range []bool{false, true} {
			var got []modelEntry
			if err := tree.Scan(Bounds{Lo: lo, Hi: hi, LoIncl: loIncl, HiIncl: hiIncl}, reverse, func(k []byte, rid uint64) (bool, error) {
				got = append(got, modelEntry{key: append([]byte(nil), k...), rid: rid})
				return true, nil
			}); err != nil {
				t.Fatal(err)
			}
			if reverse {
				for a, b := 0, len(expect)-1; a < b; a, b = a+1, b-1 {
					expect[a], expect[b] = expect[b], expect[a]
				}
			}
			if len(got) != len(expect) {
				t.Fatalf("bounded scan (%v, incl %v/%v) returned %d entries, want %d", reverse, loIncl, hiIncl, len(got), len(expect))
			}
			for j := range expect {
				if !bytes.Equal(got[j].key, expect[j].key) || got[j].rid != expect[j].rid {
					t.Fatalf("bounded scan mismatch at %d", j)
				}
			}
		}
	}

	// Point lookups.
	for i := 0; i < 500; i++ {
		key := randomKey(rng)
		got, err := tree.Get(key)
		if err != nil {
			t.Fatal(err)
		}
		var wantRids []uint64
		for rid := range model[string(key)] {
			wantRids = append(wantRids, rid)
		}
		sort.Slice(wantRids, func(a, b int) bool { return wantRids[a] < wantRids[b] })
		if len(got) != len(wantRids) {
			t.Fatalf("Get(%x) returned %d rids, want %d", key, len(got), len(wantRids))
		}
		for j := range got {
			if got[j] != wantRids[j] {
				t.Fatalf("Get(%x) mismatch", key)
			}
		}
	}

	// Deleting everything must leave a single empty root leaf.
	for _, e := range want {
		remove(e.key, e.rid)
	}
	if _, height, err := tree.Root(); err != nil || height != 1 {
		t.Fatalf("empty tree has height %d (err %v), want 1", height, err)
	}
	checkTreeShape(t, tree)
}

func TestBTreeEarlyStop(t *testing.T) {
	p, _, err := Open(filepath.Join(t.TempDir(), "early.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tree, err := CreateBTree(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if err := tree.Insert(codec.AppendKey(nil, types.Int(int64(i))), uint64(i)); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	if err := tree.Scan(Bounds{}, false, func(k []byte, rid uint64) (bool, error) {
		n++
		return n < 10, nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 10 {
		t.Fatalf("scan visited %d entries after stopping, want 10", n)
	}
}

func TestBTreeRejectsHugeKey(t *testing.T) {
	p, _, err := Open(filepath.Join(t.TempDir(), "huge.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tree, err := CreateBTree(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Insert(bytes.Repeat([]byte("x"), MaxIndexKeyLen+1), 1); err != ErrKeyTooLarge {
		t.Fatalf("expected ErrKeyTooLarge, got %v", err)
	}
}

func TestBTreeDropFreesPages(t *testing.T) {
	p, _, err := Open(filepath.Join(t.TempDir(), "drop.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	tree, err := CreateBTree(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if err := tree.Insert(codec.AppendKey(nil, types.Int(int64(i))), uint64(i)); err != nil {
			t.Fatal(err)
		}
	}
	before := p.NumPages()
	if err := tree.Drop(); err != nil {
		t.Fatal(err)
	}
	// The two meta pages and the checkpoint state chain are not part of the tree.
	if p.FreePages() < int(before)-4 {
		t.Fatalf("dropping the tree left only %d free pages of %d", p.FreePages(), before)
	}
}
