package plan

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Cost model constants. They are deliberately simple: the point is to compare
// plans sensibly, not to predict run time.
const (
	seqPageCost    = 1.0
	randomPageCost = 4.0
	cpuTupleCost   = 0.01
	cpuCompareCost = 0.02
	hashBuildCost  = 0.02
)

// Optimize rewrites a bound plan into a physical plan: it folds constants,
// pushes predicates towards the scans, chooses join order and algorithms,
// picks index access paths and annotates every node with cardinality and cost
// estimates.
func Optimize(n Node) Node {
	n = foldConstants(n)
	n = pushPredicates(n)
	n = reorderJoins(n)
	n = chooseAccessPaths(n, nil)
	n = chooseJoinAlgorithms(n)
	n = chooseSorts(n)
	n = estimate(n)
	return n
}

// ---- constant folding ----

func foldConstants(n Node) Node {
	switch x := n.(type) {
	case *Filter:
		x.Input = foldConstants(x.Input)
		x.Expr = foldExpr(x.Expr)
		if l, ok := x.Expr.(*Literal); ok {
			if !l.Val.IsNull() && !l.Val.AsBool() {
				// The filter rejects everything.
				x.Expr = &Literal{Val: types.Bool(false), Typ: types.TypeBool}
			}
		}
	case *Project:
		x.Input = foldConstants(x.Input)
		for i := range x.Exprs {
			x.Exprs[i] = foldExpr(x.Exprs[i])
		}
	case *Join:
		x.Left = foldConstants(x.Left)
		x.Right = foldConstants(x.Right)
		if x.Cond != nil {
			x.Cond = foldExpr(x.Cond)
		}
	case *Aggregate:
		x.Input = foldConstants(x.Input)
		for i := range x.GroupBy {
			x.GroupBy[i] = foldExpr(x.GroupBy[i])
		}
		for i := range x.Aggs {
			if x.Aggs[i].Arg != nil {
				x.Aggs[i].Arg = foldExpr(x.Aggs[i].Arg)
			}
			if x.Aggs[i].Filter != nil {
				x.Aggs[i].Filter = foldExpr(x.Aggs[i].Filter)
			}
		}
	case *Sort:
		x.Input = foldConstants(x.Input)
	case *Limit:
		x.Input = foldConstants(x.Input)
	case *Distinct:
		x.Input = foldConstants(x.Input)
	case *Window:
		x.Input = foldConstants(x.Input)
		for i := range x.Specs {
			for j := range x.Specs[i].Args {
				x.Specs[i].Args[j] = foldExpr(x.Specs[i].Args[j])
			}
			if x.Specs[i].Filter != nil {
				x.Specs[i].Filter = foldExpr(x.Specs[i].Filter)
			}
		}
	case *SetOp:
		x.Left = foldConstants(x.Left)
		x.Right = foldConstants(x.Right)
	case *Materialize:
		x.Input = foldConstants(x.Input)
	case *RecursiveUnion:
		x.Base = foldConstants(x.Base)
		x.Rec = foldConstants(x.Rec)
	case *Values:
		for i := range x.Rows {
			for j := range x.Rows[i] {
				x.Rows[i][j] = foldExpr(x.Rows[i][j])
			}
		}
	case *Scan:
		if x.Filter != nil {
			x.Filter = foldExpr(x.Filter)
		}
	case *Insert:
		x.Input = foldConstants(x.Input)
		for i := range x.Returning {
			x.Returning[i] = foldExpr(x.Returning[i])
		}
	case *Update:
		x.Input = foldConstants(x.Input)
		for i := range x.Assignments {
			x.Assignments[i].Expr = foldExpr(x.Assignments[i].Expr)
		}
		for i := range x.Returning {
			x.Returning[i] = foldExpr(x.Returning[i])
		}
	case *Delete:
		x.Input = foldConstants(x.Input)
		for i := range x.Returning {
			x.Returning[i] = foldExpr(x.Returning[i])
		}
	}
	// Subqueries inside expressions are plans too.
	n = foldSubplans(n)
	return n
}

func foldSubplans(n Node) Node {
	rewrite := func(e Expr) Expr {
		switch x := e.(type) {
		case *ScalarSub:
			x.Sub = foldConstants(x.Sub)
		case *ExistsSub:
			x.Sub = foldConstants(x.Sub)
		case *InSub:
			x.Sub = foldConstants(x.Sub)
		}
		return e
	}
	return mapExprs(n, rewrite)
}

// mapExprs applies fn to every expression stored in a node.
func mapExprs(n Node, fn func(Expr) Expr) Node {
	switch x := n.(type) {
	case *Filter:
		x.Expr = fn(x.Expr)
	case *Project:
		for i := range x.Exprs {
			x.Exprs[i] = fn(x.Exprs[i])
		}
	case *Join:
		if x.Cond != nil {
			x.Cond = fn(x.Cond)
		}
	case *Aggregate:
		for i := range x.GroupBy {
			x.GroupBy[i] = fn(x.GroupBy[i])
		}
		for i := range x.Aggs {
			if x.Aggs[i].Arg != nil {
				x.Aggs[i].Arg = fn(x.Aggs[i].Arg)
			}
			if x.Aggs[i].Filter != nil {
				x.Aggs[i].Filter = fn(x.Aggs[i].Filter)
			}
		}
	case *Window:
		for i := range x.Specs {
			for j := range x.Specs[i].Args {
				x.Specs[i].Args[j] = fn(x.Specs[i].Args[j])
			}
			if x.Specs[i].Filter != nil {
				x.Specs[i].Filter = fn(x.Specs[i].Filter)
			}
		}
	case *Values:
		for i := range x.Rows {
			for j := range x.Rows[i] {
				x.Rows[i][j] = fn(x.Rows[i][j])
			}
		}
	case *Scan:
		if x.Filter != nil {
			x.Filter = fn(x.Filter)
		}
	case *Insert:
		for i := range x.Returning {
			x.Returning[i] = fn(x.Returning[i])
		}
	case *Update:
		for i := range x.Assignments {
			x.Assignments[i].Expr = fn(x.Assignments[i].Expr)
		}
		for i := range x.Returning {
			x.Returning[i] = fn(x.Returning[i])
		}
	case *Delete:
		for i := range x.Returning {
			x.Returning[i] = fn(x.Returning[i])
		}
	}
	return n
}

