package exec

import (
	"io"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
)

// Affected is implemented by the operators that modify rows, so that the
// engine can report how many rows a statement changed.
type Affected interface {
	Affected() int64
}

// insertOp writes the rows its child produces into a table.
type insertOp struct {
	child    Operator
	node     *plan.Insert
	ctx      *Context
	affected int64
}

func (o *insertOp) Open() error {
	o.affected = 0
	return o.child.Open()
}
func (o *insertOp) Close() error    { return o.child.Close() }
func (o *insertOp) Affected() int64 { return o.affected }

func (o *insertOp) Next() (Row, error) {
	row, err := o.child.Next()
	if err != nil {
		return nil, err
	}
	_, full, err := o.ctx.Store.Insert(o.ctx.Txn, o.node.Table, o.node.Cols, row)
	if err != nil {
		return nil, err
	}
	o.affected++
	if len(o.node.Returning) == 0 {
		return Row{}, nil
	}
	return evalReturning(o.node.Returning, full, o.ctx)
}

func evalReturning(exprs []plan.Expr, row Row, ctx *Context) (Row, error) {
	out := make(Row, len(exprs))
	ec := ctx.Eval(row)
	for i, e := range exprs {
		v, err := plan.Eval(e, ec)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// updateOp rewrites rows. The input is drained completely before the first
// write, so a statement never sees the rows it has just produced.
type updateOp struct {
	child    Operator
	node     *plan.Update
	ctx      *Context
	pos      int
	rows     []Row
	affected int64
}

func (o *updateOp) Affected() int64 { return o.affected }

func (o *updateOp) Open() error {
	o.affected = 0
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
	if err := o.child.Close(); err != nil {
		return err
	}
	o.pos = 0
	return nil
}

func (o *updateOp) Close() error { return nil }

func (o *updateOp) Next() (Row, error) {
	for o.pos < len(o.rows) {
		input := o.rows[o.pos]
		o.pos++
		width := len(o.node.Table.Cols)
		old := make(Row, width)
		copy(old, input[:width])
		newRow := make(Row, width)
		copy(newRow, old)
		ec := o.ctx.Eval(input)
		for _, a := range o.node.Assignments {
			v, err := plan.Eval(a.Expr, ec)
			if err != nil {
				return nil, err
			}
			newRow[a.Col] = v
		}
		rid := storage.UnpackRID(uint64(input[o.node.RIDCol].I))
		if err := o.ctx.Store.Update(o.ctx.Txn, o.node.Table, rid, old, newRow); err != nil {
			return nil, err
		}
		o.affected++
		if len(o.node.Returning) == 0 {
			continue
		}
		// RETURNING sees the new values plus any columns joined in from FROM.
		after := make(Row, len(input))
		copy(after, input)
		copy(after[:width], newRow)
		return evalReturning(o.node.Returning, after, o.ctx)
	}
	return nil, io.EOF
}

// deleteOp removes rows.
type deleteOp struct {
	child    Operator
	node     *plan.Delete
	ctx      *Context
	pos      int
	rows     []Row
	affected int64
}

func (o *deleteOp) Affected() int64 { return o.affected }

func (o *deleteOp) Open() error {
	o.affected = 0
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
	if err := o.child.Close(); err != nil {
		return err
	}
	o.pos = 0
	return nil
}

func (o *deleteOp) Close() error { return nil }

func (o *deleteOp) Next() (Row, error) {
	for o.pos < len(o.rows) {
		input := o.rows[o.pos]
		o.pos++
		width := len(o.node.Table.Cols)
		old := make(Row, width)
		copy(old, input[:width])
		rid := storage.UnpackRID(uint64(input[o.node.RIDCol].I))
		if err := o.ctx.Store.Delete(o.ctx.Txn, o.node.Table, rid, old); err != nil {
			return nil, err
		}
		o.affected++
		if len(o.node.Returning) == 0 {
			continue
		}
		return evalReturning(o.node.Returning, input, o.ctx)
	}
	return nil, io.EOF
}
