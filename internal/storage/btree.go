package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// ErrKeyTooLarge is returned when a key cannot fit in a page even alone.
var ErrKeyTooLarge = errors.New("storage: index key does not fit in a page")

// BTree is a B+tree mapping encoded keys to row identifiers.
//
// Entries are the concatenation of the caller's key and a big-endian row
// identifier, which makes every entry unique and gives duplicates of one key a
// stable order. That is what lets the tree serve MVCC: each version of a row
// gets its own entry, and stale entries are removed by garbage collection.
//
// Concurrency: readers hold the tree's shared lock for the duration of a scan
// and writers hold it exclusively, so a reader never observes a half-finished
// split or merge. Page latches are only held while copying entries out of a
// node, never while the caller's callback runs.
type BTree struct {
	pager *Pager
	meta  PageID
	mu    sync.RWMutex
}

// Bounds describes the key range of a scan. A nil bound is unbounded.
type Bounds struct {
	Lo, Hi         []byte
	LoIncl, HiIncl bool
}

// CreateBTree allocates a new, empty tree and returns it.
func CreateBTree(p *Pager) (*BTree, error) {
	h, rootID, err := p.NewPage(PageTypeLeaf)
	if err != nil {
		return nil, err
	}
	h.Release()
	h, metaID, err := p.NewPage(PageTypeBTreeMeta)
	if err != nil {
		return nil, err
	}
	pg := h.Page()
	pg.SetAux(uint32(rootID))
	pg.SetFlags(1) // height
	h.MarkDirty()
	h.Release()
	return &BTree{pager: p, meta: metaID}, nil
}

// OpenBTree attaches to an existing tree.
func OpenBTree(p *Pager, meta PageID) *BTree { return &BTree{pager: p, meta: meta} }

// MetaPage returns the page that anchors the tree.
func (t *BTree) MetaPage() PageID { return t.meta }

func (t *BTree) readMeta() (root PageID, height int, err error) {
	h, err := t.pager.Pool.FetchShared(t.meta)
	if err != nil {
		return 0, 0, err
	}
	pg := h.Page()
	if pg.Type() != PageTypeBTreeMeta {
		h.Release()
		return 0, 0, fmt.Errorf("storage: page %d is not a btree meta page", t.meta)
	}
	root, height = PageID(pg.Aux()), int(pg.Flags())
	h.Release()
	return root, height, nil
}

func (t *BTree) writeMeta(root PageID, height int) error {
	h, err := t.pager.Pool.FetchExclusive(t.meta)
	if err != nil {
		return err
	}
	pg := h.Page()
	pg.SetAux(uint32(root))
	pg.SetFlags(uint8(height))
	h.MarkDirty()
	h.Release()
	return nil
}

// Root and Height expose the tree shape for the consistency checker.
func (t *BTree) Root() (PageID, int, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.readMeta()
}

// ---- entry encoding ----

func leafEntry(key []byte, rid uint64) []byte {
	e := make([]byte, len(key)+8)
	copy(e, key)
	binary.BigEndian.PutUint64(e[len(key):], rid)
	return e
}

func entryKey(cell []byte) []byte { return cell[:len(cell)-8] }

func entryRID(cell []byte) uint64 { return binary.BigEndian.Uint64(cell[len(cell)-8:]) }

func internalCell(child PageID, key []byte) []byte {
	c := make([]byte, 6+len(key))
	binary.LittleEndian.PutUint32(c[0:], uint32(child))
	binary.LittleEndian.PutUint16(c[4:], uint16(len(key)))
	copy(c[6:], key)
	return c
}

func internalKey(cell []byte) []byte { return cell[6:] }

func internalChild(cell []byte) PageID { return PageID(binary.LittleEndian.Uint32(cell[0:])) }

func lessLeaf(a, b []byte) bool { return bytes.Compare(a, b) < 0 }

