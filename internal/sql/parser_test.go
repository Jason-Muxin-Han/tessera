package sql

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, src string) Statement {
	t.Helper()
	stmt, err := ParseOne(src)
	if err != nil {
		t.Fatalf("parsing %q: %v", src, err)
	}
	return stmt
}

func TestParseValidStatements(t *testing.T) {
	statements := []string{
		`SELECT 1`,
		`SELECT 1 + 2 * 3, 'text', NULL, TRUE, -4.5e2`,
		`SELECT a, b AS bee, t.c, t.*, * FROM t`,
		`SELECT DISTINCT a FROM t WHERE a > 1 AND b IS NOT NULL OR c IN (1, 2, 3)`,
		`SELECT * FROM a JOIN b ON a.id = b.aid LEFT OUTER JOIN c USING (id) NATURAL JOIN d CROSS JOIN e`,
		`SELECT * FROM a, b WHERE a.x = b.x`,
		`SELECT count(*), sum(x), avg(DISTINCT y), min(z), max(z) FROM t GROUP BY a, b HAVING count(*) > 2`,
		`SELECT * FROM t ORDER BY a ASC, b DESC NULLS FIRST LIMIT 10 OFFSET 5`,
		`SELECT * FROM (SELECT a FROM t) AS d (x)`,
		`WITH c AS (SELECT 1 AS x) SELECT * FROM c`,
		`WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 10) SELECT * FROM c`,
		`SELECT a FROM t UNION SELECT b FROM u UNION ALL SELECT c FROM v ORDER BY 1 LIMIT 3`,
		`SELECT a FROM t INTERSECT SELECT b FROM u EXCEPT SELECT c FROM v`,
		`SELECT (SELECT max(x) FROM u WHERE u.id = t.id) FROM t`,
		`SELECT * FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.id = t.id)`,
		`SELECT * FROM t WHERE a NOT IN (SELECT b FROM u)`,
		`SELECT * FROM t WHERE a BETWEEN 1 AND 10 AND b LIKE 'x%' ESCAPE '\' AND c NOT ILIKE 'y_'`,
		`SELECT CASE WHEN a = 1 THEN 'one' WHEN a = 2 THEN 'two' ELSE 'many' END FROM t`,
		`SELECT CASE a WHEN 1 THEN 2 END, CAST(a AS TEXT), CAST(b AS DOUBLE PRECISION) FROM t`,
		`SELECT row_number() OVER (PARTITION BY a ORDER BY b DESC), rank() OVER (), sum(x) OVER (ORDER BY y ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t`,
		`SELECT sum(x) FILTER (WHERE y > 0) FROM t`,
		`SELECT a || b, a % b, a / b FROM t`,
		`SELECT * FROM t WHERE NOT (a = 1)`,
		`SELECT "quoted col" FROM "quoted table"`,
		`INSERT INTO t VALUES (1, 'a'), (2, 'b')`,
		`INSERT INTO t (a, b) SELECT x, y FROM u`,
		`INSERT INTO t DEFAULT VALUES`,
		`INSERT INTO t (a) VALUES (1) RETURNING *`,
		`UPDATE t SET a = 1, b = b + 1 WHERE c = 3`,
		`UPDATE t AS x SET a = u.a FROM u WHERE u.id = x.id RETURNING x.a`,
		`DELETE FROM t WHERE a = 1`,
		`DELETE FROM t USING u WHERE u.id = t.id RETURNING t.*`,
		`CREATE TABLE t (a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x', c FLOAT CHECK (c > 0), d BOOLEAN UNIQUE)`,
		`CREATE TABLE IF NOT EXISTS t (a INT, b INT, PRIMARY KEY (a, b), UNIQUE (b), CHECK (a > b), FOREIGN KEY (a) REFERENCES u (x))`,
		`CREATE TABLE t (a INT CONSTRAINT pk PRIMARY KEY, b INT REFERENCES u)`,
		`CREATE INDEX idx ON t (a, b)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx ON t (a)`,
		`CREATE VIEW v AS SELECT a FROM t`,
		`CREATE OR REPLACE VIEW v (x) AS SELECT a FROM t`,
		`DROP TABLE IF EXISTS t`,
		`DROP INDEX idx`,
		`DROP VIEW v`,
		`ALTER TABLE t ADD COLUMN c INT DEFAULT 0`,
		`ALTER TABLE t DROP COLUMN IF EXISTS c`,
		`ALTER TABLE t RENAME TO u`,
		`ALTER TABLE t RENAME COLUMN a TO b`,
		`BEGIN`,
		`BEGIN ISOLATION LEVEL SERIALIZABLE`,
		`BEGIN TRANSACTION ISOLATION LEVEL READ COMMITTED`,
		`COMMIT`,
		`ROLLBACK`,
		`SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`,
		`SET synchronous_commit = off`,
		`EXPLAIN SELECT * FROM t`,
		`EXPLAIN ANALYZE SELECT * FROM t`,
		`ANALYZE`,
		`ANALYZE t`,
		`VACUUM`,
		`VACUUM t`,
		`SHOW TABLES`,
		`SHOW COLUMNS FROM t`,
		`SHOW INDEXES FROM t`,
		`DESCRIBE t`,
		`-- a comment
		 SELECT 1 /* inline comment */`,
	}
	for _, src := range statements {
		if _, err := ParseOne(src); err != nil {
			t.Errorf("failed to parse %q: %v", src, err)
		}
	}
}