// foldExpr evaluates constant sub-expressions and applies a few algebraic
// simplifications.
func foldExpr(e Expr) Expr {
	if e == nil {
		return nil
	}
	switch x := e.(type) {
	case *Binary:
		l, r := foldExpr(x.Left), foldExpr(x.Right)
		if ll, ok := l.(*Literal); ok {
			if rl, ok := r.(*Literal); ok && !ll.Val.IsNull() && !rl.Val.IsNull() {
				if v, err := Eval(&Binary{Op: x.Op, Left: l, Right: r, Typ: x.Typ}, &EvalCtx{}); err == nil {
					return &Literal{Val: v, Typ: x.Typ}
				}
			}
		}
		switch x.Op {
		case "AND":
			if isTrue(l) {
				return r
			}
			if isTrue(r) {
				return l
			}
			if isFalse(l) || isFalse(r) {
				return &Literal{Val: types.Bool(false), Typ: types.TypeBool}
			}
		case "OR":
			if isFalse(l) {
				return r
			}
			if isFalse(r) {
				return l
			}
			if isTrue(l) || isTrue(r) {
				return &Literal{Val: types.Bool(true), Typ: types.TypeBool}
			}
		case "=":
			if sameExpr(l, r) && !nullable(l) {
				return &Literal{Val: types.Bool(true), Typ: types.TypeBool}
			}
		case "<>":
			if sameExpr(l, r) && !nullable(l) {
				return &Literal{Val: types.Bool(false), Typ: types.TypeBool}
			}
		}
		return &Binary{Op: x.Op, Left: l, Right: r, Typ: x.Typ}
	case *Unary:
		inner := foldExpr(x.Expr)
		if ll, ok := inner.(*Literal); ok && !ll.Val.IsNull() {
			if v, err := Eval(&Unary{Op: x.Op, Expr: inner, Typ: x.Typ}, &EvalCtx{}); err == nil {
				return &Literal{Val: v, Typ: x.Typ}
			}
		}
		if x.Op == "NOT" {
			if isTrue(inner) {
				return &Literal{Val: types.Bool(false), Typ: types.TypeBool}
			}
			if isFalse(inner) {
				return &Literal{Val: types.Bool(true), Typ: types.TypeBool}
			}
		}
		return &Unary{Op: x.Op, Expr: inner, Typ: x.Typ}
	case *Func:
		args := make([]Expr, len(x.Args))
		allLit := true
		for i, a := range x.Args {
			args[i] = foldExpr(a)
			if _, ok := args[i].(*Literal); !ok {
				allLit = false
			}
		}
		if allLit && x.Name != "random" && x.Name != "now" && x.Name != "current_timestamp" && x.Name != "current_date" {
			if v, err := Eval(&Func{Name: x.Name, Args: args, Typ: x.Typ}, &EvalCtx{}); err == nil {
				return &Literal{Val: v, Typ: x.Typ}
			}
		}
		return &Func{Name: x.Name, Args: args, Typ: x.Typ}
	case *Cast:
		inner := foldExpr(x.Expr)
		if ll, ok := inner.(*Literal); ok {
			if v, err := types.Coerce(ll.Val, x.To); err == nil {
				return &Literal{Val: v, Typ: x.To}
			}
		}
		return &Cast{Expr: inner, To: x.To}
	case *IsNull:
		inner := foldExpr(x.Expr)
		if ll, ok := inner.(*Literal); ok {
			return &Literal{Val: types.Bool(ll.Val.IsNull() != x.Not), Typ: types.TypeBool}
		}
		return &IsNull{Expr: inner, Not: x.Not}
	case *InList:
		inner := foldExpr(x.Expr)
		list := make([]Expr, len(x.List))
		allLit := true
		for i, item := range x.List {
			list[i] = foldExpr(item)
			if _, ok := list[i].(*Literal); !ok {
				allLit = false
			}
		}
		if _, ok := inner.(*Literal); ok && allLit {
			if v, err := Eval(&InList{Expr: inner, List: list, Not: x.Not}, &EvalCtx{}); err == nil {
				return &Literal{Val: v, Typ: types.TypeBool}
			}
		}
		return &InList{Expr: inner, List: list, Not: x.Not}
	case *Between:
		return &Between{Expr: foldExpr(x.Expr), Low: foldExpr(x.Low), High: foldExpr(x.High), Not: x.Not}
	case *Like:
		out := &Like{Expr: foldExpr(x.Expr), Pattern: foldExpr(x.Pattern), Not: x.Not, CaseInsensitive: x.CaseInsensitive}
		if x.Escape != nil {
			out.Escape = foldExpr(x.Escape)
		}
		return out
	case *Case:
		out := &Case{Typ: x.Typ}
		if x.Operand != nil {
			out.Operand = foldExpr(x.Operand)
		}
		for _, w := range x.Whens {
			out.Whens = append(out.Whens, CaseWhen{Cond: foldExpr(w.Cond), Result: foldExpr(w.Result)})
		}
		if x.Else != nil {
			out.Else = foldExpr(x.Else)
		}
		return out
	}
	return e
}

func isTrue(e Expr) bool {
	l, ok := e.(*Literal)
	return ok && l.Val.T == types.TypeBool && l.Val.I != 0
}

func isFalse(e Expr) bool {
	l, ok := e.(*Literal)
	return ok && l.Val.T == types.TypeBool && l.Val.I == 0
}

func sameExpr(a, b Expr) bool { return ExprString(a) == ExprString(b) }

func nullable(e Expr) bool { return e.Type() == types.TypeNull }

// ---- predicate pushdown ----

// splitConjuncts breaks an expression into its top-level AND terms.
func splitConjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*Binary); ok && b.Op == "AND" {
		return append(splitConjuncts(b.Left), splitConjuncts(b.Right)...)
	}
	return []Expr{e}
}

func conjoinAll(conds []Expr) Expr {
	if len(conds) == 0 {
		return nil
	}
	out := conds[0]
	for _, c := range conds[1:] {
		out = &Binary{Op: "AND", Left: out, Right: c, Typ: types.TypeBool}
	}
	return out
}

