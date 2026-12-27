package plan

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Expr is a bound, type-checked expression.
type Expr interface {
	Type() types.Type
}

// Literal is a constant.
type Literal struct {
	Val types.Value
	Typ types.Type
}

func (l *Literal) Type() types.Type { return l.Typ }

// Column reads a slot of the input row, or of the outer row when Outer is set
// (which is how correlated subqueries reach their enclosing query).
type Column struct {
	Ord   int
	Typ   types.Type
	Name  string
	Outer bool
}

func (c *Column) Type() types.Type { return c.Typ }

// Binary applies an infix operator.
type Binary struct {
	Op          string
	Left, Right Expr
	Typ         types.Type
}

func (b *Binary) Type() types.Type { return b.Typ }

// Unary applies a prefix operator (NOT, -).
type Unary struct {
	Op   string
	Expr Expr
	Typ  types.Type
}

func (u *Unary) Type() types.Type { return u.Typ }

// Func is a scalar function call.
type Func struct {
	Name string
	Args []Expr
	Typ  types.Type
}

func (f *Func) Type() types.Type { return f.Typ }

// CaseWhen is one WHEN/THEN pair.
type CaseWhen struct{ Cond, Result Expr }

// Case is a CASE expression.
type Case struct {
	Operand Expr
	Whens   []CaseWhen
	Else    Expr
	Typ     types.Type
}

func (c *Case) Type() types.Type { return c.Typ }

// Cast converts a value to another type.
type Cast struct {
	Expr Expr
	To   types.Type
}

func (c *Cast) Type() types.Type { return c.To }

// IsNull is IS [NOT] NULL.
type IsNull struct {
	Expr Expr
	Not  bool
}

func (*IsNull) Type() types.Type { return types.TypeBool }

// InList is IN (v1, v2, ...).
type InList struct {
	Expr Expr
	List []Expr
	Not  bool
}

func (*InList) Type() types.Type { return types.TypeBool }

// Between is BETWEEN low AND high.
type Between struct {
	Expr, Low, High Expr
	Not             bool
}

func (*Between) Type() types.Type { return types.TypeBool }

// Like is LIKE or ILIKE.
type Like struct {
	Expr, Pattern, Escape Expr
	Not                   bool
	CaseInsensitive       bool
}

func (*Like) Type() types.Type { return types.TypeBool }

// ScalarSub is a scalar subquery.
type ScalarSub struct {
	Sub        Node
	Correlated bool
	Typ        types.Type
}

func (s *ScalarSub) Type() types.Type { return s.Typ }

// ExistsSub is [NOT] EXISTS (subquery).
type ExistsSub struct {
	Sub        Node
	Correlated bool
	Not        bool
}

func (*ExistsSub) Type() types.Type { return types.TypeBool }

// InSub is [NOT] IN (subquery).
type InSub struct {
	Expr       Expr
	Sub        Node
	Correlated bool
	Not        bool
}

func (*InSub) Type() types.Type { return types.TypeBool }

// SubqueryRunner evaluates subqueries on behalf of expression evaluation.
// The executor implements it; uncorrelated subqueries are evaluated once and
// cached.
type SubqueryRunner interface {
	Scalar(sub *ScalarSub, outer []types.Value) (types.Value, error)
	Exists(sub *ExistsSub, outer []types.Value) (bool, error)
	// In reports whether v equals any value the subquery produced, and
	// whether any of those values was NULL (which makes a non-match NULL
	// rather than false, as SQL requires).
	In(sub *InSub, outer []types.Value, v types.Value) (found, sawNull bool, err error)
}

// debugEvalPanic turns out-of-range column references into panics so that a
// stack trace points at the operator that built the wrong row.
const debugEvalPanic = false

// EvalCtx carries the rows an expression is evaluated against.
type EvalCtx struct {
	Row   []types.Value
	Outer []types.Value
	Subs  SubqueryRunner
}

