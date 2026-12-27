package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// testDB opens a fresh database in a temporary directory.
func testDB(t *testing.T) (*DB, *Conn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.tessera")
	db, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, db.Conn()
}

// query runs a statement and renders the rows as a string, one row per line.
func query(t *testing.T, c *Conn, src string) string {
	t.Helper()
	res, err := c.Query(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	var sb strings.Builder
	for _, row := range res.Rows {
		parts := make([]string, len(row))
		for i, v := range row {
			parts[i] = v.Display()
		}
		sb.WriteString(strings.Join(parts, "|"))
		sb.WriteString("\n")
	}
	return sb.String()
}

// exec runs a statement that is expected to succeed.
func run(t *testing.T, c *Conn, src string) *Result {
	t.Helper()
	res, err := c.Query(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return res
}

// mustFail runs a statement that is expected to fail.
func mustFail(t *testing.T, c *Conn, src string) error {
	t.Helper()
	_, err := c.Query(src)
	if err == nil {
		t.Fatalf("%s: expected an error", src)
	}
	return err
}

func expectRows(t *testing.T, c *Conn, src, want string) {
	t.Helper()
	got := query(t, c, src)
	if got != want {
		t.Errorf("%s\n got:\n%s\nwant:\n%s", src, got, want)
	}
}

func TestBasicCRUD(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT NOT NULL, score FLOAT)`)
	run(t, c, `INSERT INTO t (id, name, score) VALUES (1, 'ann', 9.5), (2, 'bob', 7.25), (3, 'cy', NULL)`)
	expectRows(t, c, `SELECT id, name, score FROM t ORDER BY id`,
		"1|ann|9.5\n2|bob|7.25\n3|cy|NULL\n")
	expectRows(t, c, `SELECT name FROM t WHERE score > 8`, "ann\n")
	expectRows(t, c, `SELECT name FROM t WHERE score IS NULL`, "cy\n")
	run(t, c, `UPDATE t SET score = score + 1 WHERE id = 2`)
	expectRows(t, c, `SELECT score FROM t WHERE id = 2`, "8.25\n")
	res := run(t, c, `DELETE FROM t WHERE id = 3`)
	if res.RowsAffected != 1 || res.Tag != "DELETE 1" {
		t.Fatalf("delete result: %+v", res)
	}
	expectRows(t, c, `SELECT count(*) FROM t`, "2\n")
	expectRows(t, c, `SELECT * FROM t ORDER BY name DESC LIMIT 1`, "2|bob|8.25\n")
}

func TestTypesAndNulls(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (a INT, b FLOAT, c TEXT, d BOOLEAN, e TIMESTAMP, f DATE, g BLOB)`)
	run(t, c, `INSERT INTO t VALUES (1, 2.5, 'x', TRUE, '2024-01-02 03:04:05', '2024-01-02', 'abc')`)
	expectRows(t, c, `SELECT a, b, c, d, e, f FROM t`,
		"1|2.5|x|true|2024-01-02 03:04:05|2024-01-02\n")
	expectRows(t, c, `SELECT g FROM t`, "616263\n")
	expectRows(t, c, `SELECT a + b, a * 2, b / 2, a % 2 FROM t`, "3.5|2|1.25|1\n")
	expectRows(t, c, `SELECT NULL + 1, 1 = NULL, NULL AND FALSE, NULL OR TRUE`, "NULL|NULL|false|true\n")
	expectRows(t, c, `SELECT coalesce(NULL, NULL, 5), nullif(3, 3)`, "5|NULL\n")
	expectRows(t, c, `SELECT CAST('42' AS INT) + 1, CAST(3.7 AS INT), CAST(3 AS TEXT) || '!'`, "43|3|3!\n")
}

