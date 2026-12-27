package plan

import (
	"fmt"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/sql"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Catalog is the part of the schema the binder needs.
type Catalog interface {
	Get(name string) (*catalog.Table, bool)
}

// TableLookup turns a catalog table into planner metadata. The engine supplies
// it so that the planner can see index handles and statistics.
type TableLookup func(t *catalog.Table) *TableInfo

// ridColumn is the name of the hidden row identifier column a scan can expose.
const ridColumn = "__rid"

// Binder resolves names and types, turning a syntax tree into a plan.
type Binder struct {
	cat    Catalog
	lookup TableLookup
	ctes   map[string]*boundCTE
}

type boundCTE struct {
	node      Node
	cols      []ColMeta
	recursive bool
	self      *WorkingTable
}

// WorkingTable is the placeholder a recursive CTE's second term reads.
type WorkingTable struct {
	schema *Schema
	Estimates
}

func (n *WorkingTable) Schema() *Schema  { return n.schema }
func (n *WorkingTable) Children() []Node { return nil }
func (n *WorkingTable) Est() *Estimates  { return &n.Estimates }

// RecursiveUnion evaluates a recursive common table expression by iterating
// the recursive term until it stops producing new rows.
type RecursiveUnion struct {
	Base, Rec Node
	All       bool
	schema    *Schema
	Estimates
}

func (n *RecursiveUnion) Schema() *Schema  { return n.schema }
func (n *RecursiveUnion) Children() []Node { return []Node{n.Base, n.Rec} }
func (n *RecursiveUnion) Est() *Estimates  { return &n.Estimates }

// NewBinder creates a binder over a catalog.
func NewBinder(cat Catalog, lookup TableLookup) *Binder {
	return &Binder{cat: cat, lookup: lookup, ctes: map[string]*boundCTE{}}
}

// scope is a name resolution context: the columns visible at some point of a
// query, plus a link to the enclosing query for correlated references.
type scope struct {
	parent *scope
	cols   []ColMeta
}

// resolve finds a column, returning its ordinal in the row of the scope that
// owns it. The second result is that scope, which lets the caller tell a local
// reference from a correlated one.
func (s *scope) resolve(table, name string) (int, *scope, bool) {
	found := -1
	ambiguous := false
	for i, c := range s.cols {
		if !strings.EqualFold(c.Name, name) {
			continue
		}
		if table != "" && !strings.EqualFold(c.Table, table) {
			continue
		}
		if found >= 0 {
			ambiguous = true
		}
		found = i
	}
	if found >= 0 {
		return found, s, !ambiguous
	}
	if s.parent != nil {
		return s.parent.resolve(table, name)
	}
	return -1, nil, false
}

func (s *scope) len() int { return len(s.cols) }

// bindCtx carries the state that changes while binding one expression list:
// which aggregates and window functions have been seen so far.
type bindCtx struct {
	sc         *scope
	groupBy    []Expr
	groupKeys  map[string]int
	aggs       []AggSpec
	aggBase    int
	windows    []WindowSpec
	winBase    int
	aggregated bool
	allowAgg   bool
	inAgg      bool
	allowWin   bool
	colErr     error
}

func (c *bindCtx) addAgg(spec AggSpec) Expr {
	for i, a := range c.aggs {
		if a.Name == spec.Name && a.Distinct == spec.Distinct && ExprString(a.Arg) == ExprString(spec.Arg) &&
			ExprString(a.Filter) == ExprString(spec.Filter) {
			return &Column{Ord: c.aggBase + i, Typ: a.Typ, Name: a.Name}
		}
	}
	c.aggs = append(c.aggs, spec)
	return &Column{Ord: c.aggBase + len(c.aggs) - 1, Typ: spec.Typ, Name: spec.Name}
}

// Bind resolves a statement into a plan.
func (b *Binder) Bind(stmt sql.Statement) (Node, error) {
	switch s := stmt.(type) {
	case *sql.SelectStmt:
		return b.bindSelect(s, nil)
	case *sql.SetOpStmt:
		return b.bindSetOp(s, nil)
	case *sql.InsertStmt:
		return b.bindInsert(s)
	case *sql.UpdateStmt:
		return b.bindUpdate(s)
	case *sql.DeleteStmt:
		return b.bindDelete(s)
	}
	return nil, fmt.Errorf("cannot plan statement of type %T", stmt)
}

// ---- common table expressions ----

func (b *Binder) bindWith(with []*sql.CTE, parent *scope) error {
	if len(with) == 0 {
		return nil
	}
	outer := b.ctes
	b.ctes = map[string]*boundCTE{}
	for k, v := range outer {
		b.ctes[k] = v
	}
	for _, cte := range with {
		name := strings.ToLower(cte.Name)
		if _, exists := b.ctes[name]; exists {
			return fmt.Errorf("duplicate common table expression %s", cte.Name)
		}
		if cte.Recursive {
			if err := b.bindRecursiveCTE(cte, parent); err != nil {
				return err
			}
			continue
		}
		node, err := b.bindQuery(cte.Query, parent)
		if err != nil {
			return err
		}
		cols := append([]ColMeta(nil), node.Schema().Cols...)
		if len(cte.Columns) > 0 {
			if len(cte.Columns) != len(cols) {
				return fmt.Errorf("common table expression %s has %d columns, not %d", cte.Name, len(cols), len(cte.Columns))
			}
			for i, n := range cte.Columns {
				cols[i].Name = n
			}
		}
		for i := range cols {
			cols[i].Table = cte.Name
		}
		b.ctes[name] = &boundCTE{node: node, cols: cols}
	}
	return nil
}

func (b *Binder) bindRecursiveCTE(cte *sql.CTE, parent *scope) error {
	name := strings.ToLower(cte.Name)
	set, ok := cte.Query.(*sql.SetOpStmt)
	if !ok || (set.Op != sql.SetUnion && set.Op != sql.SetUnionAll) {
		return fmt.Errorf("a recursive common table expression must be a UNION of a base and a recursive term")
	}
	if len(set.With) > 0 || len(set.OrderBy) > 0 || set.Limit != nil || set.Offset != nil {
		return fmt.Errorf("a recursive common table expression cannot have WITH, ORDER BY or LIMIT")
	}
	base, err := b.bindQuery(set.Left, parent)
	if err != nil {
		return err
	}
	baseCols := append([]ColMeta(nil), base.Schema().Cols...)
	if len(cte.Columns) > 0 {
		if len(cte.Columns) != len(baseCols) {
			return fmt.Errorf("common table expression %s has %d columns, not %d", cte.Name, len(baseCols), len(cte.Columns))
		}
		for i, n := range cte.Columns {
			baseCols[i].Name = n
		}
	}
	for i := range baseCols {
		baseCols[i].Table = cte.Name
	}
	working := &WorkingTable{schema: &Schema{Cols: baseCols}}
	b.ctes[name] = &boundCTE{node: working, cols: baseCols, recursive: true, self: working}

	rec, err := b.bindQuery(set.Right, parent)
	if err != nil {
		return err
	}
	if rec.Schema().Len() != len(baseCols) {
		return fmt.Errorf("the recursive term of %s returns %d columns, but the base term returns %d", cte.Name, rec.Schema().Len(), len(baseCols))
	}
	rec = b.coerceTo(rec, baseCols)
	delete(b.ctes, name)
	union := &RecursiveUnion{Base: base, Rec: rec, All: set.Op == sql.SetUnionAll, schema: &Schema{Cols: baseCols}}
	b.ctes[name] = &boundCTE{node: union, cols: baseCols, recursive: true}
	return nil
}

// coerceTo casts a node's columns to the given types and names.
func (b *Binder) coerceTo(n Node, cols []ColMeta) Node {
	in := n.Schema()
	if in.Len() != len(cols) {
		return n
	}
	exprs := make([]Expr, len(cols))
	for i := range cols {
		exprs[i] = castTo(&Column{Ord: i, Typ: in.Cols[i].Type, Name: in.Cols[i].Name}, cols[i].Type)
	}
	return &Project{Input: n, Exprs: exprs, Visible: len(cols), schema: &Schema{Cols: cols}}
}

func (b *Binder) bindQuery(q sql.Statement, parent *scope) (Node, error) {
	switch s := q.(type) {
	case *sql.SelectStmt:
		return b.bindSelect(s, parent)
	case *sql.SetOpStmt:
		return b.bindSetOp(s, parent)
	}
	return nil, fmt.Errorf("unsupported query type %T", q)
}

func (b *Binder) bindSetOp(s *sql.SetOpStmt, parent *scope) (Node, error) {
	saved := b.ctes
	defer func() { b.ctes = saved }()
	if err := b.bindWith(s.With, parent); err != nil {
		return nil, err
	}
	left, err := b.bindQuery(s.Left, parent)
	if err != nil {
		return nil, err
	}
	right, err := b.bindQuery(s.Right, parent)
	if err != nil {
		return nil, err
	}
	ls, rs := left.Schema(), right.Schema()
	if ls.Len() != rs.Len() {
		return nil, fmt.Errorf("set operation branches have %d and %d columns", ls.Len(), rs.Len())
	}
	cols := make([]ColMeta, ls.Len())
	for i := range cols {
		cols[i] = ls.Cols[i]
		switch {
		case ls.Cols[i].Type == rs.Cols[i].Type:
		case ls.Cols[i].Type == types.TypeNull:
			cols[i].Type = rs.Cols[i].Type
		case rs.Cols[i].Type == types.TypeNull:
		case ls.Cols[i].Type.IsNumeric() && rs.Cols[i].Type.IsNumeric():
			cols[i].Type = types.TypeFloat
		default:
			return nil, fmt.Errorf("set operation column %d has incompatible types %s and %s", i+1, ls.Cols[i].Type, rs.Cols[i].Type)
		}
	}
	left = b.coerceTo(left, cols)
	right = b.coerceTo(right, cols)
	node := Node(&SetOp{Op: setOpKind(s.Op), Left: left, Right: right, schema: &Schema{Cols: cols}})

	if len(s.OrderBy) > 0 {
		keys := make([]SortKey, 0, len(s.OrderBy))
		for _, item := range s.OrderBy {
			ord := -1
			if ref, ok := item.Expr.(*sql.ColumnRef); ok && ref.Table == "" {
				ord = outputIndex(cols, ref.Column)
			} else if lit, ok := item.Expr.(*sql.Literal); ok && lit.Value.T == types.TypeInt {
				ord = int(lit.Value.I) - 1
			}
			if ord < 0 || ord >= len(cols) {
				return nil, fmt.Errorf("ORDER BY of a set operation must name one of its output columns")
			}
			key := SortKey{Ord: ord, Desc: item.Desc, NullsFirst: item.Desc}
			if item.NullsFirst != nil {
				key.NullsFirst = *item.NullsFirst
			}
			keys = append(keys, key)
		}
		node = &Sort{Input: node, Keys: keys, schema: node.Schema()}
	}
	node, err = b.applyLimit(node, s.Limit, s.Offset)
	if err != nil {
		return nil, err
	}
	return node, nil
}

func setOpKind(op sql.SetOp) SetOpKind {
	switch op {
	case sql.SetUnionAll:
		return SetUnionAll
	case sql.SetIntersect:
		return SetIntersect
	case sql.SetExcept:
		return SetExcept
	}
	return SetUnion
}

// outputIndex finds a column by name among the output columns.
func outputIndex(cols []ColMeta, name string) int {
	found := -1
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}

func (b *Binder) bindSelect(sel *sql.SelectStmt, parent *scope) (Node, error) {
	saved := b.ctes
	defer func() { b.ctes = saved }()
	if err := b.bindWith(sel.With, parent); err != nil {
		return nil, err
	}
	base, sc, err := b.bindFrom(sel.From, parent)
	if err != nil {
		return nil, err
	}
	if sel.Where != nil {
		e, err := b.bindExpr(sel.Where, &bindCtx{sc: sc})
		if err != nil {
			return nil, err
		}
		if err := requireBool(e, "WHERE"); err != nil {
			return nil, err
		}
		base = &Filter{Input: base, Expr: e, schema: base.Schema()}
	}

	hasAgg := len(sel.GroupBy) > 0 || sel.Having != nil
	hasWin := false
	for _, item := range sel.Items {
		if item.Star {
			continue
		}
		if containsAggregate(item.Expr) {
			hasAgg = true
		}
		if containsWindow(item.Expr) {
			hasWin = true
		}
	}
	if hasAgg && hasWin {
		return nil, fmt.Errorf("window functions cannot be combined with aggregation in the same select block")
	}
	if sel.Having != nil && !hasAgg {
		return nil, fmt.Errorf("HAVING requires GROUP BY or an aggregate function")
	}

	var itemExprs []Expr
	var outCols []ColMeta
	var orderCtx *bindCtx

	if hasAgg {
		ctx := &bindCtx{sc: sc, aggregated: true, allowAgg: true, groupKeys: map[string]int{}}
		for _, g := range sel.GroupBy {
			ge, err := b.bindExpr(g, &bindCtx{sc: sc})
			if err != nil {
				return nil, err
			}
			ctx.groupKeys[ExprString(ge)] = len(ctx.groupBy)
			ctx.groupBy = append(ctx.groupBy, ge)
		}
		ctx.aggBase = len(ctx.groupBy)
		for _, item := range sel.Items {
			if item.Star {
				return nil, fmt.Errorf("SELECT * cannot be combined with GROUP BY or aggregation")
			}
			e, err := b.bindAggExpr(item.Expr, ctx)
			if err != nil {
				return nil, err
			}
			itemExprs = append(itemExprs, e)
			outCols = append(outCols, ColMeta{Name: outputName(item, e, len(outCols)), Type: e.Type()})
		}
		var having Expr
		if sel.Having != nil {
			if having, err = b.bindAggExpr(sel.Having, ctx); err != nil {
				return nil, err
			}
			if err := requireBool(having, "HAVING"); err != nil {
				return nil, err
			}
		}
		keys, hidden, hiddenCols, err := b.bindOrder(sel, itemExprs, outCols, ctx)
		if err != nil {
			return nil, err
		}
		aggCols := make([]ColMeta, 0, len(ctx.groupBy)+len(ctx.aggs))
		for i, ge := range ctx.groupBy {
			aggCols = append(aggCols, ColMeta{Name: fmt.Sprintf("group%d", i), Type: ge.Type()})
		}
		for _, a := range ctx.aggs {
			aggCols = append(aggCols, ColMeta{Name: a.Name, Type: a.Typ})
		}
		current := Node(&Aggregate{Input: base, GroupBy: ctx.groupBy, Aggs: ctx.aggs, schema: &Schema{Cols: aggCols}})
		if having != nil {
			current = &Filter{Input: current, Expr: having, schema: current.Schema()}
		}
		return b.assemble(current, itemExprs, outCols, keys, hidden, hiddenCols, sel)
	}

	if hasWin {
		ctx := &bindCtx{sc: sc, allowWin: true, winBase: sc.len()}
		for _, item := range sel.Items {
			if item.Star {
				return nil, fmt.Errorf("SELECT * cannot be combined with window functions")
			}
			e, err := b.bindExpr(item.Expr, ctx)
			if err != nil {
				return nil, err
			}
			itemExprs = append(itemExprs, e)
			outCols = append(outCols, ColMeta{Name: outputName(item, e, len(outCols)), Type: e.Type()})
		}
		winCols := append([]ColMeta(nil), sc.cols...)
		for _, w := range ctx.windows {
			winCols = append(winCols, ColMeta{Name: w.Func, Type: w.Typ})
		}
		orderCtx = &bindCtx{sc: &scope{parent: parent, cols: winCols}}
		keys, hidden, hiddenCols, err := b.bindOrder(sel, itemExprs, outCols, orderCtx)
		if err != nil {
			return nil, err
		}
		current := Node(&Window{Input: base, Specs: ctx.windows, schema: &Schema{Cols: winCols}})
		return b.assemble(current, itemExprs, outCols, keys, hidden, hiddenCols, sel)
	}

	for _, item := range sel.Items {
		if item.Star {
			ref, _ := item.Expr.(*sql.ColumnRef)
			for i, c := range sc.cols {
				if ref != nil && ref.Table != "" && !strings.EqualFold(c.Table, ref.Table) {
					continue
				}
				if c.Name == ridColumn {
					continue
				}
				itemExprs = append(itemExprs, &Column{Ord: i, Typ: c.Type, Name: c.Name})
				outCols = append(outCols, ColMeta{Name: c.Name, Type: c.Type, Table: c.Table})
			}
			continue
		}
		e, err := b.bindExpr(item.Expr, &bindCtx{sc: sc})
		if err != nil {
			return nil, err
		}
		itemExprs = append(itemExprs, e)
		outCols = append(outCols, ColMeta{Name: outputName(item, e, len(outCols)), Type: e.Type()})
	}
	orderCtx = &bindCtx{sc: sc}
	keys, hidden, hiddenCols, err := b.bindOrder(sel, itemExprs, outCols, orderCtx)
	if err != nil {
		return nil, err
	}
	return b.assemble(base, itemExprs, outCols, keys, hidden, hiddenCols, sel)
}

// bindOrder resolves ORDER BY terms. A term is matched against the output
// columns first, then against the select list, and otherwise becomes a hidden
// extra output column.
func (b *Binder) bindOrder(sel *sql.SelectStmt, itemExprs []Expr, outCols []ColMeta, ctx *bindCtx) ([]SortKey, []Expr, []ColMeta, error) {
	if len(sel.OrderBy) == 0 {
		return nil, nil, nil, nil
	}
	var keys []SortKey
	var hidden []Expr
	var hiddenCols []ColMeta
	for _, item := range sel.OrderBy {
		ord := -1
		switch x := item.Expr.(type) {
		case *sql.ColumnRef:
			if x.Table == "" {
				ord = outputIndex(outCols, x.Column)
			}
		case *sql.Literal:
			if x.Value.T == types.TypeInt {
				ord = int(x.Value.I) - 1
				if ord < 0 || ord >= len(outCols) {
					return nil, nil, nil, fmt.Errorf("ORDER BY position %d is out of range", ord+1)
				}
			}
		}
		if ord < 0 {
			ctx.colErr = nil
			e, err := b.bindExpr(item.Expr, ctx)
			if err != nil {
				return nil, nil, nil, err
			}
			if ctx.aggregated && ctx.colErr != nil {
				return nil, nil, nil, ctx.colErr
			}
			es := ExprString(e)
			for i, ie := range itemExprs {
				if ExprString(ie) == es {
					ord = i
					break
				}
			}
			if ord < 0 {
				if sel.Distinct {
					return nil, nil, nil, fmt.Errorf("ORDER BY expressions must appear in the select list when DISTINCT is used")
				}
				ord = len(itemExprs) + len(hidden)
				hidden = append(hidden, e)
				hiddenCols = append(hiddenCols, ColMeta{Name: fmt.Sprintf("sort%d", len(hidden)), Type: e.Type()})
			}
		}
		key := SortKey{Ord: ord, Desc: item.Desc, NullsFirst: item.Desc}
		if item.NullsFirst != nil {
			key.NullsFirst = *item.NullsFirst
		}
		keys = append(keys, key)
	}
	return keys, hidden, hiddenCols, nil
}

// assemble builds the projection, DISTINCT, ORDER BY and LIMIT around a node.
func (b *Binder) assemble(input Node, itemExprs []Expr, outCols []ColMeta, keys []SortKey, hidden []Expr, hiddenCols []ColMeta, sel *sql.SelectStmt) (Node, error) {
	exprs := append(append([]Expr(nil), itemExprs...), hidden...)
	cols := append(append([]ColMeta(nil), outCols...), hiddenCols...)
	node := Node(&Project{Input: input, Exprs: exprs, Visible: len(outCols), schema: &Schema{Cols: cols}})
	if sel.Distinct {
		node = &Distinct{Input: node, schema: node.Schema()}
	}
	if len(keys) > 0 {
		node = &Sort{Input: node, Keys: keys, schema: node.Schema()}
	}
	node, err := b.applyLimit(node, sel.Limit, sel.Offset)
	if err != nil {
		return nil, err
	}
	if len(hidden) > 0 {
		trim := make([]Expr, len(outCols))
		for i := range outCols {
			trim[i] = &Column{Ord: i, Typ: outCols[i].Type, Name: outCols[i].Name}
		}
		node = &Project{Input: node, Exprs: trim, Visible: len(outCols), schema: &Schema{Cols: outCols}}
	}
	return node, nil
}

func (b *Binder) applyLimit(node Node, limit, offset sql.Expr) (Node, error) {
	var count, off int64
	if limit != nil {
		v, err := b.constExpr(limit, "LIMIT")
		if err != nil {
			return nil, err
		}
		if v.T != types.TypeInt || v.I < 0 {
			return nil, fmt.Errorf("LIMIT must be a non-negative integer")
		}
		count = v.I
	}
	if offset != nil {
		v, err := b.constExpr(offset, "OFFSET")
		if err != nil {
			return nil, err
		}
		if v.T != types.TypeInt || v.I < 0 {
			return nil, fmt.Errorf("OFFSET must be a non-negative integer")
		}
		off = v.I
	}
	if limit == nil && offset == nil {
		return node, nil
	}
	return &Limit{Input: node, Count: count, Offset: off, schema: node.Schema()}, nil
}

func outputName(item sql.SelectItem, e Expr, idx int) string {
	if item.Alias != "" {
		return item.Alias
	}
	if c, ok := e.(*Column); ok && c.Name != "" {
		return c.Name
	}
	switch x := item.Expr.(type) {
	case *sql.ColumnRef:
		if x.Column != "" {
			return x.Column
		}
	case *sql.FuncCall:
		return strings.ToLower(x.Name)
	}
	return fmt.Sprintf("column%d", idx+1)
}

func (b *Binder) constExpr(e sql.Expr, what string) (types.Value, error) {
	bound, err := b.bindExpr(e, &bindCtx{sc: &scope{}})
	if err != nil {
		return types.Value{}, err
	}
	v, err := Eval(bound, &EvalCtx{})
	if err != nil {
		return types.Value{}, fmt.Errorf("%s must be a constant: %w", what, err)
	}
	return v, nil
}

// ---- FROM ----

func (b *Binder) bindFrom(items []sql.TableExpr, parent *scope) (Node, *scope, error) {
	if len(items) == 0 {
		// A query without FROM produces exactly one empty row.
		v := &Values{Rows: [][]Expr{{}}, schema: &Schema{}}
		return v, &scope{parent: parent}, nil
	}
	var node Node
	var sc *scope
	for i, item := range items {
		n, s, err := b.bindTableExpr(item, parent)
		if err != nil {
			return nil, nil, err
		}
		if i == 0 {
			node, sc = n, s
			continue
		}
		node, sc = b.crossJoin(node, n, sc, s)
	}
	return node, sc, nil
}

func (b *Binder) crossJoin(left, right Node, ls, rs *scope) (Node, *scope) {
	cols := append(append([]ColMeta(nil), ls.cols...), rs.cols...)
	join := &Join{Left: left, Right: right, Kind: JoinInner, schema: &Schema{Cols: cols}}
	return join, &scope{parent: ls.parent, cols: cols}
}

func (b *Binder) bindTableExpr(te sql.TableExpr, parent *scope) (Node, *scope, error) {
	switch t := te.(type) {
	case *sql.TableRef:
		return b.bindTableRef(t, parent)
	case *sql.SubqueryRef:
		node, err := b.bindQuery(t.Query, parent)
		if err != nil {
			return nil, nil, err
		}
		cols := append([]ColMeta(nil), node.Schema().Cols...)
		if len(t.Columns) > 0 {
			if len(t.Columns) != len(cols) {
				return nil, nil, fmt.Errorf("derived table %s has %d columns, not %d", t.Alias, len(cols), len(t.Columns))
			}
			for i, n := range t.Columns {
				cols[i].Name = n
			}
		}
		for i := range cols {
			cols[i].Table = t.Alias
		}
		return node, &scope{parent: parent, cols: cols}, nil
	case *sql.JoinExpr:
		left, ls, err := b.bindTableExpr(t.Left, parent)
		if err != nil {
			return nil, nil, err
		}
		right, rs, err := b.bindTableExpr(t.Right, parent)
		if err != nil {
			return nil, nil, err
		}
		cols := append(append([]ColMeta(nil), ls.cols...), rs.cols...)
		join := &Join{Left: left, Right: right, schema: &Schema{Cols: cols}}
		switch t.Kind {
		case sql.JoinLeft:
			join.Kind = JoinLeft
		case sql.JoinRight:
			join.Kind = JoinRight
		case sql.JoinFull:
			join.Kind = JoinFull
		}
		combined := &scope{parent: parent, cols: cols}
		switch {
		case t.Natural:
			join.Cond = b.naturalCondition(ls, rs)
		case len(t.Using) > 0:
			join.Cond = b.usingCondition(t.Using, ls, rs, combined)
		case t.On != nil:
			e, err := b.bindExpr(t.On, &bindCtx{sc: combined})
			if err != nil {
				return nil, nil, err
			}
			if err := requireBool(e, "JOIN ON"); err != nil {
				return nil, nil, err
			}
			join.Cond = e
		case t.Kind == sql.JoinCross:
		default:
			return nil, nil, fmt.Errorf("a join needs an ON or USING clause")
		}
		return join, combined, nil
	}
	return nil, nil, fmt.Errorf("unsupported FROM item %T", te)
}

func (b *Binder) naturalCondition(ls, rs *scope) Expr {
	var conds []Expr
	for i, lc := range ls.cols {
		if lc.Name == ridColumn {
			continue
		}
		for j, rc := range rs.cols {
			if rc.Name == ridColumn || !strings.EqualFold(lc.Name, rc.Name) {
				continue
			}
			conds = append(conds, &Binary{Op: "=", Typ: types.TypeBool,
				Left:  &Column{Ord: i, Typ: lc.Type, Name: lc.Name},
				Right: &Column{Ord: len(ls.cols) + j, Typ: rc.Type, Name: rc.Name}})
		}
	}
	return conjoin(conds)
}

func (b *Binder) usingCondition(names []string, ls, rs, combined *scope) Expr {
	var conds []Expr
	for _, name := range names {
		li, ri := -1, -1
		for i, c := range ls.cols {
			if strings.EqualFold(c.Name, name) {
				li = i
			}
		}
		for j, c := range rs.cols {
			if strings.EqualFold(c.Name, name) {
				ri = len(ls.cols) + j
			}
		}
		if li < 0 || ri < 0 {
			return nil
		}
		conds = append(conds, &Binary{Op: "=", Typ: types.TypeBool,
			Left:  &Column{Ord: li, Typ: combined.cols[li].Type, Name: name},
			Right: &Column{Ord: ri, Typ: combined.cols[ri].Type, Name: name}})
	}
	return conjoin(conds)
}

func conjoin(conds []Expr) Expr {
	if len(conds) == 0 {
		return &Literal{Val: types.Bool(true), Typ: types.TypeBool}
	}
	out := conds[0]
	for _, c := range conds[1:] {
		out = &Binary{Op: "AND", Left: out, Right: c, Typ: types.TypeBool}
	}
	return out
}

func (b *Binder) bindTableRef(ref *sql.TableRef, parent *scope) (Node, *scope, error) {
	alias := ref.Alias
	if alias == "" {
		alias = ref.Name
	}
	if cte, ok := b.ctes[strings.ToLower(ref.Name)]; ok {
		cols := append([]ColMeta(nil), cte.cols...)
		for i := range cols {
			cols[i].Table = alias
		}
		if cte.self != nil && cte.node == Node(cte.self) {
			// The recursive term reads the working table.
			return cte.self, &scope{parent: parent, cols: cols}, nil
		}
		mat := &Materialize{Input: cte.node, schema: &Schema{Cols: cols}}
		return mat, &scope{parent: parent, cols: cols}, nil
	}
	t, ok := b.cat.Get(ref.Name)
	if !ok {
		return nil, nil, fmt.Errorf("relation %s does not exist", ref.Name)
	}
	if t.IsView() {
		stmt, err := sql.ParseOne(t.View)
		if err != nil {
			return nil, nil, fmt.Errorf("view %s is invalid: %w", t.Name, err)
		}
		node, err := b.bindQuery(stmt, parent)
		if err != nil {
			return nil, nil, fmt.Errorf("view %s: %w", t.Name, err)
		}
		cols := append([]ColMeta(nil), node.Schema().Cols...)
		if len(t.Columns) == len(cols) {
			for i := range t.Columns {
				cols[i].Name = t.Columns[i].Name
			}
		}
		for i := range cols {
			cols[i].Table = alias
		}
		return node, &scope{parent: parent, cols: cols}, nil
	}
	info := b.lookup(t)
	scan := &Scan{Table: info, Alias: alias}
	cols := make([]ColMeta, len(info.Cols))
	for i, c := range info.Cols {
		cols[i] = ColMeta{Name: c.Name, Type: c.Type, Table: alias}
	}
	scan.schema = &Schema{Cols: cols}
	return scan, &scope{parent: parent, cols: cols}, nil
}

// ---- expressions ----

func requireBool(e Expr, where string) error {
	switch e.Type() {
	case types.TypeBool, types.TypeNull:
		return nil
	}
	return fmt.Errorf("%s requires a boolean expression, got %s", where, e.Type())
}

// bindAggExpr binds an expression in an aggregated query. An expression that
// matches a GROUP BY term resolves to that term's column of the aggregate's
// output; otherwise every column it reads must be a group key.
func (b *Binder) bindAggExpr(e sql.Expr, ctx *bindCtx) (Expr, error) {
	ctx.colErr = nil
	bound, err := b.bindExpr(e, ctx)
	if err != nil {
		return nil, err
	}
	if i, ok := ctx.groupKeys[ExprString(bound)]; ok {
		// A group key that is a plain column keeps its name, so that the
		// output column can be referred to by it — a common table expression
		// over a grouped query depends on that.
		name := fmt.Sprintf("group%d", i)
		if c, isCol := bound.(*Column); isCol && c.Name != "" {
			name = c.Name
		}
		return &Column{Ord: i, Typ: bound.Type(), Name: name}, nil
	}
	if ctx.colErr != nil {
		return nil, ctx.colErr
	}
	return bound, nil
}

func (b *Binder) bindExpr(e sql.Expr, ctx *bindCtx) (Expr, error) {
	if e == nil {
		return nil, fmt.Errorf("missing expression")
	}
	switch x := e.(type) {
	case *sql.Literal:
		return &Literal{Val: x.Value, Typ: x.Value.T}, nil

	case *sql.ColumnRef:
		if x.Star {
			return nil, fmt.Errorf("* is not allowed here")
		}
		ord, owner, ok := ctx.sc.resolve(x.Table, x.Column)
		if !ok {
			if ctx.aggregated && !ctx.inAgg {
				if ctx.colErr == nil {
					ctx.colErr = fmt.Errorf("column %s must appear in GROUP BY or be used in an aggregate function", x.Column)
				}
				return &Column{Ord: -1, Typ: types.TypeNull, Name: x.Column}, nil
			}
			if x.Table != "" {
				return nil, fmt.Errorf("column %s.%s does not exist", x.Table, x.Column)
			}
			return nil, fmt.Errorf("column %s does not exist", x.Column)
		}
		col := owner.cols[ord]
		outer := owner != ctx.sc
		if ctx.aggregated && !ctx.inAgg && !outer {
			// Inside an aggregate the argument reads the base row; outside it a
			// group key reads the aggregate's output.
			if i, ok := ctx.groupKeys[ExprString(&Column{Ord: -1, Typ: col.Type, Name: col.Name})]; ok {
				return &Column{Ord: i, Typ: col.Type, Name: col.Name}, nil
			}
			if ctx.colErr == nil {
				ctx.colErr = fmt.Errorf("column %s must appear in GROUP BY or be used in an aggregate function", x.Column)
			}
			return &Column{Ord: -1, Typ: col.Type, Name: col.Name}, nil
		}
		return &Column{Ord: ord, Typ: col.Type, Name: col.Name, Outer: outer}, nil

	case *sql.UnaryExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "NOT":
			if err := requireBool(inner, "NOT"); err != nil {
				return nil, err
			}
			return &Unary{Op: "NOT", Expr: inner, Typ: types.TypeBool}, nil
		case "-":
			if !inner.Type().IsNumeric() && inner.Type() != types.TypeNull {
				return nil, fmt.Errorf("cannot negate %s", inner.Type())
			}
			return &Unary{Op: "-", Expr: inner, Typ: inner.Type()}, nil
		}
		return nil, fmt.Errorf("unsupported unary operator %s", x.Op)

	case *sql.BinaryExpr:
		return b.bindBinary(x, ctx)

	case *sql.FuncCall:
		return b.bindFunc(x, ctx)

	case *sql.CaseExpr:
		out := &Case{}
		if x.Operand != nil {
			v, err := b.bindExpr(x.Operand, ctx)
			if err != nil {
				return nil, err
			}
			out.Operand = v
		}
		resultType := types.TypeNull
		for _, w := range x.Whens {
			cond, err := b.bindExpr(w.Cond, ctx)
			if err != nil {
				return nil, err
			}
			if out.Operand == nil {
				if err := requireBool(cond, "CASE WHEN"); err != nil {
					return nil, err
				}
			}
			res, err := b.bindExpr(w.Result, ctx)
			if err != nil {
				return nil, err
			}
			t, err := unifyType(resultType, res.Type())
			if err != nil {
				return nil, err
			}
			resultType = t
			out.Whens = append(out.Whens, CaseWhen{Cond: cond, Result: res})
		}
		if x.Else != nil {
			els, err := b.bindExpr(x.Else, ctx)
			if err != nil {
				return nil, err
			}
			t, err := unifyType(resultType, els.Type())
			if err != nil {
				return nil, err
			}
			resultType = t
			out.Else = els
		}
		for i := range out.Whens {
			out.Whens[i].Result = castTo(out.Whens[i].Result, resultType)
		}
		if out.Else != nil {
			out.Else = castTo(out.Else, resultType)
		}
		out.Typ = resultType
		return out, nil

	case *sql.CastExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		to, err := types.ParseTypeName(x.Type)
		if err != nil {
			return nil, err
		}
		return &Cast{Expr: inner, To: to}, nil

	case *sql.IsNullExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		return &IsNull{Expr: inner, Not: x.Not}, nil

	case *sql.InExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		if x.Sub != nil {
			sub, err := b.bindSubquery(x.Sub, ctx)
			if err != nil {
				return nil, err
			}
			if sub.Schema().Len() != 1 {
				return nil, fmt.Errorf("IN subquery must return exactly one column, not %d", sub.Schema().Len())
			}
			return &InSub{Expr: castTo(inner, sub.Schema().Cols[0].Type), Sub: sub, Correlated: planIsCorrelated(sub), Not: x.Not}, nil
		}
		out := &InList{Expr: inner, Not: x.Not}
		for _, item := range x.List {
			v, err := b.bindExpr(item, ctx)
			if err != nil {
				return nil, err
			}
			out.List = append(out.List, castTo(v, inner.Type()))
		}
		return out, nil

	case *sql.BetweenExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		lo, err := b.bindExpr(x.Low, ctx)
		if err != nil {
			return nil, err
		}
		hi, err := b.bindExpr(x.High, ctx)
		if err != nil {
			return nil, err
		}
		return &Between{Expr: inner, Low: castTo(lo, inner.Type()), High: castTo(hi, inner.Type()), Not: x.Not}, nil

	case *sql.LikeExpr:
		inner, err := b.bindExpr(x.Expr, ctx)
		if err != nil {
			return nil, err
		}
		pat, err := b.bindExpr(x.Pattern, ctx)
		if err != nil {
			return nil, err
		}
		out := &Like{Expr: inner, Pattern: pat, Not: x.Not, CaseInsensitive: x.CaseInsensitive}
		if x.Escape != nil {
			esc, err := b.bindExpr(x.Escape, ctx)
			if err != nil {
				return nil, err
			}
			out.Escape = esc
		}
		return out, nil

	case *sql.ExistsExpr:
		sub, err := b.bindSubquery(x.Sub, ctx)
		if err != nil {
			return nil, err
		}
		return &ExistsSub{Sub: sub, Correlated: planIsCorrelated(sub), Not: x.Not}, nil

	case *sql.SubqueryExpr:
		sub, err := b.bindSubquery(x.Sub, ctx)
		if err != nil {
			return nil, err
		}
		if sub.Schema().Len() != 1 {
			return nil, fmt.Errorf("a scalar subquery must return exactly one column, not %d", sub.Schema().Len())
		}
		return &ScalarSub{Sub: sub, Correlated: planIsCorrelated(sub), Typ: sub.Schema().Cols[0].Type}, nil
	}
	return nil, fmt.Errorf("unsupported expression %T", e)
}