// Eval computes the value of an expression.
func Eval(e Expr, ctx *EvalCtx) (types.Value, error) {
	switch x := e.(type) {
	case *Literal:
		return x.Val, nil
	case *Column:
		row := ctx.Row
		if x.Outer {
			row = ctx.Outer
		}
		if x.Ord < 0 || x.Ord >= len(row) {
			if debugEvalPanic {
				panic(fmt.Sprintf("column %s is out of range (%d of %d)", x.Name, x.Ord, len(row)))
			}
			return types.Value{}, fmt.Errorf("column %s is out of range (%d of %d)", x.Name, x.Ord, len(row))
		}
		return row[x.Ord], nil
	case *Binary:
		return evalBinary(x, ctx)
	case *Unary:
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		switch x.Op {
		case "NOT":
			if v.IsNull() {
				return v, nil
			}
			return types.Bool(!v.AsBool()), nil
		case "-":
			if v.IsNull() {
				return v, nil
			}
			switch v.T {
			case types.TypeInt:
				if v.I == math.MinInt64 {
					return types.Value{}, errors.New("integer overflow")
				}
				return types.Int(-v.I), nil
			case types.TypeFloat:
				return types.Float(-v.F), nil
			}
			return types.Value{}, fmt.Errorf("cannot negate %s", v.T)
		}
		return types.Value{}, fmt.Errorf("unknown unary operator %s", x.Op)
	case *Func:
		args := make([]types.Value, len(x.Args))
		for i, a := range x.Args {
			v, err := Eval(a, ctx)
			if err != nil {
				return v, err
			}
			args[i] = v
		}
		return EvalFunc(x.Name, args)
	case *Cast:
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		return types.Coerce(v, x.To)
	case *IsNull:
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		return types.Bool(v.IsNull() != x.Not), nil
	case *InList:
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		if v.IsNull() {
			return types.Null(), nil
		}
		sawNull := false
		for _, item := range x.List {
			iv, err := Eval(item, ctx)
			if err != nil {
				return iv, err
			}
			if iv.IsNull() {
				sawNull = true
				continue
			}
			if types.Compare(v, iv) == 0 {
				return types.Bool(!x.Not), nil
			}
		}
		if sawNull {
			return types.Null(), nil
		}
		return types.Bool(x.Not), nil
	case *Between:
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		lo, err := Eval(x.Low, ctx)
		if err != nil {
			return lo, err
		}
		hi, err := Eval(x.High, ctx)
		if err != nil {
			return hi, err
		}
		if v.IsNull() || lo.IsNull() || hi.IsNull() {
			return types.Null(), nil
		}
		in := types.Compare(v, lo) >= 0 && types.Compare(v, hi) <= 0
		return types.Bool(in != x.Not), nil
	case *Like:
		return evalLike(x, ctx)
	case *Case:
		return evalCase(x, ctx)
	case *ScalarSub:
		if ctx.Subs == nil {
			return types.Value{}, errors.New("subquery evaluation is not available here")
		}
		// A correlated subquery reads the row its enclosing expression is
		// being evaluated against.
		return ctx.Subs.Scalar(x, ctx.Row)
	case *ExistsSub:
		if ctx.Subs == nil {
			return types.Value{}, errors.New("subquery evaluation is not available here")
		}
		found, err := ctx.Subs.Exists(x, ctx.Row)
		if err != nil {
			return types.Value{}, err
		}
		return types.Bool(found != x.Not), nil
	case *InSub:
		if ctx.Subs == nil {
			return types.Value{}, errors.New("subquery evaluation is not available here")
		}
		v, err := Eval(x.Expr, ctx)
		if err != nil {
			return v, err
		}
		if v.IsNull() {
			return types.Null(), nil
		}
		found, sawNull, err := ctx.Subs.In(x, ctx.Row, v)
		if err != nil {
			return types.Value{}, err
		}
		if found {
			return types.Bool(!x.Not), nil
		}
		if sawNull {
			return types.Null(), nil
		}
		return types.Bool(x.Not), nil
	}
	return types.Value{}, fmt.Errorf("cannot evaluate expression %T", e)
}