// pushPredicates moves filters as close to the scans as possible.
func pushPredicates(n Node) Node {
	switch x := n.(type) {
	case *Filter:
		x.Input = pushPredicates(x.Input)
		conds := splitConjuncts(x.Expr)
		remaining := pushInto(x.Input, conds)
		if len(remaining) == 0 {
			return x.Input
		}
		x.Expr = conjoinAll(remaining)
		return x
	case *Project:
		x.Input = pushPredicates(x.Input)
	case *Join:
		x.Left = pushPredicates(x.Left)
		x.Right = pushPredicates(x.Right)
	case *Aggregate:
		x.Input = pushPredicates(x.Input)
	case *Sort:
		x.Input = pushPredicates(x.Input)
	case *Limit:
		x.Input = pushPredicates(x.Input)
	case *Distinct:
		x.Input = pushPredicates(x.Input)
	case *Window:
		x.Input = pushPredicates(x.Input)
	case *SetOp:
		x.Left = pushPredicates(x.Left)
		x.Right = pushPredicates(x.Right)
	case *Materialize:
		x.Input = pushPredicates(x.Input)
	case *RecursiveUnion:
		x.Base = pushPredicates(x.Base)
		x.Rec = pushPredicates(x.Rec)
	case *Insert:
		x.Input = pushPredicates(x.Input)
	case *Update:
		x.Input = pushPredicates(x.Input)
	case *Delete:
		x.Input = pushPredicates(x.Input)
	}
	return n
}

// pushInto pushes conjuncts into a node, returning those that must stay above.
func pushInto(n Node, conds []Expr) []Expr {
	switch x := n.(type) {
	case *Filter:
		inner := splitConjuncts(x.Expr)
		rest := pushInto(x.Input, append(inner, conds...))
		if len(rest) == 0 {
			return nil
		}
		x.Expr = conjoinAll(rest)
		return nil
	case *Scan:
		// Subqueries must stay above the scan: they are evaluated by the
		// thread that pulls rows, not by the scan's producer.
		var pushable, keep []Expr
		for _, c := range conds {
			if hasSubquery(c) {
				keep = append(keep, c)
			} else {
				pushable = append(pushable, c)
			}
		}
		if len(pushable) > 0 {
			if x.Filter == nil {
				x.Filter = conjoinAll(pushable)
			} else {
				x.Filter = conjoinAll(append(splitConjuncts(x.Filter), pushable...))
			}
		}
		return keep
	case *Project:
		// Substitute the projection into each conjunct, then push what can be
		// expressed over the input.
		var pushable []Expr
		var keep []Expr
		for _, c := range conds {
			if !hasSubquery(c) {
				pushable = append(pushable, substituteProjection(c, x.Exprs))
			} else {
				keep = append(keep, c)
			}
		}
		if len(pushable) == 0 {
			return keep
		}
		rest := pushInto(x.Input, pushable)
		// Expressions that could not be pushed have to be re-expressed over
		// the projection's output.
		if len(rest) > 0 {
			// Rebuild a filter above the projection for anything left; this is
			// rare, so simply keep the original conjuncts.
			for _, r := range rest {
				keep = append(keep, unproject(r, x.Exprs))
			}
		}
		return keep
	case *Join:
		return pushIntoJoin(x, conds)
	case *Aggregate:
		var keep []Expr
		var pushable []Expr
		for _, c := range conds {
			cols := ColumnsOf(c)
			ok := true
			rewritten := c
			for _, ord := range cols {
				if ord >= len(x.GroupBy) {
					ok = false
					break
				}
				rewritten = replaceColumn(rewritten, ord, x.GroupBy[ord])
			}
			if ok && !hasSubquery(c) {
				pushable = append(pushable, rewritten)
			} else {
				keep = append(keep, c)
			}
		}
		if len(pushable) > 0 {
			rest := pushInto(x.Input, pushable)
			for _, r := range rest {
				keep = append(keep, r)
			}
		}
		return keep
	}
	return conds
}

// pushIntoJoin pushes conjuncts below a join, converting an outer join to an
// inner one when a predicate rejects the null-extended side.
func pushIntoJoin(j *Join, conds []Expr) []Expr {
	leftWidth := j.Left.Schema().Len()
	var toLeft, toRight, keep []Expr
	convert := false
	for _, c := range conds {
		cols := ColumnsOf(c)
		if hasSubquery(c) || len(cols) == 0 {
			keep = append(keep, c)
			continue
		}
		onlyLeft, onlyRight := true, true
		for _, ord := range cols {
			if ord >= leftWidth {
				onlyLeft = false
			} else {
				onlyRight = false
			}
		}
		switch {
		case onlyLeft:
			if j.Kind == JoinInner || j.Kind == JoinLeft || j.Kind == JoinSemi || j.Kind == JoinAnti {
				toLeft = append(toLeft, c)
			} else {
				keep = append(keep, c)
			}
		case onlyRight:
			switch j.Kind {
			case JoinInner, JoinSemi, JoinAnti:
				toRight = append(toRight, shiftColumns(c, -leftWidth))
			case JoinLeft:
				// Filtering the null-extended side turns a left join into an
				// inner join, after which the predicate can be pushed.
				if nullRejecting(c) {
					convert = true
					toRight = append(toRight, shiftColumns(c, -leftWidth))
				} else {
					keep = append(keep, c)
				}
			default:
				keep = append(keep, c)
			}
		default:
			keep = append(keep, c)
		}
	}
	if convert && j.Kind == JoinLeft {
		j.Kind = JoinInner
	}
	if len(toLeft) > 0 {
		rest := pushInto(j.Left, toLeft)
		keep = append(keep, rest...)
	}
	if len(toRight) > 0 {
		rest := pushInto(j.Right, toRight)
		// Anything that could not be pushed must be shifted back.
		for _, r := range rest {
			keep = append(keep, shiftColumns(r, leftWidth))
		}
	}
	if len(keep) > 0 {
		if j.Kind == JoinInner {
			// Above an inner join a WHERE predicate and an ON condition are
			// interchangeable, and folding it in lets the join planner see it.
			if j.Cond == nil {
				j.Cond = conjoinAll(keep)
			} else {
				j.Cond = conjoinAll(append(splitConjuncts(j.Cond), keep...))
			}
			return nil
		}
		// Above an outer, semi or anti join the predicate has to stay a
		// filter: as an ON condition it would be applied before the null
		// extension, or before the match test, which changes the result.
		return keep
	}
	return nil
}

// nullRejecting reports whether an expression evaluates to NULL (or false)
// when its columns are NULL, which is what lets an outer join become inner.
func nullRejecting(e Expr) bool {
	switch x := e.(type) {
	case *Binary:
		switch x.Op {
		case "=", "<>", "<", "<=", ">", ">=":
			return true
		case "AND", "OR":
			return nullRejecting(x.Left) && nullRejecting(x.Right)
		}
		return false
	case *IsNull:
		return x.Not
	case *InList:
		return true
	case *Between:
		return true
	case *Like:
		return true
	case *Unary:
		return x.Op == "NOT" && nullRejecting(x.Expr)
	}
	return false
}

