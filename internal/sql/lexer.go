// Package sql turns SQL text into an abstract syntax tree. It performs no
// name resolution or type checking; that is the binder's job.
package sql

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// TokenType classifies a lexical token.
type TokenType int

const (
	TokEOF TokenType = iota
	TokIdent
	TokQuotedIdent
	TokKeyword
	TokInt
	TokFloat
	TokString
	TokOperator
)

// Token is one lexical token.
type Token struct {
	Type TokenType
	Val  string // identifier text, upper-cased keyword, operator, or literal text
	Pos  int    // byte offset of the first character
	End  int    // byte offset just past the last character
}

func (t Token) String() string {
	if t.Type == TokEOF {
		return "end of input"
	}
	return t.Val
}

// Is reports whether the token is the given keyword.
func (t Token) Is(kw string) bool { return t.Type == TokKeyword && t.Val == kw }

// IsOp reports whether the token is the given operator or punctuation.
func (t Token) IsOp(op string) bool { return t.Type == TokOperator && t.Val == op }

var keywords = map[string]bool{}

func init() {
	for _, kw := range []string{
		"ALL", "ALTER", "ANALYZE", "AND", "AS", "ASC", "BEGIN", "BETWEEN", "BY", "CASCADE", "CASE",
		"CAST", "CHECK", "COLUMN", "COMMIT", "CONSTRAINT", "CREATE", "CROSS", "CURRENT_DATE",
		"CURRENT_TIMESTAMP", "DEFAULT", "DELETE", "DESC", "DESCRIBE", "DISTINCT", "DROP", "ELSE",
		"END", "ESCAPE", "EXCEPT", "EXISTS", "EXPLAIN", "FALSE", "FILTER", "FOLLOWING", "FOREIGN",
		"FROM", "FULL", "GROUP", "GROUPS", "HAVING", "IF", "ILIKE", "IN", "INDEX", "INNER",
		"INSERT", "INTERSECT", "INTO", "IS", "JOIN", "KEY", "LEFT", "LIKE", "LIMIT", "NATURAL",
		"NOT", "NULL", "NULLS", "OFFSET", "ON", "OR", "ORDER", "OUTER", "OVER", "PARTITION",
		"PRECEDING", "PRIMARY", "RANGE", "RECURSIVE", "REFERENCES", "RENAME", "REPLACE",
		"RETURNING", "RIGHT", "ROLLBACK", "ROWS", "SELECT", "SET", "SHOW", "TABLE", "TABLES",
		"THEN", "TO", "TRANSACTION", "TRUE", "UNBOUNDED", "UNION", "UNIQUE", "UPDATE", "USING",
		"VACUUM", "VALUES", "VIEW", "WHEN", "WHERE", "WINDOW", "WITH", "WORK",
		"ISOLATION", "LEVEL", "READ", "COMMITTED", "UNCOMMITTED", "REPEATABLE", "SERIALIZABLE",
		"SYNCHRONOUS_COMMIT", "COLUMNS", "INDEXES",
		"ADD", "FIRST", "LAST", "PRECISION", "VARYING", "TIME", "ZONE", "WITHOUT", "ROW",
		"ACTION", "NO", "NAME", "CURRENT",
	} {
		keywords[kw] = true
	}
}

// Error is a syntax error with the position it was detected at.
type Error struct {
	Pos  int
	Msg  string
	Near string
}

func (e *Error) Error() string {
	if e.Near == "" {
		return fmt.Sprintf("syntax error at position %d: %s", e.Pos, e.Msg)
	}
	return fmt.Sprintf("syntax error at position %d near %q: %s", e.Pos, e.Near, e.Msg)
}

// Lexer splits SQL text into tokens.
type Lexer struct {
	src    string
	pos    int
	tokens []Token
}

// Tokenize converts SQL text into tokens, ending with an EOF token.
func Tokenize(src string) ([]Token, error) {
	l := &Lexer{src: src}
	if err := l.run(); err != nil {
		return nil, err
	}
	// The end of a token is the start of the next one, minus the whitespace
	// and comments in between; computing it from the next start keeps the
	// lexer simple and is exact enough for extracting source text.
	for i := 0; i < len(l.tokens)-1; i++ {
		l.tokens[i].End = l.tokens[i+1].Pos
	}
	if n := len(l.tokens); n > 0 {
		l.tokens[n-1].End = len(src)
	}
	return l.tokens, nil
}