func evalCase(x *Case, ctx *EvalCtx) (types.Value, error) {
	var operand types.Value
	hasOperand := x.Operand != nil
	if hasOperand {
		v, err := Eval(x.Operand, ctx)
		if err != nil {
			return v, err
		}
		operand = v
	}
	for _, w := range x.Whens {
		cond, err := Eval(w.Cond, ctx)
		if err != nil {
			return cond, err
		}
		if cond.IsNull() {
			continue
		}
		match := false
		if hasOperand {
			if operand.IsNull() {
				continue
			}
			match = types.Compare(operand, cond) == 0
		} else {
			match = cond.AsBool()
		}
		if match {
			return Eval(w.Result, ctx)
		}
	}
	if x.Else != nil {
		return Eval(x.Else, ctx)
	}
	return types.Null(), nil
}

func evalBinary(x *Binary, ctx *EvalCtx) (types.Value, error) {
	// AND and OR short-circuit, but still have to report errors.
	switch x.Op {
	case "AND", "OR":
		l, err := Eval(x.Left, ctx)
		if err != nil {
			return l, err
		}
		if !l.IsNull() {
			if x.Op == "AND" && !l.AsBool() {
				return types.Bool(false), nil
			}
			if x.Op == "OR" && l.AsBool() {
				return types.Bool(true), nil
			}
		}
		r, err := Eval(x.Right, ctx)
		if err != nil {
			return r, err
		}
		if r.IsNull() {
			if !l.IsNull() && x.Op == "AND" && !l.AsBool() {
				return types.Bool(false), nil
			}
			if !l.IsNull() && x.Op == "OR" && l.AsBool() {
				return types.Bool(true), nil
			}
			return types.Null(), nil
		}
		if l.IsNull() {
			if x.Op == "AND" && !r.AsBool() {
				return types.Bool(false), nil
			}
			if x.Op == "OR" && r.AsBool() {
				return types.Bool(true), nil
			}
			return types.Null(), nil
		}
		if x.Op == "AND" {
			return types.Bool(l.AsBool() && r.AsBool()), nil
		}
		return types.Bool(l.AsBool() || r.AsBool()), nil
	}

	l, err := Eval(x.Left, ctx)
	if err != nil {
		return l, err
	}
	r, err := Eval(x.Right, ctx)
	if err != nil {
		return r, err
	}
	if l.IsNull() || r.IsNull() {
		return types.Null(), nil
	}
	switch x.Op {
	case "=", "<>", "<", "<=", ">", ">=":
		c := types.Compare(l, r)
		switch x.Op {
		case "=":
			return types.Bool(c == 0), nil
		case "<>":
			return types.Bool(c != 0), nil
		case "<":
			return types.Bool(c < 0), nil
		case "<=":
			return types.Bool(c <= 0), nil
		case ">":
			return types.Bool(c > 0), nil
		default:
			return types.Bool(c >= 0), nil
		}
	case "||":
		return types.Str(l.Display() + r.Display()), nil
	case "+", "-", "*", "/", "%":
		return evalArithmetic(x.Op, l, r)
	}
	return types.Value{}, fmt.Errorf("unknown operator %s", x.Op)
}

func evalArithmetic(op string, l, r types.Value) (types.Value, error) {
	if l.T == types.TypeFloat || r.T == types.TypeFloat {
		a, b := l.AsFloat(), r.AsFloat()
		if l.T != types.TypeFloat {
			a = float64(l.I)
		}
		if r.T != types.TypeFloat {
			b = float64(r.I)
		}
		switch op {
		case "+":
			return types.Float(a + b), nil
		case "-":
			return types.Float(a - b), nil
		case "*":
			return types.Float(a * b), nil
		case "/":
			if b == 0 {
				return types.Value{}, errors.New("division by zero")
			}
			return types.Float(a / b), nil
		case "%":
			if b == 0 {
				return types.Value{}, errors.New("division by zero")
			}
			return types.Float(math.Mod(a, b)), nil
		}
	}
	if l.T != types.TypeInt || r.T != types.TypeInt {
		return types.Value{}, fmt.Errorf("cannot apply %s to %s and %s", op, l.T, r.T)
	}
	a, b := l.I, r.I
	switch op {
	case "+":
		if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
			return types.Value{}, errors.New("integer overflow")
		}
		return types.Int(a + b), nil
	case "-":
		if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
			return types.Value{}, errors.New("integer overflow")
		}
		return types.Int(a - b), nil
	case "*":
		if a != 0 && b != 0 {
			c := a * b
			if c/b != a || (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
				return types.Value{}, errors.New("integer overflow")
			}
		}
		return types.Int(a * b), nil
	case "/":
		if b == 0 {
			return types.Value{}, errors.New("division by zero")
		}
		if a == math.MinInt64 && b == -1 {
			return types.Value{}, errors.New("integer overflow")
		}
		return types.Int(a / b), nil
	case "%":
		if b == 0 {
			return types.Value{}, errors.New("division by zero")
		}
		if a == math.MinInt64 && b == -1 {
			return types.Int(0), nil
		}
		return types.Int(a % b), nil
	}
	return types.Value{}, fmt.Errorf("unknown operator %s", op)
}

