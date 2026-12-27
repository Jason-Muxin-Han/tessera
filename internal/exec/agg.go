package exec

import (
	"io"
	"math"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// accumulator holds the running state of one aggregate function.
type accumulator struct {
	name     string
	typ      types.Type
	distinct bool
	seen     map[string]bool

	count    int64
	sumInt   int64
	sumFloat float64
	sawFloat bool
	overflow bool
	any      bool
	best     types.Value
	hasBest  bool
	parts    []string
	boolVal  bool
	hasBool  bool
}

func newAccumulator(spec plan.AggSpec) *accumulator {
	a := &accumulator{name: spec.Name, typ: spec.Typ, distinct: spec.Distinct}
	if spec.Distinct {
		a.seen = map[string]bool{}
	}
	switch spec.Name {
	case "bool_and":
		a.boolVal = true
	case "bool_or":
		a.boolVal = false
	}
	return a
}

func (a *accumulator) add(v types.Value) error {
	if a.distinct {
		key := rowKey(Row{v})
		if a.seen[key] {
			return nil
		}
		a.seen[key] = true
	}
	if !v.IsNull() {
		a.any = true
	}
	switch a.name {
	case "count":
		if !v.IsNull() {
			a.count++
		}
	case "sum":
		if v.IsNull() {
			return nil
		}
		if v.T == types.TypeFloat || a.sawFloat {
			a.sawFloat = true
			a.sumFloat += v.AsFloat()
		} else {
			if (v.I > 0 && a.sumInt > math.MaxInt64-v.I) || (v.I < 0 && a.sumInt < math.MinInt64-v.I) {
				a.overflow = true
			}
			a.sumInt += v.I
		}
	case "avg":
		if v.IsNull() {
			return nil
		}
		a.count++
		a.sumFloat += v.AsFloat()
	case "min", "max":
		if v.IsNull() {
			return nil
		}
		if !a.hasBest {
			a.best, a.hasBest = v, true
			return nil
		}
		c := types.Compare(v, a.best)
		if (a.name == "min" && c < 0) || (a.name == "max" && c > 0) {
			a.best = v
		}
	case "string_agg":
		if v.IsNull() {
			return nil
		}
		a.parts = append(a.parts, v.Display())
	case "bool_and", "bool_or":
		if v.IsNull() {
			return nil
		}
		if !a.hasBool {
			a.boolVal = v.AsBool()
			a.hasBool = true
		} else if a.name == "bool_and" {
			a.boolVal = a.boolVal && v.AsBool()
		} else {
			a.boolVal = a.boolVal || v.AsBool()
		}
	}
	return nil
}

func (a *accumulator) result() types.Value {
	switch a.name {
	case "count":
		return types.Int(a.count)
	case "sum":
		if !a.any {
			return types.Null()
		}
		if a.overflow {
			return types.Float(a.sumFloat + float64(a.sumInt))
		}
		if a.sawFloat {
			return types.Float(a.sumFloat)
		}
		return types.Int(a.sumInt)
	case "avg":
		if a.count == 0 {
			return types.Null()
		}
		return types.Float(a.sumFloat / float64(a.count))
	case "min", "max":
		if !a.hasBest {
			return types.Null()
		}
		return a.best
	case "string_agg":
		if len(a.parts) == 0 {
			return types.Null()
		}
		return types.Str(strings.Join(a.parts, ","))
	case "bool_and", "bool_or":
		if !a.hasBool {
			return types.Null()
		}
		return types.Bool(a.boolVal)
	}
	return types.Null()
}

// any records whether the accumulator ever saw a non-null value.
type aggGroup struct {
	key  Row
	accs []*accumulator
}

func newAggGroup(key Row, specs []plan.AggSpec) *aggGroup {
	g := &aggGroup{key: key, accs: make([]*accumulator, len(specs))}
	for i, s := range specs {
		g.accs[i] = newAccumulator(s)
	}
	return g
}

// feed adds one input row to the group.
func (g *aggGroup) feed(row Row, node *plan.Aggregate, ctx *Context) error {
	ec := ctx.Eval(row)
	for i, spec := range node.Aggs {
		if spec.Filter != nil {
			v, err := plan.Eval(spec.Filter, ec)
			if err != nil {
				return err
			}
			if v.IsNull() || !v.AsBool() {
				continue
			}
		}
		var arg types.Value
		if spec.Arg == nil {
			arg = types.Int(1) // COUNT(*)
		} else {
			v, err := plan.Eval(spec.Arg, ec)
			if err != nil {
				return err
			}
			arg = v
		}
		if err := g.accs[i].add(arg); err != nil {
			return err
		}
	}
	return nil
}

func (g *aggGroup) result() Row {
	out := make(Row, 0, len(g.key)+len(g.accs))
	out = append(out, g.key...)
	for _, a := range g.accs {
		out = append(out, a.result())
	}
	return out
}

func newAggregate(child Operator, node *plan.Aggregate, ctx *Context) (Operator, error) {
	if node.Sorted && len(node.GroupBy) > 0 {
		return &sortedAggOp{child: child, node: node, ctx: ctx}, nil
	}
	return &hashAggOp{child: child, node: node, ctx: ctx}, nil
}

func groupKeyOf(row Row, node *plan.Aggregate, ctx *Context) (Row, error) {
	if len(node.GroupBy) == 0 {
		return nil, nil
	}
	key := make(Row, len(node.GroupBy))
	ec := ctx.Eval(row)
	for i, e := range node.GroupBy {
		v, err := plan.Eval(e, ec)
		if err != nil {
			return nil, err
		}
		key[i] = v
	}
	return key, nil
}

// ---- hash aggregation ----

type hashAggOp struct {
	child  Operator
	node   *plan.Aggregate
	ctx    *Context
	groups map[string]*aggGroup
	order  []*aggGroup
	pos    int
}

func (o *hashAggOp) Open() error {
	if err := o.child.Open(); err != nil {
		return err
	}
	o.groups = map[string]*aggGroup{}
	o.order = o.order[:0]
	o.pos = 0
	for {
		row, err := o.child.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			o.child.Close()
			return err
		}
		key, err := groupKeyOf(row, o.node, o.ctx)
		if err != nil {
			o.child.Close()
			return err
		}
		k := rowKey(key)
		g := o.groups[k]
		if g == nil {
			g = newAggGroup(key, o.node.Aggs)
			o.groups[k] = g
			o.order = append(o.order, g)
		}
		if err := g.feed(row, o.node, o.ctx); err != nil {
			o.child.Close()
			return err
		}
	}
	return o.child.Close()
}