func (l *Lexer) errAt(pos int, format string, args ...any) error {
	near := l.src[pos:]
	if len(near) > 24 {
		near = near[:24]
	}
	return &Error{Pos: pos, Msg: fmt.Sprintf(format, args...), Near: strings.TrimSpace(near)}
}

func (l *Lexer) run() error {
	for {
		l.skipSpaceAndComments()
		if l.pos >= len(l.src) {
			l.tokens = append(l.tokens, Token{Type: TokEOF, Pos: l.pos})
			return nil
		}
		start := l.pos
		c := l.src[l.pos]
		switch {
		case c == '"':
			s, err := l.readQuoted('"')
			if err != nil {
				return err
			}
			l.tokens = append(l.tokens, Token{Type: TokQuotedIdent, Val: s, Pos: start})
		case c == '\'':
			s, err := l.readQuoted('\'')
			if err != nil {
				return err
			}
			l.tokens = append(l.tokens, Token{Type: TokString, Val: s, Pos: start})
		case c >= '0' && c <= '9':
			tok, err := l.readNumber()
			if err != nil {
				return err
			}
			l.tokens = append(l.tokens, tok)
		case isIdentStart(rune(c)):
			for l.pos < len(l.src) && isIdentPart(rune(l.src[l.pos])) {
				l.pos++
			}
			word := l.src[start:l.pos]
			if keywords[strings.ToUpper(word)] {
				l.tokens = append(l.tokens, Token{Type: TokKeyword, Val: strings.ToUpper(word), Pos: start})
			} else {
				l.tokens = append(l.tokens, Token{Type: TokIdent, Val: word, Pos: start})
			}
		default:
			op, ok := l.readOperator()
			if !ok {
				return l.errAt(start, "unexpected character %q", string(c))
			}
			l.tokens = append(l.tokens, Token{Type: TokOperator, Val: op, Pos: start})
		}
	}
}

func isIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func (l *Lexer) skipSpaceAndComments() {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			l.pos++
		case c == '-' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '-':
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		case c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*':
			end := strings.Index(l.src[l.pos+2:], "*/")
			if end < 0 {
				l.pos = len(l.src)
			} else {
				l.pos += 2 + end + 2
			}
		default:
			return
		}
	}
}

// readQuoted reads a '...' string or a "..." identifier, where the quote
// character is escaped by doubling it.
func (l *Lexer) readQuoted(q byte) (string, error) {
	start := l.pos
	l.pos++ // opening quote
	var sb strings.Builder
	for {
		if l.pos >= len(l.src) {
			return "", l.errAt(start, "unterminated quoted text")
		}
		c := l.src[l.pos]
		if c == q {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == q {
				sb.WriteByte(q)
				l.pos += 2
				continue
			}
			l.pos++
			return sb.String(), nil
		}
		sb.WriteByte(c)
		l.pos++
	}
}

func (l *Lexer) readNumber() (Token, error) {
	start := l.pos
	isFloat := false
	for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
		l.pos++
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' && l.pos+1 < len(l.src) && l.src[l.pos+1] >= '0' && l.src[l.pos+1] <= '9' {
		isFloat = true
		l.pos++
		for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
			l.pos++
		}
	}
	if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
		save := l.pos
		l.pos++
		if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
			l.pos++
		}
		if l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
			isFloat = true
			for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
				l.pos++
			}
		} else {
			l.pos = save
		}
	}
	typ := TokInt
	if isFloat {
		typ = TokFloat
	}
	return Token{Type: typ, Val: l.src[start:l.pos], Pos: start}, nil
}

var operators = []string{"<=", ">=", "<>", "!=", "||", "=", "<", ">", "+", "-", "*", "/", "%", "(", ")", ",", ".", ";"}

func (l *Lexer) readOperator() (string, bool) {
	for _, op := range operators {
		if strings.HasPrefix(l.src[l.pos:], op) {
			l.pos += len(op)
			return op, true
		}
	}
	return "", false
}

// ---- AST ----

// Statement is any parsed statement.
type Statement interface{ statement() }

// Expr is any parsed expression.
type Expr interface{ expr() }

// TableExpr is a FROM item.
type TableExpr interface{ tableExpr() }

// SelectItem is one entry of a select list.
type SelectItem struct {
	Expr  Expr
	Alias string
	Star  bool
}

// OrderItem is one ORDER BY term.
type OrderItem struct {
	Expr       Expr
	Desc       bool
	NullsFirst *bool
}