// bindSubquery binds a subquery that appears inside an expression. Correlation
// is only supported outside aggregation, where the enclosing row is the row
// the subquery is evaluated against.
func (b *Binder) bindSubquery(q sql.Statement, ctx *bindCtx) (Node, error) {
	if ctx.aggregated && !ctx.inAgg {
		return nil, fmt.Errorf("subqueries are not supported in an aggregated select list or HAVING clause")
	}
	sub, err := b.bindQuery(q, ctx.sc)
	if err != nil {
		return nil, err
	}
	if ctx.inAgg && planIsCorrelated(sub) {
		return nil, fmt.Errorf("aggregate arguments cannot contain correlated subqueries")
	}
	return sub, nil
}

func (b *Binder) bindBinary(x *sql.BinaryExpr, ctx *bindCtx) (Expr, error) {
	left, err := b.bindExpr(x.Left, ctx)
	if err != nil {
		return nil, err
	}
	right, err := b.bindExpr(x.Right, ctx)
	if err != nil {
		return nil, err
	}
	switch x.Op {
	case "AND", "OR":
		if err := requireBool(left, x.Op); err != nil {
			return nil, err
		}
		if err := requireBool(right, x.Op); err != nil {
			return nil, err
		}
		return &Binary{Op: x.Op, Left: left, Right: right, Typ: types.TypeBool}, nil
	case "=", "<>", "<", "<=", ">", ">=":
		lt, rt := left.Type(), right.Type()
		switch {
		case lt == rt:
		case lt == types.TypeNull:
			left = castTo(left, rt)
		case rt == types.TypeNull:
			right = castTo(right, lt)
		case lt.IsNumeric() && rt.IsNumeric():
			if lt == types.TypeInt {
				left = castTo(left, types.TypeFloat)
			} else {
				right = castTo(right, types.TypeFloat)
			}
		default:
			return nil, fmt.Errorf("cannot compare %s with %s", lt, rt)
		}
		return &Binary{Op: x.Op, Left: left, Right: right, Typ: types.TypeBool}, nil
	case "||":
		return &Binary{Op: "||", Left: left, Right: right, Typ: types.TypeString}, nil
	case "+", "-", "*", "/", "%":
		lt, rt := left.Type(), right.Type()
		if !lt.IsNumeric() && lt != types.TypeNull {
			return nil, fmt.Errorf("cannot apply %s to %s", x.Op, lt)
		}
		if !rt.IsNumeric() && rt != types.TypeNull {
			return nil, fmt.Errorf("cannot apply %s to %s", x.Op, rt)
		}
		typ := types.TypeInt
		if lt == types.TypeFloat || rt == types.TypeFloat {
			typ = types.TypeFloat
		}
		if typ == types.TypeFloat {
			left, right = castTo(left, typ), castTo(right, typ)
		}
		return &Binary{Op: x.Op, Left: left, Right: right, Typ: typ}, nil
	}
	return nil, fmt.Errorf("unsupported operator %s", x.Op)
}