func evalLike(x *Like, ctx *EvalCtx) (types.Value, error) {
	v, err := Eval(x.Expr, ctx)
	if err != nil {
		return v, err
	}
	p, err := Eval(x.Pattern, ctx)
	if err != nil {
		return p, err
	}
	if v.IsNull() || p.IsNull() {
		return types.Null(), nil
	}
	esc := byte('\\')
	if x.Escape != nil {
		e, err := Eval(x.Escape, ctx)
		if err != nil {
			return e, err
		}
		if e.IsNull() || len(e.S) != 1 {
			return types.Value{}, errors.New("LIKE escape must be a single character")
		}
		esc = e.S[0]
	}
	s, pat := v.Display(), p.Display()
	if x.CaseInsensitive {
		s, pat = strings.ToLower(s), strings.ToLower(pat)
		if esc >= 'A' && esc <= 'Z' {
			esc += 'a' - 'A'
		}
	}
	matched := likeMatch(s, pat, esc)
	return types.Bool(matched != x.Not), nil
}

// likeMatch reports whether s matches a LIKE pattern where % matches any run
// of characters and _ matches exactly one. It is an iterative backtracking
// matcher, which avoids the exponential blow-up of the naive recursion.
func likeMatch(s, pat string, esc byte) bool {
	si, pi := 0, 0
	starPi, starSi := -1, 0
	for si < len(s) {
		if pi < len(pat) {
			c := pat[pi]
			if c == esc && pi+1 < len(pat) {
				if s[si] == pat[pi+1] {
					si++
					pi += 2
					continue
				}
			} else if c == '%' {
				starPi, starSi = pi, si
				pi++
				continue
			} else if c == '_' || s[si] == c {
				si++
				pi++
				continue
			}
		}
		if starPi >= 0 {
			pi = starPi + 1
			starSi++
			si = starSi
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '%' {
		pi++
	}
	return pi == len(pat)
}

// ---- scalar functions ----

type funcDef struct {
	minArgs, maxArgs int
	ret              func(args []types.Type) (types.Type, error)
	eval             func(args []types.Value) (types.Value, error)
	// strict functions return NULL as soon as any argument is NULL.
	strict bool
}

func numeric1(f func(float64) float64) func([]types.Value) (types.Value, error) {
	return func(a []types.Value) (types.Value, error) {
		switch a[0].T {
		case types.TypeInt:
			return types.Float(f(float64(a[0].I))), nil
		case types.TypeFloat:
			return types.Float(f(a[0].F)), nil
		}
		return types.Value{}, fmt.Errorf("expected a number, got %s", a[0].T)
	}
}

func numTypes(args []types.Type) (types.Type, error) {
	for _, t := range args {
		if !t.IsNumeric() && t != types.TypeNull {
			return types.TypeNull, fmt.Errorf("expected a number, got %s", t)
		}
	}
	for _, t := range args {
		if t == types.TypeFloat {
			return types.TypeFloat, nil
		}
	}
	return types.TypeInt, nil
}

func firstType(args []types.Type) (types.Type, error) {
	if len(args) == 0 {
		return types.TypeNull, errors.New("missing argument")
	}
	return args[0], nil
}

func strArg(v types.Value) string {
	if v.T == types.TypeString {
		return v.S
	}
	return v.Display()
}

var scalarFuncs = map[string]funcDef{
	"abs": {1, 1, numTypes, func(a []types.Value) (types.Value, error) {
		switch a[0].T {
		case types.TypeInt:
			if a[0].I == math.MinInt64 {
				return types.Value{}, errors.New("integer overflow")
			}
			if a[0].I < 0 {
				return types.Int(-a[0].I), nil
			}
			return a[0], nil
		default:
			return types.Float(math.Abs(a[0].AsFloat())), nil
		}
	}, true},
	"round": {1, 2, func(a []types.Type) (types.Type, error) {
		if len(a) == 2 {
			return types.TypeFloat, nil
		}
		return numTypes(a)
	}, func(a []types.Value) (types.Value, error) {
		if len(a) == 1 {
			switch a[0].T {
			case types.TypeInt:
				return a[0], nil
			default:
				return types.Float(math.Round(a[0].AsFloat())), nil
			}
		}
		places := int(a[1].I)
		if a[1].T != types.TypeInt || places < -15 || places > 15 {
			return types.Value{}, errors.New("round() places must be an integer between -15 and 15")
		}
		scale := math.Pow(10, float64(places))
		return types.Float(math.Round(a[0].AsFloat()*scale) / scale), nil
	}, true},
	"floor":   {1, 1, numTypes, numeric1(math.Floor), true},
	"ceil":    {1, 1, numTypes, numeric1(math.Ceil), true},
	"ceiling": {1, 1, numTypes, numeric1(math.Ceil), true},
	"sqrt":    {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, numeric1(math.Sqrt), true},
	"exp":     {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, numeric1(math.Exp), true},
	"ln": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, func(a []types.Value) (types.Value, error) {
		if a[0].AsFloat() <= 0 {
			return types.Value{}, errors.New("ln() requires a positive argument")
		}
		return types.Float(math.Log(a[0].AsFloat())), nil
	}, true},
	"log": {1, 2, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, func(a []types.Value) (types.Value, error) {
		if len(a) == 1 {
			if a[0].AsFloat() <= 0 {
				return types.Value{}, errors.New("log() requires a positive argument")
			}
			return types.Float(math.Log10(a[0].AsFloat())), nil
		}
		base, x := a[0].AsFloat(), a[1].AsFloat()
		if base <= 0 || base == 1 || x <= 0 {
			return types.Value{}, errors.New("log() has an invalid base or argument")
		}
		return types.Float(math.Log(x) / math.Log(base)), nil
	}, true},
	"power": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, func(a []types.Value) (types.Value, error) {
		return types.Float(math.Pow(a[0].AsFloat(), a[1].AsFloat())), nil
	}, true},
	"pow": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, func(a []types.Value) (types.Value, error) {
		return types.Float(math.Pow(a[0].AsFloat(), a[1].AsFloat())), nil
	}, true},
	"mod": {2, 2, numTypes, func(a []types.Value) (types.Value, error) {
		return evalArithmetic("%", a[0], a[1])
	}, true},
	"sign": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		switch {
		case a[0].AsFloat() > 0:
			return types.Int(1), nil
		case a[0].AsFloat() < 0:
			return types.Int(-1), nil
		}
		return types.Int(0), nil
	}, true},
	"trunc": {1, 1, numTypes, numeric1(math.Trunc), true},
	"length": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		if a[0].T == types.TypeBytes {
			return types.Int(int64(len(a[0].B))), nil
		}
		return types.Int(int64(len([]rune(strArg(a[0]))))), nil
	}, true},
	"char_length": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		return types.Int(int64(len([]rune(strArg(a[0]))))), nil
	}, true},
	"octet_length": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		return types.Int(int64(len(strArg(a[0])))), nil
	}, true},
	"upper": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.ToUpper(strArg(a[0]))), nil
	}, true},
	"lower": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.ToLower(strArg(a[0]))), nil
	}, true},
	"trim": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.TrimSpace(strArg(a[0]))), nil
	}, true},
	"ltrim": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.TrimLeft(strArg(a[0]), " \t\n\r")), nil
	}, true},
	"rtrim": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.TrimRight(strArg(a[0]), " \t\n\r")), nil
	}, true},
	"substr": {2, 3, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return substr(strArg(a[0]), a[1], a[2:])
	}, true},
	"substring": {2, 3, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return substr(strArg(a[0]), a[1], a[2:])
	}, true},
	"concat": {1, 16, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		var sb strings.Builder
		for _, v := range a {
			if !v.IsNull() {
				sb.WriteString(strArg(v))
			}
		}
		return types.Str(sb.String()), nil
	}, false},
	"replace": {3, 3, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		return types.Str(strings.ReplaceAll(strArg(a[0]), strArg(a[1]), strArg(a[2]))), nil
	}, true},
	"instr": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		return types.Int(int64(strings.Index(strArg(a[0]), strArg(a[1])) + 1)), nil
	}, true},
	"position": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, func(a []types.Value) (types.Value, error) {
		return types.Int(int64(strings.Index(strArg(a[0]), strArg(a[1])) + 1)), nil
	}, true},
	"left": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		r := []rune(strArg(a[0]))
		n := int(a[1].I)
		if n < 0 {
			n = 0
		}
		if n > len(r) {
			n = len(r)
		}
		return types.Str(string(r[:n])), nil
	}, true},
	"right": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		r := []rune(strArg(a[0]))
		n := int(a[1].I)
		if n < 0 {
			n = 0
		}
		if n > len(r) {
			n = len(r)
		}
		return types.Str(string(r[len(r)-n:])), nil
	}, true},
	"reverse": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		r := []rune(strArg(a[0]))
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return types.Str(string(r)), nil
	}, true},
	"repeat": {2, 2, func(a []types.Type) (types.Type, error) { return types.TypeString, nil }, func(a []types.Value) (types.Value, error) {
		n := int(a[1].I)
		if n < 0 || n > 1<<20 {
			return types.Value{}, errors.New("repeat() count is out of range")
		}
		return types.Str(strings.Repeat(strArg(a[0]), n)), nil
	}, true},
	"coalesce": {1, 16, coalesceType, func(a []types.Value) (types.Value, error) {
		for _, v := range a {
			if !v.IsNull() {
				return v, nil
			}
		}
		return types.Null(), nil
	}, false},
	"ifnull": {2, 2, coalesceType, func(a []types.Value) (types.Value, error) {
		if !a[0].IsNull() {
			return a[0], nil
		}
		return a[1], nil
	}, false},
	"nullif": {2, 2, firstType, func(a []types.Value) (types.Value, error) {
		if types.Compare(a[0], a[1]) == 0 && !a[0].IsNull() {
			return types.Null(), nil
		}
		return a[0], nil
	}, false},
	"greatest": {1, 16, coalesceType, func(a []types.Value) (types.Value, error) {
		return extremum(a, 1), nil
	}, false},
	"least": {1, 16, coalesceType, func(a []types.Value) (types.Value, error) {
		return extremum(a, -1), nil
	}, false},
	"current_timestamp": {0, 0, func(a []types.Type) (types.Type, error) { return types.TypeTimestamp, nil }, func(a []types.Value) (types.Value, error) {
		return types.Timestamp(nowMicros()), nil
	}, false},
	"now": {0, 0, func(a []types.Type) (types.Type, error) { return types.TypeTimestamp, nil }, func(a []types.Value) (types.Value, error) {
		return types.Timestamp(nowMicros()), nil
	}, false},
	"current_date": {0, 0, func(a []types.Type) (types.Type, error) { return types.TypeDate, nil }, func(a []types.Value) (types.Value, error) {
		return types.Date(nowMicros() / (86400 * 1000000)), nil
	}, false},
	"year":   {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("year"), true},
	"month":  {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("month"), true},
	"day":    {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("day"), true},
	"hour":   {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("hour"), true},
	"minute": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("minute"), true},
	"second": {1, 1, func(a []types.Type) (types.Type, error) { return types.TypeInt, nil }, datePart("second"), true},
	"random": {0, 0, func(a []types.Type) (types.Type, error) { return types.TypeFloat, nil }, func(a []types.Value) (types.Value, error) {
		return types.Float(randFloat()), nil
	}, false},
}