// CTE is a common table expression.
type CTE struct {
	Name      string
	Columns   []string
	Query     Statement
	Recursive bool
}

// SelectStmt is a single SELECT block. OrderBy, Limit and Offset bind to the
// whole query, which for a set operation is the outermost SetOpStmt.
type SelectStmt struct {
	With     []*CTE
	Distinct bool
	Items    []SelectItem
	From     []TableExpr
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	Windows  map[string]*WindowSpec
	OrderBy  []OrderItem
	Limit    Expr
	Offset   Expr
}

func (*SelectStmt) statement() {}

// SetOp is a set operation kind.
type SetOp string

const (
	SetUnion     SetOp = "UNION"
	SetUnionAll  SetOp = "UNION ALL"
	SetIntersect SetOp = "INTERSECT"
	SetExcept    SetOp = "EXCEPT"
)

// SetOpStmt combines two queries.
type SetOpStmt struct {
	With    []*CTE
	Op      SetOp
	Left    Statement
	Right   Statement
	OrderBy []OrderItem
	Limit   Expr
	Offset  Expr
}

func (*SetOpStmt) statement() {}

// TableRef names a base table.
type TableRef struct {
	Name  string
	Alias string
}

func (*TableRef) tableExpr() {}

// SubqueryRef is a derived table.
type SubqueryRef struct {
	Query   Statement
	Alias   string
	Columns []string
}

func (*SubqueryRef) tableExpr() {}

// JoinKind is the type of a join.
type JoinKind string

const (
	JoinInner JoinKind = "INNER"
	JoinLeft  JoinKind = "LEFT"
	JoinRight JoinKind = "RIGHT"
	JoinFull  JoinKind = "FULL"
	JoinCross JoinKind = "CROSS"
)

// JoinExpr joins two FROM items.
type JoinExpr struct {
	Left    TableExpr
	Right   TableExpr
	Kind    JoinKind
	On      Expr
	Using   []string
	Natural bool
}

func (*JoinExpr) tableExpr() {}

// Literal is a constant.
type Literal struct {
	Value types.Value
	Raw   string
}

func (*Literal) expr() {}

// ColumnRef is a possibly qualified column reference.
type ColumnRef struct {
	Table  string
	Column string
	Star   bool
}

func (*ColumnRef) expr() {}

// UnaryExpr applies a prefix operator.
type UnaryExpr struct {
	Op   string // NOT, -, +
	Expr Expr
}

func (*UnaryExpr) expr() {}

// BinaryExpr applies an infix operator.
type BinaryExpr struct {
	Op          string
	Left, Right Expr
}

func (*BinaryExpr) expr() {}

// FuncCall is a scalar, aggregate or window function call.
type FuncCall struct {
	Name     string
	Args     []Expr
	Star     bool
	Distinct bool
	OrderBy  []OrderItem
	Filter   Expr
	Over     *WindowSpec
	OverName string
}

func (*FuncCall) expr() {}

// WindowSpec is an OVER clause.
type WindowSpec struct {
	PartitionBy []Expr
	OrderBy     []OrderItem
	Frame       *FrameSpec
}

// FrameSpec is a window frame clause.
type FrameSpec struct {
	Mode       string // ROWS, RANGE, GROUPS
	Start, End FrameBound
}

// FrameBound is one end of a frame.
type FrameBound struct {
	Kind   string // UNBOUNDED PRECEDING, PRECEDING, CURRENT ROW, FOLLOWING, UNBOUNDED FOLLOWING
	Offset Expr
}

// CaseExpr is a CASE expression.
type CaseExpr struct {
	Operand Expr
	Whens   []WhenClause
	Else    Expr
}

// WhenClause is one WHEN/THEN pair.
type WhenClause struct {
	Cond   Expr
	Result Expr
}

func (*CaseExpr) expr() {}

// CastExpr is CAST(expr AS type).
type CastExpr struct {
	Expr Expr
	Type string
}

func (*CastExpr) expr() {}

// InExpr is an IN predicate.
type InExpr struct {
	Expr Expr
	List []Expr
	Sub  Statement
	Not  bool
}

func (*InExpr) expr() {}

// BetweenExpr is a BETWEEN predicate.
type BetweenExpr struct {
	Expr, Low, High Expr
	Not             bool
}

func (*BetweenExpr) expr() {}

// LikeExpr is a LIKE or ILIKE predicate.
type LikeExpr struct {
	Expr, Pattern, Escape Expr
	Not                   bool
	CaseInsensitive       bool
}

