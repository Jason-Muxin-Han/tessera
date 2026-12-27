package plan

import (
	"fmt"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// ColMeta describes one output column of a plan node.
type ColMeta struct {
	Name  string
	Type  types.Type
	Table string
	ID    int
}

// Schema is the ordered list of columns a node produces.
type Schema struct {
	Cols []ColMeta
}

// Len returns the number of columns.
func (s *Schema) Len() int {
	if s == nil {
		return 0
	}
	return len(s.Cols)
}

// Index finds a column by name, ignoring qualification. An empty table matches
// any table. Ambiguity is reported as -2.
func (s *Schema) Index(table, name string) int {
	found := -1
	for i, c := range s.Cols {
		if !strings.EqualFold(c.Name, name) {
			continue
		}
		if table != "" && !strings.EqualFold(c.Table, table) {
			continue
		}
		if found >= 0 {
			return -2
		}
		found = i
	}
	return found
}

// String renders the schema for EXPLAIN.
func (s *Schema) String() string {
	if s == nil || len(s.Cols) == 0 {
		return "()"
	}
	parts := make([]string, len(s.Cols))
	for i, c := range s.Cols {
		parts[i] = fmt.Sprintf("%s:%s", c.Name, c.Type)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// Estimates holds the optimizer's cardinality and cost for a node.
type Estimates struct {
	Rows float64
	Cost float64
}

// Node is a plan node. The same tree serves as the logical plan the binder
// produces and the physical plan the optimizer annotates.
type Node interface {
	Schema() *Schema
	Children() []Node
	Est() *Estimates
}

// IndexInfo describes an index to the planner. Cols are ordinals in the
// table's visible column list (what the planner reasons about); PhysCols are
// the ordinals in the stored row (what the engine builds keys from).
type IndexInfo struct {
	Name     string
	Cols     []int
	PhysCols []int
	Unique   bool
	Primary  bool
	Handle   any // the engine's B+tree
}

// TableInfo describes a base table to the planner. Ordinals maps each visible
// column to its slot in the stored row, which differs once a column has been
// dropped.
type TableInfo struct {
	ID       uint32
	Name     string
	Cols     []ColMeta
	Ordinals []int
	Indexes  []*IndexInfo
	Rows     float64
	Pages    float64
	Stats    *ColumnStats
	// Runtime is an opaque handle the engine uses to reach the table's
	// storage. Keeping it here lets a statement see the version of a table
	// that its own uncommitted DDL created.
	Runtime any
}

// ColumnStats mirrors the catalog statistics the optimizer uses.
type ColumnStats struct {
	NDV      []float64
	Nulls    []float64
	Min      []types.Value
	Max      []types.Value
	Bounds   [][]types.Value
	HasMin   []bool
	HasMax   []bool
	Analyzed bool
}

// IndexScan is a chosen index access path.
type IndexScan struct {
	Index       *IndexInfo
	EqValues    []Expr // values of the leading equality columns
	Lower       Expr   // range bound on the column after the equality prefix
	Upper       Expr
	HasLower    bool
	HasUpper    bool
	LowerIncl   bool
	UpperIncl   bool
	Residual    Expr
	Selectivity float64
}

// Scan reads a base table.
type Scan struct {
	Table   *TableInfo
	Alias   string
	WithRID bool // append the row identifier as a hidden column
	Filter  Expr // predicate pushed into the scan
	Index   *IndexScan
	Ordered bool // the chosen index delivers rows in index order
	schema  *Schema
	Estimates
}

func (n *Scan) Schema() *Schema  { return n.schema }
func (n *Scan) Children() []Node { return nil }
func (n *Scan) Est() *Estimates  { return &n.Estimates }

// Filter drops rows that fail a predicate.
type Filter struct {
	Input  Node
	Expr   Expr
	schema *Schema
	Estimates
}

func (n *Filter) Schema() *Schema  { return n.schema }
func (n *Filter) Children() []Node { return []Node{n.Input} }
func (n *Filter) Est() *Estimates  { return &n.Estimates }

// Project evaluates expressions.
type Project struct {
	Input Node
	Exprs []Expr
	// Visible is the number of leading columns the statement exposes; columns
	// beyond it exist only to sort or filter on.
	Visible int
	schema  *Schema
	Estimates
}

func (n *Project) Schema() *Schema  { return n.schema }
func (n *Project) Children() []Node { return []Node{n.Input} }
func (n *Project) Est() *Estimates  { return &n.Estimates }

// JoinKind is the type of a join.
type JoinKind uint8

const (
	JoinInner JoinKind = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinSemi // emits left rows with a match
	JoinAnti // emits left rows without a match
)

func (k JoinKind) String() string {
	switch k {
	case JoinLeft:
		return "LEFT"
	case JoinRight:
		return "RIGHT"
	case JoinFull:
		return "FULL"
	case JoinSemi:
		return "SEMI"
	case JoinAnti:
		return "ANTI"
	}
	return "INNER"
}

// JoinAlgo is the physical join algorithm.
type JoinAlgo uint8

const (
	AlgoNestedLoop JoinAlgo = iota
	AlgoHash
	AlgoMerge
	AlgoIndexNestedLoop
)

func (a JoinAlgo) String() string {
	switch a {
	case AlgoHash:
		return "hash"
	case AlgoMerge:
		return "merge"
	case AlgoIndexNestedLoop:
		return "index nested loop"
	}
	return "nested loop"
}

// JoinKey is one equality of an equi-join.
type JoinKey struct {
	Left, Right int // ordinals in the left and right rows
}

// Join combines two inputs.
type Join struct {
	Left, Right Node
	Kind        JoinKind
	Cond        Expr
	Keys        []JoinKey
	Algo        JoinAlgo
	// Probe is the inner side of an index nested loop join: an index scan on
	// the right table whose key values come from the current left row.
	Probe  *Scan
	schema *Schema
	Estimates
}

func (n *Join) Schema() *Schema  { return n.schema }
func (n *Join) Children() []Node { return []Node{n.Left, n.Right} }
func (n *Join) Est() *Estimates  { return &n.Estimates }

// AggSpec is one aggregate function.
type AggSpec struct {
	Name     string
	Arg      Expr // nil for COUNT(*)
	Distinct bool
	Filter   Expr
	Typ      types.Type
}

// Aggregate groups rows and computes aggregates.
type Aggregate struct {
	Input   Node
	GroupBy []Expr
	Aggs    []AggSpec
	Sorted  bool // the input arrives sorted on the group keys
	schema  *Schema
	Estimates
}

func (n *Aggregate) Schema() *Schema  { return n.schema }
func (n *Aggregate) Children() []Node { return []Node{n.Input} }
func (n *Aggregate) Est() *Estimates  { return &n.Estimates }

// SortKey is one ORDER BY term, resolved to an input ordinal.
type SortKey struct {
	Ord        int
	Desc       bool
	NullsFirst bool
}

// Sort orders rows. TopN, when positive, turns it into a bounded sort.
type Sort struct {
	Input  Node
	Keys   []SortKey
	TopN   int64 // 0 means a full sort
	schema *Schema
	Estimates
}

func (n *Sort) Schema() *Schema  { return n.schema }
func (n *Sort) Children() []Node { return []Node{n.Input} }
func (n *Sort) Est() *Estimates  { return &n.Estimates }

// Limit truncates the input.
type Limit struct {
	Input  Node
	Count  int64
	Offset int64
	schema *Schema
	Estimates
}

func (n *Limit) Schema() *Schema  { return n.schema }
func (n *Limit) Children() []Node { return []Node{n.Input} }
func (n *Limit) Est() *Estimates  { return &n.Estimates }

// Distinct removes duplicate rows.
type Distinct struct {
	Input  Node
	Sorted bool // the input arrives sorted, so a streaming check suffices
	schema *Schema
	Estimates
}

func (n *Distinct) Schema() *Schema  { return n.schema }
func (n *Distinct) Children() []Node { return []Node{n.Input} }
func (n *Distinct) Est() *Estimates  { return &n.Estimates }

// SetOpKind is a set operation.
type SetOpKind uint8

const (
	SetUnion SetOpKind = iota
	SetUnionAll
	SetIntersect
	SetExcept
)

func (k SetOpKind) String() string {
	switch k {
	case SetUnionAll:
		return "UNION ALL"
	case SetIntersect:
		return "INTERSECT"
	case SetExcept:
		return "EXCEPT"
	}
	return "UNION"
}

// SetOp combines two queries.
type SetOp struct {
	Op          SetOpKind
	Left, Right Node
	schema      *Schema
	Estimates
}

func (n *SetOp) Schema() *Schema  { return n.schema }
func (n *SetOp) Children() []Node { return []Node{n.Left, n.Right} }
func (n *SetOp) Est() *Estimates  { return &n.Estimates }

// Values is a literal row set.
type Values struct {
	Rows   [][]Expr
	schema *Schema
	Estimates
}

func (n *Values) Schema() *Schema  { return n.schema }
func (n *Values) Children() []Node { return nil }
func (n *Values) Est() *Estimates  { return &n.Estimates }

// FrameBoundKind identifies one end of a window frame.
type FrameBoundKind uint8

const (
	FrameUnboundedPreceding FrameBoundKind = iota
	FramePreceding
	FrameCurrentRow
	FrameFollowing
	FrameUnboundedFollowing
)

// FrameBound is one end of a window frame.
type FrameBound struct {
	Kind   FrameBoundKind
	Offset int64
}

// Frame is a window frame.
type Frame struct {
	Rows  bool // ROWS rather than RANGE
	Start FrameBound
	End   FrameBound
}

// WindowSpec is one window function.
type WindowSpec struct {
	Func        string
	Args        []Expr
	PartitionBy []int
	OrderBy     []SortKey
	Frame       Frame
	Filter      Expr
	Distinct    bool
	Typ         types.Type
	Out         int // output ordinal
}

// Window computes window functions over partitions of the input.
type Window struct {
	Input  Node
	Specs  []WindowSpec
	schema *Schema
	Estimates
}

func (n *Window) Schema() *Schema  { return n.schema }
func (n *Window) Children() []Node { return []Node{n.Input} }
func (n *Window) Est() *Estimates  { return &n.Estimates }

// Materialize evaluates its input once and replays it. Common table
// expressions and uncorrelated subqueries use it.
type Materialize struct {
	Input  Node
	schema *Schema
	Estimates
}

func (n *Materialize) Schema() *Schema  { return n.schema }
func (n *Materialize) Children() []Node { return []Node{n.Input} }
func (n *Materialize) Est() *Estimates  { return &n.Estimates }

// Insert writes the rows produced by Input into a table.
type Insert struct {
	Table     *TableInfo
	Input     Node
	Cols      []int // input column -> table column
	Returning []Expr
	schema    *Schema
	Estimates
}

func (n *Insert) Schema() *Schema  { return n.schema }
func (n *Insert) Children() []Node { return []Node{n.Input} }
func (n *Insert) Est() *Estimates  { return &n.Estimates }

// Assign is one SET clause of an UPDATE.
type Assign struct {
	Col  int // table column
	Expr Expr
}

// Update rewrites the rows produced by Input. The input must expose the row
// identifier and the current values of the table's columns.
type Update struct {
	Table       *TableInfo
	Input       Node
	RIDCol      int
	Assignments []Assign
	Returning   []Expr
	schema      *Schema
	Estimates
}

func (n *Update) Schema() *Schema  { return n.schema }
func (n *Update) Children() []Node { return []Node{n.Input} }
func (n *Update) Est() *Estimates  { return &n.Estimates }

// Delete removes the rows produced by Input.
type Delete struct {
	Table     *TableInfo
	Input     Node
	RIDCol    int
	Returning []Expr
	schema    *Schema
	Estimates
}

func (n *Delete) Schema() *Schema  { return n.schema }
func (n *Delete) Children() []Node { return []Node{n.Input} }
func (n *Delete) Est() *Estimates  { return &n.Estimates }

// Nothing is an empty plan, used by statements that return no rows.
type Nothing struct {
	schema *Schema
	Estimates
}

func (n *Nothing) Schema() *Schema  { return n.schema }
func (n *Nothing) Children() []Node { return nil }
func (n *Nothing) Est() *Estimates  { return &n.Estimates }

// NewSchema builds a schema from column metadata.
func NewSchema(cols []ColMeta) *Schema { return &Schema{Cols: cols} }

// SetSchema replaces a node's schema. It exists for the binder and optimizer.
func SetSchema(n Node, s *Schema) {
	switch x := n.(type) {
	case *Scan:
		x.schema = s
	case *Filter:
		x.schema = s
	case *Project:
		x.schema = s
	case *Join:
		x.schema = s
	case *Aggregate:
		x.schema = s
	case *Sort:
		x.schema = s
	case *Limit:
		x.schema = s
	case *Distinct:
		x.schema = s
	case *SetOp:
		x.schema = s
	case *Values:
		x.schema = s
	case *Window:
		x.schema = s
	case *Materialize:
		x.schema = s
	case *Insert:
		x.schema = s
	case *Update:
		x.schema = s
	case *Delete:
		x.schema = s
	case *Nothing:
		x.schema = s
	}
}

// ---- expression helpers ----

// ColumnsOf lists the input ordinals an expression reads.
func ColumnsOf(e Expr) []int {
	var out []int
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case *Column:
			if !x.Outer {
				out = append(out, x.Ord)
			}
		case *Binary:
			walk(x.Left)
			walk(x.Right)
		case *Unary:
			walk(x.Expr)
		case *Func:
			for _, a := range x.Args {
				walk(a)
			}
		case *Case:
			if x.Operand != nil {
				walk(x.Operand)
			}
			for _, w := range x.Whens {
				walk(w.Cond)
				walk(w.Result)
			}
			if x.Else != nil {
				walk(x.Else)
			}
		case *Cast:
			walk(x.Expr)
		case *IsNull:
			walk(x.Expr)
		case *InList:
			walk(x.Expr)
			for _, i := range x.List {
				walk(i)
			}
		case *Between:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *Like:
			walk(x.Expr)
			walk(x.Pattern)
			if x.Escape != nil {
				walk(x.Escape)
			}
		case *InSub:
			walk(x.Expr)
		}
	}
	walk(e)
	return out
}

// OuterColumnsOf lists the outer-row ordinals an expression reads, which is
// what makes a subquery correlated.
func OuterColumnsOf(e Expr) []int {
	var out []int
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case *Column:
			if x.Outer {
				out = append(out, x.Ord)
			}
		case *Binary:
			walk(x.Left)
			walk(x.Right)
		case *Unary:
			walk(x.Expr)
		case *Func:
			for _, a := range x.Args {
				walk(a)
			}
		case *Case:
			if x.Operand != nil {
				walk(x.Operand)
			}
			for _, w := range x.Whens {
				walk(w.Cond)
				walk(w.Result)
			}
			if x.Else != nil {
				walk(x.Else)
			}
		case *Cast:
			walk(x.Expr)
		case *IsNull:
			walk(x.Expr)
		case *InList:
			walk(x.Expr)
			for _, i := range x.List {
				walk(i)
			}
		case *Between:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *Like:
			walk(x.Expr)
			walk(x.Pattern)
			if x.Escape != nil {
				walk(x.Escape)
			}
		case *InSub:
			walk(x.Expr)
		}
	}
	walk(e)
	return out
}

