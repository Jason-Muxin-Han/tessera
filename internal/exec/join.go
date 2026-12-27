package exec

import (
	"io"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

func newJoin(node *plan.Join, ctx *Context) (Operator, error) {
	switch {
	case node.Algo == plan.AlgoIndexNestedLoop && node.Probe != nil:
		return newIndexNLJoin(node, ctx)
	case node.Algo == plan.AlgoHash && len(node.Keys) > 0:
		return newHashJoin(node, ctx)
	default:
		return newNestedLoopJoin(node, ctx)
	}
}

// nullRow returns a row of NULLs.
func nullRow(n int) Row {
	row := make(Row, n)
	for i := range row {
		row[i] = types.Null()
	}
	return row
}

func concatRows(left, right Row) Row {
	out := make(Row, 0, len(left)+len(right))
	out = append(out, left...)
	out = append(out, right...)
	return out
}

// condTrue evaluates a join condition, treating NULL as false.
func condTrue(cond plan.Expr, row Row, ctx *Context) (bool, error) {
	if cond == nil {
		return true, nil
	}
	v, err := plan.Eval(cond, ctx.Eval(row))
	if err != nil {
		return false, err
	}
	return !v.IsNull() && v.AsBool(), nil
}

// hashKeyOf encodes the join key columns of a row.
func hashKeyOf(row Row, ords []int) string {
	var buf []byte
	for _, ord := range ords {
		buf = appendKeyBytes(buf, row[ord])
	}
	return string(buf)
}

// ---- hash join ----

type hashJoinOp struct {
	node       *plan.Join
	ctx        *Context
	left       Operator
	right      Operator
	leftWidth  int
	rightWidth int

	build        map[string][]int
	rightRows    []Row
	rightMatched []bool

	curLeft   Row
	matches   []int
	matchPos  int
	matched   bool
	leftDone  bool
	rightNext int
}

func newHashJoin(node *plan.Join, ctx *Context) (Operator, error) {
	left, err := Build(node.Left, ctx)
	if err != nil {
		return nil, err
	}
	right, err := Build(node.Right, ctx)
	if err != nil {
		return nil, err
	}
	return &hashJoinOp{
		node: node, ctx: ctx, left: left, right: right,
		leftWidth: node.Left.Schema().Len(), rightWidth: node.Right.Schema().Len(),
	}, nil
}

func (o *hashJoinOp) Open() error {
	if err := o.right.Open(); err != nil {
		return err
	}
	o.build = map[string][]int{}
	o.rightRows = o.rightRows[:0]
	rightOrds := make([]int, len(o.node.Keys))
	for i, k := range o.node.Keys {
		rightOrds[i] = k.Right
	}
	for {
		row, err := o.right.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.right.Close()
			return err
		}
		// A NULL in the join key never matches anything.
		null := false
		for _, ord := range rightOrds {
			if row[ord].IsNull() {
				null = true
				break
			}
		}
		if null {
			continue
		}
		key := hashKeyOf(row, rightOrds)
		o.build[key] = append(o.build[key], len(o.rightRows))
		o.rightRows = append(o.rightRows, row)
	}
	if err := o.right.Close(); err != nil {
		return err
	}
	o.rightMatched = make([]bool, len(o.rightRows))
	o.leftDone = false
	o.rightNext = 0
	o.curLeft = nil
	o.matches = nil
	o.matchPos = 0
	o.matched = false
	return o.left.Open()
}

func (o *hashJoinOp) Close() error { return o.left.Close() }

func (o *hashJoinOp) Next() (Row, error) {
	leftOrds := make([]int, len(o.node.Keys))
	for i, k := range o.node.Keys {
		leftOrds[i] = k.Left
	}
	for {
		if o.curLeft != nil && o.matchPos < len(o.matches) {
			idx := o.matches[o.matchPos]
			o.matchPos++
			joined := concatRows(o.curLeft, o.rightRows[idx])
			ok, err := condTrue(o.node.Cond, joined, o.ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			o.matched = true
			o.rightMatched[idx] = true
			switch o.node.Kind {
			case plan.JoinSemi, plan.JoinAnti:
				continue
			}
			return joined, nil
		}
		if o.curLeft != nil {
			left := o.curLeft
			o.curLeft = nil
			switch o.node.Kind {
			case plan.JoinSemi:
				if o.matched {
					return left, nil
				}
			case plan.JoinAnti:
				if !o.matched {
					return left, nil
				}
			case plan.JoinLeft, plan.JoinFull:
				if !o.matched {
					return concatRows(left, nullRow(o.rightWidth)), nil
				}
			}
		}
		if o.leftDone {
			break
		}
		left, err := o.left.Next()
		if err == io.EOF {
			o.leftDone = true
			continue
		}
		if err != nil {
			return nil, err
		}
		null := false
		for _, ord := range leftOrds {
			if left[ord].IsNull() {
				null = true
				break
			}
		}
		o.curLeft = left
		o.matched = false
		o.matchPos = 0
		if null {
			o.matches = nil
		} else {
			o.matches = o.build[hashKeyOf(left, leftOrds)]
		}
	}
	// Right and full joins emit the right rows that never matched.
	if o.node.Kind == plan.JoinRight || o.node.Kind == plan.JoinFull {
		for o.rightNext < len(o.rightRows) {
			idx := o.rightNext
			o.rightNext++
			if !o.rightMatched[idx] {
				return concatRows(nullRow(o.leftWidth), o.rightRows[idx]), nil
			}
		}
	}
	return nil, io.EOF
}

// ---- nested loop join ----

type nestedLoopJoinOp struct {
	node       *plan.Join
	ctx        *Context
	left       Operator
	right      Operator
	leftWidth  int
	rightWidth int

	rightRows    []Row
	rightMatched []bool
	curLeft      Row
	pos          int
	matched      bool
	leftDone     bool
	rightPhase   int
}

func newNestedLoopJoin(node *plan.Join, ctx *Context) (Operator, error) {
	left, err := Build(node.Left, ctx)
	if err != nil {
		return nil, err
	}
	right, err := Build(node.Right, ctx)
	if err != nil {
		return nil, err
	}
	return &nestedLoopJoinOp{
		node: node, ctx: ctx, left: left, right: right,
		leftWidth: node.Left.Schema().Len(), rightWidth: node.Right.Schema().Len(),
	}, nil
}

func (o *nestedLoopJoinOp) Open() error {
	if err := o.right.Open(); err != nil {
		return err
	}
	o.rightRows = o.rightRows[:0]
	for {
		row, err := o.right.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.right.Close()
			return err
		}
		o.rightRows = append(o.rightRows, row)
	}
	if err := o.right.Close(); err != nil {
		return err
	}
	o.rightMatched = make([]bool, len(o.rightRows))
	o.leftDone = false
	o.rightPhase = 0
	o.curLeft = nil
	// Start past the right side so that the first call pulls a left row.
	o.pos = len(o.rightRows)
	o.matched = false
	return o.left.Open()
}