func TestConstraints(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (
		id INT PRIMARY KEY,
		name TEXT NOT NULL,
		email TEXT UNIQUE,
		age INT CHECK (age >= 0),
		status TEXT DEFAULT 'new'
	)`)
	run(t, c, `INSERT INTO t (id, name, email, age) VALUES (1, 'ann', 'a@b', 30)`)
	expectRows(t, c, `SELECT status FROM t`, "new\n")

	if err := mustFail(t, c, `INSERT INTO t (id, name) VALUES (1, 'dup')`); !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("primary key violation: %v", err)
	}
	if err := mustFail(t, c, `INSERT INTO t (id, name) VALUES (2, NULL)`); !strings.Contains(err.Error(), "NOT NULL") {
		t.Errorf("not null violation: %v", err)
	}
	if err := mustFail(t, c, `INSERT INTO t (id, name, email) VALUES (2, 'b', 'a@b')`); !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("unique violation: %v", err)
	}
	if err := mustFail(t, c, `INSERT INTO t (id, name, age) VALUES (2, 'b', -1)`); !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("check violation: %v", err)
	}
	// A failed statement must not leave anything behind.
	expectRows(t, c, `SELECT count(*) FROM t`, "1\n")
	// NULLs never collide in a unique index.
	run(t, c, `INSERT INTO t (id, name, email) VALUES (2, 'b', NULL), (3, 'c', NULL)`)
	expectRows(t, c, `SELECT count(*) FROM t`, "3\n")
	// Updating into a duplicate key is rejected too.
	if err := mustFail(t, c, `UPDATE t SET id = 1 WHERE id = 2`); !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("update unique violation: %v", err)
	}
}

func TestIndexScans(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, k INT, v TEXT)`)
	run(t, c, `CREATE INDEX t_k ON t (k)`)
	run(t, c, `CREATE INDEX t_kv ON t (k, v)`)
	for i := 1; i <= 200; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, %d, 'v%d')`, i, i%20, i))
	}
	res := run(t, c, `EXPLAIN SELECT v FROM t WHERE id = 42`)
	if !strings.Contains(res.Plan, "Index Scan") || !strings.Contains(res.Plan, "t_pkey") {
		t.Fatalf("expected a primary key index scan:\n%s", res.Plan)
	}
	res = run(t, c, `EXPLAIN SELECT v FROM t WHERE k = 3`)
	if !strings.Contains(res.Plan, "Index Scan") {
		t.Fatalf("expected an index scan on k:\n%s", res.Plan)
	}
	expectRows(t, c, `SELECT count(*) FROM t WHERE k BETWEEN 5 AND 7`, "30\n")
	expectRows(t, c, `SELECT v FROM t WHERE id = 7`, "v7\n")
	// Results must agree with a sequential scan.
	expectRows(t, c, `SELECT count(*) FROM t WHERE k > 15`, "40\n")
}

func TestJoins(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE users (id INT PRIMARY KEY, name TEXT, city TEXT)`)
	run(t, c, `CREATE TABLE orders (id INT PRIMARY KEY, user_id INT, amount FLOAT)`)
	run(t, c, `INSERT INTO users VALUES (1, 'ann', 'bj'), (2, 'bob', 'sh'), (3, 'cy', 'bj')`)
	run(t, c, `INSERT INTO orders VALUES (10, 1, 100), (11, 1, 50), (12, 2, 75)`)

	expectRows(t, c, `SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.user_id ORDER BY o.id`,
		"ann|100.0\nann|50.0\nbob|75.0\n")
	expectRows(t, c, `SELECT u.name, o.amount FROM users u LEFT JOIN orders o ON u.id = o.user_id ORDER BY u.id, o.id`,
		"ann|100.0\nann|50.0\nbob|75.0\ncy|NULL\n")
	expectRows(t, c, `SELECT count(*) FROM users u CROSS JOIN orders o`, "9\n")
	expectRows(t, c, `SELECT u.name FROM users u WHERE u.id IN (SELECT user_id FROM orders) ORDER BY u.name`,
		"ann\nbob\n")
	expectRows(t, c, `SELECT u.name, (SELECT sum(o.amount) FROM orders o WHERE o.user_id = u.id) FROM users u ORDER BY u.id`,
		"ann|150.0\nbob|75.0\ncy|NULL\n")
	expectRows(t, c, `SELECT u.name FROM users u WHERE EXISTS (SELECT 1 FROM orders o WHERE o.user_id = u.id AND o.amount > 60) ORDER BY u.name`,
		"ann\nbob\n")
	expectRows(t, c, `SELECT u.city, count(*) FROM users u JOIN orders o ON u.id = o.user_id GROUP BY u.city ORDER BY u.city`,
		"bj|2\nsh|1\n")
}