// HasOuter reports whether an expression reads the outer row.
func HasOuter(e Expr) bool { return len(OuterColumnsOf(e)) > 0 }

// MapExpr rebuilds an expression bottom-up.
func MapExpr(e Expr, fn func(Expr) Expr) Expr {
	switch x := e.(type) {
	case *Binary:
		return fn(&Binary{Op: x.Op, Left: MapExpr(x.Left, fn), Right: MapExpr(x.Right, fn), Typ: x.Typ})
	case *Unary:
		return fn(&Unary{Op: x.Op, Expr: MapExpr(x.Expr, fn), Typ: x.Typ})
	case *Func:
		args := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = MapExpr(a, fn)
		}
		return fn(&Func{Name: x.Name, Args: args, Typ: x.Typ})
	case *Case:
		out := &Case{Typ: x.Typ}
		if x.Operand != nil {
			out.Operand = MapExpr(x.Operand, fn)
		}
		for _, w := range x.Whens {
			out.Whens = append(out.Whens, CaseWhen{Cond: MapExpr(w.Cond, fn), Result: MapExpr(w.Result, fn)})
		}
		if x.Else != nil {
			out.Else = MapExpr(x.Else, fn)
		}
		return fn(out)
	case *Cast:
		return fn(&Cast{Expr: MapExpr(x.Expr, fn), To: x.To})
	case *IsNull:
		return fn(&IsNull{Expr: MapExpr(x.Expr, fn), Not: x.Not})
	case *InList:
		list := make([]Expr, len(x.List))
		for i, item := range x.List {
			list[i] = MapExpr(item, fn)
		}
		return fn(&InList{Expr: MapExpr(x.Expr, fn), List: list, Not: x.Not})
	case *Between:
		return fn(&Between{Expr: MapExpr(x.Expr, fn), Low: MapExpr(x.Low, fn), High: MapExpr(x.High, fn), Not: x.Not})
	case *Like:
		out := &Like{Expr: MapExpr(x.Expr, fn), Pattern: MapExpr(x.Pattern, fn), Not: x.Not, CaseInsensitive: x.CaseInsensitive}
		if x.Escape != nil {
			out.Escape = MapExpr(x.Escape, fn)
		}
		return fn(out)
	}
	return fn(e)
}