// The clock and the random source are indirections so that tests can make
// them deterministic.
var (
	nowMicros = func() int64 { return time.Now().UnixMicro() }
	randFloat = rand.Float64
)

func microsToTime(us int64) time.Time { return time.UnixMicro(us).UTC() }

// SetClock replaces the clock used by now() and current_timestamp.
func SetClock(f func() int64) { nowMicros = f }

// SetRandom replaces the random source used by random().
func SetRandom(f func() float64) { randFloat = f }

func coalesceType(args []types.Type) (types.Type, error) {
	out := types.TypeNull
	for _, t := range args {
		if t == types.TypeNull {
			continue
		}
		if out == types.TypeNull {
			out = t
			continue
		}
		if out == t {
			continue
		}
		if out.IsNumeric() && t.IsNumeric() {
			out = types.TypeFloat
			continue
		}
		return types.TypeNull, fmt.Errorf("cannot combine %s and %s", out, t)
	}
	return out, nil
}

func extremum(a []types.Value, dir int) types.Value {
	var best types.Value
	first := true
	for _, v := range a {
		if v.IsNull() {
			continue
		}
		if first {
			best, first = v, false
			continue
		}
		c := types.Compare(v, best)
		if (dir > 0 && c > 0) || (dir < 0 && c < 0) {
			best = v
		}
	}
	if first {
		return types.Null()
	}
	return best
}