func unifyType(a, b types.Type) (types.Type, error) {
	switch {
	case a == b:
		return a, nil
	case a == types.TypeNull:
		return b, nil
	case b == types.TypeNull:
		return a, nil
	case a.IsNumeric() && b.IsNumeric():
		return types.TypeFloat, nil
	}
	return types.TypeNull, fmt.Errorf("cannot combine %s and %s", a, b)
}

func castTo(e Expr, to types.Type) Expr {
	if e.Type() == to || to == types.TypeNull {
		return e
	}
	if lit, ok := e.(*Literal); ok {
		if v, err := types.Coerce(lit.Val, to); err == nil {
			return &Literal{Val: v, Typ: to}
		}
	}
	return &Cast{Expr: e, To: to}
}

var aggregateNames = map[string]bool{
	"count": true, "sum": true, "avg": true, "min": true, "max": true, "string_agg": true,
	"bool_and": true, "bool_or": true,
}

var windowOnlyNames = map[string]bool{
	"row_number": true, "rank": true, "dense_rank": true, "ntile": true, "lag": true, "lead": true,
	"first_value": true, "last_value": true, "nth_value": true, "percent_rank": true, "cume_dist": true,
}

// walkExprs visits every sub-expression, including function arguments.
func walkExprs(e sql.Expr, fn func(sql.Expr)) {
	if e == nil {
		return
	}
	fn(e)
	switch x := e.(type) {
	case *sql.FuncCall:
		for _, a := range x.Args {
			walkExprs(a, fn)
		}
		walkExprs(x.Filter, fn)
	case *sql.UnaryExpr:
		walkExprs(x.Expr, fn)
	case *sql.BinaryExpr:
		walkExprs(x.Left, fn)
		walkExprs(x.Right, fn)
	case *sql.CaseExpr:
		walkExprs(x.Operand, fn)
		for _, w := range x.Whens {
			walkExprs(w.Cond, fn)
			walkExprs(w.Result, fn)
		}
		walkExprs(x.Else, fn)
	case *sql.CastExpr:
		walkExprs(x.Expr, fn)
	case *sql.IsNullExpr:
		walkExprs(x.Expr, fn)
	case *sql.InExpr:
		walkExprs(x.Expr, fn)
		for _, i := range x.List {
			walkExprs(i, fn)
		}
	case *sql.BetweenExpr:
		walkExprs(x.Expr, fn)
		walkExprs(x.Low, fn)
		walkExprs(x.High, fn)
	case *sql.LikeExpr:
		walkExprs(x.Expr, fn)
		walkExprs(x.Pattern, fn)
		walkExprs(x.Escape, fn)
	}
}

