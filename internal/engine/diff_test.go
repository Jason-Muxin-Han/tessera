package engine

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// The differential test runs the same statements against Tessera and against
// SQLite and compares the results. It only generates SQL whose meaning is
// unambiguous in both engines: integer and text columns, no NULLs in the data,
// an ORDER BY that covers every output column with an explicit NULLS clause,
// and no bare boolean expressions in the select list (SQLite has no boolean
// type, so those would differ by construction).

const (
	diffUsers  = 60
	diffOrders = 200
	diffSep    = "\x1f"
	diffNull   = "\x02"
)

var (
	diffNames  = []string{"ann", "bob", "cy", "dee", "eve", "fay", "gus", "hal", "ivy", "jo", "kim", "lee", "max", "ned", "ola", "pat", "quin", "ray", "sue", "tom"}
	diffCities = []string{"beijing", "shanghai", "shenzhen", "hangzhou", "chengdu"}
	diffStatus = []string{"new", "paid", "shipped", "cancelled"}
)

// cell is one comparable result value.
type cell struct {
	kind byte // 'n' null, 'i' int, 'f' float, 's' string
	i    int64
	f    float64
	s    string
}

func (c cell) String() string {
	switch c.kind {
	case 'n':
		return "NULL"
	case 'i':
		return strconv.FormatInt(c.i, 10)
	case 'f':
		return strconv.FormatFloat(c.f, 'g', 17, 64)
	default:
		return strconv.Quote(c.s)
	}
}

func cellFromValue(v types.Value) cell {
	switch v.T {
	case types.TypeNull:
		return cell{kind: 'n'}
	case types.TypeInt, types.TypeBool:
		return cell{kind: 'i', i: v.I}
	case types.TypeFloat:
		return cell{kind: 'f', f: v.F}
	case types.TypeString:
		return cell{kind: 's', s: v.S}
	}
	return cell{kind: 's', s: v.Display()}
}

// compareCell compares a Tessera value with the text SQLite printed for it.
// The kind Tessera reports decides how the text is read, and a text that reads
// as a number when Tessera says string (or the reverse) counts as a mismatch.
func compareCell(want cell, raw string) string {
	switch want.kind {
	case 'n':
		if raw != diffNull {
			return fmt.Sprintf("want NULL, got %q", raw)
		}
	case 'i':
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Sprintf("want integer %d, got %q", want.i, raw)
		}
		if n != want.i {
			return fmt.Sprintf("want %d, got %d", want.i, n)
		}
	case 'f':
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return fmt.Sprintf("want float %v, got %q", want.f, raw)
		}
		if math.Abs(f-want.f) > 1e-9*math.Max(1, math.Abs(want.f)) {
			return fmt.Sprintf("want %v, got %v", want.f, f)
		}
	case 's':
		if raw != want.s {
			return fmt.Sprintf("want %q, got %q", want.s, raw)
		}
		if _, err := strconv.ParseFloat(raw, 64); err == nil && raw != "" {
			return fmt.Sprintf("want text %q, but sqlite printed a number", want.s)
		}
	}
	return ""
}

func runSQLite(bin, dbPath, script string, args ...string) (string, string) {
	full := append([]string{"-batch", "-bail", "-noinit"}, args...)
	full = append(full, dbPath)
	cmd := exec.Command(bin, full...)
	cmd.Stdin = strings.NewReader(script)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return out.String(), strings.TrimSpace(errBuf.String()) + " (" + err.Error() + ")"
	}
	return out.String(), ""
}

func sqliteRows(bin, dbPath, query string) ([][]string, string) {
	out, errText := runSQLite(bin, dbPath, query+";\n", "-list", "-separator", diffSep, "-nullvalue", diffNull)
	if errText != "" {
		return nil, errText
	}
	out = strings.TrimSuffix(out, "\n")
	if out == "" {
		return nil, ""
	}
	lines := strings.Split(out, "\n")
	rows := make([][]string, 0, len(lines))
	for _, line := range lines {
		rows = append(rows, strings.Split(line, diffSep))
	}
	return rows, ""
}

func tesseraRows(c *Conn, query string) ([][]cell, error) {
	res, err := c.Query(query)
	if err != nil {
		return nil, err
	}
	rows := make([][]cell, 0, len(res.Rows))
	for _, row := range res.Rows {
		out := make([]cell, len(row))
		for i, v := range row {
			out[i] = cellFromValue(v)
		}
		rows = append(rows, out)
	}
	return rows, nil
}