func hasSubquery(e Expr) bool {
	found := false
	var walk func(Expr)
	walk = func(e Expr) {
		if found || e == nil {
			return
		}
		switch x := e.(type) {
		case *ScalarSub, *ExistsSub, *InSub:
			found = true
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
			walk(x.Operand)
			for _, w := range x.Whens {
				walk(w.Cond)
				walk(w.Result)
			}
			walk(x.Else)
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
			walk(x.Escape)
		}
	}
	walk(e)
	return found
}

// substituteProjection replaces references to the projection's output with
// the expressions that produce them.
func substituteProjection(e Expr, exprs []Expr) Expr {
	return MapExpr(e, func(x Expr) Expr {
		if c, ok := x.(*Column); ok && !c.Outer && c.Ord >= 0 && c.Ord < len(exprs) {
			return exprs[c.Ord]
		}
		return x
	})
}

// unproject is the inverse of substituteProjection for expressions that could
// not be pushed: it replaces a matching sub-expression with a reference to
// the projection's output.
func unproject(e Expr, exprs []Expr) Expr {
	target := ExprString(e)
	for i, ex := range exprs {
		if ExprString(ex) == target {
			return &Column{Ord: i, Typ: ex.Type(), Name: fmt.Sprintf("col%d", i)}
		}
	}
	return e
}

func replaceColumn(e Expr, ord int, with Expr) Expr {
	return MapExpr(e, func(x Expr) Expr {
		if c, ok := x.(*Column); ok && !c.Outer && c.Ord == ord {
			return with
		}
		return x
	})
}

func shiftColumns(e Expr, by int) Expr {
	return MapExpr(e, func(x Expr) Expr {
		if c, ok := x.(*Column); ok && !c.Outer {
			cp := *c
			cp.Ord += by
			return &cp
		}
		return x
	})
}

// ---- join reordering ----

const maxJoinRelations = 10

// reorderJoins rebuilds groups of inner joins using dynamic programming over
// the estimated cardinalities, the way System R did.
func reorderJoins(n Node) Node {
	switch x := n.(type) {
	case *Join:
		x.Left = reorderJoins(x.Left)
		x.Right = reorderJoins(x.Right)
		if x.Kind == JoinInner {
			if best := optimizeJoinGroup(x); best != nil {
				return best
			}
		}
		return x
	case *Filter:
		x.Input = reorderJoins(x.Input)
	case *Project:
		x.Input = reorderJoins(x.Input)
	case *Aggregate:
		x.Input = reorderJoins(x.Input)
	case *Sort:
		x.Input = reorderJoins(x.Input)
	case *Limit:
		x.Input = reorderJoins(x.Input)
	case *Distinct:
		x.Input = reorderJoins(x.Input)
	case *Window:
		x.Input = reorderJoins(x.Input)
	case *SetOp:
		x.Left = reorderJoins(x.Left)
		x.Right = reorderJoins(x.Right)
	case *Materialize:
		x.Input = reorderJoins(x.Input)
	case *Insert:
		x.Input = reorderJoins(x.Input)
	case *Update:
		x.Input = reorderJoins(x.Input)
	case *Delete:
		x.Input = reorderJoins(x.Input)
	}
	return n
}

type joinLeaf struct {
	node  Node
	width int
	start int // offset of this leaf in the group's flat layout
	rows  float64
}

// optimizeJoinGroup reorders a tree of inner joins. It returns nil when the
// group is too large or has nothing to gain.
func optimizeJoinGroup(root *Join) Node {
	var leaves []*joinLeaf
	var conds []Expr
	width := 0
	var collect func(Node, int) bool
	collect = func(n Node, offset int) bool {
		j, ok := n.(*Join)
		if !ok || j.Kind != JoinInner {
			leaves = append(leaves, &joinLeaf{node: n, width: n.Schema().Len(), start: offset})
			return true
		}
		if !collect(j.Left, offset) {
			return false
		}
		if !collect(j.Right, offset+j.Left.Schema().Len()) {
			return false
		}
		conds = append(conds, splitConjuncts(j.Cond)...)
		return true
	}
	if !collect(root, 0) {
		return nil
	}
	_ = width
	if len(leaves) < 2 || len(leaves) > maxJoinRelations {
		return nil
	}
	for _, l := range leaves {
		l.rows = estimateRows(l.node)
	}

	// owner maps a flat ordinal to the leaf that produces it.
	owner := make([]int, root.Schema().Len())
	for i, l := range leaves {
		for k := 0; k < l.width; k++ {
			owner[l.start+k] = i
		}
	}

	n := len(leaves)
	type best struct {
		cost float64
		rows float64
		tree Node
		// starts maps leaf index to its offset in the tree's row.
		starts []int
	}
	full := 1 << n
	bestOf := make([]*best, full)
	for i := 0; i < n; i++ {
		starts := make([]int, n)
		starts[i] = 0
		bestOf[1<<i] = &best{cost: 0, rows: leaves[i].rows, tree: leaves[i].node, starts: starts}
	}

	// applicable returns the conjuncts that connect two leaf sets.
	applicable := func(a, b int) []Expr {
		var out []Expr
		for _, c := range conds {
			touchesA, touchesB := false, false
			ok := true
			for _, ord := range ColumnsOf(c) {
				if ord < 0 || ord >= len(owner) {
					ok = false
					break
				}
				if a&(1<<owner[ord]) != 0 {
					touchesA = true
				}
				if b&(1<<owner[ord]) != 0 {
					touchesB = true
				}
			}
			if ok && touchesA && touchesB {
				out = append(out, c)
			}
		}
		return out
	}

	for mask := 1; mask < full; mask++ {
		if bestOf[mask] != nil && mask&(mask-1) == 0 {
			continue // single leaf
		}
		var bestPlan *best
		// Try every way of removing one leaf from the mask (left-deep trees).
		for i := 0; i < n; i++ {
			if mask&(1<<i) == 0 {
				continue
			}
			rest := mask &^ (1 << i)
			prev := bestOf[rest]
			if prev == nil {
				continue
			}
			conn := applicable(rest, 1<<i)
			rows := joinCardinality(prev.rows, leaves[i].rows, conn, leaves, owner, rest, 1<<i)
			cost := prev.cost + prev.rows*leaves[i].rows*hashBuildCost + rows*cpuTupleCost
			if rows < 1 {
				rows = 1
			}
			if bestPlan == nil || cost < bestPlan.cost {
				starts := make([]int, n)
				copy(starts, prev.starts)
				starts[i] = prev.tree.Schema().Len()
				tree := &Join{
					Left:   prev.tree,
					Right:  leaves[i].node,
					Kind:   JoinInner,
					schema: &Schema{Cols: append(append([]ColMeta(nil), prev.tree.Schema().Cols...), leaves[i].node.Schema().Cols...)},
				}
				// Rewrite the connecting conjuncts into the new layout.
				var rewritten []Expr
				for _, c := range conn {
					rewritten = append(rewritten, remapOrdinals(c, owner, leaves, starts))
				}
				tree.Cond = conjoinAll(rewritten)
				bestPlan = &best{cost: cost, rows: rows, tree: tree, starts: starts}
			}
		}
		bestOf[mask] = bestPlan
	}
	final := bestOf[full-1]
	if final == nil {
		return nil
	}
	// Reordering permutes the columns, so a projection restores the original
	// order and every expression above the group keeps working.
	orig := root.Schema()
	newOrd := make([]int, orig.Len())
	identity := true
	for li, l := range leaves {
		for r := 0; r < l.width; r++ {
			newOrd[l.start+r] = final.starts[li] + r
			if newOrd[l.start+r] != l.start+r {
				identity = false
			}
		}
	}
	if identity {
		return final.tree
	}
	exprs := make([]Expr, orig.Len())
	for i, ord := range newOrd {
		exprs[i] = &Column{Ord: ord, Typ: orig.Cols[i].Type, Name: orig.Cols[i].Name}
	}
	return &Project{Input: final.tree, Exprs: exprs, Visible: len(exprs), schema: orig}
}