func containsAggregate(e sql.Expr) bool {
	found := false
	walkExprs(e, func(e sql.Expr) {
		if f, ok := e.(*sql.FuncCall); ok && f.Over == nil && f.OverName == "" && aggregateNames[strings.ToLower(f.Name)] {
			found = true
		}
	})
	return found
}

func containsWindow(e sql.Expr) bool {
	found := false
	walkExprs(e, func(e sql.Expr) {
		if f, ok := e.(*sql.FuncCall); ok && (f.Over != nil || f.OverName != "") {
			found = true
		}
	})
	return found
}

func (b *Binder) bindFunc(x *sql.FuncCall, ctx *bindCtx) (Expr, error) {
	name := strings.ToLower(x.Name)
	if x.Over != nil || x.OverName != "" {
		return b.bindWindowFunc(x, ctx)
	}
	if aggregateNames[name] {
		if !ctx.allowAgg {
			return nil, fmt.Errorf("aggregate function %s is not allowed here", name)
		}
		if ctx.inAgg {
			return nil, fmt.Errorf("aggregate functions cannot be nested")
		}
		spec := AggSpec{Name: name, Distinct: x.Distinct}
		if x.Star {
			if name != "count" {
				return nil, fmt.Errorf("%s(*) is not supported", name)
			}
			spec.Typ = types.TypeInt
		} else {
			if len(x.Args) != 1 {
				return nil, fmt.Errorf("%s() takes exactly one argument", name)
			}
			ctx.inAgg = true
			arg, err := b.bindExpr(x.Args[0], ctx)
			ctx.inAgg = false
			if err != nil {
				return nil, err
			}
			spec.Arg = arg
			switch name {
			case "count":
				spec.Typ = types.TypeInt
			case "sum":
				switch {
				case arg.Type().IsNumeric():
					spec.Typ = arg.Type()
				case arg.Type() == types.TypeNull:
					spec.Typ = types.TypeInt
				default:
					return nil, fmt.Errorf("sum() requires a numeric argument, got %s", arg.Type())
				}
			case "avg":
				if !arg.Type().IsNumeric() && arg.Type() != types.TypeNull {
					return nil, fmt.Errorf("avg() requires a numeric argument, got %s", arg.Type())
				}
				spec.Typ = types.TypeFloat
			case "min", "max":
				spec.Typ = arg.Type()
			case "string_agg":
				spec.Typ = types.TypeString
			case "bool_and", "bool_or":
				if arg.Type() != types.TypeBool {
					return nil, fmt.Errorf("%s() requires a boolean argument", name)
				}
				spec.Typ = types.TypeBool
			}
		}
		if x.Filter != nil {
			// A FILTER clause is evaluated against the input rows, like an
			// aggregate argument, not against the grouped output.
			ctx.inAgg = true
			f, err := b.bindExpr(x.Filter, ctx)
			ctx.inAgg = false
			if err != nil {
				return nil, err
			}
			if err := requireBool(f, "FILTER"); err != nil {
				return nil, err
			}
			spec.Filter = f
		}
		return ctx.addAgg(spec), nil
	}
	if windowOnlyNames[name] {
		return nil, fmt.Errorf("%s() requires an OVER clause", name)
	}
	minArgs, maxArgs, ret, ok := LookupFunc(name)
	if !ok {
		return nil, fmt.Errorf("unknown function %s", name)
	}
	if len(x.Args) < minArgs || len(x.Args) > maxArgs {
		return nil, fmt.Errorf("%s() takes between %d and %d arguments, got %d", name, minArgs, maxArgs, len(x.Args))
	}
	if x.Distinct {
		return nil, fmt.Errorf("DISTINCT is only supported in aggregate functions")
	}
	args := make([]Expr, len(x.Args))
	argTypes := make([]types.Type, len(x.Args))
	for i, a := range x.Args {
		e, err := b.bindExpr(a, ctx)
		if err != nil {
			return nil, err
		}
		args[i] = e
		argTypes[i] = e.Type()
	}
	typ, err := ret(argTypes)
	if err != nil {
		return nil, fmt.Errorf("%s(): %w", name, err)
	}
	return &Func{Name: name, Args: args, Typ: typ}, nil
}