// compareRows returns a description of the first difference, or "".
func compareRows(tess [][]cell, sql [][]string) string {
	if len(tess) != len(sql) {
		return fmt.Sprintf("row count: tessera %d, sqlite %d", len(tess), len(sql))
	}
	for i := range tess {
		if len(tess[i]) != len(sql[i]) {
			return fmt.Sprintf("row %d: tessera has %d columns, sqlite %d", i, len(tess[i]), len(sql[i]))
		}
		for j := range tess[i] {
			if diff := compareCell(tess[i][j], sql[i][j]); diff != "" {
				return fmt.Sprintf("row %d column %d: %s", i, j+1, diff)
			}
		}
	}
	return ""
}

// ---- statement generation ----

type gen struct {
	rng *rand.Rand
}

func (g *gen) intn(n int) int         { return g.rng.Intn(n) }
func (g *gen) pick(l []string) string { return l[g.intn(len(l))] }
func (g *gen) lit(s string) string    { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func (g *gen) intLit(lo, hi int) string {
	return strconv.Itoa(lo + g.intn(hi-lo+1))
}

func (g *gen) intPred(col string, lo, hi int) string {
	switch g.intn(8) {
	case 0:
		return fmt.Sprintf("%s > %s", col, g.intLit(lo, hi))
	case 1:
		return fmt.Sprintf("%s <= %s", col, g.intLit(lo, hi))
	case 2:
		return fmt.Sprintf("%s BETWEEN %s AND %s", col, g.intLit(lo, hi), g.intLit(lo, hi))
	case 3:
		return fmt.Sprintf("%s IN (%s, %s, %s)", col, g.intLit(lo, hi), g.intLit(lo, hi), g.intLit(lo, hi))
	case 4:
		return fmt.Sprintf("%s <> %s", col, g.intLit(lo, hi))
	case 5:
		return fmt.Sprintf("%s %% %d = %d", col, 2+g.intn(5), g.intn(5))
	case 6:
		return fmt.Sprintf("%s + %d > %s", col, g.intn(20), g.intLit(lo, hi))
	default:
		return fmt.Sprintf("%s >= %s", col, g.intLit(lo, hi))
	}
}

func (g *gen) textPred(col string, domain []string) string {
	switch g.intn(6) {
	case 0:
		return fmt.Sprintf("%s = %s", col, g.lit(g.pick(domain)))
	case 1:
		return fmt.Sprintf("%s <> %s", col, g.lit(g.pick(domain)))
	case 2:
		return fmt.Sprintf("%s IN (%s, %s)", col, g.lit(g.pick(domain)), g.lit(g.pick(domain)))
	case 3:
		return fmt.Sprintf("length(%s) > %d", col, g.intn(8))
	case 4:
		return fmt.Sprintf("upper(%s) = %s", col, g.lit(strings.ToUpper(g.pick(domain))))
	default:
		return fmt.Sprintf("%s > %s", col, g.lit(g.pick(domain)))
	}
}

func (g *gen) userParts() []string {
	return []string{
		g.intPred("u.age", 18, 80),
		g.textPred("u.city", diffCities),
		g.textPred("u.name", diffNames),
		g.intPred("u.id", 1, diffUsers),
	}
}

func (g *gen) orderParts() []string {
	return []string{
		g.intPred("o.amount", 1, 500),
		g.textPred("o.status", diffStatus),
		g.intPred("o.user_id", 1, diffUsers),
		g.intPred("o.id", 1, diffOrders),
	}
}

// pred combines a few predicates with AND, OR and NOT.
func (g *gen) pred(parts []string) string {
	n := 1 + g.intn(3)
	expr := g.pick(parts)
	for i := 1; i < n; i++ {
		p := g.pick(parts)
		if g.intn(2) == 0 {
			expr = "(" + expr + " AND " + p + ")"
		} else {
			expr = "(" + expr + " OR " + p + ")"
		}
	}
	if g.intn(6) == 0 {
		expr = "NOT (" + expr + ")"
	}
	return expr
}

// orderBy orders by every output column, so that the row order is total.
func (g *gen) orderBy(n int) string {
	parts := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		dir, nulls := "", " NULLS FIRST"
		if g.intn(2) == 0 {
			dir, nulls = " DESC", " NULLS LAST"
		}
		parts = append(parts, strconv.Itoa(i)+dir+nulls)
	}
	return "ORDER BY " + strings.Join(parts, ", ")
}