func (o *hashAggOp) Close() error { return nil }

func (o *hashAggOp) Next() (Row, error) {
	if len(o.node.GroupBy) == 0 && len(o.order) == 0 {
		// An aggregate without GROUP BY always produces exactly one row.
		g := newAggGroup(nil, o.node.Aggs)
		o.order = append(o.order, g)
	}
	if o.pos >= len(o.order) {
		return nil, io.EOF
	}
	g := o.order[o.pos]
	o.pos++
	return g.result(), nil
}

// ---- sorted aggregation ----

type sortedAggOp struct {
	child   Operator
	node    *plan.Aggregate
	ctx     *Context
	cur     *aggGroup
	curKey  string
	pending Row
	done    bool
}

func (o *sortedAggOp) Open() error {
	o.cur = nil
	o.pending = nil
	o.done = false
	return o.child.Open()
}

func (o *sortedAggOp) Close() error { return o.child.Close() }

func (o *sortedAggOp) Next() (Row, error) {
	for {
		if o.pending != nil {
			row := o.pending
			o.pending = nil
			key, err := groupKeyOf(row, o.node, o.ctx)
			if err != nil {
				return nil, err
			}
			k := rowKey(key)
			if o.cur != nil && k != o.curKey {
				result := o.cur.result()
				o.cur = newAggGroup(key, o.node.Aggs)
				o.curKey = k
				if err := o.cur.feed(row, o.node, o.ctx); err != nil {
					return nil, err
				}
				return result, nil
			}
			if o.cur == nil {
				o.cur = newAggGroup(key, o.node.Aggs)
				o.curKey = k
			}
			if err := o.cur.feed(row, o.node, o.ctx); err != nil {
				return nil, err
			}
			continue
		}
		if o.done {
			if o.cur != nil {
				result := o.cur.result()
				o.cur = nil
				return result, nil
			}
			return nil, io.EOF
		}
		row, err := o.child.Next()
		if err == io.EOF {
			o.done = true
			continue
		}
		if err != nil {
			return nil, err
		}
		o.pending = row
	}
}