// remapOrdinals rewrites column references from the group's flat layout into
// the layout of a reordered tree.
func remapOrdinals(e Expr, owner []int, leaves []*joinLeaf, starts []int) Expr {
	return MapExpr(e, func(x Expr) Expr {
		c, ok := x.(*Column)
		if !ok || c.Outer || c.Ord < 0 || c.Ord >= len(owner) {
			return x
		}
		li := owner[c.Ord]
		cp := *c
		cp.Ord = starts[li] + (c.Ord - leaves[li].start)
		return &cp
	})
}

func joinCardinality(leftRows, rightRows float64, conn []Expr, leaves []*joinLeaf, owner []int, a, b int) float64 {
	rows := leftRows * rightRows
	for _, c := range conn {
		eq, ok := c.(*Binary)
		if !ok || eq.Op != "=" {
			continue
		}
		lc, lok := eq.Left.(*Column)
		rc, rok := eq.Right.(*Column)
		if !lok || !rok || lc.Outer || rc.Outer {
			continue
		}
		ndv := func(ord int) float64 {
			if ord < 0 || ord >= len(owner) {
				return 10
			}
			li := owner[ord]
			col := ord - leaves[li].start
			if s, ok := leaves[li].node.(*Scan); ok {
				return ndvOf(s, col)
			}
			return 10
		}
		l, r := ndv(lc.Ord), ndv(rc.Ord)
		m := math.Max(l, r)
		if m < 1 {
			m = 1
		}
		rows = rows / m
	}
	if rows < 1 {
		rows = 1
	}
	return rows
}

// ---- access paths ----

// chooseAccessPaths picks an index for each scan that has a filter, and
// notices when an index already provides the order a sort needs.
func chooseAccessPaths(n Node, sortKeys []SortKey) Node {
	switch x := n.(type) {
	case *Scan:
		if x.Index == nil {
			x.Index = pickIndex(x)
		}
		if sortKeys != nil && x.Index != nil {
			x.Ordered = indexProvidesOrder(x, sortKeys)
		}
		return x
	case *Filter:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Project:
		x.Input = chooseAccessPaths(x.Input, sortKeysFor(x, sortKeys))
	case *Join:
		x.Left = chooseAccessPaths(x.Left, nil)
		x.Right = chooseAccessPaths(x.Right, nil)
	case *Aggregate:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Sort:
		x.Input = chooseAccessPaths(x.Input, x.Keys)
	case *Limit:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Distinct:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Window:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *SetOp:
		x.Left = chooseAccessPaths(x.Left, nil)
		x.Right = chooseAccessPaths(x.Right, nil)
	case *Materialize:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *RecursiveUnion:
		x.Base = chooseAccessPaths(x.Base, nil)
		x.Rec = chooseAccessPaths(x.Rec, nil)
	case *Insert:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Update:
		x.Input = chooseAccessPaths(x.Input, nil)
	case *Delete:
		x.Input = chooseAccessPaths(x.Input, nil)
	}
	return n
}

func ndvOf(s *Scan, col int) float64 {
	if s.Table.Stats != nil && s.Table.Stats.Analyzed && col < len(s.Table.Stats.NDV) {
		if v := s.Table.Stats.NDV[col]; v > 0 {
			return v
		}
	}
	rows := s.Table.Rows
	if rows < 2 {
		return 1
	}
	return math.Max(2, math.Sqrt(rows))
}

// constValue evaluates an expression that does not depend on any row.
func constValue(e Expr) (types.Value, bool) {
	if e == nil || len(ColumnsOf(e)) > 0 || HasOuter(e) || hasSubquery(e) {
		return types.Value{}, false
	}
	v, err := Eval(e, &EvalCtx{})
	if err != nil {
		return types.Value{}, false
	}
	return v, true
}

