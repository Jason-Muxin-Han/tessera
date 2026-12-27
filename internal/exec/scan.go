package exec

import (
	"io"
	"sync"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// rowChan turns the engine's push based scans into the pull based interface
// the executor uses. The producer runs in its own goroutine and blocks when
// the consumer falls behind, which bounds memory without holding page latches
// across operator boundaries.
type rowChan struct {
	ch   chan rowResult
	done chan struct{}
	once sync.Once
}

type rowResult struct {
	rid storage.RID
	row Row
	err error
}

func newRowChan(buffer int) *rowChan {
	return &rowChan{ch: make(chan rowResult, buffer), done: make(chan struct{})}
}

// send hands a row to the consumer. It reports false when the consumer has
// gone away.
func (r *rowChan) send(rid storage.RID, row Row) bool {
	select {
	case r.ch <- rowResult{rid: rid, row: row}:
		return true
	case <-r.done:
		return false
	}
}

func (r *rowChan) sendErr(err error) {
	select {
	case r.ch <- rowResult{err: err}:
	case <-r.done:
	}
}

func (r *rowChan) next() (storage.RID, Row, error) {
	res, ok := <-r.ch
	if !ok {
		return storage.RID{}, nil, io.EOF
	}
	if res.err != nil {
		return storage.RID{}, nil, res.err
	}
	return res.rid, res.row, nil
}

func (r *rowChan) close() {
	r.once.Do(func() { close(r.done) })
}

// scanOp reads a base table, sequentially or through an index.
type scanOp struct {
	node *plan.Scan
	ctx  *Context
	iter *rowChan
	// outer is captured when the scan opens so that the producer goroutine
	// never races with a caller that changes the context's outer row.
	outer Row
}

func newScan(node *plan.Scan, ctx *Context) (Operator, error) {
	if node.Filter != nil && planHasSubquery(node.Filter) {
		return nil, errScanSubquery
	}
	if node.Index != nil && node.Index.Residual != nil && planHasSubquery(node.Index.Residual) {
		return nil, errScanSubquery
	}
	return &scanOp{node: node, ctx: ctx}, nil
}

var errScanSubquery = &scanError{"a scan predicate must not contain a subquery"}

type scanError struct{ msg string }

func (e *scanError) Error() string { return e.msg }

func planHasSubquery(e plan.Expr) bool {
	found := false
	var walk func(plan.Expr)
	walk = func(e plan.Expr) {
		if found || e == nil {
			return
		}
		switch x := e.(type) {
		case *plan.ScalarSub, *plan.ExistsSub, *plan.InSub:
			found = true
		case *plan.Binary:
			walk(x.Left)
			walk(x.Right)
		case *plan.Unary:
			walk(x.Expr)
		case *plan.Func:
			for _, a := range x.Args {
				walk(a)
			}
		case *plan.Case:
			walk(x.Operand)
			for _, w := range x.Whens {
				walk(w.Cond)
				walk(w.Result)
			}
			walk(x.Else)
		case *plan.Cast:
			walk(x.Expr)
		case *plan.IsNull:
			walk(x.Expr)
		case *plan.InList:
			walk(x.Expr)
			for _, i := range x.List {
				walk(i)
			}
		case *plan.Between:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *plan.Like:
			walk(x.Expr)
			walk(x.Pattern)
			walk(x.Escape)
		}
	}
	walk(e)
	return found
}

func (o *scanOp) Open() error {
	o.outer = o.ctx.Outer
	o.iter = newRowChan(256)
	go func() {
		defer close(o.iter.ch)
		if err := o.produce(); err != nil && err != errCancelled {
			o.iter.sendErr(err)
		}
	}()
	return nil
}

func (o *scanOp) Close() error {
	if o.iter != nil {
		o.iter.close()
	}
	return nil
}

func (o *scanOp) Next() (Row, error) {
	_, row, err := o.iter.next()
	return row, err
}

// evalCtx builds an evaluation context for the producer goroutine.
func (o *scanOp) evalCtx(row Row) *plan.EvalCtx {
	return &plan.EvalCtx{Row: row, Outer: o.outer, Subs: o.ctx.subs}
}

func (o *scanOp) produce() error {
	node := o.node
	emit := func(rid storage.RID, row Row) error {
		if node.Filter != nil {
			v, err := plan.Eval(node.Filter, o.evalCtx(row))
			if err != nil {
				return err
			}
			if v.IsNull() || !v.AsBool() {
				return nil
			}
		}
		if node.WithRID {
			out := make(Row, len(row)+1)
			copy(out, row)
			out[len(row)] = types.Int(int64(rid.Pack()))
			row = out
		}
		if !o.iter.send(rid, row) {
			return errCancelled
		}
		return nil
	}

	if node.Index == nil {
		return o.ctx.Store.ScanVisible(node.Table, o.ctx.Snapshot, emit)
	}

	idx := node.Index
	ec := o.evalCtx(nil)
	eq := make([]types.Value, len(idx.EqValues))
	for i, e := range idx.EqValues {
		v, err := plan.Eval(e, ec)
		if err != nil {
			return err
		}
		if v.IsNull() {
			return nil // equality with NULL matches nothing
		}
		eq[i] = v
	}
	var lower, upper types.Value
	if idx.HasLower {
		v, err := plan.Eval(idx.Lower, ec)
		if err != nil {
			return err
		}
		if v.IsNull() {
			return nil
		}
		lower = v
	}
	if idx.HasUpper {
		v, err := plan.Eval(idx.Upper, ec)
		if err != nil {
			return err
		}
		if v.IsNull() {
			return nil
		}
		upper = v
	}
	residual := idx.Residual
	return o.ctx.Store.IndexScan(node.Table, idx.Index, eq,
		idx.HasLower, lower, idx.LowerIncl, idx.HasUpper, upper, idx.UpperIncl,
		o.ctx.Snapshot, func(rid storage.RID, row Row) error {
			if residual != nil {
				v, err := plan.Eval(residual, o.evalCtx(row))
				if err != nil {
					return err
				}
				if v.IsNull() || !v.AsBool() {
					return nil
				}
			}
			return emit(rid, row)
		})
}