func TestAggregatesAndGrouping(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE sales (region TEXT, product TEXT, amount FLOAT, qty INT)`)
	run(t, c, `INSERT INTO sales VALUES
		('north', 'a', 10, 1), ('north', 'b', 20, 2), ('south', 'a', 30, 3),
		('south', 'a', 40, 4), ('east', 'c', NULL, 5)`)
	expectRows(t, c, `SELECT count(*), count(amount), sum(amount), avg(amount), min(amount), max(amount) FROM sales`,
		"5|4|100.0|25.0|10.0|40.0\n")
	expectRows(t, c, `SELECT region, count(*), sum(qty) FROM sales GROUP BY region ORDER BY region`,
		"east|1|5\nnorth|2|3\nsouth|2|7\n")
	expectRows(t, c, `SELECT region, sum(amount) FROM sales GROUP BY region HAVING sum(amount) > 25 ORDER BY region`,
		"north|30.0\nsouth|70.0\n")
	expectRows(t, c, `SELECT count(DISTINCT region) FROM sales`, "3\n")
	expectRows(t, c, `SELECT region FROM sales GROUP BY region ORDER BY region`, "east\nnorth\nsouth\n")
	expectRows(t, c, `SELECT sum(amount) FROM sales WHERE region = 'west'`, "NULL\n")
	expectRows(t, c, `SELECT product, sum(amount) FILTER (WHERE qty > 2) FROM sales GROUP BY product ORDER BY product`,
		"a|70.0\nb|NULL\nc|NULL\n")
}

func TestOrderLimitDistinct(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (a INT, b TEXT)`)
	run(t, c, `INSERT INTO t VALUES (3, 'c'), (1, 'a'), (2, 'b'), (1, 'a'), (NULL, 'z')`)
	expectRows(t, c, `SELECT a, b FROM t ORDER BY a`, "1|a\n1|a\n2|b\n3|c\nNULL|z\n")
	expectRows(t, c, `SELECT a, b FROM t ORDER BY a DESC`, "NULL|z\n3|c\n2|b\n1|a\n1|a\n")
	expectRows(t, c, `SELECT a, b FROM t ORDER BY a NULLS FIRST, b DESC LIMIT 2`, "NULL|z\n1|a\n")
	expectRows(t, c, `SELECT DISTINCT a FROM t ORDER BY a`, "1\n2\n3\nNULL\n")
	expectRows(t, c, `SELECT a FROM t ORDER BY a LIMIT 2 OFFSET 1`, "1\n2\n")
	expectRows(t, c, `SELECT b FROM t ORDER BY b LIMIT 3`, "a\na\nb\n")
}