// pickIndex chooses the cheapest index scan for a scan's filter, or nil for a
// sequential scan.
func pickIndex(s *Scan) *IndexScan {
	if s.Filter == nil || len(s.Table.Indexes) == 0 {
		return nil
	}
	conds := splitConjuncts(s.Filter)
	// Equality and range predicates per column.
	eq := map[int]Expr{}
	ranges := map[int][]*rangePred{}
	for _, c := range conds {
		b, ok := c.(*Binary)
		if !ok {
			continue
		}
		var col *Column
		var other Expr
		switch b.Op {
		case "=":
			if l, ok := b.Left.(*Column); ok && !l.Outer {
				col, other = l, b.Right
			} else if r, ok := b.Right.(*Column); ok && !r.Outer {
				col, other = r, b.Left
			}
			if col != nil {
				if _, ok := constValue(other); ok {
					if _, dup := eq[col.Ord]; !dup {
						eq[col.Ord] = other
					}
				}
			}
		case "<", "<=", ">", ">=":
			var isLower bool
			if l, ok := b.Left.(*Column); ok && !l.Outer {
				col, other = l, b.Right
				isLower = b.Op == ">" || b.Op == ">="
			} else if r, ok := b.Right.(*Column); ok && !r.Outer {
				col, other = r, b.Left
				isLower = b.Op == "<" || b.Op == "<="
			}
			if col != nil {
				if _, ok := constValue(other); ok {
					ranges[col.Ord] = append(ranges[col.Ord], &rangePred{isLower: isLower, inclusive: b.Op == "<=" || b.Op == ">=", value: other})
				}
			}
		}
	}
	if len(eq) == 0 && len(ranges) == 0 {
		return nil
	}

	var best *IndexScan
	bestCost := math.Inf(1)
	for _, idx := range s.Table.Indexes {
		cand := &IndexScan{Index: idx}
		sel := 1.0
		used := map[int]bool{}
		for _, col := range idx.Cols {
			v, ok := eq[col]
			if !ok {
				break
			}
			cand.EqValues = append(cand.EqValues, v)
			used[col] = true
			sel *= 1.0 / ndvOf(s, col)
		}
		if len(cand.EqValues) < len(idx.Cols) {
			next := idx.Cols[len(cand.EqValues)]
			for _, r := range ranges[next] {
				used[next] = true
				if r.isLower {
					if !cand.HasLower {
						cand.HasLower, cand.Lower, cand.LowerIncl = true, r.value, r.inclusive
					}
				} else if !cand.HasUpper {
					cand.HasUpper, cand.Upper, cand.UpperIncl = true, r.value, r.inclusive
				}
			}
			if cand.HasLower || cand.HasUpper {
				sel *= 0.3
			}
		}
		if len(cand.EqValues) == 0 && !cand.HasLower && !cand.HasUpper {
			continue
		}
		// Residual: conjuncts not fully covered by the index bounds.
		var residual []Expr
		for _, c := range conds {
			covered := true
			for _, ord := range ColumnsOf(c) {
				if !used[ord] {
					covered = false
					break
				}
			}
			if !covered {
				residual = append(residual, c)
			}
		}
		cand.Residual = conjoinAll(residual)
		cand.Selectivity = sel

		rows := math.Max(1, s.Table.Rows*sel)
		height := 1.0
		if s.Table.Pages > 1 {
			height = math.Max(1, math.Log2(s.Table.Pages))
		}
		cost := height*randomPageCost + rows*cpuTupleCost
		if len(cand.EqValues) == len(idx.Cols) && idx.Unique {
			cost = height * randomPageCost
		}
		if cost < bestCost {
			best, bestCost = cand, cost
		}
	}
	return best
}

type rangePred struct {
	isLower   bool
	inclusive bool
	value     Expr
}

// indexProvidesOrder reports whether the chosen index delivers rows in the
// order the sort keys ask for.
func indexProvidesOrder(s *Scan, keys []SortKey) bool {
	if s.Index == nil || len(keys) == 0 {
		return false
	}
	idx := s.Index.Index
	eqCols := map[int]bool{}
	for i := range s.Index.EqValues {
		eqCols[idx.Cols[i]] = true
	}
	pos := 0
	for pos < len(idx.Cols) && eqCols[idx.Cols[pos]] {
		pos++
	}
	if pos >= len(idx.Cols) {
		return false
	}
	// The first non-equality index column must match the first sort key.
	if keys[0].Ord != idx.Cols[pos] {
		return false
	}
	// A descending sort needs a reverse scan; the executor supports it.
	if len(keys) > 1 {
		if pos+1 >= len(idx.Cols) || keys[1].Ord != idx.Cols[pos+1] {
			return false
		}
	}
	return true
}

// ---- join algorithms ----

func chooseJoinAlgorithms(n Node) Node {
	switch x := n.(type) {
	case *Join:
		x.Left = chooseJoinAlgorithms(x.Left)
		x.Right = chooseJoinAlgorithms(x.Right)
		x.Keys = equiKeys(x.Cond, x.Left.Schema().Len())
		x.Algo = AlgoNestedLoop
		if len(x.Keys) > 0 && (x.Kind == JoinInner || x.Kind == JoinLeft || x.Kind == JoinRight || x.Kind == JoinFull ||
			x.Kind == JoinSemi || x.Kind == JoinAnti) {
			x.Algo = AlgoHash
			if x.Kind == JoinFull {
				x.Algo = AlgoHash
			}
		}
		if x.Kind == JoinInner || x.Kind == JoinLeft || x.Kind == JoinSemi || x.Kind == JoinAnti {
			if probe := indexProbeFor(x); probe != nil {
				x.Algo = AlgoIndexNestedLoop
				x.Probe = probe
			}
		}
		return x
	case *Filter:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Project:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Aggregate:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Sort:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Limit:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Distinct:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Window:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *SetOp:
		x.Left = chooseJoinAlgorithms(x.Left)
		x.Right = chooseJoinAlgorithms(x.Right)
	case *Materialize:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *RecursiveUnion:
		x.Base = chooseJoinAlgorithms(x.Base)
		x.Rec = chooseJoinAlgorithms(x.Rec)
	case *Insert:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Update:
		x.Input = chooseJoinAlgorithms(x.Input)
	case *Delete:
		x.Input = chooseJoinAlgorithms(x.Input)
	}
	return n
}

// equiKeys extracts the equality pairs of a join condition.
func equiKeys(cond Expr, leftWidth int) []JoinKey {
	var keys []JoinKey
	for _, c := range splitConjuncts(cond) {
		b, ok := c.(*Binary)
		if !ok || b.Op != "=" {
			continue
		}
		l, lok := b.Left.(*Column)
		r, rok := b.Right.(*Column)
		if !lok || !rok || l.Outer || r.Outer {
			continue
		}
		switch {
		case l.Ord < leftWidth && r.Ord >= leftWidth:
			keys = append(keys, JoinKey{Left: l.Ord, Right: r.Ord - leftWidth})
		case r.Ord < leftWidth && l.Ord >= leftWidth:
			keys = append(keys, JoinKey{Left: r.Ord, Right: l.Ord - leftWidth})
		}
	}
	return keys
}

// indexProbeFor builds an index nested loop probe when the right side is a
// base table with an index on the join key.
func indexProbeFor(j *Join) *Scan {
	scan, ok := j.Right.(*Scan)
	if !ok || len(j.Keys) == 0 || len(scan.Table.Indexes) == 0 {
		return nil
	}
	for _, idx := range scan.Table.Indexes {
		// The index must start with the first join key column.
		if idx.Cols[0] != j.Keys[0].Right {
			continue
		}
		// A filter on the right side becomes the probe's residual predicate.
		probe := &Scan{Table: scan.Table, Alias: scan.Alias, WithRID: scan.WithRID, schema: scan.schema}
		is := &IndexScan{Index: idx}
		for _, k := range j.Keys {
			is.EqValues = append(is.EqValues, &Column{Ord: k.Left, Typ: types.TypeNull, Name: "outer", Outer: true})
		}
		is.Residual = scan.Filter
		probe.Index = is
		return probe
	}
	return nil
}