func TestParseMultipleStatements(t *testing.T) {
	stmts, err := Parse(`CREATE TABLE t (a INT); INSERT INTO t VALUES (1); SELECT * FROM t;`)
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 3 {
		t.Fatalf("parsed %d statements, want 3", len(stmts))
	}
	if _, err := Parse("SELECT 1; SELECT 2"); err != nil {
		t.Fatalf("trailing statement without semicolon: %v", err)
	}
	if stmts, err := Parse("  ; ; "); err != nil || len(stmts) != 0 {
		t.Fatalf("empty script: %v %d", err, len(stmts))
	}
}

func TestParseErrors(t *testing.T) {
	bad := []string{
		`SELECT`,
		`SELECT FROM t`,
		`SELECT * FROM`,
		`SELECT * FROM t WHERE`,
		`SELECT * FROM t WHERE a =`,
		`SELECT * FROM t GROUP`,
		`SELECT * FROM t ORDER`,
		`SELECT (1`,
		`SELECT 'unterminated`,
		`SELECT "unterminated`,
		`SELECT * FROM t JOIN u`,
		`INSERT INTO t`,
		`UPDATE t SET`,
		`DELETE t`,
		`CREATE TABLE`,
		`CREATE TABLE t (a)`,
		`CREATE TABLE t (a INT,)`,
		`DROP`,
		`ALTER TABLE t`,
		`BEGIN ISOLATION LEVEL`,
		`SELECT 1 +`,
		`SELECT a FROM t WHERE a = 1 b = 2`,
		`SELECT * FROM t; SELECT`,
		`@`,
	}
	for _, src := range bad {
		if _, err := ParseOne(src); err == nil {
			t.Errorf("expected a syntax error for %q", src)
		} else if !strings.Contains(err.Error(), "syntax error") {
			t.Errorf("error for %q is not a syntax error: %v", src, err)
		}
	}
}

func TestParseSelectShape(t *testing.T) {
	stmt := mustParse(t, `SELECT a, b + 1 AS c FROM t AS x JOIN u ON x.id = u.id WHERE a > 1 GROUP BY a HAVING count(*) > 2 ORDER BY c DESC LIMIT 10`)
	sel, ok := stmt.(*SelectStmt)
	if !ok {
		t.Fatalf("got %T", stmt)
	}
	if len(sel.Items) != 2 || sel.Items[1].Alias != "c" {
		t.Fatalf("select items: %+v", sel.Items)
	}
	if len(sel.From) != 1 {
		t.Fatalf("from items: %d", len(sel.From))
	}
	join, ok := sel.From[0].(*JoinExpr)
	if !ok || join.Kind != JoinInner || join.On == nil {
		t.Fatalf("join: %+v", sel.From[0])
	}
	if left, ok := join.Left.(*TableRef); !ok || left.Name != "t" || left.Alias != "x" {
		t.Fatalf("left table: %+v", join.Left)
	}
	if sel.Where == nil || len(sel.GroupBy) != 1 || sel.Having == nil {
		t.Fatal("where/group by/having missing")
	}
	if len(sel.OrderBy) != 1 || !sel.OrderBy[0].Desc || sel.Limit == nil {
		t.Fatal("order by/limit wrong")
	}
}

func TestParseOperatorPrecedence(t *testing.T) {
	sel := mustParse(t, `SELECT 1 + 2 * 3 = 7 AND NOT FALSE OR TRUE`).(*SelectStmt)
	e := sel.Items[0].Expr.(*BinaryExpr)
	if e.Op != "OR" {
		t.Fatalf("top level operator is %s, want OR", e.Op)
	}
	and := e.Left.(*BinaryExpr)
	if and.Op != "AND" {
		t.Fatalf("left operator is %s, want AND", and.Op)
	}
	eq := and.Left.(*BinaryExpr)
	if eq.Op != "=" {
		t.Fatalf("comparison is %s", eq.Op)
	}
	add := eq.Left.(*BinaryExpr)
	if add.Op != "+" || add.Right.(*BinaryExpr).Op != "*" {
		t.Fatalf("arithmetic precedence wrong: %+v", add)
	}
}