func TestSetOperations(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE a (x INT)`)
	run(t, c, `CREATE TABLE b (x INT)`)
	run(t, c, `INSERT INTO a VALUES (1), (2), (3)`)
	run(t, c, `INSERT INTO b VALUES (2), (3), (4)`)
	expectRows(t, c, `SELECT x FROM a UNION SELECT x FROM b ORDER BY x`, "1\n2\n3\n4\n")
	expectRows(t, c, `SELECT x FROM a UNION ALL SELECT x FROM b ORDER BY x`, "1\n2\n2\n3\n3\n4\n")
	expectRows(t, c, `SELECT x FROM a INTERSECT SELECT x FROM b ORDER BY x`, "2\n3\n")
	expectRows(t, c, `SELECT x FROM a EXCEPT SELECT x FROM b ORDER BY x`, "1\n")
}

func TestWindowFunctions(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (g TEXT, v INT)`)
	run(t, c, `INSERT INTO t VALUES ('a', 1), ('a', 3), ('a', 2), ('b', 5), ('b', 4)`)
	expectRows(t, c, `SELECT g, v, row_number() OVER (PARTITION BY g ORDER BY v) FROM t ORDER BY g, v`,
		"a|1|1\na|2|2\na|3|3\nb|4|1\nb|5|2\n")
	expectRows(t, c, `SELECT g, v, rank() OVER (PARTITION BY g ORDER BY v), dense_rank() OVER (PARTITION BY g ORDER BY v) FROM t ORDER BY g, v`,
		"a|1|1|1\na|2|2|2\na|3|3|3\nb|4|1|1\nb|5|2|2\n")
	expectRows(t, c, `SELECT v, sum(v) OVER (ORDER BY v) FROM t ORDER BY v`,
		"1|1\n2|3\n3|6\n4|10\n5|15\n")
	expectRows(t, c, `SELECT v, sum(v) OVER (ORDER BY v ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t ORDER BY v`,
		"1|1\n2|3\n3|5\n4|7\n5|9\n")
	expectRows(t, c, `SELECT v, lag(v) OVER (ORDER BY v), lead(v) OVER (ORDER BY v) FROM t ORDER BY v`,
		"1|NULL|2\n2|1|3\n3|2|4\n4|3|5\n5|4|NULL\n")
	expectRows(t, c, `SELECT g, v, first_value(v) OVER (PARTITION BY g ORDER BY v) FROM t ORDER BY g, v`,
		"a|1|1\na|2|1\na|3|1\nb|4|4\nb|5|4\n")
}

func TestCommonTableExpressions(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT, parent INT, name TEXT)`)
	run(t, c, `INSERT INTO t VALUES (1, NULL, 'root'), (2, 1, 'a'), (3, 1, 'b'), (4, 2, 'a1')`)
	expectRows(t, c, `WITH kids AS (SELECT id, name FROM t WHERE parent = 1)
		SELECT name FROM kids ORDER BY name`, "a\nb\n")
	expectRows(t, c, `WITH RECURSIVE tree(id, parent, name, depth) AS (
			SELECT id, parent, name, 0 FROM t WHERE parent IS NULL
			UNION ALL
			SELECT t.id, t.parent, t.name, tree.depth + 1 FROM t JOIN tree ON t.parent = tree.id
		) SELECT name, depth FROM tree ORDER BY depth, name`,
		"root|0\na|1\nb|1\na1|2\n")
}

func TestTransactions(t *testing.T) {
	db, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v INT)`)
	run(t, c, `INSERT INTO t VALUES (1, 10)`)

	// Rollback discards changes.
	run(t, c, `BEGIN`)
	run(t, c, `UPDATE t SET v = 20 WHERE id = 1`)
	expectRows(t, c, `SELECT v FROM t`, "20\n")
	run(t, c, `ROLLBACK`)
	expectRows(t, c, `SELECT v FROM t`, "10\n")

	// Commit keeps them.
	run(t, c, `BEGIN`)
	run(t, c, `INSERT INTO t VALUES (2, 30)`)
	run(t, c, `COMMIT`)
	expectRows(t, c, `SELECT count(*) FROM t`, "2\n")

	// A second connection does not see uncommitted changes and its snapshot
	// is unaffected by a later commit.
	c2 := db.Conn()
	defer c2.Close()
	run(t, c, `BEGIN`)
	run(t, c, `INSERT INTO t VALUES (3, 40)`)
	expectRows(t, c2, `SELECT count(*) FROM t`, "2\n")
	run(t, c2, `BEGIN`)
	run(t, c, `COMMIT`)
	expectRows(t, c2, `SELECT count(*) FROM t`, "2\n")
	run(t, c2, `COMMIT`)
	expectRows(t, c2, `SELECT count(*) FROM t`, "3\n")

	// An error inside a transaction block aborts it.
	run(t, c, `BEGIN`)
	run(t, c, `INSERT INTO t VALUES (4, 50)`)
	mustFail(t, c, `INSERT INTO t VALUES (4, 60)`)
	if _, err := c.Query(`SELECT count(*) FROM t`); err == nil {
		t.Fatal("expected the transaction to be aborted")
	}
	run(t, c, `ROLLBACK`)
	expectRows(t, c, `SELECT count(*) FROM t`, "3\n")
}