func (g *gen) query() string {
	switch g.intn(10) {
	case 0:
		return g.single()
	case 1:
		return g.join()
	case 2:
		return g.agg()
	case 3:
		return g.globalAgg()
	case 4:
		return g.subquery()
	case 5:
		return g.setOp()
	case 6:
		return g.exprs()
	case 7:
		return g.cte()
	case 8:
		return g.window()
	default:
		return g.limit()
	}
}

func (g *gen) single() string {
	cols := []string{"u.id", "u.name", "u.age", "u.city"}
	n := 1 + g.intn(3)
	sel := make([]string, 0, n)
	for i := 0; i < n; i++ {
		sel = append(sel, g.pick(cols))
	}
	distinct := ""
	if g.intn(4) == 0 {
		distinct = "DISTINCT "
	}
	return fmt.Sprintf("SELECT %s%s FROM users u WHERE %s %s",
		distinct, strings.Join(sel, ", "), g.pred(g.userParts()), g.orderBy(len(sel)))
}

func (g *gen) join() string {
	kind := "INNER"
	if g.intn(2) == 0 {
		kind = "LEFT"
	}
	ucols := []string{"u.id", "u.name", "u.age", "u.city"}
	ocols := []string{"o.id", "o.user_id", "o.amount", "o.status"}
	sel := []string{g.pick(ucols), g.pick(ocols)}
	if g.intn(2) == 0 {
		sel = append(sel, g.pick(ucols))
	}
	where := ""
	if g.intn(3) != 0 {
		parts := append(g.userParts(), g.orderParts()...)
		where = " WHERE " + g.pred(parts)
	}
	return fmt.Sprintf("SELECT %s FROM users u %s JOIN orders o ON u.id = o.user_id%s %s",
		strings.Join(sel, ", "), kind, where, g.orderBy(len(sel)))
}

func (g *gen) agg() string {
	groups := []string{"u.city", "u.name", "o.status", "u.age"}
	n := 1 + g.intn(2)
	var sel, group []string
	for i := 0; i < n; i++ {
		e := g.pick(groups)
		if contains(group, e) {
			continue
		}
		group = append(group, e)
		sel = append(sel, e)
	}
	aggs := []string{"count(*)", "sum(o.amount)", "avg(o.amount)", "min(o.amount)", "max(o.amount)", "count(o.id)"}
	for i := 1 + g.intn(3); i > 0; i-- {
		sel = append(sel, g.pick(aggs))
	}
	having := ""
	if g.intn(2) == 0 {
		having = " HAVING " + g.pick([]string{
			"count(*) > 1", "sum(o.amount) > 500", "avg(o.amount) < 250", "max(o.amount) >= 100",
		})
	}
	return fmt.Sprintf("SELECT %s FROM users u JOIN orders o ON u.id = o.user_id GROUP BY %s%s %s",
		strings.Join(sel, ", "), strings.Join(group, ", "), having, g.orderBy(len(sel)))
}

func (g *gen) globalAgg() string {
	aggs := []string{"count(*)", "sum(u.age)", "avg(u.age)", "min(u.age)", "max(u.age)", "count(u.city)"}
	var sel []string
	for i := 1 + g.intn(3); i > 0; i-- {
		sel = append(sel, g.pick(aggs))
	}
	return fmt.Sprintf("SELECT %s FROM users u WHERE %s %s",
		strings.Join(sel, ", "), g.pred(g.userParts()), g.orderBy(len(sel)))
}

func (g *gen) subquery() string {
	switch g.intn(4) {
	case 0:
		return fmt.Sprintf("SELECT u.id, u.name FROM users u WHERE u.id IN (SELECT o.user_id FROM orders o WHERE %s) %s",
			g.pred(g.orderParts()), g.orderBy(2))
	case 1:
		return fmt.Sprintf("SELECT u.id, u.name FROM users u WHERE EXISTS (SELECT 1 FROM orders o WHERE o.user_id = u.id AND %s) %s",
			g.pred(g.orderParts()), g.orderBy(2))
	case 2:
		return fmt.Sprintf("SELECT u.id, (SELECT max(o.amount) FROM orders o WHERE o.user_id = u.id) FROM users u %s",
			g.orderBy(2))
	default:
		return fmt.Sprintf("SELECT u.id, u.age FROM users u WHERE u.id NOT IN (SELECT o.user_id FROM orders o WHERE %s) %s",
			g.pred(g.orderParts()), g.orderBy(2))
	}
}

