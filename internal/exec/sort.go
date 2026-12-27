package exec

import (
	"bufio"
	"container/heap"
	"encoding/binary"
	"io"
	"os"
	"sort"

	"github.com/Jason-Muxin-Han/tessera/internal/codec"
	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// compareRows orders two rows by the sort keys. NULLs sort first or last
// depending on the key, which is what NULLS FIRST / NULLS LAST control.
func compareRows(a, b Row, keys []plan.SortKey) int {
	for _, k := range keys {
		av, bv := a[k.Ord], b[k.Ord]
		if av.IsNull() || bv.IsNull() {
			if av.IsNull() && bv.IsNull() {
				continue
			}
			if av.IsNull() {
				if k.NullsFirst {
					return -1
				}
				return 1
			}
			if k.NullsFirst {
				return 1
			}
			return -1
		}
		c := types.Compare(av, bv)
		if c != 0 {
			if k.Desc {
				return -c
			}
			return c
		}
	}
	return 0
}

// rowSize estimates the memory a row occupies.
func rowSize(r Row) int64 {
	n := int64(len(r)) * 24
	for _, v := range r {
		n += int64(len(v.S)) + int64(len(v.B))
	}
	return n
}

// ---- temporary runs ----

type tempRun struct {
	path string
	f    *os.File
	w    *bufio.Writer
}

func newTempRun(dir string) (*tempRun, error) {
	f, err := os.CreateTemp(dir, "tessera-run-*")
	if err != nil {
		return nil, err
	}
	return &tempRun{path: f.Name(), f: f, w: bufio.NewWriterSize(f, 64<<10)}, nil
}

func (r *tempRun) write(row Row) error {
	buf := codec.EncodeTuple(nil, row)
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(len(buf)))
	if _, err := r.w.Write(hdr[:n]); err != nil {
		return err
	}
	_, err := r.w.Write(buf)
	return err
}

func (r *tempRun) finish() error {
	if err := r.w.Flush(); err != nil {
		r.f.Close()
		os.Remove(r.path)
		return err
	}
	return r.f.Close()
}

type runReader struct {
	path string
	f    *os.File
	r    *bufio.Reader
}

func openRun(path string) (*runReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &runReader{path: path, f: f, r: bufio.NewReaderSize(f, 64<<10)}, nil
}

func (r *runReader) next() (Row, error) {
	n, err := binary.ReadUvarint(r.r)
	if err == io.EOF {
		return nil, io.EOF
	}
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r.r, buf); err != nil {
		return nil, err
	}
	return codec.DecodeTuple(buf)
}

func (r *runReader) close() error {
	r.f.Close()
	return os.Remove(r.path)
}

// ---- merge heap ----

type mergeItem struct {
	row    Row
	reader *runReader // nil for the in-memory run
	memPos int
}

type mergeHeap struct {
	items []*mergeItem
	keys  []plan.SortKey
	mem   []Row
}

func (h *mergeHeap) Len() int { return len(h.items) }
func (h *mergeHeap) Less(i, j int) bool {
	return compareRows(h.items[i].row, h.items[j].row, h.keys) < 0
}
func (h *mergeHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *mergeHeap) Push(x any)    { h.items = append(h.items, x.(*mergeItem)) }
func (h *mergeHeap) Pop() any {
	n := len(h.items)
	item := h.items[n-1]
	h.items = h.items[:n-1]
	return item
}

// ---- sort operator ----

type sortOp struct {
	child Operator
	keys  []plan.SortKey
	topN  int64
	ctx   *Context

	rows    []Row
	runs    []string
	mem     int64
	sorted  bool
	pos     int
	readers []*runReader
	merge   *mergeHeap
}

func newSort(child Operator, keys []plan.SortKey, topN int64, ctx *Context) Operator {
	return &sortOp{child: child, keys: keys, topN: topN, ctx: ctx}
}

func (o *sortOp) Open() error {
	o.rows = nil
	o.runs = nil
	o.mem = 0
	o.sorted = false
	o.pos = 0
	o.readers = nil
	o.merge = nil
	if err := o.child.Open(); err != nil {
		return err
	}
	if o.topN > 0 {
		return o.openTopN()
	}
	return o.openFull()
}