func (b *Binder) bindWindowFunc(x *sql.FuncCall, ctx *bindCtx) (Expr, error) {
	if !ctx.allowWin {
		return nil, fmt.Errorf("window functions are not allowed here")
	}
	name := strings.ToLower(x.Name)
	isAgg := aggregateNames[name]
	if !isAgg && !windowOnlyNames[name] {
		return nil, fmt.Errorf("%s() is not a window function", name)
	}
	spec := WindowSpec{Func: name, Distinct: x.Distinct}
	base := &bindCtx{sc: ctx.sc}
	switch name {
	case "row_number", "rank", "dense_rank", "ntile":
		spec.Typ = types.TypeInt
		if len(x.Args) > 1 || (name == "ntile" && len(x.Args) != 1) || (name != "ntile" && len(x.Args) != 0) {
			return nil, fmt.Errorf("%s() takes %s", name, map[bool]string{true: "one argument", false: "no arguments"}[name == "ntile"])
		}
	case "percent_rank", "cume_dist":
		spec.Typ = types.TypeFloat
		if len(x.Args) != 0 {
			return nil, fmt.Errorf("%s() takes no arguments", name)
		}
	case "lag", "lead":
		if len(x.Args) < 1 || len(x.Args) > 3 {
			return nil, fmt.Errorf("%s() takes one to three arguments", name)
		}
	case "first_value", "last_value", "nth_value":
		if len(x.Args) < 1 || len(x.Args) > 2 {
			return nil, fmt.Errorf("%s() takes one or two arguments", name)
		}
	default: // an aggregate used as a window function
		if x.Star {
			if name != "count" {
				return nil, fmt.Errorf("%s(*) is not supported", name)
			}
			spec.Typ = types.TypeInt
		} else if len(x.Args) != 1 {
			return nil, fmt.Errorf("%s() takes exactly one argument", name)
		}
	}
	for _, a := range x.Args {
		e, err := b.bindExpr(a, base)
		if err != nil {
			return nil, err
		}
		spec.Args = append(spec.Args, e)
	}
	switch name {
	case "lag", "lead", "first_value", "last_value", "nth_value":
		spec.Typ = spec.Args[0].Type()
	case "count":
		spec.Typ = types.TypeInt
	case "avg":
		spec.Typ = types.TypeFloat
	case "sum", "min", "max":
		if !x.Star {
			spec.Typ = spec.Args[0].Type()
		}
	case "string_agg":
		spec.Typ = types.TypeString
	case "bool_and", "bool_or":
		spec.Typ = types.TypeBool
	}
	if x.Filter != nil {
		f, err := b.bindExpr(x.Filter, base)
		if err != nil {
			return nil, err
		}
		spec.Filter = f
	}
	if x.OverName != "" {
		return nil, fmt.Errorf("named windows are not supported")
	}
	ws := x.Over
	for _, p := range ws.PartitionBy {
		e, err := b.bindExpr(p, base)
		if err != nil {
			return nil, err
		}
		cols := ColumnsOf(e)
		if len(cols) != 1 || HasOuter(e) {
			return nil, fmt.Errorf("PARTITION BY must reference a column of the query")
		}
		spec.PartitionBy = append(spec.PartitionBy, cols[0])
	}
	for _, o := range ws.OrderBy {
		e, err := b.bindExpr(o.Expr, base)
		if err != nil {
			return nil, err
		}
		cols := ColumnsOf(e)
		if len(cols) != 1 || HasOuter(e) {
			return nil, fmt.Errorf("window ORDER BY must reference a column of the query")
		}
		key := SortKey{Ord: cols[0], Desc: o.Desc, NullsFirst: o.Desc}
		if o.NullsFirst != nil {
			key.NullsFirst = *o.NullsFirst
		}
		spec.OrderBy = append(spec.OrderBy, key)
	}
	spec.Frame = Frame{Rows: true, Start: FrameBound{Kind: FrameUnboundedPreceding}, End: FrameBound{Kind: FrameCurrentRow}}
	if ws.Frame != nil {
		f := Frame{Rows: ws.Frame.Mode != "RANGE"}
		start, err := b.frameBound(ws.Frame.Start)
		if err != nil {
			return nil, err
		}
		end, err := b.frameBound(ws.Frame.End)
		if err != nil {
			return nil, err
		}
		f.Start, f.End = start, end
		if !f.Rows && (start.Kind == FramePreceding || start.Kind == FrameFollowing || end.Kind == FramePreceding || end.Kind == FrameFollowing) {
			return nil, fmt.Errorf("RANGE frames only support UNBOUNDED and CURRENT ROW bounds")
		}
		spec.Frame = f
	} else if len(spec.OrderBy) == 0 && isAgg {
		spec.Frame.End = FrameBound{Kind: FrameUnboundedFollowing}
	}
	spec.Out = ctx.winBase + len(ctx.windows)
	ctx.windows = append(ctx.windows, spec)
	return &Column{Ord: spec.Out, Typ: spec.Typ, Name: name}, nil
}