// ---- sorts ----

func chooseSorts(n Node) Node {
	switch x := n.(type) {
	case *Limit:
		x.Input = chooseSorts(x.Input)
		// LIMIT over ORDER BY becomes a bounded sort.
		if s, ok := x.Input.(*Sort); ok && x.Offset == 0 && x.Count > 0 {
			s.TopN = x.Count
		}
		return x
	case *Sort:
		x.Input = chooseSorts(x.Input)
		// An index may already deliver the required order.
		if providesOrder(x.Input, x.Keys) {
			return x.Input
		}
		return x
	case *Aggregate:
		x.Input = chooseSorts(x.Input)
		x.Sorted = groupKeysSorted(x)
		return x
	case *Distinct:
		x.Input = chooseSorts(x.Input)
		return x
	case *Filter:
		x.Input = chooseSorts(x.Input)
	case *Project:
		x.Input = chooseSorts(x.Input)
	case *Join:
		x.Left = chooseSorts(x.Left)
		x.Right = chooseSorts(x.Right)
	case *Window:
		x.Input = chooseSorts(x.Input)
	case *SetOp:
		x.Left = chooseSorts(x.Left)
		x.Right = chooseSorts(x.Right)
	case *Materialize:
		x.Input = chooseSorts(x.Input)
	case *RecursiveUnion:
		x.Base = chooseSorts(x.Base)
		x.Rec = chooseSorts(x.Rec)
	case *Insert:
		x.Input = chooseSorts(x.Input)
	case *Update:
		x.Input = chooseSorts(x.Input)
	case *Delete:
		x.Input = chooseSorts(x.Input)
	}
	return n
}

// sortKeysFor maps sort keys through a projection, so that an index scan
// underneath can be asked for the order the sort needs. It returns nil when a
// key is not a plain column reference.
func sortKeysFor(n Node, keys []SortKey) []SortKey {
	if keys == nil {
		return nil
	}
	p, ok := n.(*Project)
	if !ok {
		return keys
	}
	out := make([]SortKey, 0, len(keys))
	for _, k := range keys {
		if k.Ord < 0 || k.Ord >= len(p.Exprs) {
			return nil
		}
		c, ok := p.Exprs[k.Ord].(*Column)
		if !ok || c.Outer {
			return nil
		}
		nk := k
		nk.Ord = c.Ord
		out = append(out, nk)
	}
	return sortKeysFor(p.Input, out)
}

// providesOrder reports whether a node produces rows already sorted by keys.
func providesOrder(n Node, keys []SortKey) bool {
	switch x := n.(type) {
	case *Scan:
		return x.Ordered
	case *Project:
		mapped := sortKeysFor(x, keys)
		return mapped != nil && providesOrder(x.Input, mapped)
	}
	return false
}

func groupKeysSorted(a *Aggregate) bool {
	if len(a.GroupBy) == 0 {
		return false
	}
	s, ok := a.Input.(*Sort)
	if !ok {
		return false
	}
	if len(s.Keys) != len(a.GroupBy) {
		return false
	}
	for i, g := range a.GroupBy {
		cols := ColumnsOf(g)
		if len(cols) != 1 || cols[0] != s.Keys[i].Ord {
			return false
		}
	}
	return true
}

// ---- cardinality and cost ----

func estimateRows(n Node) float64 {
	switch x := n.(type) {
	case *Scan:
		return scanRows(x)
	case *Filter:
		return math.Max(1, estimateRows(x.Input)*selectivity(x.Expr, x.Input))
	case *Project:
		return estimateRows(x.Input)
	case *Join:
		l, r := estimateRows(x.Left), estimateRows(x.Right)
		if x.Kind == JoinSemi || x.Kind == JoinAnti {
			return math.Max(1, l*0.5)
		}
		return math.Max(1, l*r*joinSelectivity(x))
	case *Aggregate:
		in := estimateRows(x.Input)
		if len(x.GroupBy) == 0 {
			return 1
		}
		ndv := 1.0
		for _, g := range x.GroupBy {
			ndv *= float64(len(ColumnsOf(g)))
			ndv = math.Min(ndv, math.Max(1, in/2))
		}
		return math.Max(1, math.Min(in, ndv*10))
	case *Sort:
		return estimateRows(x.Input)
	case *Limit:
		in := estimateRows(x.Input)
		if float64(x.Count) < in {
			return float64(x.Count)
		}
		return in
	case *Distinct:
		return math.Max(1, estimateRows(x.Input)*0.7)
	case *Window:
		return estimateRows(x.Input)
	case *SetOp:
		l, r := estimateRows(x.Left), estimateRows(x.Right)
		switch x.Op {
		case SetUnionAll:
			return l + r
		case SetUnion:
			return l + r
		default:
			return math.Max(1, math.Min(l, r))
		}
	case *Values:
		return float64(len(x.Rows))
	case *Materialize:
		return estimateRows(x.Input)
	case *RecursiveUnion:
		return estimateRows(x.Base) * 4
	}
	return 1
}

func scanRows(s *Scan) float64 {
	rows := s.Table.Rows
	if s.Index != nil {
		rows *= s.Index.Selectivity
	}
	if s.Filter != nil {
		rows *= selectivity(s.Filter, nil)
	}
	return math.Max(1, rows)
}

func joinSelectivity(j *Join) float64 {
	sel := 1.0
	for range j.Keys {
		sel *= 0.1
	}
	if len(j.Keys) == 0 && j.Cond != nil {
		sel = 0.5
	}
	return sel
}

func selectivity(e Expr, input Node) float64 {
	switch x := e.(type) {
	case *Binary:
		switch x.Op {
		case "AND":
			return selectivity(x.Left, input) * selectivity(x.Right, input)
		case "OR":
			return math.Min(1, selectivity(x.Left, input)+selectivity(x.Right, input))
		case "=":
			return 1.0 / math.Max(2, ndvOfExpr(x.Left, input))
		case "<", "<=", ">", ">=":
			return 0.3
		case "<>":
			return 0.9
		}
	case *IsNull:
		return 0.05
	case *InList:
		return math.Min(1, 0.1*float64(len(x.List)))
	case *Between:
		return 0.3
	case *Like:
		return 0.2
	case *Unary:
		if x.Op == "NOT" {
			return 1 - selectivity(x.Expr, input)
		}
	case *Literal:
		if x.Val.T == types.TypeBool {
			if x.Val.I != 0 {
				return 1
			}
			return 0
		}
	}
	return 0.5
}

