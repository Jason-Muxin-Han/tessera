package sql

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Precedence levels. Higher binds tighter.
const (
	precOr      = 1
	precAnd     = 2
	precNot     = 3
	precCompare = 4
	precConcat  = 5
	precAdd     = 6
	precMul     = 7
	precUnary   = 8
	precPrimary = 9
)

func binaryPrecedence(t Token) (int, bool) {
	switch t.Type {
	case TokKeyword:
		switch t.Val {
		case "OR":
			return precOr, true
		case "AND":
			return precAnd, true
		}
	case TokOperator:
		switch t.Val {
		case "=", "<>", "!=", "<", "<=", ">", ">=":
			return precCompare, true
		case "||":
			return precConcat, true
		case "+", "-":
			return precAdd, true
		case "*", "/", "%":
			return precMul, true
		}
	}
	return 0, false
}

// Parser turns a token stream into statements.
type Parser struct {
	toks []Token
	pos  int
	src  string
}

// Parse parses a script of one or more statements separated by semicolons.
func Parse(src string) ([]Statement, error) {
	toks, err := Tokenize(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks, src: src}
	var out []Statement
	for {
		for p.acceptOp(";") {
		}
		if p.peek().Type == TokEOF {
			break
		}
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		out = append(out, stmt)
		if p.peek().Type == TokEOF {
			break
		}
		if !p.acceptOp(";") {
			return nil, p.errorf("expected ; between statements")
		}
	}
	return out, nil
}

// ParseOne parses exactly one statement.
func ParseOne(src string) (Statement, error) {
	stmts, err := Parse(src)
	if err != nil {
		return nil, err
	}
	if len(stmts) == 0 {
		return nil, errors.New("syntax error: empty statement")
	}
	if len(stmts) > 1 {
		return nil, errors.New("syntax error: expected a single statement")
	}
	return stmts[0], nil
}

// ---- token helpers ----

func (p *Parser) peek() Token { return p.toks[p.pos] }

func (p *Parser) peekN(n int) Token {
	if p.pos+n < len(p.toks) {
		return p.toks[p.pos+n]
	}
	return p.toks[len(p.toks)-1]
}

func (p *Parser) next() Token {
	t := p.toks[p.pos]
	if t.Type != TokEOF {
		p.pos++
	}
	return t
}

// text returns the source text of the tokens consumed between start and the
// current position.
func (p *Parser) text(start int) string {
	if p.pos == 0 || start >= len(p.src) {
		return ""
	}
	end := p.toks[p.pos-1].End
	if end > len(p.src) {
		end = len(p.src)
	}
	if end <= start {
		return ""
	}
	return p.src[start:end]
}

func (p *Parser) accept(kw string) bool {
	if p.peek().Is(kw) {
		p.pos++
		return true
	}
	return false
}

func (p *Parser) acceptOp(op string) bool {
	if p.peek().IsOp(op) {
		p.pos++
		return true
	}
	return false
}

// peekWord reports whether the next token is the given word, whether it was
// lexed as a keyword or as an identifier.
func (p *Parser) peekWord(w string) bool {
	t := p.peek()
	return (t.Type == TokIdent || t.Type == TokKeyword) && strings.EqualFold(t.Val, w)
}

func (p *Parser) acceptWord(w string) bool {
	if p.peekWord(w) {
		p.pos++
		return true
	}
	return false
}

func (p *Parser) errorf(format string, args ...any) error {
	t := p.peek()
	return &Error{Pos: t.Pos, Msg: fmt.Sprintf(format, args...), Near: t.String()}
}

func (p *Parser) expect(kw string) error {
	if !p.accept(kw) {
		return p.errorf("expected %s", kw)
	}
	return nil
}

func (p *Parser) expectOp(op string) error {
	if !p.acceptOp(op) {
		return p.errorf("expected %q", op)
	}
	return nil
}

// softKeywords may be used as identifiers without quoting.
var softKeywords = map[string]bool{
	"KEY": true, "WORK": true, "LEVEL": true, "TABLES": true, "COLUMNS": true, "INDEXES": true,
	"READ": true, "COMMITTED": true, "UNCOMMITTED": true, "REPEATABLE": true, "SERIALIZABLE": true,
	"ISOLATION": true, "TRANSACTION": true, "SYNCHRONOUS_COMMIT": true, "REPLACE": true,
	"FILTER": true, "FIRST": true, "LAST": true, "ACTION": true, "NO": true, "NAME": true,
}

func (p *Parser) parseIdent() (string, error) {
	t := p.peek()
	switch {
	case t.Type == TokIdent || t.Type == TokQuotedIdent:
		p.next()
		return t.Val, nil
	case t.Type == TokKeyword && softKeywords[t.Val]:
		p.next()
		return strings.ToLower(t.Val), nil
	}
	return "", p.errorf("expected an identifier")
}

// parseName parses a possibly qualified name and returns its last part. Tessera
// has no schemas, so a qualifier is accepted and ignored.
func (p *Parser) parseName() (string, error) {
	name, err := p.parseIdent()
	if err != nil {
		return "", err
	}
	for p.acceptOp(".") {
		name, err = p.parseIdent()
		if err != nil {
			return "", err
		}
	}
	return name, nil
}

// ---- statements ----