func TestParseBetweenDoesNotEatAnd(t *testing.T) {
	sel := mustParse(t, `SELECT * FROM t WHERE a BETWEEN 1 AND 2 AND b = 3`).(*SelectStmt)
	and, ok := sel.Where.(*BinaryExpr)
	if !ok || and.Op != "AND" {
		t.Fatalf("where is %T", sel.Where)
	}
	if _, ok := and.Left.(*BetweenExpr); !ok {
		t.Fatalf("left of AND is %T, want BETWEEN", and.Left)
	}
	if _, ok := and.Right.(*BinaryExpr); !ok {
		t.Fatalf("right of AND is %T", and.Right)
	}
}

func TestParseJoinKinds(t *testing.T) {
	cases := map[string]JoinKind{
		`SELECT * FROM a JOIN b ON a.x = b.x`:            JoinInner,
		`SELECT * FROM a INNER JOIN b ON a.x = b.x`:      JoinInner,
		`SELECT * FROM a LEFT JOIN b ON a.x = b.x`:       JoinLeft,
		`SELECT * FROM a LEFT OUTER JOIN b ON a.x = b.x`: JoinLeft,
		`SELECT * FROM a RIGHT JOIN b ON a.x = b.x`:      JoinRight,
		`SELECT * FROM a FULL OUTER JOIN b ON a.x = b.x`: JoinFull,
		`SELECT * FROM a CROSS JOIN b`:                   JoinCross,
	}
	for src, want := range cases {
		sel := mustParse(t, src).(*SelectStmt)
		join, ok := sel.From[0].(*JoinExpr)
		if !ok {
			t.Fatalf("%q: from is %T", src, sel.From[0])
		}
		if join.Kind != want {
			t.Errorf("%q: kind %s, want %s", src, join.Kind, want)
		}
	}
}

func TestParseWindowSpec(t *testing.T) {
	sel := mustParse(t, `SELECT sum(x) OVER (PARTITION BY a ORDER BY b ROWS BETWEEN UNBOUNDED PRECEDING AND 2 FOLLOWING) FROM t`).(*SelectStmt)
	fn := sel.Items[0].Expr.(*FuncCall)
	if fn.Over == nil || len(fn.Over.PartitionBy) != 1 || len(fn.Over.OrderBy) != 1 {
		t.Fatalf("window spec: %+v", fn.Over)
	}
	if fn.Over.Frame == nil || fn.Over.Frame.Mode != "ROWS" ||
		fn.Over.Frame.Start.Kind != "UNBOUNDED PRECEDING" || fn.Over.Frame.End.Kind != "FOLLOWING" {
		t.Fatalf("frame: %+v", fn.Over.Frame)
	}
}

func TestParseInsertUpdateDelete(t *testing.T) {
	ins := mustParse(t, `INSERT INTO t (a, b) VALUES (1, 'x'), (2, 'y')`).(*InsertStmt)
	if ins.Table != "t" || len(ins.Columns) != 2 || len(ins.Values) != 2 || len(ins.Values[0]) != 2 {
		t.Fatalf("insert: %+v", ins)
	}
	upd := mustParse(t, `UPDATE t SET a = 1, b = 2 WHERE c = 3`).(*UpdateStmt)
	if len(upd.Set) != 2 || upd.Where == nil {
		t.Fatalf("update: %+v", upd)
	}
	del := mustParse(t, `DELETE FROM t WHERE a = 1`).(*DeleteStmt)
	if del.Table != "t" || del.Where == nil {
		t.Fatalf("delete: %+v", del)
	}
}

func TestParseCreateTable(t *testing.T) {
	stmt := mustParse(t, `CREATE TABLE t (
		a INTEGER PRIMARY KEY,
		b TEXT NOT NULL DEFAULT 'x' CHECK (b <> ''),
		c FLOAT UNIQUE REFERENCES u (id)
	)`).(*CreateTableStmt)
	if len(stmt.Columns) != 3 {
		t.Fatalf("columns: %d", len(stmt.Columns))
	}
	if !stmt.Columns[0].PrimaryKey || !stmt.Columns[1].NotNull || stmt.Columns[1].Default == nil ||
		stmt.Columns[1].Check == nil || !stmt.Columns[2].Unique || stmt.Columns[2].References == nil {
		t.Fatalf("column definitions: %+v", stmt.Columns)
	}
}

func TestLexStringEscapes(t *testing.T) {
	sel := mustParse(t, `SELECT 'it''s', "a""b"`).(*SelectStmt)
	lit := sel.Items[0].Expr.(*Literal)
	if lit.Value.S != "it's" {
		t.Fatalf("string literal is %q", lit.Value.S)
	}
	ref := sel.Items[1].Expr.(*ColumnRef)
	if ref.Column != `a"b` {
		t.Fatalf("quoted identifier is %q", ref.Column)
	}
}