func lessInternal(a, b []byte) bool { return bytes.Compare(internalKey(a), internalKey(b)) < 0 }

// childAt returns the child pointer stored at cell idx, or the leftmost child
// for idx == -1.
func childAt(p *Page, idx int) PageID {
	if idx < 0 {
		return PageID(p.Aux())
	}
	return internalChild(p.Cell(idx))
}

// childIndex returns the cell index whose subtree contains target, or -1 when
// target belongs in the leftmost subtree.
func childIndex(p *Page, target []byte) int {
	lo, hi := 0, p.SlotCount()
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(internalKey(p.Cell(mid)), target) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo - 1
}

// findCell locates an exact entry in a leaf.
func findCell(p *Page, entry []byte) (int, bool) {
	lo, hi := 0, p.SlotCount()
	for lo < hi {
		mid := (lo + hi) / 2
		c := bytes.Compare(p.Cell(mid), entry)
		switch {
		case c == 0:
			return mid, true
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return lo, false
}

// lowerBound returns the position of the first cell >= target.
func lowerBound(p *Page, target []byte) int {
	lo, hi := 0, p.SlotCount()
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(p.Cell(mid), target) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

type pathStep struct {
	pid PageID
	idx int // cell index followed on the way down, -1 for the leftmost child
}

type nodeSnapshot struct {
	cells      [][]byte
	aux        uint32
	prev, next PageID
	typ        PageType
}

func (t *BTree) snapshot(id PageID) (*nodeSnapshot, error) {
	h, err := t.pager.Pool.FetchShared(id)
	if err != nil {
		return nil, err
	}
	pg := h.Page()
	s := &nodeSnapshot{
		aux:  pg.Aux(),
		prev: pg.Prev(),
		next: pg.Next(),
		typ:  pg.Type(),
	}
	n := pg.SlotCount()
	s.cells = make([][]byte, 0, n)
	for i := 0; i < n; i++ {
		if c := pg.Cell(i); c != nil {
			s.cells = append(s.cells, append([]byte(nil), c...))
		}
	}
	h.Release()
	return s, nil
}

func splitPoint(cells [][]byte) int {
	total := 0
	for _, c := range cells {
		total += len(c)
	}
	acc := 0
	for i, c := range cells {
		acc += len(c)
		if acc*2 >= total {
			return i + 1
		}
	}
	return len(cells)
}

// Insert adds an entry. Inserting the same (key, rid) twice is a no-op.
func (t *BTree) Insert(key []byte, rid uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := leafEntry(key, rid)
	if len(key) > MaxIndexKeyLen {
		return ErrKeyTooLarge
	}
	// Splitting a full node leaves room behind, so the second pass always
	// succeeds; further passes only happen for pathological key sizes.
	for attempt := 0; attempt < 4; attempt++ {
		done, err := t.insertOnce(entry)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return ErrKeyTooLarge
}

// insertOnce walks to the leaf and inserts. It reports false when the leaf
// had to be split, in which case the caller must try again.
func (t *BTree) insertOnce(entry []byte) (bool, error) {
	root, _, err := t.readMeta()
	if err != nil {
		return false, err
	}
	var path []pathStep
	pid := root
	for {
		h, err := t.pager.Pool.FetchExclusive(pid)
		if err != nil {
			return false, err
		}
		pg := h.Page()
		typ := pg.Type()
		if typ == PageTypeLeaf {
			if _, found := findCell(pg, entry); found {
				h.Release()
				return true, nil
			}
			ok := pg.InsertOrdered(entry, lessLeaf)
			h.MarkDirty()
			h.Release()
			if ok {
				return true, nil
			}
			return false, t.splitUp(path, pid, 1, true)
		}
		if typ != PageTypeInternal {
			h.Release()
			return false, fmt.Errorf("storage: unexpected page type %s in btree", typ)
		}
		idx := childIndex(pg, entry)
		child := childAt(pg, idx)
		path = append(path, pathStep{pid: pid, idx: idx})
		h.Release()
		pid = child
	}
}

// ErrNodeFull reports that a node cannot take another cell.
var ErrNodeFull = errors.New("storage: btree node is full")

// MaxIndexKeyLen bounds the size of an index key. Capping keys at a quarter
// of a page guarantees that a freshly split node always has room for the
// separator that the split produced, which is what makes cascading splits
// terminate.
const MaxIndexKeyLen = PageSize / 4

// splitUp splits the node at the top of path and propagates its separator
// upwards, splitting parents as needed and growing a new root if required.
// level is the height of the node being split (leaves are level 1).
func (t *BTree) splitUp(path []pathStep, nodeID PageID, level int, isLeaf bool) error {
	leftID := nodeID
	typ := PageTypeInternal
	if isLeaf {
		typ = PageTypeLeaf
	}
	h, rightID, err := t.pager.NewPage(typ)
	if err != nil {
		return err
	}
	h.Release()
	var sep []byte
	if isLeaf {
		sep, err = t.splitLeaf(leftID, rightID)
	} else {
		sep, err = t.splitInternal(leftID, rightID)
	}
	if err != nil {
		t.pager.FreePage(rightID)
		return err
	}

	for {
		if len(path) == 0 {
			h, newRoot, err := t.pager.NewPage(PageTypeInternal)
			if err != nil {
				return err
			}
			pg := h.Page()
			pg.SetAux(uint32(leftID))
			if !pg.InsertOrdered(internalCell(rightID, sep), lessInternal) {
				h.Release()
				return ErrKeyTooLarge
			}
			h.MarkDirty()
			h.Release()
			return t.writeMeta(newRoot, level+1)
		}
		top := path[len(path)-1]
		path = path[:len(path)-1]

		err := t.insertSeparator(top.pid, sep, rightID)
		if err == nil {
			return nil
		}
		if err != ErrNodeFull {
			return err
		}
		// The parent is full. Split it, then place the pending separator in
		// whichever half owns it: the lower half keeps keys below the key that
		// moves up, the upper half takes the rest.
		h, parentRight, err := t.pager.NewPage(PageTypeInternal)
		if err != nil {
			return err
		}
		h.Release()
		upKey, err := t.splitInternal(top.pid, parentRight)
		if err != nil {
			t.pager.FreePage(parentRight)
			return err
		}
		target := top.pid
		if bytes.Compare(sep, upKey) >= 0 {
			target = parentRight
		}
		if err := t.insertSeparator(target, sep, rightID); err != nil {
			return err
		}
		leftID, sep, rightID = top.pid, upKey, parentRight
		level++
	}
}

// insertSeparator adds a (key, child) cell to an internal node.
func (t *BTree) insertSeparator(pid PageID, sep []byte, child PageID) error {
	h, err := t.pager.Pool.FetchExclusive(pid)
	if err != nil {
		return err
	}
	pg := h.Page()
	ok := pg.InsertOrdered(internalCell(child, sep), lessInternal)
	h.MarkDirty()
	h.Release()
	if !ok {
		return ErrNodeFull
	}
	return nil
}

// splitLeaf moves the upper half of a leaf into rightID and returns the
// separator, which is the first entry of the new right sibling.
func (t *BTree) splitLeaf(leftID, rightID PageID) ([]byte, error) {
	s, err := t.snapshot(leftID)
	if err != nil {
		return nil, err
	}
	if s.typ != PageTypeLeaf || len(s.cells) < 2 {
		return nil, ErrKeyTooLarge
	}
	m := splitPoint(s.cells)
	if m >= len(s.cells) {
		m = len(s.cells) - 1
	}
	sep := s.cells[m]

	if err := t.rewrite(rightID, PageTypeLeaf, s.cells[m:], 0, leftID, s.next, lessLeaf); err != nil {
		return nil, err
	}
	if err := t.setPrev(s.next, rightID); err != nil {
		return nil, err
	}
	if err := t.rewrite(leftID, PageTypeLeaf, s.cells[:m], 0, s.prev, rightID, lessLeaf); err != nil {
		return nil, err
	}
	return sep, nil
}

// splitInternal splits an internal node: the middle key moves up, the left
// node keeps the lower half and the right node adopts the middle key's child
// as its leftmost child.
func (t *BTree) splitInternal(leftID, rightID PageID) ([]byte, error) {
	s, err := t.snapshot(leftID)
	if err != nil {
		return nil, err
	}
	if s.typ != PageTypeInternal || len(s.cells) < 2 {
		return nil, ErrKeyTooLarge
	}
	m := splitPoint(s.cells)
	if m >= len(s.cells) {
		m = len(s.cells) - 1
	}
	upKey := internalKey(s.cells[m])
	rightLeftmost := internalChild(s.cells[m])

	if err := t.rewrite(rightID, PageTypeInternal, s.cells[m+1:], uint32(rightLeftmost), leftID, s.next, lessInternal); err != nil {
		return nil, err
	}
	if err := t.setPrev(s.next, rightID); err != nil {
		return nil, err
	}
	if err := t.rewrite(leftID, PageTypeInternal, s.cells[:m], s.aux, s.prev, rightID, lessInternal); err != nil {
		return nil, err
	}
	return upKey, nil
}

// rewrite replaces the contents of a node with the given cells.
func (t *BTree) rewrite(id PageID, typ PageType, cells [][]byte, aux uint32, prev, next PageID, less func(a, b []byte) bool) error {
	h, err := t.pager.Pool.FetchExclusive(id)
	if err != nil {
		return err
	}
	pg := h.Page()
	pg.Reset(typ)
	pg.SetAux(aux)
	for _, c := range cells {
		if !pg.InsertOrdered(c, less) {
			h.Release()
			return ErrKeyTooLarge
		}
	}
	pg.SetPrev(prev)
	pg.SetNext(next)
	h.MarkDirty()
	h.Release()
	return nil
}

func (t *BTree) setPrev(id, prev PageID) error {
	if id == InvalidPageID {
		return nil
	}
	h, err := t.pager.Pool.FetchExclusive(id)
	if err != nil {
		return err
	}
	h.Page().SetPrev(prev)
	h.MarkDirty()
	h.Release()
	return nil
}

// Delete removes an entry and reports whether it existed.
func (t *BTree) Delete(key []byte, rid uint64) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := leafEntry(key, rid)
	root, _, err := t.readMeta()
	if err != nil {
		return false, err
	}
	var path []pathStep
	pid := root
	for {
		h, err := t.pager.Pool.FetchExclusive(pid)
		if err != nil {
			return false, err
		}
		pg := h.Page()
		typ := pg.Type()
		if typ == PageTypeLeaf {
			idx, found := findCell(pg, entry)
			if !found {
				h.Release()
				return false, nil
			}
			pg.DeleteSlot(idx)
			h.MarkDirty()
			h.Release()
			return true, t.rebalance(path, pid)
		}
		if typ != PageTypeInternal {
			h.Release()
			return false, fmt.Errorf("storage: unexpected page type %s in btree", typ)
		}
		idx := childIndex(pg, entry)
		child := childAt(pg, idx)
		path = append(path, pathStep{pid: pid, idx: idx})
		h.Release()
		pid = child
	}
}

// rebalance merges an underfull node with a sibling, repeating upwards.
func (t *BTree) rebalance(path []pathStep, pid PageID) error {
	for len(path) > 0 {
		top := path[len(path)-1]
		path = path[:len(path)-1]

		hp, err := t.pager.Pool.FetchShared(top.pid)
		if err != nil {
			return err
		}
		pp := hp.Page()
		if pp.Type() != PageTypeInternal {
			hp.Release()
			return fmt.Errorf("storage: unexpected page type %s in btree", pp.Type())
		}
		n := pp.SlotCount()
		isRoot := len(path) == 0
		if isRoot && n == 0 {
			// The root has a single child left: make it the new root.
			child := PageID(pp.Aux())
			hp.Release()
			_, height, err := t.readMeta()
			if err != nil {
				return err
			}
			if err := t.writeMeta(child, height-1); err != nil {
				return err
			}
			t.retire(top.pid)
			pid = child
			continue
		}
		var leftID, rightID PageID
		var sepIdx int
		switch {
		case top.idx == -1:
			if n == 0 {
				hp.Release()
				return nil
			}
			leftID, rightID, sepIdx = pid, internalChild(pp.Cell(0)), 0
		case top.idx == 0:
			leftID, rightID, sepIdx = PageID(pp.Aux()), pid, 0
		default:
			// The left sibling is the child of cell idx-1 and this node is the
			// child of cell idx, so cell idx holds the separator between them.
			leftID, rightID, sepIdx = internalChild(pp.Cell(top.idx-1)), pid, top.idx
		}
		sepKey := append([]byte(nil), internalKey(pp.Cell(sepIdx))...)
		hp.Release()

		under, err := t.underfull(pid)
		if err != nil {
			return err
		}
		if !under {
			return nil
		}
		fits, err := t.canMerge(leftID, rightID, sepKey)
		if err != nil {
			return err
		}
		if !fits {
			return nil
		}
		if err := t.merge(top.pid, sepIdx, leftID, rightID, sepKey); err != nil {
			return err
		}
		pid = top.pid
	}
	return nil
}

func (t *BTree) underfull(id PageID) (bool, error) {
	h, err := t.pager.Pool.FetchShared(id)
	if err != nil {
		return false, err
	}
	pg := h.Page()
	live, capacity := pg.LiveBytes(), pg.Capacity()
	h.Release()
	return live < capacity/4, nil
}

// canMerge reports whether two sibling nodes fit into one page. An internal
// merge also has to keep the separator that routes to the right node's
// leftmost child.
func (t *BTree) canMerge(leftID, rightID PageID, sepKey []byte) (bool, error) {
	l, err := t.snapshot(leftID)
	if err != nil {
		return false, err
	}
	r, err := t.snapshot(rightID)
	if err != nil {
		return false, err
	}
	live := 0
	for _, c := range l.cells {
		live += len(c) + SlotSize
	}
	for _, c := range r.cells {
		live += len(c) + SlotSize
	}
	if l.typ == PageTypeInternal {
		live += len(sepKey) + SlotSize
	}
	return live <= PageSize-HeaderSize-SlotSize, nil
}

// merge folds the right node into the left one and drops the separator that
// divided them from the parent. sepKey is that separator: an internal merge
// has to keep it, because it is what routes keys to the right node's leftmost
// child.
func (t *BTree) merge(parentID PageID, sepIdx int, leftID, rightID PageID, sepKey []byte) error {
	l, err := t.snapshot(leftID)
	if err != nil {
		return err
	}
	r, err := t.snapshot(rightID)
	if err != nil {
		return err
	}
	if l.typ != r.typ {
		return fmt.Errorf("storage: cannot merge %s with %s", l.typ, r.typ)
	}
	cells := append([][]byte(nil), l.cells...)
	less := lessLeaf
	if l.typ == PageTypeInternal {
		less = lessInternal
		cells = append(cells, internalCell(PageID(r.aux), sepKey))
	}
	cells = append(cells, r.cells...)
	if err := t.rewrite(leftID, l.typ, cells, l.aux, l.prev, r.next, less); err != nil {
		return err
	}
	if err := t.setPrev(r.next, leftID); err != nil {
		return err
	}
	t.retire(rightID)

	h, err := t.pager.Pool.FetchExclusive(parentID)
	if err != nil {
		return err
	}
	h.Page().DeleteSlot(sepIdx)
	h.MarkDirty()
	h.Release()
	return nil
}

// retire turns a node into a free page and returns it to the pager.
func (t *BTree) retire(id PageID) {
	h, err := t.pager.Pool.FetchExclusive(id)
	if err == nil {
		h.Page().Reset(PageTypeFree)
		h.MarkDirty()
		h.Release()
	}
	t.pager.FreePage(id)
}

// ---- lookups ----

// Get returns every row identifier stored under key.
func (t *BTree) Get(key []byte) ([]uint64, error) {
	var out []uint64
	err := t.Scan(Bounds{Lo: key, Hi: key, LoIncl: true, HiIncl: true}, false, func(k []byte, rid uint64) (bool, error) {
		out = append(out, rid)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// seekGE returns the leaf and position of the first entry >= target.
func (t *BTree) seekGE(root PageID, target []byte) (PageID, int, error) {
	pid := root
	for {
		h, err := t.pager.Pool.FetchShared(pid)
		if err != nil {
			return 0, 0, err
		}
		pg := h.Page()
		switch pg.Type() {
		case PageTypeLeaf:
			pos := lowerBound(pg, target)
			h.Release()
			return pid, pos, nil
		case PageTypeInternal:
			child := childAt(pg, childIndex(pg, target))
			h.Release()
			pid = child
		default:
			h.Release()
			return 0, 0, fmt.Errorf("storage: unexpected page type %s in btree", pg.Type())
		}
	}
}

// seekEdge returns the leftmost (last == false) or rightmost (last == true)
// leaf and a position at its start or one past its end.
func (t *BTree) seekEdge(root PageID, last bool) (PageID, int, error) {
	pid := root
	for {
		h, err := t.pager.Pool.FetchShared(pid)
		if err != nil {
			return 0, 0, err
		}
		pg := h.Page()
		switch pg.Type() {
		case PageTypeLeaf:
			pos := 0
			if last {
				pos = pg.SlotCount()
			}
			h.Release()
			return pid, pos, nil
		case PageTypeInternal:
			idx := -1
			if last {
				idx = pg.SlotCount() - 1
			}
			child := childAt(pg, idx)
			h.Release()
			pid = child
		default:
			h.Release()
			return 0, 0, fmt.Errorf("storage: unexpected page type %s in btree", pg.Type())
		}
	}
}

// stepBack moves one entry backwards, crossing leaf boundaries as needed.
func (t *BTree) stepBack(leaf PageID, pos int) (PageID, int, bool, error) {
	for {
		h, err := t.pager.Pool.FetchShared(leaf)
		if err != nil {
			return 0, 0, false, err
		}
		pg := h.Page()
		if pg.Type() != PageTypeLeaf {
			h.Release()
			return 0, 0, false, fmt.Errorf("storage: unexpected page type %s in btree", pg.Type())
		}
		n := pg.SlotCount()
		prev := pg.Prev()
		h.Release()
		if pos > n {
			pos = n
		}
		if pos > 0 {
			return leaf, pos - 1, true, nil
		}
		if prev == InvalidPageID {
			return leaf, 0, false, nil
		}
		leaf = prev
		pos = 1 << 30
	}
}

var (
	zeroRID = make([]byte, 8)
	maxRID  = bytes.Repeat([]byte{0xFF}, 8)
)

// Scan visits the entries within bounds in key order, forwards or backwards.
// The key slice handed to fn is only valid for the duration of the call.
//
// The callback runs without any page latch held, but the tree stays locked
// against writers for the whole scan, so fn must not modify the tree.
func (t *BTree) Scan(b Bounds, reverse bool, fn func(key []byte, rid uint64) (bool, error)) error {
	t.mu.RLock()
	defer t.mu.RUnlock()
	root, _, err := t.readMeta()
	if err != nil {
		return err
	}

	var leaf PageID
	var pos int
	if !reverse {
		if b.Lo == nil {
			leaf, pos, err = t.seekEdge(root, false)
		} else {
			leaf, pos, err = t.seekGE(root, append(append([]byte(nil), b.Lo...), zeroRID...))
		}
		if err != nil {
			return err
		}
	} else {
		if b.Hi == nil {
			leaf, pos, err = t.seekEdge(root, true)
		} else if b.HiIncl {
			// Start just past the largest entry whose key equals Hi.
			target := append(append([]byte(nil), b.Hi...), maxRID...)
			leaf, pos, err = t.seekGE(root, target)
			if err != nil {
				return err
			}
			h, err := t.pager.Pool.FetchShared(leaf)
			if err != nil {
				return err
			}
			pg := h.Page()
			for pos < pg.SlotCount() {
				c := pg.Cell(pos)
				if c == nil || !bytes.Equal(entryKey(c), b.Hi) {
					break
				}
				pos++
			}
			h.Release()
		} else {
			leaf, pos, err = t.seekGE(root, append(append([]byte(nil), b.Hi...), zeroRID...))
		}
		if err != nil {
			return err
		}
		var ok bool
		leaf, pos, ok, err = t.stepBack(leaf, pos)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}

	buf := make([][]byte, 0, 256)
	for {
		buf = buf[:0]
		h, err := t.pager.Pool.FetchShared(leaf)
		if err != nil {
			return err
		}
		pg := h.Page()
		if pg.Type() != PageTypeLeaf {
			h.Release()
			return fmt.Errorf("storage: unexpected page type %s in btree", pg.Type())
		}
		n := pg.SlotCount()
		var next PageID
		done := false
		if reverse && pos >= n {
			pos = n - 1 // entering a new leaf from its right edge
		}
		if !reverse {
			for ; pos < n; pos++ {
				cell := pg.Cell(pos)
				if cell == nil {
					continue
				}
				key := entryKey(cell)
				if b.Hi != nil {
					c := bytes.Compare(key, b.Hi)
					if c > 0 || (c == 0 && !b.HiIncl) {
						done = true
						break
					}
				}
				if b.Lo != nil {
					c := bytes.Compare(key, b.Lo)
					if c < 0 || (c == 0 && !b.LoIncl) {
						continue
					}
				}
				buf = append(buf, append([]byte(nil), cell...))
			}
			next = pg.Next()
		} else {
			for ; pos >= 0; pos-- {
				cell := pg.Cell(pos)
				if cell == nil {
					continue
				}
				key := entryKey(cell)
				if b.Lo != nil {
					c := bytes.Compare(key, b.Lo)
					if c < 0 || (c == 0 && !b.LoIncl) {
						done = true
						break
					}
				}
				if b.Hi != nil {
					c := bytes.Compare(key, b.Hi)
					if c > 0 || (c == 0 && !b.HiIncl) {
						continue
					}
				}
				buf = append(buf, append([]byte(nil), cell...))
			}
			next = pg.Prev()
		}
		h.Release()

		for _, cell := range buf {
			cont, err := fn(entryKey(cell), entryRID(cell))
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
		}
		if done || next == InvalidPageID {
			return nil
		}
		leaf = next
		if !reverse {
			pos = 0
		} else {
			pos = 1 << 30 // clamped to the slot count by stepBack's logic
		}
	}
}

// Drop frees every page of the tree. The tree must not be used afterwards.
func (t *BTree) Drop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	root, _, err := t.readMeta()
	if err != nil {
		return err
	}
	var walk func(id PageID, depth int) error
	walk = func(id PageID, depth int) error {
		if depth > 64 {
			return errors.New("storage: btree is too deep")
		}
		s, err := t.snapshot(id)
		if err != nil {
			return err
		}
		if s.typ == PageTypeInternal {
			children := []PageID{PageID(s.aux)}
			for _, c := range s.cells {
				children = append(children, internalChild(c))
			}
			for _, child := range children {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		t.retire(id)
		return nil
	}
	if err := walk(root, 0); err != nil {
		return err
	}
	t.retire(t.meta)
	return nil
}

// Check verifies the tree's structure: node types, key order, the bounds
// implied by separators, uniform leaf depth and the leaf chain. It returns a
// list of problems, empty when the tree is sound.
func (t *BTree) Check() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var problems []string
	root, height, err := t.readMeta()
	if err != nil {
		return []string{err.Error()}
	}
	var walk func(id PageID, depth int, lo, hi []byte) int
	walk = func(id PageID, depth int, lo, hi []byte) int {
		h, err := t.pager.Pool.FetchShared(id)
		if err != nil {
			problems = append(problems, err.Error())
			return 0
		}
		pg := h.Page()
		typ := pg.Type()
		n := pg.SlotCount()
		count := 0
		var children []PageID
		var bounds [][2][]byte
		released := false
		switch typ {
		case PageTypeLeaf:
			if depth != 1 {
				problems = append(problems, fmt.Sprintf("leaf %d is at depth %d, want 1", id, depth))
			}
			for i := 0; i < n; i++ {
				c := pg.Cell(i)
				if c == nil {
					problems = append(problems, fmt.Sprintf("leaf %d has an empty slot %d", id, i))
					continue
				}
				if i > 0 && pg.Cell(i-1) != nil && bytes.Compare(pg.Cell(i-1), c) >= 0 {
					problems = append(problems, fmt.Sprintf("leaf %d is not sorted at slot %d", id, i))
				}
				if lo != nil && bytes.Compare(c, lo) < 0 {
					problems = append(problems, fmt.Sprintf("leaf %d holds a key below its lower bound", id))
				}
				if hi != nil && bytes.Compare(c, hi) >= 0 {
					problems = append(problems, fmt.Sprintf("leaf %d holds a key at or above its upper bound", id))
				}
				count++
			}
			next := pg.Next()
			// The successor is inspected after this page is released: no
			// caller may hold two page latches at once.
			h.Release()
			released = true
			if next != InvalidPageID {
				nh, err := t.pager.Pool.FetchShared(next)
				if err != nil {
					problems = append(problems, err.Error())
				} else {
					if nh.Page().Prev() != id {
						problems = append(problems, fmt.Sprintf("leaf %d and its successor %d disagree about their order", id, next))
					}
					nh.Release()
				}
			}
		case PageTypeInternal:
			if depth < 2 {
				problems = append(problems, fmt.Sprintf("internal node %d is at depth %d", id, depth))
			}
			if n == 0 && id != root {
				problems = append(problems, fmt.Sprintf("internal node %d has no cells", id))
			}
			keys := make([][]byte, n)
			for i := 0; i < n; i++ {
				c := pg.Cell(i)
				keys[i] = append([]byte(nil), internalKey(c)...)
				if i > 0 && bytes.Compare(keys[i-1], keys[i]) >= 0 {
					problems = append(problems, fmt.Sprintf("internal node %d is not sorted at slot %d", id, i))
				}
			}
			children = append(children, PageID(pg.Aux()))
			bounds = append(bounds, [2][]byte{lo, nil})
			if n > 0 {
				bounds[0][1] = keys[0]
			} else {
				bounds[0][1] = hi
			}
			for i := 0; i < n; i++ {
				children = append(children, internalChild(pg.Cell(i)))
				upper := hi
				if i+1 < n {
					upper = keys[i+1]
				}
				bounds = append(bounds, [2][]byte{keys[i], upper})
			}
		default:
			problems = append(problems, fmt.Sprintf("page %d has type %s", id, typ))
		}
		if !released {
			h.Release()
		}
		for i, child := range children {
			count += walk(child, depth-1, bounds[i][0], bounds[i][1])
		}
		return count
	}
	walk(root, height, nil, nil)
	return problems
}