func (p *Parser) parseStatement() (Statement, error) {
	t := p.peek()
	switch {
	case t.Is("SELECT") || t.Is("WITH") || t.IsOp("("):
		return p.parseQuery()
	case t.Is("INSERT"):
		return p.parseInsert()
	case t.Is("UPDATE"):
		return p.parseUpdate()
	case t.Is("DELETE"):
		return p.parseDelete()
	case t.Is("CREATE"):
		return p.parseCreate()
	case t.Is("DROP"):
		return p.parseDrop()
	case t.Is("ALTER"):
		return p.parseAlter()
	case t.Is("BEGIN"):
		return p.parseBegin()
	case t.Is("COMMIT"):
		p.next()
		p.accept("WORK")
		p.accept("TRANSACTION")
		return &CommitStmt{}, nil
	case t.Is("ROLLBACK"):
		p.next()
		p.accept("WORK")
		p.accept("TRANSACTION")
		return &RollbackStmt{}, nil
	case t.Is("SET"):
		return p.parseSet()
	case t.Is("EXPLAIN"):
		return p.parseExplain()
	case t.Is("ANALYZE"):
		p.next()
		stmt := &AnalyzeStmt{}
		if p.peek().Type == TokIdent || p.peek().Type == TokQuotedIdent {
			name, err := p.parseName()
			if err != nil {
				return nil, err
			}
			stmt.Table = name
		}
		return stmt, nil
	case t.Is("VACUUM"):
		p.next()
		stmt := &VacuumStmt{}
		if p.peek().Type == TokIdent || p.peek().Type == TokQuotedIdent {
			name, err := p.parseName()
			if err != nil {
				return nil, err
			}
			stmt.Table = name
		}
		return stmt, nil
	case t.Is("SHOW"):
		return p.parseShow()
	case t.Is("DESCRIBE"):
		p.next()
		name, err := p.parseName()
		if err != nil {
			return nil, err
		}
		return &ShowStmt{Kind: "COLUMNS", Table: name}, nil
	}
	return nil, p.errorf("unexpected token %q at the start of a statement", t.String())
}

// ---- queries ----

func (p *Parser) parseQuery() (Statement, error) {
	var with []*CTE
	if p.accept("WITH") {
		var err error
		with, err = p.parseCTEs()
		if err != nil {
			return nil, err
		}
	}
	left, err := p.parseIntersectChain()
	if err != nil {
		return nil, err
	}
	for p.peek().Is("UNION") || p.peek().Is("EXCEPT") {
		op := SetOp(p.next().Val)
		if op == SetUnion && p.accept("ALL") {
			op = SetUnionAll
		}
		right, err := p.parseIntersectChain()
		if err != nil {
			return nil, err
		}
		left = &SetOpStmt{Op: op, Left: left, Right: right}
	}

	// ORDER BY, LIMIT and OFFSET bind to the whole query.
	var orderBy []OrderItem
	var limit, offset Expr
	if p.accept("ORDER") {
		if err := p.expect("BY"); err != nil {
			return nil, err
		}
		orderBy, err = p.parseOrderList()
		if err != nil {
			return nil, err
		}
	}
	for {
		if p.accept("LIMIT") {
			if limit != nil {
				return nil, p.errorf("duplicate LIMIT")
			}
			if limit, err = p.parseExpr(0); err != nil {
				return nil, err
			}
			continue
		}
		if p.accept("OFFSET") {
			if offset != nil {
				return nil, p.errorf("duplicate OFFSET")
			}
			if offset, err = p.parseExpr(0); err != nil {
				return nil, err
			}
			continue
		}
		break
	}

	switch q := left.(type) {
	case *SelectStmt:
		q.With = with
		q.OrderBy, q.Limit, q.Offset = orderBy, limit, offset
	case *SetOpStmt:
		q.With = with
		q.OrderBy, q.Limit, q.Offset = orderBy, limit, offset
	}
	return left, nil
}

func (p *Parser) parseCTEs() ([]*CTE, error) {
	recursive := p.accept("RECURSIVE")
	var out []*CTE
	for {
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		cte := &CTE{Name: name, Recursive: recursive}
		if p.peek().IsOp("(") {
			if cte.Columns, err = p.parseColumnList(); err != nil {
				return nil, err
			}
		}
		if err := p.expect("AS"); err != nil {
			return nil, err
		}
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		if cte.Query, err = p.parseQuery(); err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		out = append(out, cte)
		if !p.acceptOp(",") {
			return out, nil
		}
	}
}