func (o *sortOp) openFull() error {
	limit := o.ctx.MemLimit
	for {
		row, err := o.child.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.child.Close()
			return err
		}
		o.rows = append(o.rows, row)
		o.mem += rowSize(row)
		if limit > 0 && o.mem > limit {
			if err := o.spill(); err != nil {
				o.child.Close()
				return err
			}
		}
	}
	return o.child.Close()
}

// openTopN keeps only the smallest topN rows using a bounded heap.
func (o *sortOp) openTopN() error {
	h := &topNHeap{keys: o.keys, rows: o.rows}
	for {
		row, err := o.child.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.child.Close()
			return err
		}
		if int64(len(h.rows)) < o.topN {
			h.rows = append(h.rows, row)
			if int64(len(h.rows)) == o.topN {
				heap.Init(h)
			}
			continue
		}
		// The heap is a max-heap, so the root is the largest kept row.
		if compareRows(row, h.rows[0], o.keys) < 0 {
			h.rows[0] = row
			heap.Fix(h, 0)
		}
	}
	o.rows = h.rows
	return o.child.Close()
}

type topNHeap struct {
	keys []plan.SortKey
	rows []Row
}

func (h *topNHeap) Len() int { return len(h.rows) }
func (h *topNHeap) Less(i, j int) bool {
	// Reversed: the root is the largest row.
	return compareRows(h.rows[i], h.rows[j], h.keys) > 0
}
func (h *topNHeap) Swap(i, j int) { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }
func (h *topNHeap) Push(x any)    { h.rows = append(h.rows, x.(Row)) }
func (h *topNHeap) Pop() any {
	n := len(h.rows)
	row := h.rows[n-1]
	h.rows = h.rows[:n-1]
	return row
}

func (o *sortOp) spill() error {
	sort.SliceStable(o.rows, func(i, j int) bool { return compareRows(o.rows[i], o.rows[j], o.keys) < 0 })
	run, err := newTempRun(o.ctx.TempDir)
	if err != nil {
		return err
	}
	for _, row := range o.rows {
		if err := run.write(row); err != nil {
			run.f.Close()
			os.Remove(run.path)
			return err
		}
	}
	if err := run.finish(); err != nil {
		return err
	}
	o.runs = append(o.runs, run.path)
	o.rows = o.rows[:0]
	o.mem = 0
	return nil
}

func (o *sortOp) Close() error {
	for _, r := range o.readers {
		r.close()
	}
	o.readers = nil
	for _, p := range o.runs {
		os.Remove(p)
	}
	o.runs = nil
	return o.child.Close()
}

func (o *sortOp) Next() (Row, error) {
	if len(o.runs) == 0 {
		if !o.sorted {
			sort.SliceStable(o.rows, func(i, j int) bool { return compareRows(o.rows[i], o.rows[j], o.keys) < 0 })
			o.sorted = true
		}
		if o.pos >= len(o.rows) {
			return nil, io.EOF
		}
		row := o.rows[o.pos]
		o.pos++
		return row, nil
	}
	if o.merge == nil {
		if err := o.startMerge(); err != nil {
			return nil, err
		}
	}
	if o.merge.Len() == 0 {
		return nil, io.EOF
	}
	item := heap.Pop(o.merge).(*mergeItem)
	out := item.row
	var err error
	if item.reader != nil {
		var next Row
		next, err = item.reader.next()
		if err == nil {
			item.row = next
			heap.Push(o.merge, item)
		} else if err == io.EOF {
			err = nil
		}
	} else {
		item.memPos++
		if item.memPos < len(o.merge.mem) {
			item.row = o.merge.mem[item.memPos]
			heap.Push(o.merge, item)
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (o *sortOp) startMerge() error {
	sort.SliceStable(o.rows, func(i, j int) bool { return compareRows(o.rows[i], o.rows[j], o.keys) < 0 })
	mh := &mergeHeap{keys: o.keys, mem: o.rows}
	for _, p := range o.runs {
		r, err := openRun(p)
		if err != nil {
			return err
		}
		o.readers = append(o.readers, r)
		row, err := r.next()
		if err == io.EOF {
			continue
		}
		if err != nil {
			return err
		}
		mh.items = append(mh.items, &mergeItem{row: row, reader: r})
	}
	if len(o.rows) > 0 {
		mh.items = append(mh.items, &mergeItem{row: o.rows[0], memPos: 0})
	}
	heap.Init(mh)
	o.merge = mh
	return nil
}
