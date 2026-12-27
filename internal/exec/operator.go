// Package exec turns a physical plan into a tree of streaming operators.
//
// Operators follow the volcano model: Open prepares the operator, Next
// produces one row at a time and returns io.EOF at the end, and Close
// releases resources. Sorts spill to temporary files when their input exceeds
// the memory budget; hash joins and hash aggregation keep their build side in
// memory.
package exec

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/txn"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Row is one tuple of values.
type Row = []types.Value

// Operator is a node of an executing plan.
type Operator interface {
	Open() error
	Next() (Row, error)
	Close() error
}

// Storage is the engine functionality the executor depends on.
type Storage interface {
	// ScanVisible calls fn for every version of every row in the table that is
	// visible to the snapshot.
	ScanVisible(tbl *plan.TableInfo, snap *txn.Snapshot, fn func(rid storage.RID, row Row) error) error
	// FetchVisible returns the visible version stored at rid.
	FetchVisible(tbl *plan.TableInfo, rid storage.RID, snap *txn.Snapshot) (Row, bool, error)
	// IndexScan calls fn for every visible row whose index entry falls in the
	// range. eq holds the values of the leading equality columns; the bounds
	// apply to the column after them.
	IndexScan(tbl *plan.TableInfo, idx *plan.IndexInfo, eq []types.Value,
		hasLower bool, lower types.Value, lowerIncl bool,
		hasUpper bool, upper types.Value, upperIncl bool,
		snap *txn.Snapshot, fn func(rid storage.RID, row Row) error) error
	// Insert stores a row, filling in defaults for columns that are not
	// supplied, and returns the identifier and the full stored row.
	Insert(t *txn.Txn, tbl *plan.TableInfo, cols []int, values Row) (storage.RID, Row, error)
	// Update replaces the row at rid.
	Update(t *txn.Txn, tbl *plan.TableInfo, rid storage.RID, oldRow, newRow Row) error
	// Delete removes the row at rid.
	Delete(t *txn.Txn, tbl *plan.TableInfo, rid storage.RID, oldRow Row) error
}

// Stats counts what an operator produced, for EXPLAIN ANALYZE.
type Stats struct {
	Rows    int64
	Spilled bool
}

// Context is the shared state of one statement's execution.
type Context struct {
	Txn      *txn.Txn
	Snapshot *txn.Snapshot
	Store    Storage
	// MemLimit is the number of bytes an operator may hold before spilling.
	MemLimit int64
	TempDir  string
	// Outer is the row a correlated subquery is evaluated against.
	Outer Row
	// Working holds the rows a recursive common table expression's second term
	// reads in each iteration.
	Working map[*plan.WorkingTable][]Row

	subs *subqueryRunner
	// stats maps an operator instance to its counters.
	stats map[Operator]*Stats
}

// NewContext creates an execution context.
func NewContext(t *txn.Txn, snap *txn.Snapshot, store Storage, memLimit int64, tempDir string) *Context {
	c := &Context{Txn: t, Snapshot: snap, Store: store, MemLimit: memLimit, TempDir: tempDir,
		stats: map[Operator]*Stats{}}
	c.subs = &subqueryRunner{ctx: c, scalar: map[*plan.ScalarSub]types.Value{}, exists: map[*plan.ExistsSub]bool{},
		in: map[*plan.InSub][]types.Value{}, inNulls: map[*plan.InSub]bool{}}
	return c
}

// Eval returns an evaluation context for an expression over row.
func (c *Context) Eval(row Row) *plan.EvalCtx {
	return &plan.EvalCtx{Row: row, Outer: c.Outer, Subs: c.subs}
}

// Track registers an operator for statistics.
func (c *Context) Track(op Operator) { c.stats[op] = &Stats{} }

// RowsOf returns the number of rows an operator produced.
func (c *Context) RowsOf(op Operator) int64 {
	if s, ok := c.stats[op]; ok {
		return s.Rows
	}
	return 0
}