func (g *gen) setOp() string {
	op := g.pick([]string{"UNION", "UNION ALL", "INTERSECT", "EXCEPT"})
	left := fmt.Sprintf("SELECT u.city FROM users u WHERE %s", g.pred(g.userParts()))
	right := fmt.Sprintf("SELECT o.status FROM orders o WHERE %s", g.pred(g.orderParts()))
	return fmt.Sprintf("%s %s %s %s", left, op, right, g.orderBy(1))
}

func (g *gen) exprs() string {
	exprs := []string{
		"u.age * 2 + 1",
		"u.age / 7",
		"u.age % 7",
		"CASE WHEN u.age > 40 THEN 'old' ELSE 'young' END",
		"upper(u.name) || '!'",
		"length(u.city)",
		"abs(u.age - 50)",
		"substr(u.name, 1, 3)",
		"u.age - 18",
		"coalesce(u.name, 'none')",
	}
	sel := []string{"u.id"}
	for i := 2 + g.intn(3); i > 0; i-- {
		sel = append(sel, g.pick(exprs))
	}
	return fmt.Sprintf("SELECT %s FROM users u WHERE %s %s",
		strings.Join(sel, ", "), g.pred(g.userParts()), g.orderBy(len(sel)))
}

func (g *gen) cte() string {
	return fmt.Sprintf("WITH t AS (SELECT o.user_id, sum(o.amount) AS total FROM orders o WHERE %s GROUP BY o.user_id) "+
		"SELECT t.user_id, t.total FROM t WHERE t.total > %s %s",
		g.pred(g.orderParts()), g.intLit(100, 900), g.orderBy(2))
}

func (g *gen) window() string {
	windows := []string{
		"row_number() OVER (PARTITION BY o.status ORDER BY o.amount, o.id)",
		"rank() OVER (PARTITION BY o.status ORDER BY o.amount)",
		"sum(o.amount) OVER (PARTITION BY o.status)",
	}
	sel := []string{"o.id", "o.amount"}
	for i := 1 + g.intn(3); i > 0; i-- {
		sel = append(sel, g.pick(windows))
	}
	return fmt.Sprintf("SELECT %s FROM orders o WHERE %s %s",
		strings.Join(sel, ", "), g.pred(g.orderParts()), g.orderBy(len(sel)))
}

func (g *gen) limit() string {
	cols := []string{"o.id", "o.user_id", "o.amount", "o.status"}
	var sel []string
	for i := 1 + g.intn(3); i > 0; i-- {
		sel = append(sel, g.pick(cols))
	}
	off := ""
	if g.intn(2) == 0 {
		off = fmt.Sprintf(" OFFSET %d", g.intn(50))
	}
	return fmt.Sprintf("SELECT %s FROM orders o WHERE %s %s LIMIT %d%s",
		strings.Join(sel, ", "), g.pred(g.orderParts()), g.orderBy(len(sel)), 1+g.intn(20), off)
}