func (b *Binder) frameBound(fb sql.FrameBound) (FrameBound, error) {
	switch fb.Kind {
	case "UNBOUNDED PRECEDING":
		return FrameBound{Kind: FrameUnboundedPreceding}, nil
	case "UNBOUNDED FOLLOWING":
		return FrameBound{Kind: FrameUnboundedFollowing}, nil
	case "CURRENT ROW":
		return FrameBound{Kind: FrameCurrentRow}, nil
	case "PRECEDING", "FOLLOWING":
		v, err := b.constExpr(fb.Offset, "frame offset")
		if err != nil {
			return FrameBound{}, err
		}
		if v.T != types.TypeInt || v.I < 0 {
			return FrameBound{}, fmt.Errorf("a frame offset must be a non-negative integer")
		}
		kind := FramePreceding
		if fb.Kind == "FOLLOWING" {
			kind = FrameFollowing
		}
		return FrameBound{Kind: kind, Offset: v.I}, nil
	}
	return FrameBound{}, fmt.Errorf("unsupported frame bound %s", fb.Kind)
}

// planIsCorrelated reports whether a subplan reads its enclosing query's row.
func planIsCorrelated(n Node) bool {
	found := false
	var walkExpr func(Expr)
	walkExpr = func(e Expr) {
		if found || e == nil {
			return
		}
		if HasOuter(e) {
			found = true
			return
		}
		switch x := e.(type) {
		case *ScalarSub:
			if planIsCorrelated(x.Sub) {
				found = true
			}
		case *ExistsSub:
			if planIsCorrelated(x.Sub) {
				found = true
			}
		case *InSub:
			if planIsCorrelated(x.Sub) {
				found = true
			}
		}
	}
	var walk func(Node)
	walk = func(n Node) {
		if found || n == nil {
			return
		}
		switch x := n.(type) {
		case *Scan:
			if x.Filter != nil {
				walkExpr(x.Filter)
			}
			if x.Index != nil {
				for _, e := range x.Index.EqValues {
					walkExpr(e)
				}
				walkExpr(x.Index.Lower)
				walkExpr(x.Index.Upper)
				walkExpr(x.Index.Residual)
			}
		case *Filter:
			walkExpr(x.Expr)
		case *Project:
			for _, e := range x.Exprs {
				walkExpr(e)
			}
		case *Join:
			walkExpr(x.Cond)
		case *Aggregate:
			for _, e := range x.GroupBy {
				walkExpr(e)
			}
			for _, a := range x.Aggs {
				walkExpr(a.Arg)
				walkExpr(a.Filter)
			}
		case *Window:
			for _, w := range x.Specs {
				for _, a := range w.Args {
					walkExpr(a)
				}
				walkExpr(w.Filter)
			}
		case *Values:
			for _, row := range x.Rows {
				for _, e := range row {
					walkExpr(e)
				}
			}
		case *Update:
			for _, a := range x.Assignments {
				walkExpr(a.Expr)
			}
			for _, e := range x.Returning {
				walkExpr(e)
			}
		case *Insert:
			for _, e := range x.Returning {
				walkExpr(e)
			}
		case *Delete:
			for _, e := range x.Returning {
				walkExpr(e)
			}
		}
		for _, c := range n.Children() {
			walk(c)
		}
	}
	walk(n)
	return found
}