func substr(s string, start types.Value, rest []types.Value) (types.Value, error) {
	if start.T != types.TypeInt {
		return types.Value{}, errors.New("substr() start must be an integer")
	}
	r := []rune(s)
	from := int(start.I)
	if from > 0 {
		from-- // SQL positions are 1-based
	} else if from < 0 {
		from = len(r) + from
	}
	if from < 0 {
		from = 0
	}
	to := len(r)
	if len(rest) == 1 {
		if rest[0].T != types.TypeInt || rest[0].I < 0 {
			return types.Value{}, errors.New("substr() length must be a non-negative integer")
		}
		to = from + int(rest[0].I)
	}
	if from > len(r) {
		from = len(r)
	}
	if to > len(r) {
		to = len(r)
	}
	if to < from {
		to = from
	}
	return types.Str(string(r[from:to])), nil
}

func datePart(part string) func([]types.Value) (types.Value, error) {
	return func(a []types.Value) (types.Value, error) {
		var us int64
		switch a[0].T {
		case types.TypeTimestamp:
			us = a[0].I
		case types.TypeDate:
			us = a[0].I * 86400 * 1000000
		default:
			return types.Value{}, fmt.Errorf("expected a date or timestamp, got %s", a[0].T)
		}
		t := microsToTime(us)
		switch part {
		case "year":
			return types.Int(int64(t.Year())), nil
		case "month":
			return types.Int(int64(t.Month())), nil
		case "day":
			return types.Int(int64(t.Day())), nil
		case "hour":
			return types.Int(int64(t.Hour())), nil
		case "minute":
			return types.Int(int64(t.Minute())), nil
		default:
			return types.Int(int64(t.Second())), nil
		}
	}
}

// LookupFunc returns the definition of a scalar function.
func LookupFunc(name string) (minArgs, maxArgs int, ret func([]types.Type) (types.Type, error), ok bool) {
	def, ok := scalarFuncs[strings.ToLower(name)]
	if !ok {
		return 0, 0, nil, false
	}
	return def.minArgs, def.maxArgs, def.ret, true
}

// EvalFunc applies a scalar function to already evaluated arguments.
func EvalFunc(name string, args []types.Value) (types.Value, error) {
	def, ok := scalarFuncs[strings.ToLower(name)]
	if !ok {
		return types.Value{}, fmt.Errorf("unknown function %s", name)
	}
	if len(args) < def.minArgs || len(args) > def.maxArgs {
		return types.Value{}, fmt.Errorf("%s() takes between %d and %d arguments, got %d", name, def.minArgs, def.maxArgs, len(args))
	}
	if def.strict {
		for _, a := range args {
			if a.IsNull() {
				return types.Null(), nil
			}
		}
	}
	return def.eval(args)
}
