package exec

import (
	"errors"
	"io"
	"sort"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// ---- DISTINCT ----

type distinctOp struct {
	child  Operator
	sorted bool
	seen   map[string]bool
	last   Row
	first  bool
}

func newDistinct(child Operator, sorted bool) Operator {
	return &distinctOp{child: child, sorted: sorted}
}

func (o *distinctOp) Open() error {
	o.seen = map[string]bool{}
	o.last = nil
	o.first = true
	return o.child.Open()
}

func (o *distinctOp) Close() error { return o.child.Close() }

func (o *distinctOp) Next() (Row, error) {
	for {
		row, err := o.child.Next()
		if err != nil {
			return nil, err
		}
		if o.sorted {
			if !o.first && sameRowValues(o.last, row) {
				continue
			}
			o.first = false
			o.last = row
			return row, nil
		}
		key := rowKey(row)
		if o.seen[key] {
			continue
		}
		o.seen[key] = true
		return row, nil
	}
}

// ---- set operations ----

type setOpOp struct {
	op    plan.SetOpKind
	left  Operator
	right Operator

	phase    int
	seen     map[string]bool
	rightSet map[string]bool
}

func newSetOp(op plan.SetOpKind, left, right Operator) Operator {
	return &setOpOp{op: op, left: left, right: right}
}

func (o *setOpOp) Open() error {
	o.phase = 0
	o.seen = map[string]bool{}
	o.rightSet = nil
	if o.op == plan.SetIntersect || o.op == plan.SetExcept {
		if err := o.right.Open(); err != nil {
			return err
		}
		o.rightSet = map[string]bool{}
		for {
			row, err := o.right.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				o.right.Close()
				return err
			}
			o.rightSet[rowKey(row)] = true
		}
		if err := o.right.Close(); err != nil {
			return err
		}
	}
	return o.left.Open()
}

func (o *setOpOp) Close() error {
	if o.phase == 0 {
		return o.left.Close()
	}
	return o.right.Close()
}

func (o *setOpOp) Next() (Row, error) {
	for {
		var src Operator
		switch o.phase {
		case 0:
			src = o.left
		case 1:
			src = o.right
		default:
			return nil, io.EOF
		}
		row, err := src.Next()
		if err == io.EOF {
			if o.phase == 0 && (o.op == plan.SetUnion || o.op == plan.SetUnionAll) {
				o.phase = 1
				if err := o.left.Close(); err != nil {
					return nil, err
				}
				if err := o.right.Open(); err != nil {
					return nil, err
				}
				continue
			}
			return nil, io.EOF
		}
		if err != nil {
			return nil, err
		}
		key := rowKey(row)
		switch o.op {
		case plan.SetUnionAll:
			return row, nil
		case plan.SetUnion:
			if o.seen[key] {
				continue
			}
			o.seen[key] = true
			return row, nil
		case plan.SetIntersect:
			if !o.rightSet[key] || o.seen[key] {
				continue
			}
			o.seen[key] = true
			return row, nil
		case plan.SetExcept:
			if o.rightSet[key] || o.seen[key] {
				continue
			}
			o.seen[key] = true
			return row, nil
		}
	}
}

// ---- materialise ----

type materializeOp struct {
	child Operator
	rows  []Row
	pos   int
}

func (o *materializeOp) Open() error {
	if err := o.child.Open(); err != nil {
		return err
	}
	o.rows = o.rows[:0]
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
	}
	o.pos = 0
	return o.child.Close()
}

func (o *materializeOp) Close() error { return nil }

func (o *materializeOp) Next() (Row, error) {
	if o.pos >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return row, nil
}

// ---- recursive common table expressions ----

type workingTableOp struct {
	node *plan.WorkingTable
	ctx  *Context
	rows []Row
	pos  int
}

func (o *workingTableOp) Open() error {
	o.rows = o.ctx.Working[o.node]
	o.pos = 0
	return nil
}

func (o *workingTableOp) Close() error { return nil }

func (o *workingTableOp) Next() (Row, error) {
	if o.pos >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return row, nil
}

type recursiveUnionOp struct {
	node *plan.RecursiveUnion
	ctx  *Context
	rows []Row
	pos  int
}

func newRecursiveUnion(node *plan.RecursiveUnion, ctx *Context) (Operator, error) {
	if ctx.Working == nil {
		ctx.Working = map[*plan.WorkingTable][]Row{}
	}
	return &recursiveUnionOp{node: node, ctx: ctx}, nil
}