// ---- DML ----

func (b *Binder) tableInfo(name string) (*catalog.Table, *TableInfo, error) {
	t, ok := b.cat.Get(name)
	if !ok {
		return nil, nil, fmt.Errorf("relation %s does not exist", name)
	}
	if t.IsView() {
		return nil, nil, fmt.Errorf("%s is a view and cannot be modified", name)
	}
	return t, b.lookup(t), nil
}

func (b *Binder) bindInsert(stmt *sql.InsertStmt) (Node, error) {
	t, info, err := b.tableInfo(stmt.Table)
	if err != nil {
		return nil, err
	}
	targets := make([]int, 0, len(info.Cols))
	if len(stmt.Columns) == 0 {
		for i := range t.Columns {
			targets = append(targets, i)
		}
	} else {
		seen := map[string]bool{}
		for _, name := range stmt.Columns {
			i := t.ColumnIndex(name)
			if i < 0 {
				return nil, fmt.Errorf("column %s does not exist in table %s", name, t.Name)
			}
			if seen[strings.ToLower(name)] {
				return nil, fmt.Errorf("column %s is specified twice", name)
			}
			seen[strings.ToLower(name)] = true
			targets = append(targets, i)
		}
	}
	targetCols := make([]ColMeta, len(targets))
	for i, c := range targets {
		targetCols[i] = ColMeta{Name: t.Columns[c].Name, Type: t.Columns[c].Type}
	}

	var input Node
	switch {
	case stmt.DefaultValues:
		input = &Values{Rows: [][]Expr{{}}, schema: &Schema{}}
	case stmt.Query != nil:
		input, err = b.bindQuery(stmt.Query, nil)
		if err != nil {
			return nil, err
		}
		if input.Schema().Len() != len(targets) {
			return nil, fmt.Errorf("INSERT supplies %d columns, but the target has %d", input.Schema().Len(), len(targets))
		}
		exprs := make([]Expr, len(targets))
		for i := range targets {
			exprs[i] = castTo(&Column{Ord: i, Typ: input.Schema().Cols[i].Type, Name: input.Schema().Cols[i].Name}, targetCols[i].Type)
		}
		input = &Project{Input: input, Exprs: exprs, Visible: len(exprs), schema: &Schema{Cols: targetCols}}
	default:
		if len(stmt.Values) == 0 {
			return nil, fmt.Errorf("INSERT has no rows")
		}
		rows := make([][]Expr, len(stmt.Values))
		for r, row := range stmt.Values {
			if len(row) != len(targets) {
				return nil, fmt.Errorf("row %d has %d values, but %d columns are expected", r+1, len(row), len(targets))
			}
			exprs := make([]Expr, len(targets))
			for i, e := range row {
				bound, err := b.bindExpr(e, &bindCtx{sc: &scope{}})
				if err != nil {
					return nil, err
				}
				exprs[i] = castTo(bound, targetCols[i].Type)
			}
			rows[r] = exprs
		}
		input = &Values{Rows: rows, schema: &Schema{Cols: targetCols}}
	}

	ins := &Insert{Table: info, Input: input, Cols: targets}
	if len(stmt.Returning) > 0 {
		full := &scope{cols: make([]ColMeta, len(info.Cols))}
		for i, c := range info.Cols {
			full.cols[i] = ColMeta{Name: c.Name, Type: c.Type, Table: t.Name}
		}
		exprs, cols, err := b.bindReturning(stmt.Returning, full)
		if err != nil {
			return nil, err
		}
		ins.Returning = exprs
		ins.schema = &Schema{Cols: cols}
	} else {
		ins.schema = &Schema{}
	}
	return ins, nil
}