// dml returns a statement that changes data, along with the ids it may touch.
func (g *gen) dml(nextUser, nextOrder *int) string {
	switch g.intn(5) {
	case 0:
		id := *nextUser
		*nextUser++
		return fmt.Sprintf("INSERT INTO users VALUES (%d, %s, %s, %s)",
			id, g.lit(g.pick(diffNames)), g.intLit(18, 80), g.lit(g.pick(diffCities)))
	case 1:
		id := *nextOrder
		*nextOrder++
		return fmt.Sprintf("INSERT INTO orders VALUES (%d, %s, %s, %s)",
			id, g.intLit(1, diffUsers), g.intLit(1, 500), g.lit(g.pick(diffStatus)))
	case 2:
		return fmt.Sprintf("UPDATE users SET age = %s WHERE %s",
			g.intLit(18, 80), g.pred([]string{
				g.intPred("users.age", 18, 80),
				g.textPred("users.city", diffCities),
				g.intPred("users.id", 1, *nextUser-1),
			}))
	case 3:
		return fmt.Sprintf("UPDATE orders SET amount = amount + %s WHERE %s",
			g.intLit(1, 50), g.pred([]string{
				g.intPred("orders.amount", 1, 500),
				g.textPred("orders.status", diffStatus),
				g.intPred("orders.id", 1, *nextOrder-1),
			}))
	default:
		return fmt.Sprintf("DELETE FROM orders WHERE %s", g.pred([]string{
			g.intPred("orders.amount", 1, 500),
			g.textPred("orders.status", diffStatus),
			g.intPred("orders.id", 1, *nextOrder-1),
		}))
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestDifferentialAgainstSQLite(t *testing.T) {
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed; skipping the differential test")
	}
	seed := int64(20240607)
	if s := os.Getenv("TESSERA_DIFF_SEED"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			seed = v
		}
	}
	nQueries := 300
	if testing.Short() {
		nQueries = 60
	}
	if s := os.Getenv("TESSERA_DIFF_QUERIES"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			nQueries = v
		}
	}

	dir := t.TempDir()
	sqlitePath := filepath.Join(dir, "ref.sqlite")
	db, err := Open(filepath.Join(dir, "tessera.tessera"), Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := db.Conn()

	schema := []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER NOT NULL, city TEXT NOT NULL)`,
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, amount INTEGER NOT NULL, status TEXT NOT NULL)`,
		`CREATE INDEX users_city ON users (city)`,
		`CREATE INDEX orders_user ON orders (user_id)`,
	}

	g := &gen{rng: rand.New(rand.NewSource(seed))}
	var users, orders []string
	for i := 1; i <= diffUsers; i++ {
		users = append(users, fmt.Sprintf("(%d, %s, %s, %s)",
			i, g.lit(g.pick(diffNames)), g.intLit(18, 80), g.lit(g.pick(diffCities))))
	}
	for i := 1; i <= diffOrders; i++ {
		orders = append(orders, fmt.Sprintf("(%d, %s, %s, %s)",
			i, g.intLit(1, diffUsers), g.intLit(1, 500), g.lit(g.pick(diffStatus))))
	}
	setup := append([]string{}, schema...)
	setup = append(setup,
		"INSERT INTO users VALUES "+strings.Join(users, ", "),
		"INSERT INTO orders VALUES "+strings.Join(orders, ", "),
	)
	if _, errText := runSQLite(bin, sqlitePath, strings.Join(setup, ";\n")+";\n"); errText != "" {
		t.Fatalf("sqlite setup failed: %s", errText)
	}
	for _, stmt := range setup {
		if _, err := c.Query(stmt); err != nil {
			t.Fatalf("tessera setup: %s: %v", stmt, err)
		}
	}

	// A phase of data changes, so that the queries below run against tables
	// that have been updated, deleted from and extended.
	nextUser, nextOrder := diffUsers+1, diffOrders+1
	for i := 0; i < 40; i++ {
		stmt := g.dml(&nextUser, &nextOrder)
		if _, errText := runSQLite(bin, sqlitePath, stmt+";\n"); errText != "" {
			t.Fatalf("sqlite rejected statement %d: %s\n%s", i, stmt, errText)
		}
		if _, err := c.Query(stmt); err != nil {
			t.Fatalf("tessera rejected statement %d: %s: %v", i, stmt, err)
		}
	}

	compare := func(what, query string) bool {
		t.Helper()
		tess, terr := tesseraRows(c, query)
		sql, serr := sqliteRows(bin, sqlitePath, query)
		switch {
		case terr != nil && serr != "":
			return true // both reject it: not a difference worth reporting
		case terr != nil:
			t.Errorf("%s: tessera failed but sqlite succeeded: %v\n  %s", what, terr, query)
			return false
		case serr != "":
			t.Errorf("%s: sqlite failed but tessera succeeded: %s\n  %s", what, serr, query)
			return false
		}
		if diff := compareRows(tess, sql); diff != "" {
			t.Errorf("%s: %s\n  %s", what, diff, query)
			return false
		}
		return true
	}

	if !compare("dump users", `SELECT id, name, age, city FROM users ORDER BY id`) {
		t.FailNow()
	}
	if !compare("dump orders", `SELECT id, user_id, amount, status FROM orders ORDER BY id`) {
		t.FailNow()
	}

	failures, bothErrors := 0, 0
	for i := 0; i < nQueries; i++ {
		query := g.query()
		tess, terr := tesseraRows(c, query)
		sql, serr := sqliteRows(bin, sqlitePath, query)
		switch {
		case terr != nil && serr != "":
			bothErrors++
			continue
		case terr != nil:
			t.Errorf("query %d: tessera failed but sqlite succeeded: %v\n  %s", i, terr, query)
		case serr != "":
			t.Errorf("query %d: sqlite failed but tessera succeeded: %s\n  %s", i, serr, query)
		default:
			if diff := compareRows(tess, sql); diff != "" {
				t.Errorf("query %d: %s\n  %s", i, diff, query)
			} else {
				continue
			}
		}
		failures++
		if failures >= 15 {
			t.Fatalf("stopping after %d differences (seed %d)", failures, seed)
		}
	}
	t.Logf("seed %d: %d queries, %d rejected by both engines", seed, nQueries, bothErrors)
}