func TestDDL(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, a TEXT, b INT)`)
	run(t, c, `INSERT INTO t VALUES (1, 'x', 10), (2, 'y', 20)`)

	run(t, c, `ALTER TABLE t ADD COLUMN c INT DEFAULT 7`)
	expectRows(t, c, `SELECT id, c FROM t ORDER BY id`, "1|7\n2|7\n")
	run(t, c, `INSERT INTO t (id, a, b) VALUES (3, 'z', 30)`)
	expectRows(t, c, `SELECT id, c FROM t WHERE id = 3`, "3|7\n")

	run(t, c, `ALTER TABLE t RENAME COLUMN a TO name`)
	expectRows(t, c, `SELECT name FROM t WHERE id = 1`, "x\n")

	run(t, c, `ALTER TABLE t DROP COLUMN b`)
	expectRows(t, c, `SELECT * FROM t WHERE id = 1`, "1|x|7\n")
	mustFail(t, c, `SELECT b FROM t`)

	run(t, c, `CREATE VIEW v AS SELECT id, name FROM t WHERE c = 7`)
	expectRows(t, c, `SELECT name FROM v ORDER BY id`, "x\ny\nz\n")

	run(t, c, `CREATE INDEX t_c ON t (c)`)
	expectRows(t, c, `SELECT count(*) FROM t WHERE c = 7`, "3\n")
	run(t, c, `DROP INDEX t_c`)
	res := run(t, c, `EXPLAIN SELECT count(*) FROM t WHERE c = 7`)
	if strings.Contains(res.Plan, "t_c") {
		t.Fatalf("dropped index is still used:\n%s", res.Plan)
	}

	run(t, c, `DROP TABLE t`)
	mustFail(t, c, `SELECT * FROM t`)
	run(t, c, `DROP TABLE IF EXISTS t`)

	// Transactional DDL: a rolled back CREATE TABLE leaves nothing behind.
	run(t, c, `BEGIN`)
	run(t, c, `CREATE TABLE gone (id INT)`)
	expectRows(t, c, `SELECT count(*) FROM gone`, "0\n")
	run(t, c, `ROLLBACK`)
	mustFail(t, c, `SELECT * FROM gone`)
}

func TestReturning(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v INT)`)
	res := run(t, c, `INSERT INTO t VALUES (1, 10), (2, 20) RETURNING id, v * 2`)
	if len(res.Rows) != 2 || res.Rows[0][1].I != 20 || res.Rows[1][1].I != 40 {
		t.Fatalf("insert returning: %+v", res.Rows)
	}
	res = run(t, c, `UPDATE t SET v = v + 1 WHERE id = 1 RETURNING v`)
	if len(res.Rows) != 1 || res.Rows[0][0].I != 11 {
		t.Fatalf("update returning: %+v", res.Rows)
	}
	res = run(t, c, `DELETE FROM t WHERE id = 2 RETURNING id`)
	if len(res.Rows) != 1 || res.Rows[0][0].I != 2 {
		t.Fatalf("delete returning: %+v", res.Rows)
	}
}