func (b *Binder) bindReturning(items []sql.SelectItem, sc *scope) ([]Expr, []ColMeta, error) {
	var exprs []Expr
	var cols []ColMeta
	for _, item := range items {
		if item.Star {
			for i, c := range sc.cols {
				if c.Name == ridColumn {
					continue
				}
				exprs = append(exprs, &Column{Ord: i, Typ: c.Type, Name: c.Name})
				cols = append(cols, c)
			}
			continue
		}
		e, err := b.bindExpr(item.Expr, &bindCtx{sc: sc})
		if err != nil {
			return nil, nil, err
		}
		exprs = append(exprs, e)
		cols = append(cols, ColMeta{Name: outputName(item, e, len(cols)), Type: e.Type()})
	}
	return exprs, cols, nil
}

func (b *Binder) dmlInput(t *catalog.Table, info *TableInfo, alias string, extra []sql.TableExpr, parent *scope) (Node, *scope, int, error) {
	if alias == "" {
		alias = t.Name
	}
	scan := &Scan{Table: info, Alias: alias, WithRID: true}
	cols := make([]ColMeta, len(info.Cols))
	for i, c := range info.Cols {
		cols[i] = ColMeta{Name: c.Name, Type: c.Type, Table: alias}
	}
	ridOrd := len(cols)
	cols = append(cols, ColMeta{Name: ridColumn, Type: types.TypeInt, Table: alias})
	scan.schema = &Schema{Cols: cols}
	node := Node(scan)
	sc := &scope{parent: parent, cols: cols}
	for _, te := range extra {
		n, s, err := b.bindTableExpr(te, parent)
		if err != nil {
			return nil, nil, 0, err
		}
		node, sc = b.crossJoin(node, n, sc, s)
	}
	return node, sc, ridOrd, nil
}

func (b *Binder) bindUpdate(stmt *sql.UpdateStmt) (Node, error) {
	t, info, err := b.tableInfo(stmt.Table)
	if err != nil {
		return nil, err
	}
	node, sc, ridOrd, err := b.dmlInput(t, info, stmt.Alias, stmt.From, nil)
	if err != nil {
		return nil, err
	}
	if stmt.Where != nil {
		e, err := b.bindExpr(stmt.Where, &bindCtx{sc: sc})
		if err != nil {
			return nil, err
		}
		if err := requireBool(e, "WHERE"); err != nil {
			return nil, err
		}
		node = &Filter{Input: node, Expr: e, schema: node.Schema()}
	}
	upd := &Update{Table: info, Input: node, RIDCol: ridOrd}
	seen := map[int]bool{}
	for _, a := range stmt.Set {
		i := t.ColumnIndex(a.Column)
		if i < 0 {
			return nil, fmt.Errorf("column %s does not exist in table %s", a.Column, t.Name)
		}
		if seen[i] {
			return nil, fmt.Errorf("column %s is assigned twice", a.Column)
		}
		seen[i] = true
		e, err := b.bindExpr(a.Value, &bindCtx{sc: sc})
		if err != nil {
			return nil, err
		}
		upd.Assignments = append(upd.Assignments, Assign{Col: i, Expr: castTo(e, info.Cols[i].Type)})
	}
	if len(stmt.Returning) > 0 {
		exprs, cols, err := b.bindReturning(stmt.Returning, sc)
		if err != nil {
			return nil, err
		}
		upd.Returning = exprs
		upd.schema = &Schema{Cols: cols}
	} else {
		upd.schema = &Schema{}
	}
	return upd, nil
}

func (b *Binder) bindDelete(stmt *sql.DeleteStmt) (Node, error) {
	t, info, err := b.tableInfo(stmt.Table)
	if err != nil {
		return nil, err
	}
	node, sc, ridOrd, err := b.dmlInput(t, info, stmt.Alias, stmt.Using, nil)
	if err != nil {
		return nil, err
	}
	if stmt.Where != nil {
		e, err := b.bindExpr(stmt.Where, &bindCtx{sc: sc})
		if err != nil {
			return nil, err
		}
		if err := requireBool(e, "WHERE"); err != nil {
			return nil, err
		}
		node = &Filter{Input: node, Expr: e, schema: node.Schema()}
	}
	del := &Delete{Table: info, Input: node, RIDCol: ridOrd}
	if len(stmt.Returning) > 0 {
		exprs, cols, err := b.bindReturning(stmt.Returning, sc)
		if err != nil {
			return nil, err
		}
		del.Returning = exprs
		del.schema = &Schema{Cols: cols}
	} else {
		del.schema = &Schema{}
	}
	return del, nil
}

// BindStandalone binds an expression against a fixed list of columns. CHECK
// constraints use it, since they are stored as SQL text and evaluated against
// one row of their table.
func BindStandalone(text string, cols []ColMeta) (Expr, error) {
	stmt, err := sql.ParseOne("SELECT " + text)
	if err != nil {
		return nil, err
	}
	sel, ok := stmt.(*sql.SelectStmt)
	if !ok || len(sel.Items) != 1 || sel.Items[0].Star {
		return nil, fmt.Errorf("%q is not a single expression", text)
	}
	b := NewBinder(nil, nil)
	sc := &scope{cols: cols}
	e, err := b.bindExpr(sel.Items[0].Expr, &bindCtx{sc: sc})
	if err != nil {
		return nil, err
	}
	if err := requireBool(e, "CHECK"); err != nil {
		return nil, err
	}
	return e, nil
}