// ExprString renders an expression for EXPLAIN.
func ExprString(e Expr) string {
	switch x := e.(type) {
	case *Literal:
		return x.Val.String()
	case *Column:
		if x.Outer {
			return "outer." + x.Name
		}
		return x.Name
	case *Binary:
		return "(" + ExprString(x.Left) + " " + x.Op + " " + ExprString(x.Right) + ")"
	case *Unary:
		return x.Op + " " + ExprString(x.Expr)
	case *Func:
		args := make([]string, len(x.Args))
		for i, a := range x.Args {
			args[i] = ExprString(a)
		}
		return x.Name + "(" + strings.Join(args, ", ") + ")"
	case *Case:
		var sb strings.Builder
		sb.WriteString("CASE")
		if x.Operand != nil {
			sb.WriteString(" " + ExprString(x.Operand))
		}
		for _, w := range x.Whens {
			sb.WriteString(" WHEN " + ExprString(w.Cond) + " THEN " + ExprString(w.Result))
		}
		if x.Else != nil {
			sb.WriteString(" ELSE " + ExprString(x.Else))
		}
		sb.WriteString(" END")
		return sb.String()
	case *Cast:
		return "CAST(" + ExprString(x.Expr) + " AS " + x.To.String() + ")"
	case *IsNull:
		if x.Not {
			return ExprString(x.Expr) + " IS NOT NULL"
		}
		return ExprString(x.Expr) + " IS NULL"
	case *InList:
		items := make([]string, len(x.List))
		for i, item := range x.List {
			items[i] = ExprString(item)
		}
		s := ExprString(x.Expr) + " IN (" + strings.Join(items, ", ") + ")"
		if x.Not {
			return "NOT " + s
		}
		return s
	case *Between:
		s := ExprString(x.Expr) + " BETWEEN " + ExprString(x.Low) + " AND " + ExprString(x.High)
		if x.Not {
			return "NOT " + s
		}
		return s
	case *Like:
		op := " LIKE "
		if x.CaseInsensitive {
			op = " ILIKE "
		}
		s := ExprString(x.Expr) + op + ExprString(x.Pattern)
		if x.Not {
			return "NOT " + s
		}
		return s
	case *ScalarSub:
		return "scalar subquery"
	case *ExistsSub:
		return "EXISTS subquery"
	case *InSub:
		return ExprString(x.Expr) + " IN subquery"
	}
	return fmt.Sprintf("%T", e)
}