func TestVacuumAnalyzeAndCheck(t *testing.T) {
	db, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v INT)`)
	run(t, c, `CREATE INDEX t_v ON t (v)`)
	for i := 0; i < 500; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, i, i%10))
	}
	run(t, c, `UPDATE t SET v = v + 100 WHERE id % 2 = 0`)
	run(t, c, `DELETE FROM t WHERE id % 3 = 0`)
	expectRows(t, c, `SELECT count(*) FROM t`, "333\n")

	res := run(t, c, `VACUUM`)
	if res.RowsAffected == 0 {
		t.Fatal("vacuum reclaimed nothing")
	}
	expectRows(t, c, `SELECT count(*) FROM t`, "333\n")
	// Rows that were updated to 100 and not deleted: ids divisible by 10 but
	// not by 3.
	expectRows(t, c, `SELECT count(*) FROM t WHERE v = 100`, "33\n")

	run(t, c, `ANALYZE`)
	rep, err := db.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check failed: %v", rep.Errors)
	}
	if rep.LiveVersions != 333 {
		t.Fatalf("checker counted %d live versions, want 333", rep.LiveVersions)
	}
}

func TestRecoveryAfterCrash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crash.tessera")
	db, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	c := db.Conn()
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v TEXT)`)
	run(t, c, `CREATE INDEX t_v ON t (v)`)
	for i := 0; i < 200; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d')`, i, i))
	}
	// One transaction that never commits.
	run(t, c, `BEGIN`)
	run(t, c, `INSERT INTO t VALUES (1000, 'ghost')`)
	db.Abort() // crash

	db2, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	c2 := db2.Conn()
	expectRows(t, c2, `SELECT count(*) FROM t`, "200\n")
	expectRows(t, c2, `SELECT v FROM t WHERE id = 42`, "v42\n")
	expectRows(t, c2, `SELECT id FROM t WHERE v = 'v7'`, "7\n")
	rep, err := db2.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check after recovery: %v", rep.Errors)
	}
}

func TestReopenAfterCleanClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clean.tessera")
	db, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := db.Conn()
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v TEXT)`)
	run(t, c, `CREATE INDEX t_v ON t (v)`)
	for i := 0; i < 50; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d')`, i, i))
	}
	run(t, c, `UPDATE t SET v = 'changed' WHERE id = 7`)
	run(t, c, `DELETE FROM t WHERE id = 9`)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	c2 := db2.Conn()
	expectRows(t, c2, `SELECT count(*) FROM t`, "49\n")
	expectRows(t, c2, `SELECT v FROM t WHERE id = 7`, "changed\n")
	expectRows(t, c2, `SELECT id FROM t WHERE v = 'v3'`, "3\n")
	expectRows(t, c2, `SELECT count(*) FROM t WHERE id = 9`, "0\n")
	rep, err := db2.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check after reopen: %v", rep.Errors)
	}
	if rep.LiveVersions != 49 {
		t.Fatalf("checker counted %d live versions, want 49", rep.LiveVersions)
	}
}

func TestErrorMessages(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v INT)`)
	for _, src := range []string{
		`SELECT * FROM nope`,
		`SELECT nope FROM t`,
		`SELECT * FROM t WHERE nope = 1`,
		`SELECT 1 +`,
		`INSERT INTO t (id) VALUES ('x')`,
		`SELECT * FROM t GROUP BY id HAVING count(*) > 1 AND v > 1`,
	} {
		mustFail(t, c, src)
	}
}

func TestLargeValuesAndOverflow(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, body TEXT, raw BLOB)`)
	big := strings.Repeat("abcdefghij", 5000) // 50 KB
	run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (1, '%s', NULL)`, big))
	res := run(t, c, `SELECT length(body) FROM t`)
	if res.Rows[0][0].I != 50000 {
		t.Fatalf("length = %v", res.Rows[0][0])
	}
	res = run(t, c, `SELECT body FROM t`)
	if res.Rows[0][0].S != big {
		t.Fatal("large value round trip mismatch")
	}
}

func TestExplainAnalyze(t *testing.T) {
	_, c := testDB(t)
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v INT)`)
	for i := 0; i < 100; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, i, i))
	}
	res := run(t, c, `EXPLAIN ANALYZE SELECT count(*) FROM t WHERE v > 50`)
	if !strings.Contains(res.Plan, "Execution time") || !strings.Contains(res.Plan, "rows: 1") {
		t.Fatalf("explain analyze:\n%s", res.Plan)
	}
}

func TestValueDisplay(t *testing.T) {
	if got := types.Float(1).Display(); got != "1.0" {
		t.Fatalf("float display = %q", got)
	}
	if got := types.Timestamp(0).Display(); got != "1970-01-01 00:00:00" {
		t.Fatalf("timestamp display = %q", got)
	}
}