func (p *Parser) parseIntersectChain() (Statement, error) {
	left, err := p.parseQueryPrimary()
	if err != nil {
		return nil, err
	}
	for p.accept("INTERSECT") {
		p.accept("ALL")
		right, err := p.parseQueryPrimary()
		if err != nil {
			return nil, err
		}
		left = &SetOpStmt{Op: SetIntersect, Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseQueryPrimary() (Statement, error) {
	if p.peek().IsOp("(") {
		p.next()
		q, err := p.parseQuery()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return q, nil
	}
	return p.parseSelectCore()
}

func (p *Parser) parseSelectCore() (*SelectStmt, error) {
	if err := p.expect("SELECT"); err != nil {
		return nil, err
	}
	stmt := &SelectStmt{}
	if p.accept("DISTINCT") {
		stmt.Distinct = true
	} else {
		p.accept("ALL")
	}
	for {
		item, err := p.parseSelectItem()
		if err != nil {
			return nil, err
		}
		stmt.Items = append(stmt.Items, item)
		if !p.acceptOp(",") {
			break
		}
	}
	if p.accept("FROM") {
		for {
			te, err := p.parseTableExpr()
			if err != nil {
				return nil, err
			}
			stmt.From = append(stmt.From, te)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("WHERE") {
		var err error
		if stmt.Where, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	if p.accept("GROUP") {
		if err := p.expect("BY"); err != nil {
			return nil, err
		}
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			stmt.GroupBy = append(stmt.GroupBy, e)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("HAVING") {
		var err error
		if stmt.Having, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	if p.accept("WINDOW") {
		stmt.Windows = map[string]*WindowSpec{}
		for {
			name, err := p.parseIdent()
			if err != nil {
				return nil, err
			}
			if err := p.expect("AS"); err != nil {
				return nil, err
			}
			spec, err := p.parseWindowSpec()
			if err != nil {
				return nil, err
			}
			stmt.Windows[strings.ToLower(name)] = spec
			if !p.acceptOp(",") {
				break
			}
		}
	}
	return stmt, nil
}

func (p *Parser) parseSelectItem() (SelectItem, error) {
	if p.peek().IsOp("*") {
		p.next()
		return SelectItem{Star: true, Expr: &ColumnRef{Star: true}}, nil
	}
	// t.*
	if (p.peek().Type == TokIdent || p.peek().Type == TokQuotedIdent) && p.peekN(1).IsOp(".") && p.peekN(2).IsOp("*") {
		table := p.next().Val
		p.next()
		p.next()
		return SelectItem{Star: true, Expr: &ColumnRef{Table: table, Star: true}}, nil
	}
	e, err := p.parseExpr(0)
	if err != nil {
		return SelectItem{}, err
	}
	item := SelectItem{Expr: e}
	if p.accept("AS") {
		if item.Alias, err = p.parseIdent(); err != nil {
			return SelectItem{}, err
		}
	} else if t := p.peek(); t.Type == TokIdent || t.Type == TokQuotedIdent || (t.Type == TokKeyword && softKeywords[t.Val]) {
		if item.Alias, err = p.parseIdent(); err != nil {
			return SelectItem{}, err
		}
	}
	return item, nil
}

func (p *Parser) parseOrderList() ([]OrderItem, error) {
	var out []OrderItem
	for {
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		item := OrderItem{Expr: e}
		if p.accept("DESC") {
			item.Desc = true
		} else {
			p.accept("ASC")
		}
		if p.accept("NULLS") {
			b := false
			if p.accept("FIRST") {
				b = true
			} else if !p.accept("LAST") {
				return nil, p.errorf("expected FIRST or LAST after NULLS")
			}
			item.NullsFirst = &b
		}
		out = append(out, item)
		if !p.acceptOp(",") {
			return out, nil
		}
	}
}

func (p *Parser) parseColumnList() ([]string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	var out []string
	for {
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		out = append(out, name)
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return out, nil
}

// ---- FROM ----

func (p *Parser) parseTableExpr() (TableExpr, error) {
	left, err := p.parseTablePrimary()
	if err != nil {
		return nil, err
	}
	for {
		kind, natural, ok, err := p.parseJoinKind()
		if err != nil {
			return nil, err
		}
		if !ok {
			return left, nil
		}
		right, err := p.parseTablePrimary()
		if err != nil {
			return nil, err
		}
		join := &JoinExpr{Left: left, Right: right, Kind: kind, Natural: natural}
		switch {
		case p.accept("ON"):
			if join.On, err = p.parseExpr(0); err != nil {
				return nil, err
			}
		case p.accept("USING"):
			if join.Using, err = p.parseColumnList(); err != nil {
				return nil, err
			}
		case kind == JoinCross || natural:
		default:
			return nil, p.errorf("expected ON or USING after JOIN")
		}
		left = join
	}
}

func (p *Parser) parseJoinKind() (kind JoinKind, natural, ok bool, err error) {
	save := p.pos
	natural = p.accept("NATURAL")
	kind = JoinInner
	switch {
	case p.accept("INNER"):
	case p.accept("LEFT"):
		p.accept("OUTER")
		kind = JoinLeft
	case p.accept("RIGHT"):
		p.accept("OUTER")
		kind = JoinRight
	case p.accept("FULL"):
		p.accept("OUTER")
		kind = JoinFull
	case p.accept("CROSS"):
		kind = JoinCross
	}
	if !p.accept("JOIN") {
		p.pos = save
		return "", false, false, nil
	}
	return kind, natural, true, nil
}

func (p *Parser) parseTablePrimary() (TableExpr, error) {
	if p.peek().IsOp("(") {
		// Either a derived table or a parenthesised join.
		if p.peekN(1).Is("SELECT") || p.peekN(1).Is("WITH") {
			p.next()
			q, err := p.parseQuery()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			ref := &SubqueryRef{Query: q}
			if p.accept("AS") {
				if ref.Alias, err = p.parseIdent(); err != nil {
					return nil, err
				}
			} else if t := p.peek(); t.Type == TokIdent || t.Type == TokQuotedIdent {
				if ref.Alias, err = p.parseIdent(); err != nil {
					return nil, err
				}
			} else {
				return nil, p.errorf("derived table requires an alias")
			}
			if p.peek().IsOp("(") {
				if ref.Columns, err = p.parseColumnList(); err != nil {
					return nil, err
				}
			}
			return ref, nil
		}
		p.next()
		inner, err := p.parseTableExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return inner, nil
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	ref := &TableRef{Name: name}
	if p.accept("AS") {
		if ref.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	} else if t := p.peek(); t.Type == TokIdent || t.Type == TokQuotedIdent {
		if ref.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	}
	return ref, nil
}

// ---- expressions ----

func (p *Parser) parseExpr(minPrec int) (Expr, error) {
	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}
	for {
		tok := p.peek()
		if tok.Is("IS") {
			if minPrec >= precCompare {
				return left, nil
			}
			p.next()
			not := p.accept("NOT")
			if !p.accept("NULL") {
				return nil, p.errorf("expected NULL after IS")
			}
			left = &IsNullExpr{Expr: left, Not: not}
			continue
		}
		if tok.Is("NOT") || tok.Is("IN") || tok.Is("LIKE") || tok.Is("ILIKE") || tok.Is("BETWEEN") {
			save := p.pos
			not := false
			if tok.Is("NOT") {
				p.next()
				n := p.peek()
				if !(n.Is("IN") || n.Is("LIKE") || n.Is("ILIKE") || n.Is("BETWEEN")) {
					p.pos = save
					return left, nil
				}
				not = true
			}
			if minPrec >= precCompare {
				p.pos = save
				return left, nil
			}
			kw := p.next()
			switch kw.Val {
			case "IN":
				e, err := p.parseInTail(left, not)
				if err != nil {
					return nil, err
				}
				left = e
			case "LIKE", "ILIKE":
				pattern, err := p.parseExpr(precConcat)
				if err != nil {
					return nil, err
				}
				like := &LikeExpr{Expr: left, Pattern: pattern, Not: not, CaseInsensitive: kw.Val == "ILIKE"}
				if p.accept("ESCAPE") {
					if like.Escape, err = p.parseExpr(precConcat); err != nil {
						return nil, err
					}
				}
				left = like
			case "BETWEEN":
				low, err := p.parseExpr(precConcat)
				if err != nil {
					return nil, err
				}
				if err := p.expect("AND"); err != nil {
					return nil, err
				}
				high, err := p.parseExpr(precConcat)
				if err != nil {
					return nil, err
				}
				left = &BetweenExpr{Expr: left, Low: low, High: high, Not: not}
			}
			continue
		}
		prec, ok := binaryPrecedence(tok)
		if !ok || prec <= minPrec {
			return left, nil
		}
		p.next()
		op := tok.Val
		if op == "!=" {
			op = "<>"
		}
		right, err := p.parseExpr(prec)
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: op, Left: left, Right: right}
	}
}

func (p *Parser) parseInTail(left Expr, not bool) (Expr, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	if p.peek().Is("SELECT") || p.peek().Is("WITH") {
		sub, err := p.parseQuery()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return &InExpr{Expr: left, Sub: sub, Not: not}, nil
	}
	in := &InExpr{Expr: left, Not: not}
	for {
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		in.List = append(in.List, e)
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return in, nil
}

func (p *Parser) parsePrefix() (Expr, error) {
	tok := p.peek()
	switch {
	case tok.Is("NOT"):
		p.next()
		e, err := p.parseExpr(precNot)
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "NOT", Expr: e}, nil
	case tok.IsOp("-"), tok.IsOp("+"):
		p.next()
		e, err := p.parseExpr(precUnary)
		if err != nil {
			return nil, err
		}
		if tok.Val == "+" {
			return e, nil
		}
		// Fold the sign into numeric literals.
		if lit, ok := e.(*Literal); ok && lit.Value.T.IsNumeric() {
			v := lit.Value
			if v.T == types.TypeInt {
				v.I = -v.I
			} else {
				v.F = -v.F
			}
			return &Literal{Value: v, Raw: "-" + lit.Raw}, nil
		}
		return &UnaryExpr{Op: "-", Expr: e}, nil
	}
	return p.parsePrimary()
}

func (p *Parser) parsePrimary() (Expr, error) {
	tok := p.peek()
	switch tok.Type {
	case TokInt:
		p.next()
		i, err := strconv.ParseInt(tok.Val, 10, 64)
		if err != nil {
			f, ferr := strconv.ParseFloat(tok.Val, 64)
			if ferr != nil {
				return nil, p.errorf("integer literal %s is out of range", tok.Val)
			}
			return &Literal{Value: types.Float(f), Raw: tok.Val}, nil
		}
		return &Literal{Value: types.Int(i), Raw: tok.Val}, nil
	case TokFloat:
		p.next()
		f, err := strconv.ParseFloat(tok.Val, 64)
		if err != nil {
			return nil, p.errorf("invalid numeric literal %s", tok.Val)
		}
		return &Literal{Value: types.Float(f), Raw: tok.Val}, nil
	case TokString:
		p.next()
		return &Literal{Value: types.Str(tok.Val), Raw: tok.Val}, nil
	case TokQuotedIdent:
		return p.parseColumnOrFunc()
	case TokIdent:
		return p.parseColumnOrFunc()
	case TokOperator:
		if tok.Val == "(" {
			p.next()
			if p.peek().Is("SELECT") || p.peek().Is("WITH") {
				sub, err := p.parseQuery()
				if err != nil {
					return nil, err
				}
				if err := p.expectOp(")"); err != nil {
					return nil, err
				}
				return &SubqueryExpr{Sub: sub}, nil
			}
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return e, nil
		}
	case TokKeyword:
		switch tok.Val {
		case "TRUE":
			p.next()
			return &Literal{Value: types.Bool(true), Raw: "TRUE"}, nil
		case "FALSE":
			p.next()
			return &Literal{Value: types.Bool(false), Raw: "FALSE"}, nil
		case "NULL":
			p.next()
			return &Literal{Value: types.Null(), Raw: "NULL"}, nil
		case "CURRENT_TIMESTAMP":
			p.next()
			return &FuncCall{Name: "current_timestamp"}, nil
		case "CURRENT_DATE":
			p.next()
			return &FuncCall{Name: "current_date"}, nil
		case "CASE":
			return p.parseCase()
		case "CAST":
			return p.parseCast()
		case "EXISTS":
			p.next()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			sub, err := p.parseQuery()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return &ExistsExpr{Sub: sub}, nil
		case "NOT":
			return p.parsePrefix()
		}
		if softKeywords[tok.Val] {
			return p.parseColumnOrFunc()
		}
	}
	return nil, p.errorf("unexpected token %q in an expression", tok.String())
}

func (p *Parser) parseColumnOrFunc() (Expr, error) {
	name, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	if p.peek().IsOp("(") {
		return p.parseFuncCall(name)
	}
	ref := &ColumnRef{Column: name}
	if p.acceptOp(".") {
		if p.peek().IsOp("*") {
			p.next()
			ref.Table, ref.Column, ref.Star = name, "", true
			return ref, nil
		}
		col, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		ref.Table, ref.Column = name, col
	}
	return ref, nil
}

func (p *Parser) parseFuncCall(name string) (Expr, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	fn := &FuncCall{Name: strings.ToLower(name)}
	fn.Distinct = p.accept("DISTINCT")
	if p.peek().IsOp("*") {
		p.next()
		fn.Star = true
	} else if !p.peek().IsOp(")") {
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			fn.Args = append(fn.Args, e)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("ORDER") {
		if err := p.expect("BY"); err != nil {
			return nil, err
		}
		var err error
		if fn.OrderBy, err = p.parseOrderList(); err != nil {
			return nil, err
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	if p.accept("FILTER") {
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		if err := p.expect("WHERE"); err != nil {
			return nil, err
		}
		var err error
		if fn.Filter, err = p.parseExpr(0); err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
	}
	if p.accept("OVER") {
		if p.peek().IsOp("(") {
			spec, err := p.parseWindowSpec()
			if err != nil {
				return nil, err
			}
			fn.Over = spec
		} else {
			wname, err := p.parseIdent()
			if err != nil {
				return nil, err
			}
			fn.OverName = wname
		}
	}
	return fn, nil
}

func (p *Parser) parseCase() (Expr, error) {
	p.next() // CASE
	c := &CaseExpr{}
	if !p.peek().Is("WHEN") {
		var err error
		if c.Operand, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	for p.accept("WHEN") {
		cond, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if err := p.expect("THEN"); err != nil {
			return nil, err
		}
		result, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, WhenClause{Cond: cond, Result: result})
	}
	if len(c.Whens) == 0 {
		return nil, p.errorf("CASE requires at least one WHEN")
	}
	if p.accept("ELSE") {
		var err error
		if c.Else, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	if err := p.expect("END"); err != nil {
		return nil, err
	}
	return c, nil
}

func (p *Parser) parseCast() (Expr, error) {
	p.next() // CAST
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	e, err := p.parseExpr(0)
	if err != nil {
		return nil, err
	}
	if err := p.expect("AS"); err != nil {
		return nil, err
	}
	typ, err := p.parseTypeName()
	if err != nil {
		return nil, err
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return &CastExpr{Expr: e, Type: typ}, nil
}

func (p *Parser) parseTypeName() (string, error) {
	t := p.peek()
	if t.Type != TokIdent && t.Type != TokQuotedIdent && !(t.Type == TokKeyword && softKeywords[t.Val]) {
		return "", p.errorf("expected a type name")
	}
	p.next()
	name := strings.ToUpper(t.Val)
	// Multi-word type names.
	switch {
	case name == "DOUBLE" && p.acceptWord("PRECISION"):
		name = "DOUBLE PRECISION"
	case name == "CHARACTER" && p.acceptWord("VARYING"):
		name = "CHARACTER VARYING"
	case name == "TIMESTAMP" && (p.peekWord("WITH") || p.peekWord("WITHOUT")):
		name += " " + p.next().Val
		if p.acceptWord("TIME") {
			p.acceptWord("ZONE")
			name += " TIME ZONE"
		}
	}
	if p.peek().IsOp("(") {
		p.next()
		for !p.peek().IsOp(")") {
			if p.peek().Type == TokEOF {
				return "", p.errorf("unterminated type modifier")
			}
			p.next()
		}
		p.next()
	}
	return name, nil
}

func (p *Parser) parseWindowSpec() (*WindowSpec, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	spec := &WindowSpec{}
	if p.accept("PARTITION") {
		if err := p.expect("BY"); err != nil {
			return nil, err
		}
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			spec.PartitionBy = append(spec.PartitionBy, e)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("ORDER") {
		if err := p.expect("BY"); err != nil {
			return nil, err
		}
		var err error
		if spec.OrderBy, err = p.parseOrderList(); err != nil {
			return nil, err
		}
	}
	if t := p.peek(); t.Is("ROWS") || t.Is("RANGE") || t.Is("GROUPS") {
		frame := &FrameSpec{Mode: p.next().Val}
		if p.accept("BETWEEN") {
			start, err := p.parseFrameBound()
			if err != nil {
				return nil, err
			}
			if err := p.expect("AND"); err != nil {
				return nil, err
			}
			end, err := p.parseFrameBound()
			if err != nil {
				return nil, err
			}
			frame.Start, frame.End = start, end
		} else {
			start, err := p.parseFrameBound()
			if err != nil {
				return nil, err
			}
			frame.Start, frame.End = start, FrameBound{Kind: "CURRENT ROW"}
		}
		spec.Frame = frame
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return spec, nil
}

func (p *Parser) parseFrameBound() (FrameBound, error) {
	if p.accept("UNBOUNDED") {
		switch {
		case p.accept("PRECEDING"):
			return FrameBound{Kind: "UNBOUNDED PRECEDING"}, nil
		case p.accept("FOLLOWING"):
			return FrameBound{Kind: "UNBOUNDED FOLLOWING"}, nil
		}
		return FrameBound{}, p.errorf("expected PRECEDING or FOLLOWING after UNBOUNDED")
	}
	if p.accept("CURRENT") {
		if !p.acceptWord("ROW") {
			return FrameBound{}, p.errorf("expected ROW after CURRENT")
		}
		return FrameBound{Kind: "CURRENT ROW"}, nil
	}
	off, err := p.parseExpr(precConcat)
	if err != nil {
		return FrameBound{}, err
	}
	switch {
	case p.accept("PRECEDING"):
		return FrameBound{Kind: "PRECEDING", Offset: off}, nil
	case p.accept("FOLLOWING"):
		return FrameBound{Kind: "FOLLOWING", Offset: off}, nil
	}
	return FrameBound{}, p.errorf("expected PRECEDING or FOLLOWING in a window frame")
}

// ---- DML ----

func (p *Parser) parseReturning() ([]SelectItem, error) {
	if !p.accept("RETURNING") {
		return nil, nil
	}
	var out []SelectItem
	for {
		item, err := p.parseSelectItem()
		if err != nil {
			return nil, err
		}
		out = append(out, item)
		if !p.acceptOp(",") {
			return out, nil
		}
	}
}

func (p *Parser) parseInsert() (Statement, error) {
	p.next() // INSERT
	if err := p.expect("INTO"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &InsertStmt{Table: name}
	if p.peek().IsOp("(") {
		if stmt.Columns, err = p.parseColumnList(); err != nil {
			return nil, err
		}
	}
	switch {
	case p.accept("VALUES"):
		for {
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			var row []Expr
			if !p.peek().IsOp(")") {
				for {
					e, err := p.parseExpr(0)
					if err != nil {
						return nil, err
					}
					row = append(row, e)
					if !p.acceptOp(",") {
						break
					}
				}
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			stmt.Values = append(stmt.Values, row)
			if !p.acceptOp(",") {
				break
			}
		}
	case p.accept("DEFAULT"):
		if err := p.expect("VALUES"); err != nil {
			return nil, err
		}
		stmt.DefaultValues = true
	default:
		if stmt.Query, err = p.parseQuery(); err != nil {
			return nil, err
		}
	}
	if stmt.Returning, err = p.parseReturning(); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseUpdate() (Statement, error) {
	p.next() // UPDATE
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &UpdateStmt{Table: name}
	if p.accept("AS") {
		if stmt.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	} else if t := p.peek(); t.Type == TokIdent || t.Type == TokQuotedIdent {
		if stmt.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	}
	if err := p.expect("SET"); err != nil {
		return nil, err
	}
	for {
		col, err := p.parseName()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp("="); err != nil {
			return nil, err
		}
		val, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		stmt.Set = append(stmt.Set, Assignment{Column: col, Value: val})
		if !p.acceptOp(",") {
			break
		}
	}
	if p.accept("FROM") {
		for {
			te, err := p.parseTableExpr()
			if err != nil {
				return nil, err
			}
			stmt.From = append(stmt.From, te)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("WHERE") {
		if stmt.Where, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	if stmt.Returning, err = p.parseReturning(); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseDelete() (Statement, error) {
	p.next() // DELETE
	if err := p.expect("FROM"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &DeleteStmt{Table: name}
	if p.accept("AS") {
		if stmt.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	} else if t := p.peek(); t.Type == TokIdent || t.Type == TokQuotedIdent {
		if stmt.Alias, err = p.parseIdent(); err != nil {
			return nil, err
		}
	}
	if p.accept("USING") {
		for {
			te, err := p.parseTableExpr()
			if err != nil {
				return nil, err
			}
			stmt.Using = append(stmt.Using, te)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.accept("WHERE") {
		if stmt.Where, err = p.parseExpr(0); err != nil {
			return nil, err
		}
	}
	if stmt.Returning, err = p.parseReturning(); err != nil {
		return nil, err
	}
	return stmt, nil
}

// ---- DDL ----

func (p *Parser) parseCreate() (Statement, error) {
	p.next() // CREATE
	replace := false
	if p.accept("OR") {
		if err := p.expect("REPLACE"); err != nil {
			return nil, err
		}
		replace = true
	}
	unique := p.accept("UNIQUE")
	switch {
	case p.accept("TABLE"):
		return p.parseCreateTable()
	case p.accept("INDEX"):
		return p.parseCreateIndex(unique)
	case p.accept("VIEW"):
		return p.parseCreateView(replace)
	}
	return nil, p.errorf("expected TABLE, INDEX or VIEW after CREATE")
}

func (p *Parser) parseCreateTable() (Statement, error) {
	stmt := &CreateTableStmt{}
	if p.accept("IF") {
		if err := p.expect("NOT"); err != nil {
			return nil, err
		}
		if err := p.expect("EXISTS"); err != nil {
			return nil, err
		}
		stmt.IfNotExists = true
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt.Table = name
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	for {
		if p.peek().Is("CONSTRAINT") || p.peek().Is("PRIMARY") || p.peek().Is("UNIQUE") || p.peek().Is("CHECK") || p.peek().Is("FOREIGN") {
			tc, err := p.parseTableConstraint()
			if err != nil {
				return nil, err
			}
			stmt.Constraints = append(stmt.Constraints, tc)
		} else {
			col, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, col)
		}
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseColumnDef() (ColumnDef, error) {
	name, err := p.parseIdent()
	if err != nil {
		return ColumnDef{}, err
	}
	typ, err := p.parseTypeName()
	if err != nil {
		return ColumnDef{}, err
	}
	col := ColumnDef{Name: name, Type: typ}
	for {
		switch {
		case p.accept("CONSTRAINT"):
			// A named column constraint: the name is recorded but not used.
			if _, err := p.parseIdent(); err != nil {
				return ColumnDef{}, err
			}
		case p.accept("NOT"):
			if err := p.expect("NULL"); err != nil {
				return ColumnDef{}, err
			}
			col.NotNull = true
		case p.accept("NULL"):
		case p.accept("PRIMARY"):
			if err := p.expect("KEY"); err != nil {
				return ColumnDef{}, err
			}
			col.PrimaryKey = true
			col.NotNull = true
		case p.accept("UNIQUE"):
			col.Unique = true
		case p.accept("DEFAULT"):
			if col.Default, err = p.parseExpr(precUnary); err != nil {
				return ColumnDef{}, err
			}
		case p.accept("CHECK"):
			if err := p.expectOp("("); err != nil {
				return ColumnDef{}, err
			}
			start := p.peek().Pos
			if col.Check, err = p.parseExpr(0); err != nil {
				return ColumnDef{}, err
			}
			col.CheckText = p.text(start)
			if err := p.expectOp(")"); err != nil {
				return ColumnDef{}, err
			}
		case p.accept("REFERENCES"):
			ref := &Reference{}
			if ref.Table, err = p.parseName(); err != nil {
				return ColumnDef{}, err
			}
			if p.peek().IsOp("(") {
				if ref.Columns, err = p.parseColumnList(); err != nil {
					return ColumnDef{}, err
				}
			}
			col.References = ref
		default:
			return col, nil
		}
	}
}

func (p *Parser) parseTableConstraint() (TableConstraint, error) {
	tc := TableConstraint{}
	if p.accept("CONSTRAINT") {
		name, err := p.parseIdent()
		if err != nil {
			return tc, err
		}
		tc.Name = name
	}
	switch {
	case p.accept("PRIMARY"):
		if err := p.expect("KEY"); err != nil {
			return tc, err
		}
		tc.Kind = "PRIMARY KEY"
		cols, err := p.parseColumnList()
		if err != nil {
			return tc, err
		}
		tc.Columns = cols
	case p.accept("UNIQUE"):
		tc.Kind = "UNIQUE"
		cols, err := p.parseColumnList()
		if err != nil {
			return tc, err
		}
		tc.Columns = cols
	case p.accept("CHECK"):
		tc.Kind = "CHECK"
		if err := p.expectOp("("); err != nil {
			return tc, err
		}
		start := p.peek().Pos
		var err error
		if tc.Check, err = p.parseExpr(0); err != nil {
			return tc, err
		}
		tc.CheckText = p.text(start)
		if err := p.expectOp(")"); err != nil {
			return tc, err
		}
	case p.accept("FOREIGN"):
		if err := p.expect("KEY"); err != nil {
			return tc, err
		}
		tc.Kind = "FOREIGN KEY"
		cols, err := p.parseColumnList()
		if err != nil {
			return tc, err
		}
		tc.Columns = cols
		if err := p.expect("REFERENCES"); err != nil {
			return tc, err
		}
		if tc.RefTable, err = p.parseName(); err != nil {
			return tc, err
		}
		if p.peek().IsOp("(") {
			if tc.RefColumns, err = p.parseColumnList(); err != nil {
				return tc, err
			}
		}
	default:
		return tc, p.errorf("expected PRIMARY KEY, UNIQUE, CHECK or FOREIGN KEY")
	}
	return tc, nil
}

func (p *Parser) parseCreateIndex(unique bool) (Statement, error) {
	stmt := &CreateIndexStmt{Unique: unique}
	if p.accept("IF") {
		if err := p.expect("NOT"); err != nil {
			return nil, err
		}
		if err := p.expect("EXISTS"); err != nil {
			return nil, err
		}
		stmt.IfNotExists = true
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt.Name = name
	if err := p.expect("ON"); err != nil {
		return nil, err
	}
	if stmt.Table, err = p.parseName(); err != nil {
		return nil, err
	}
	if stmt.Columns, err = p.parseColumnList(); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseCreateView(replace bool) (Statement, error) {
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &CreateViewStmt{Name: name, Replace: replace}
	if p.peek().IsOp("(") {
		if stmt.Columns, err = p.parseColumnList(); err != nil {
			return nil, err
		}
	}
	if err := p.expect("AS"); err != nil {
		return nil, err
	}
	start := p.peek().Pos
	if stmt.Query, err = p.parseQuery(); err != nil {
		return nil, err
	}
	stmt.QueryText = p.text(start)
	return stmt, nil
}

func (p *Parser) parseDrop() (Statement, error) {
	p.next() // DROP
	stmt := &DropStmt{}
	switch {
	case p.accept("TABLE"):
		stmt.Kind = "TABLE"
	case p.accept("INDEX"):
		stmt.Kind = "INDEX"
	case p.accept("VIEW"):
		stmt.Kind = "VIEW"
	default:
		return nil, p.errorf("expected TABLE, INDEX or VIEW after DROP")
	}
	if p.accept("IF") {
		if err := p.expect("EXISTS"); err != nil {
			return nil, err
		}
		stmt.IfExists = true
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt.Name = name
	p.accept("CASCADE")
	return stmt, nil
}

func (p *Parser) parseAlter() (Statement, error) {
	p.next() // ALTER
	if err := p.expect("TABLE"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &AlterTableStmt{Table: name}
	switch {
	case p.accept("ADD"):
		if p.accept("COLUMN") {
			stmt.Action = "ADD COLUMN"
			if stmt.Column, err = p.parseColumnDef(); err != nil {
				return nil, err
			}
			return stmt, nil
		}
		stmt.Action = "ADD COLUMN"
		if stmt.Column, err = p.parseColumnDef(); err != nil {
			return nil, err
		}
		return stmt, nil
	case p.accept("DROP"):
		if err := p.expect("COLUMN"); err != nil {
			return nil, err
		}
		stmt.Action = "DROP COLUMN"
		if p.accept("IF") {
			if err := p.expect("EXISTS"); err != nil {
				return nil, err
			}
			stmt.IfExists = true
		}
		if stmt.OldName, err = p.parseIdent(); err != nil {
			return nil, err
		}
		return stmt, nil
	case p.accept("RENAME"):
		if p.accept("TO") {
			stmt.Action = "RENAME TO"
			if stmt.NewName, err = p.parseName(); err != nil {
				return nil, err
			}
			return stmt, nil
		}
		if err := p.expect("COLUMN"); err != nil {
			return nil, err
		}
		stmt.Action = "RENAME COLUMN"
		if stmt.OldName, err = p.parseIdent(); err != nil {
			return nil, err
		}
		if err := p.expect("TO"); err != nil {
			return nil, err
		}
		if stmt.NewName, err = p.parseIdent(); err != nil {
			return nil, err
		}
		return stmt, nil
	}
	return nil, p.errorf("expected ADD, DROP or RENAME after ALTER TABLE")
}

// ---- transaction and utility statements ----

func (p *Parser) parseBegin() (Statement, error) {
	p.next() // BEGIN
	p.accept("WORK")
	p.accept("TRANSACTION")
	stmt := &BeginStmt{}
	if p.accept("ISOLATION") {
		if err := p.expect("LEVEL"); err != nil {
			return nil, err
		}
		level, err := p.parseIsolationLevel()
		if err != nil {
			return nil, err
		}
		stmt.Isolation = level
	}
	return stmt, nil
}

func (p *Parser) parseIsolationLevel() (string, error) {
	switch {
	case p.accept("SERIALIZABLE"):
		return "SERIALIZABLE", nil
	case p.accept("REPEATABLE"):
		if err := p.expect("READ"); err != nil {
			return "", err
		}
		return "REPEATABLE READ", nil
	case p.accept("READ"):
		switch {
		case p.accept("COMMITTED"):
			return "READ COMMITTED", nil
		case p.accept("UNCOMMITTED"):
			return "READ UNCOMMITTED", nil
		}
		return "", p.errorf("expected COMMITTED or UNCOMMITTED")
	}
	return "", p.errorf("expected an isolation level")
}

func (p *Parser) parseSet() (Statement, error) {
	p.next() // SET
	if p.accept("TRANSACTION") {
		if p.accept("ISOLATION") {
			if err := p.expect("LEVEL"); err != nil {
				return nil, err
			}
			level, err := p.parseIsolationLevel()
			if err != nil {
				return nil, err
			}
			return &SetStmt{Name: "transaction_isolation", Value: level}, nil
		}
		return nil, p.errorf("expected ISOLATION LEVEL")
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	if !p.acceptOp("=") {
		if err := p.expect("TO"); err != nil {
			return nil, err
		}
	}
	t := p.peek()
	switch t.Type {
	case TokInt, TokFloat, TokString, TokIdent, TokQuotedIdent:
		p.next()
		return &SetStmt{Name: strings.ToLower(name), Value: t.Val}, nil
	case TokKeyword:
		switch t.Val {
		case "TRUE", "FALSE", "ON", "OFF", "DEFAULT", "COMMITTED", "UNCOMMITTED", "SERIALIZABLE", "REPEATABLE", "READ":
			p.next()
			val := t.Val
			if t.Val == "REPEATABLE" {
				if err := p.expect("READ"); err != nil {
					return nil, err
				}
				val = "REPEATABLE READ"
			} else if t.Val == "READ" {
				if p.accept("COMMITTED") {
					val = "READ COMMITTED"
				} else if p.accept("UNCOMMITTED") {
					val = "READ UNCOMMITTED"
				} else {
					return nil, p.errorf("expected COMMITTED or UNCOMMITTED")
				}
			}
			return &SetStmt{Name: strings.ToLower(name), Value: val}, nil
		}
	}
	return nil, p.errorf("expected a value")
}

func (p *Parser) parseExplain() (Statement, error) {
	p.next() // EXPLAIN
	stmt := &ExplainStmt{Analyze: p.accept("ANALYZE")}
	var err error
	if stmt.Stmt, err = p.parseStatement(); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseShow() (Statement, error) {
	p.next() // SHOW
	switch {
	case p.accept("TABLES"):
		return &ShowStmt{Kind: "TABLES"}, nil
	case p.accept("COLUMNS"):
		if err := p.expect("FROM"); err != nil {
			return nil, err
		}
		name, err := p.parseName()
		if err != nil {
			return nil, err
		}
		return &ShowStmt{Kind: "COLUMNS", Table: name}, nil
	case p.accept("INDEXES"):
		if err := p.expect("FROM"); err != nil {
			return nil, err
		}
		name, err := p.parseName()
		if err != nil {
			return nil, err
		}
		return &ShowStmt{Kind: "INDEXES", Table: name}, nil
	}
	return nil, p.errorf("expected TABLES, COLUMNS FROM or INDEXES FROM")
}