func ndvOfExpr(e Expr, input Node) float64 {
	c, ok := e.(*Column)
	if !ok {
		return 10
	}
	if s, ok := input.(*Scan); ok {
		return ndvOf(s, c.Ord)
	}
	return 10
}

func estimate(n Node) Node {
	for _, c := range n.Children() {
		estimate(c)
	}
	rows := estimateRows(n)
	est := n.Est()
	est.Rows = rows
	est.Cost = localCost(n) + childCost(n)
	return n
}

func childCost(n Node) float64 {
	total := 0.0
	for _, c := range n.Children() {
		total += c.Est().Cost
	}
	return total
}

func localCost(n Node) float64 {
	switch x := n.(type) {
	case *Scan:
		if x.Index != nil {
			return x.Est().Rows*cpuTupleCost + 2
		}
		return x.Table.Pages*seqPageCost + x.Table.Rows*cpuTupleCost
	case *Filter:
		return x.Est().Rows * cpuCompareCost
	case *Project:
		return x.Est().Rows * cpuTupleCost
	case *Join:
		l, r := estimateRows(x.Left), estimateRows(x.Right)
		switch x.Algo {
		case AlgoHash:
			return (l + r) * hashBuildCost
		case AlgoIndexNestedLoop:
			return l * 5
		default:
			return l * r * cpuCompareCost
		}
	case *Aggregate:
		return estimateRows(x.Input) * hashBuildCost
	case *Sort:
		in := estimateRows(x.Input)
		if in < 2 {
			return in
		}
		return in * math.Log2(in) * cpuCompareCost
	case *Distinct:
		return estimateRows(x.Input) * hashBuildCost
	case *Window:
		in := estimateRows(x.Input)
		return in * math.Log2(math.Max(2, in)) * cpuCompareCost
	}
	return 0
}

// ---- EXPLAIN ----

// Explain renders a plan tree for EXPLAIN output.
func Explain(n Node) string {
	var sb strings.Builder
	var walk func(Node, string, bool)
	walk = func(n Node, prefix string, last bool) {
		if n == nil {
			return
		}
		branch := "├─ "
		if last {
			branch = "└─ "
		}
		sb.WriteString(prefix + branch + describe(n) + "\n")
		childPrefix := prefix
		if last {
			childPrefix += "   "
		} else {
			childPrefix += "│  "
		}
		children := n.Children()
		for i, c := range children {
			walk(c, childPrefix, i == len(children)-1)
		}
	}
	walk(n, "", true)
	return sb.String()
}

func describe(n Node) string {
	est := n.Est()
	suffix := fmt.Sprintf("  (rows=%.0f cost=%.2f)", est.Rows, est.Cost)
	switch x := n.(type) {
	case *Scan:
		name := x.Table.Name
		if x.Alias != "" && x.Alias != x.Table.Name {
			name += " AS " + x.Alias
		}
		kind := "Seq Scan on " + name
		if x.Index != nil {
			kind = "Index Scan on " + name + " using " + x.Index.Index.Name
			var parts []string
			if len(x.Index.EqValues) > 0 {
				var vals []string
				for _, v := range x.Index.EqValues {
					vals = append(vals, ExprString(v))
				}
				parts = append(parts, "eq("+strings.Join(vals, ", ")+")")
			}
			if x.Index.HasLower {
				parts = append(parts, "lo("+ExprString(x.Index.Lower)+")")
			}
			if x.Index.HasUpper {
				parts = append(parts, "hi("+ExprString(x.Index.Upper)+")")
			}
			if len(parts) > 0 {
				kind += " " + strings.Join(parts, " ")
			}
		}
		if x.Filter != nil {
			kind += "  filter: " + ExprString(x.Filter)
		}
		if x.Ordered {
			kind += "  [ordered]"
		}
		return kind + suffix
	case *Filter:
		return "Filter: " + ExprString(x.Expr) + suffix
	case *Project:
		var parts []string
		for i, e := range x.Exprs {
			if i == x.Visible {
				parts = append(parts, "...")
			}
			parts = append(parts, ExprString(e))
		}
		return "Project: " + strings.Join(parts, ", ") + suffix
	case *Join:
		s := x.Kind.String() + " " + x.Algo.String() + " join"
		if x.Cond != nil {
			s += "  on: " + ExprString(x.Cond)
		}
		return s + suffix
	case *Aggregate:
		var parts []string
		for _, g := range x.GroupBy {
			parts = append(parts, ExprString(g))
		}
		for _, a := range x.Aggs {
			s := a.Name + "("
			if a.Distinct {
				s += "DISTINCT "
			}
			if a.Arg == nil {
				s += "*"
			} else {
				s += ExprString(a.Arg)
			}
			s += ")"
			parts = append(parts, s)
		}
		algo := "HashAggregate"
		if x.Sorted {
			algo = "SortedAggregate"
		}
		return algo + ": " + strings.Join(parts, ", ") + suffix
	case *Sort:
		var parts []string
		for _, k := range x.Keys {
			dir := "asc"
			if k.Desc {
				dir = "desc"
			}
			parts = append(parts, fmt.Sprintf("#%d %s", k.Ord, dir))
		}
		if x.TopN > 0 {
			return fmt.Sprintf("Top-N Sort (limit %d): %s", x.TopN, strings.Join(parts, ", ")) + suffix
		}
		return "Sort: " + strings.Join(parts, ", ") + suffix
	case *Limit:
		return fmt.Sprintf("Limit: count=%d offset=%d", x.Count, x.Offset) + suffix
	case *Distinct:
		return "Distinct" + suffix
	case *SetOp:
		return x.Op.String() + suffix
	case *Values:
		return fmt.Sprintf("Values (%d rows)", len(x.Rows)) + suffix
	case *Window:
		var parts []string
		for _, w := range x.Specs {
			parts = append(parts, w.Func)
		}
		return "Window: " + strings.Join(parts, ", ") + suffix
	case *Materialize:
		return "Materialize" + suffix
	case *RecursiveUnion:
		return "RecursiveUnion" + suffix
	case *Insert:
		return "Insert on " + x.Table.Name + suffix
	case *Update:
		return "Update on " + x.Table.Name + suffix
	case *Delete:
		return "Delete on " + x.Table.Name + suffix
	case *WorkingTable:
		return "Working Table" + suffix
	case *Nothing:
		return "Nothing" + suffix
	}
	return fmt.Sprintf("%T", n) + suffix
}

// sortStrings is a tiny helper used by tests.
func sortStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}