func (o *recursiveUnionOp) Open() error {
	base, err := Build(o.node.Base, o.ctx)
	if err != nil {
		return err
	}
	rows, err := Collect(base)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	result := make([]Row, 0, len(rows))
	for _, r := range rows {
		if !o.node.All {
			k := rowKey(r)
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		result = append(result, r)
	}
	working := result
	tables := collectWorkingTables(o.node.Rec)
	for iteration := 0; len(working) > 0; iteration++ {
		if iteration > 1<<20 {
			return errors.New("exec: recursive query did not terminate")
		}
		for _, wt := range tables {
			o.ctx.Working[wt] = working
		}
		op, err := Build(o.node.Rec, o.ctx)
		if err != nil {
			return err
		}
		next, err := Collect(op)
		if err != nil {
			return err
		}
		fresh := make([]Row, 0, len(next))
		for _, r := range next {
			if !o.node.All {
				k := rowKey(r)
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			fresh = append(fresh, r)
		}
		result = append(result, fresh...)
		working = fresh
	}
	o.rows = result
	o.pos = 0
	return nil
}

func (o *recursiveUnionOp) Close() error { return nil }

func (o *recursiveUnionOp) Next() (Row, error) {
	if o.pos >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return row, nil
}

func collectWorkingTables(n plan.Node) []*plan.WorkingTable {
	var out []*plan.WorkingTable
	var walk func(plan.Node)
	walk = func(n plan.Node) {
		if wt, ok := n.(*plan.WorkingTable); ok {
			out = append(out, wt)
			return
		}
		for _, c := range n.Children() {
			walk(c)
		}
	}
	walk(n)
	return out
}

// ---- window functions ----

type windowOp struct {
	child Operator
	node  *plan.Window
	ctx   *Context
	rows  []Row
	pos   int
}

func (o *windowOp) Open() error {
	if err := o.child.Open(); err != nil {
		return err
	}
	o.rows = o.rows[:0]
	width := o.node.Input.Schema().Len()
	for {
		row, err := o.child.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.child.Close()
			return err
		}
		ext := make(Row, width+len(o.node.Specs))
		copy(ext, row)
		for i := width; i < len(ext); i++ {
			ext[i] = types.Null()
		}
		o.rows = append(o.rows, ext)
	}
	if err := o.child.Close(); err != nil {
		return err
	}
	for _, spec := range o.node.Specs {
		if err := o.compute(spec); err != nil {
			return err
		}
	}
	o.pos = 0
	return nil
}

func (o *windowOp) Close() error { return nil }

func (o *windowOp) Next() (Row, error) {
	if o.pos >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return row, nil
}

func sameCols(a, b Row, cols []int) bool {
	for _, c := range cols {
		if a[c].T != b[c].T || types.Compare(a[c], b[c]) != 0 {
			return false
		}
	}
	return true
}

func sameOrderKey(a, b Row, keys []plan.SortKey) bool {
	for _, k := range keys {
		av, bv := a[k.Ord], b[k.Ord]
		if av.T != bv.T || types.Compare(av, bv) != 0 {
			return false
		}
	}
	return true
}

func compareWindowOrder(a, b Row, spec plan.WindowSpec) int {
	for _, c := range spec.PartitionBy {
		if cmp := types.Compare(a[c], b[c]); cmp != 0 {
			return cmp
		}
	}
	return compareRows(a, b, spec.OrderBy)
}

func (o *windowOp) compute(spec plan.WindowSpec) error {
	n := len(o.rows)
	if n == 0 {
		return nil
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool {
		return compareWindowOrder(o.rows[idx[i]], o.rows[idx[j]], spec) < 0
	})
	start := 0
	for start < n {
		end := start + 1
		for end < n && sameCols(o.rows[idx[start]], o.rows[idx[end]], spec.PartitionBy) {
			end++
		}
		if err := o.computePartition(spec, idx[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (o *windowOp) computePartition(spec plan.WindowSpec, part []int) error {
	m := len(part)
	peerStart := make([]int, m)
	peerEnd := make([]int, m)
	dense := make([]int, m)
	group := 0
	for i := 0; i < m; {
		j := i + 1
		for j < m && sameOrderKey(o.rows[part[i]], o.rows[part[j]], spec.OrderBy) {
			j++
		}
		for k := i; k < j; k++ {
			peerStart[k], peerEnd[k], dense[k] = i, j-1, group
		}
		group++
		i = j
	}

	for pos, rowIdx := range part {
		row := o.rows[rowIdx]
		var out types.Value
		switch spec.Func {
		case "row_number":
			out = types.Int(int64(pos + 1))
		case "rank":
			out = types.Int(int64(peerStart[pos] + 1))
		case "dense_rank":
			out = types.Int(int64(dense[pos] + 1))
		case "ntile":
			buckets := int64(1)
			if len(spec.Args) == 1 {
				v, err := plan.Eval(spec.Args[0], o.ctx.Eval(row))
				if err != nil {
					return err
				}
				if v.T != types.TypeInt || v.I <= 0 {
					return errors.New("ntile() requires a positive integer")
				}
				buckets = v.I
			}
			out = types.Int(int64(pos)*buckets/int64(m) + 1)
		case "percent_rank":
			if m == 1 {
				out = types.Float(0)
			} else {
				out = types.Float(float64(peerStart[pos]) / float64(m-1))
			}
		case "cume_dist":
			out = types.Float(float64(peerEnd[pos]+1) / float64(m))
		case "lag", "lead":
			offset := int64(1)
			if len(spec.Args) >= 2 {
				v, err := plan.Eval(spec.Args[1], o.ctx.Eval(row))
				if err != nil {
					return err
				}
				if v.T != types.TypeInt || v.I < 0 {
					return errors.New("lag()/lead() offset must be a non-negative integer")
				}
				offset = v.I
			}
			target := pos - int(offset)
			if spec.Func == "lead" {
				target = pos + int(offset)
			}
			if target < 0 || target >= m {
				out = types.Null()
				if len(spec.Args) >= 3 {
					v, err := plan.Eval(spec.Args[2], o.ctx.Eval(row))
					if err != nil {
						return err
					}
					out = v
				}
			} else {
				v, err := plan.Eval(spec.Args[0], o.ctx.Eval(o.rows[part[target]]))
				if err != nil {
					return err
				}
				out = v
			}
		case "first_value", "last_value", "nth_value":
			lo, hi := frameBounds(spec.Frame, pos, m, peerStart, peerEnd)
			if lo > hi {
				out = types.Null()
				break
			}
			target := lo
			switch spec.Func {
			case "last_value":
				target = hi
			case "nth_value":
				n := int64(1)
				if len(spec.Args) >= 2 {
					v, err := plan.Eval(spec.Args[1], o.ctx.Eval(row))
					if err != nil {
						return err
					}
					if v.T != types.TypeInt || v.I < 1 {
						return errors.New("nth_value() requires a positive position")
					}
					n = v.I
				}
				target = lo + int(n) - 1
			}
			if target > hi {
				out = types.Null()
				break
			}
			v, err := plan.Eval(spec.Args[0], o.ctx.Eval(o.rows[part[target]]))
			if err != nil {
				return err
			}
			out = v
		default:
			// An aggregate over the frame.
			lo, hi := frameBounds(spec.Frame, pos, m, peerStart, peerEnd)
			acc := newAccumulator(plan.AggSpec{Name: spec.Func, Typ: spec.Typ, Distinct: spec.Distinct})
			for k := lo; k <= hi; k++ {
				target := o.rows[part[k]]
				if spec.Filter != nil {
					v, err := plan.Eval(spec.Filter, o.ctx.Eval(target))
					if err != nil {
						return err
					}
					if v.IsNull() || !v.AsBool() {
						continue
					}
				}
				var arg types.Value
				if spec.Func == "count" && len(spec.Args) == 0 {
					arg = types.Int(1)
				} else if len(spec.Args) > 0 {
					v, err := plan.Eval(spec.Args[0], o.ctx.Eval(target))
					if err != nil {
						return err
					}
					arg = v
				} else {
					arg = types.Int(1)
				}
				if err := acc.add(arg); err != nil {
					return err
				}
			}
			out = acc.result()
		}
		o.rows[rowIdx][spec.Out] = out
	}
	return nil
}

// frameBounds resolves a frame to positions within a partition.
func frameBounds(f plan.Frame, pos, m int, peerStart, peerEnd []int) (int, int) {
	resolve := func(b plan.FrameBound, isStart bool) int {
		switch b.Kind {
		case plan.FrameUnboundedPreceding:
			return 0
		case plan.FrameUnboundedFollowing:
			return m - 1
		case plan.FrameCurrentRow:
			if f.Rows {
				return pos
			}
			if isStart {
				return peerStart[pos]
			}
			return peerEnd[pos]
		case plan.FramePreceding:
			return pos - int(b.Offset)
		case plan.FrameFollowing:
			return pos + int(b.Offset)
		}
		return pos
	}
	lo, hi := resolve(f.Start, true), resolve(f.End, false)
	if lo < 0 {
		lo = 0
	}
	if hi > m-1 {
		hi = m - 1
	}
	return lo, hi
}