func (o *nestedLoopJoinOp) Close() error { return o.left.Close() }

func (o *nestedLoopJoinOp) Next() (Row, error) {
	for {
		for o.pos < len(o.rightRows) {
			idx := o.pos
			right := o.rightRows[idx]
			o.pos++
			switch o.node.Kind {
			case plan.JoinSemi:
				ok, err := condTrue(o.node.Cond, concatRows(o.curLeft, right), o.ctx)
				if err != nil {
					return nil, err
				}
				if ok {
					o.pos = len(o.rightRows)
					return o.curLeft, nil
				}
				continue
			case plan.JoinAnti:
				ok, err := condTrue(o.node.Cond, concatRows(o.curLeft, right), o.ctx)
				if err != nil {
					return nil, err
				}
				if ok {
					o.matched = true
				}
				continue
			}
			joined := concatRows(o.curLeft, right)
			ok, err := condTrue(o.node.Cond, joined, o.ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			o.matched = true
			o.rightMatched[idx] = true
			return joined, nil
		}
		if o.leftDone {
			break
		}
		if o.curLeft != nil {
			switch o.node.Kind {
			case plan.JoinLeft, plan.JoinFull:
				if !o.matched {
					row := concatRows(o.curLeft, nullRow(o.rightWidth))
					o.curLeft = nil
					return row, nil
				}
			case plan.JoinAnti:
				if !o.matched {
					row := o.curLeft
					o.curLeft = nil
					return row, nil
				}
			}
		}
		left, err := o.left.Next()
		if err == io.EOF {
			o.leftDone = true
			o.curLeft = nil
			break
		}
		if err != nil {
			return nil, err
		}
		o.curLeft = left
		o.pos = 0
		o.matched = false
	}
	if o.node.Kind == plan.JoinRight || o.node.Kind == plan.JoinFull {
		for o.rightPhase < len(o.rightRows) {
			idx := o.rightPhase
			o.rightPhase++
			if !o.rightMatched[idx] {
				return concatRows(nullRow(o.leftWidth), o.rightRows[idx]), nil
			}
		}
	}
	return nil, io.EOF
}

// ---- index nested loop join ----

type indexNLJoinOp struct {
	node       *plan.Join
	ctx        *Context
	left       Operator
	leftWidth  int
	rightWidth int

	curLeft  Row
	probe    Operator
	emitted  bool
	leftDone bool
}

func newIndexNLJoin(node *plan.Join, ctx *Context) (Operator, error) {
	left, err := Build(node.Left, ctx)
	if err != nil {
		return nil, err
	}
	return &indexNLJoinOp{
		node: node, ctx: ctx, left: left,
		leftWidth:  node.Left.Schema().Len(),
		rightWidth: node.Right.Schema().Len(),
	}, nil
}

func (o *indexNLJoinOp) Open() error {
	o.leftDone = false
	o.curLeft = nil
	o.probe = nil
	return o.left.Open()
}

func (o *indexNLJoinOp) Close() error {
	if o.probe != nil {
		o.probe.Close()
		o.probe = nil
	}
	return o.left.Close()
}

func (o *indexNLJoinOp) Next() (Row, error) {
	for {
		if o.probe != nil {
			right, err := o.probe.Next()
			if err == io.EOF {
				o.probe.Close()
				o.probe = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			joined := concatRows(o.curLeft, right)
			ok, err := condTrue(o.node.Cond, joined, o.ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			o.emitted = true
			return joined, nil
		}
		if o.leftDone {
			return nil, io.EOF
		}
		// A left row that produced no match is null-extended.
		if o.curLeft != nil && !o.emitted && (o.node.Kind == plan.JoinLeft || o.node.Kind == plan.JoinFull) {
			row := concatRows(o.curLeft, nullRow(o.rightWidth))
			o.curLeft = nil
			return row, nil
		}
		left, err := o.left.Next()
		if err == io.EOF {
			o.leftDone = true
			return nil, io.EOF
		}
		if err != nil {
			return nil, err
		}
		o.curLeft = left
		o.emitted = false
		o.ctx.Outer = left
		probe, err := newScan(o.node.Probe, o.ctx)
		if err != nil {
			return nil, err
		}
		if err := probe.Open(); err != nil {
			return nil, err
		}
		o.probe = probe
	}
}