// counted wraps an operator to count the rows it emits.
type counted struct {
	Operator
	ctx *Context
}

// Affected forwards the row count of a DML operator.
func (c *counted) Affected() int64 {
	if a, ok := c.Operator.(Affected); ok {
		return a.Affected()
	}
	return 0
}

func (c *counted) Next() (Row, error) {
	row, err := c.Operator.Next()
	if err == nil {
		c.ctx.stats[c.Operator].Rows++
	}
	return row, err
}

// Build creates the operator tree for a plan node.
func Build(n plan.Node, ctx *Context) (Operator, error) {
	op, err := build(n, ctx)
	if err != nil {
		return nil, err
	}
	ctx.Track(op)
	return &counted{Operator: op, ctx: ctx}, nil
}

func build(n plan.Node, ctx *Context) (Operator, error) {
	switch x := n.(type) {
	case *plan.Scan:
		return newScan(x, ctx)
	case *plan.Filter:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &filterOp{child: child, expr: x.Expr, ctx: ctx}, nil
	case *plan.Project:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &projectOp{child: child, exprs: x.Exprs, ctx: ctx}, nil
	case *plan.Values:
		return &valuesOp{node: x, ctx: ctx}, nil
	case *plan.Limit:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &limitOp{child: child, count: x.Count, offset: x.Offset}, nil
	case *plan.Distinct:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return newDistinct(child, x.Sorted), nil
	case *plan.Sort:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return newSort(child, x.Keys, x.TopN, ctx), nil
	case *plan.Aggregate:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return newAggregate(child, x, ctx)
	case *plan.Join:
		return newJoin(x, ctx)
	case *plan.Window:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &windowOp{child: child, node: x, ctx: ctx}, nil
	case *plan.SetOp:
		left, err := Build(x.Left, ctx)
		if err != nil {
			return nil, err
		}
		right, err := Build(x.Right, ctx)
		if err != nil {
			return nil, err
		}
		return newSetOp(x.Op, left, right), nil
	case *plan.Materialize:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &materializeOp{child: child}, nil
	case *plan.RecursiveUnion:
		return newRecursiveUnion(x, ctx)
	case *plan.WorkingTable:
		return &workingTableOp{node: x, ctx: ctx}, nil
	case *plan.Insert:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &insertOp{child: child, node: x, ctx: ctx}, nil
	case *plan.Update:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &updateOp{child: child, node: x, ctx: ctx}, nil
	case *plan.Delete:
		child, err := Build(x.Input, ctx)
		if err != nil {
			return nil, err
		}
		return &deleteOp{child: child, node: x, ctx: ctx}, nil
	case *plan.Nothing:
		return &nothingOp{}, nil
	}
	return nil, fmt.Errorf("exec: cannot execute plan node %T", n)
}

// Drain runs an operator to completion, discarding its rows.
func Drain(op Operator) error {
	if err := op.Open(); err != nil {
		op.Close()
		return err
	}
	for {
		_, err := op.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			op.Close()
			return err
		}
	}
	return op.Close()
}

// Collect runs an operator and returns all of its rows.
func Collect(op Operator) ([]Row, error) {
	if err := op.Open(); err != nil {
		op.Close()
		return nil, err
	}
	var out []Row
	for {
		row, err := op.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			op.Close()
			return nil, err
		}
		out = append(out, row)
	}
	return out, op.Close()
}

// ---- small operators ----

type nothingOp struct{}

func (*nothingOp) Open() error        { return nil }
func (*nothingOp) Next() (Row, error) { return nil, io.EOF }
func (*nothingOp) Close() error       { return nil }

type filterOp struct {
	child Operator
	expr  plan.Expr
	ctx   *Context
}

func (o *filterOp) Open() error  { return o.child.Open() }
func (o *filterOp) Close() error { return o.child.Close() }