func (*LikeExpr) expr() {}

// IsNullExpr is IS [NOT] NULL.
type IsNullExpr struct {
	Expr Expr
	Not  bool
}

func (*IsNullExpr) expr() {}

// ExistsExpr is [NOT] EXISTS (subquery).
type ExistsExpr struct {
	Sub Statement
	Not bool
}

func (*ExistsExpr) expr() {}

// SubqueryExpr is a scalar subquery.
type SubqueryExpr struct {
	Sub Statement
}

func (*SubqueryExpr) expr() {}

// Assignment is one SET clause of an UPDATE.
type Assignment struct {
	Column string
	Value  Expr
}

// InsertStmt is an INSERT statement.
type InsertStmt struct {
	Table         string
	Columns       []string
	Values        [][]Expr
	Query         Statement
	DefaultValues bool
	Returning     []SelectItem
}

func (*InsertStmt) statement() {}

// UpdateStmt is an UPDATE statement.
type UpdateStmt struct {
	Table     string
	Alias     string
	Set       []Assignment
	From      []TableExpr
	Where     Expr
	Returning []SelectItem
}

func (*UpdateStmt) statement() {}

// DeleteStmt is a DELETE statement.
type DeleteStmt struct {
	Table     string
	Alias     string
	Using     []TableExpr
	Where     Expr
	Returning []SelectItem
}

func (*DeleteStmt) statement() {}

// ColumnDef is a column definition in CREATE TABLE.
type ColumnDef struct {
	Name       string
	Type       string
	NotNull    bool
	PrimaryKey bool
	Unique     bool
	Default    Expr
	Check      Expr
	CheckText  string
	References *Reference
}

// Reference is a column level REFERENCES clause.
type Reference struct {
	Table   string
	Columns []string
}

// TableConstraint is a table level constraint.
type TableConstraint struct {
	Name       string
	Kind       string // PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY
	Columns    []string
	Check      Expr
	CheckText  string
	RefTable   string
	RefColumns []string
}

// CreateTableStmt creates a table.
type CreateTableStmt struct {
	Table       string
	IfNotExists bool
	Columns     []ColumnDef
	Constraints []TableConstraint
}

func (*CreateTableStmt) statement() {}

// CreateIndexStmt creates an index.
type CreateIndexStmt struct {
	Name        string
	Table       string
	Columns     []string
	Unique      bool
	IfNotExists bool
}

func (*CreateIndexStmt) statement() {}

// CreateViewStmt creates or replaces a view.
type CreateViewStmt struct {
	Name      string
	Columns   []string
	Query     Statement
	QueryText string
	Replace   bool
}

func (*CreateViewStmt) statement() {}

// DropStmt drops a table, index or view.
type DropStmt struct {
	Kind     string // TABLE, INDEX, VIEW
	Name     string
	IfExists bool
}

func (*DropStmt) statement() {}

// AlterTableStmt alters a table.
type AlterTableStmt struct {
	Table    string
	Action   string // ADD COLUMN, DROP COLUMN, RENAME TO, RENAME COLUMN
	Column   ColumnDef
	OldName  string
	NewName  string
	IfExists bool
}

func (*AlterTableStmt) statement() {}

// BeginStmt starts a transaction.
type BeginStmt struct{ Isolation string }

func (*BeginStmt) statement() {}

// CommitStmt commits a transaction.
type CommitStmt struct{}

func (*CommitStmt) statement() {}

// RollbackStmt rolls a transaction back.
type RollbackStmt struct{}

func (*RollbackStmt) statement() {}

// SetStmt is a SET statement.
type SetStmt struct {
	Name  string
	Value string
}

func (*SetStmt) statement() {}

// ExplainStmt explains a statement.
type ExplainStmt struct {
	Stmt    Statement
	Analyze bool
}

func (*ExplainStmt) statement() {}

// AnalyzeStmt refreshes optimizer statistics.
type AnalyzeStmt struct{ Table string }

func (*AnalyzeStmt) statement() {}

// VacuumStmt reclaims dead row versions.
type VacuumStmt struct{ Table string }

func (*VacuumStmt) statement() {}

// ShowStmt is SHOW TABLES, SHOW COLUMNS FROM t or SHOW INDEXES FROM t.
type ShowStmt struct {
	Kind  string // TABLES, COLUMNS, INDEXES
	Table string
}

func (*ShowStmt) statement() {}