func (o *filterOp) Next() (Row, error) {
	for {
		row, err := o.child.Next()
		if err != nil {
			return nil, err
		}
		v, err := plan.Eval(o.expr, o.ctx.Eval(row))
		if err != nil {
			return nil, err
		}
		if !v.IsNull() && v.AsBool() {
			return row, nil
		}
	}
}

type projectOp struct {
	child Operator
	exprs []plan.Expr
	ctx   *Context
}

func (o *projectOp) Open() error  { return o.child.Open() }
func (o *projectOp) Close() error { return o.child.Close() }

func (o *projectOp) Next() (Row, error) {
	row, err := o.child.Next()
	if err != nil {
		return nil, err
	}
	ec := o.ctx.Eval(row)
	out := make(Row, len(o.exprs))
	for i, e := range o.exprs {
		v, err := plan.Eval(e, ec)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

type valuesOp struct {
	node *plan.Values
	ctx  *Context
	pos  int
	rows []Row
}

func (o *valuesOp) Open() error {
	o.pos = 0
	o.rows = o.rows[:0]
	for _, exprs := range o.node.Rows {
		row := make(Row, len(exprs))
		ec := o.ctx.Eval(nil)
		for i, e := range exprs {
			v, err := plan.Eval(e, ec)
			if err != nil {
				return err
			}
			row[i] = v
		}
		o.rows = append(o.rows, row)
	}
	return nil
}

func (o *valuesOp) Close() error { return nil }

func (o *valuesOp) Next() (Row, error) {
	if o.pos >= len(o.rows) {
		return nil, io.EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return row, nil
}

type limitOp struct {
	child    Operator
	count    int64
	offset   int64
	skipped  int64
	emitted  int64
	hasCount bool
}

func (o *limitOp) Open() error {
	o.skipped, o.emitted = 0, 0
	o.hasCount = o.count > 0
	return o.child.Open()
}

func (o *limitOp) Close() error { return o.child.Close() }

func (o *limitOp) Next() (Row, error) {
	for o.skipped < o.offset {
		if _, err := o.child.Next(); err != nil {
			return nil, err
		}
		o.skipped++
	}
	if o.hasCount && o.emitted >= o.count {
		return nil, io.EOF
	}
	row, err := o.child.Next()
	if err != nil {
		return nil, err
	}
	o.emitted++
	return row, nil
}

// rowKey encodes a row so that equal rows produce equal keys.
func rowKey(row Row) string {
	var sb []byte
	for _, v := range row {
		sb = appendKeyBytes(sb, v)
	}
	return string(sb)
}

func appendKeyBytes(dst []byte, v types.Value) []byte {
	switch v.T {
	case types.TypeNull:
		return append(dst, 0)
	case types.TypeBool:
		if v.I != 0 {
			return append(dst, 1, 1)
		}
		return append(dst, 1, 0)
	case types.TypeInt, types.TypeTimestamp, types.TypeDate:
		dst = append(dst, 2)
		for i := 7; i >= 0; i-- {
			dst = append(dst, byte(uint64(v.I)>>(8*uint(i))))
		}
		return dst
	case types.TypeFloat:
		dst = append(dst, 3)
		bits := v.F
		if bits == 0 {
			bits = 0
		}
		u := floatBits(bits)
		for i := 7; i >= 0; i-- {
			dst = append(dst, byte(u>>(8*uint(i))))
		}
		return dst
	case types.TypeString:
		dst = append(dst, 4)
		dst = append(dst, v.S...)
		return append(dst, 0)
	case types.TypeBytes:
		dst = append(dst, 5)
		dst = append(dst, v.B...)
		return append(dst, 0)
	}
	return append(dst, 0)
}

func floatBits(f float64) uint64 { return math.Float64bits(f) }

// sameRowValues reports whether two rows hold equal values of equal types.
func sameRowValues(a, b Row) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].T != b[i].T || types.Compare(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

// errCancelled stops a producer goroutine when its consumer went away.
var errCancelled = errors.New("exec: scan cancelled")
