package plan

import (
	"strings"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/sql"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

func TestEvalArithmeticAndComparison(t *testing.T) {
	cases := []struct {
		expr string
		row  []types.Value
		want types.Value
	}{
		{"1 + 2 * 3", nil, types.Int(7)},
		{"(1 + 2) * 3", nil, types.Int(9)},
		{"7 / 2", nil, types.Int(3)},
		{"-7 / 2", nil, types.Int(-3)},
		{"7 % 3", nil, types.Int(1)},
		{"7.0 / 2", nil, types.Float(3.5)},
		{"1 = 1", nil, types.Bool(true)},
		{"1 <> 1", nil, types.Bool(false)},
		{"2 < 3", nil, types.Bool(true)},
		{"'a' < 'b'", nil, types.Bool(true)},
		{"'a' || 'b' || 'c'", nil, types.Str("abc")},
		{"NOT TRUE", nil, types.Bool(false)},
		{"TRUE AND NULL", nil, types.Null()},
		{"FALSE AND NULL", nil, types.Bool(false)},
		{"TRUE OR NULL", nil, types.Bool(true)},
		{"NULL OR FALSE", nil, types.Null()},
		{"NULL = 1", nil, types.Null()},
		{"a + 1", []types.Value{types.Int(41)}, types.Int(42)},
		{"a IS NULL", []types.Value{types.Null()}, types.Bool(true)},
		{"a IS NOT NULL", []types.Value{types.Int(1)}, types.Bool(true)},
		{"a IN (1, 2, 3)", []types.Value{types.Int(2)}, types.Bool(true)},
		{"a NOT IN (1, 2, 3)", []types.Value{types.Int(4)}, types.Bool(true)},
		{"a IN (1, NULL)", []types.Value{types.Int(4)}, types.Null()},
		{"a BETWEEN 2 AND 4", []types.Value{types.Int(3)}, types.Bool(true)},
		{"a NOT BETWEEN 2 AND 4", []types.Value{types.Int(5)}, types.Bool(true)},
		{"a LIKE 'ab%'", []types.Value{types.Str("abcdef")}, types.Bool(true)},
		{"a LIKE '_b%'", []types.Value{types.Str("abcdef")}, types.Bool(true)},
		{"a LIKE '%x%'", []types.Value{types.Str("abc")}, types.Bool(false)},
		{"a NOT LIKE 'ab%'", []types.Value{types.Str("abc")}, types.Bool(false)},
		{"a ILIKE 'AB%'", []types.Value{types.Str("abc")}, types.Bool(true)},
		{"a LIKE 'a\\_c' ESCAPE '\\'", []types.Value{types.Str("a_c")}, types.Bool(true)},
		{"a LIKE 'a\\_c' ESCAPE '\\'", []types.Value{types.Str("abc")}, types.Bool(false)},
		{"CASE WHEN a > 2 THEN 'big' ELSE 'small' END", []types.Value{types.Int(3)}, types.Str("big")},
		{"CASE a WHEN 1 THEN 'one' WHEN 2 THEN 'two' END", []types.Value{types.Int(2)}, types.Str("two")},
		{"CASE a WHEN 1 THEN 'one' END", []types.Value{types.Int(9)}, types.Null()},
		{"CAST(a AS TEXT)", []types.Value{types.Int(7)}, types.Str("7")},
		{"CAST(a AS FLOAT)", []types.Value{types.Int(7)}, types.Float(7)},
		{"abs(-3)", nil, types.Int(3)},
		{"round(2.567, 2)", nil, types.Float(2.57)},
		{"length('héllo')", nil, types.Int(5)},
		{"upper('abc')", nil, types.Str("ABC")},
		{"substr('abcdef', 2, 3)", nil, types.Str("bcd")},
		{"substr('abcdef', -2)", nil, types.Str("ef")},
		{"concat('a', NULL, 'b')", nil, types.Str("ab")},
		{"coalesce(NULL, NULL, 3)", nil, types.Int(3)},
		{"nullif(3, 3)", nil, types.Null()},
		{"greatest(1, 5, 3)", nil, types.Int(5)},
		{"least(1, 5, 3)", nil, types.Int(1)},
		{"replace('a-b-c', '-', '+')", nil, types.Str("a+b+c")},
		{"instr('hello', 'll')", nil, types.Int(3)},
		{"mod(7, 3)", nil, types.Int(1)},
		{"power(2, 10)", nil, types.Float(1024)},
	}
	cat := catalog.New()
	if err := cat.Add(&catalog.Table{
		ID: 1, Name: "t",
		Columns: []catalog.Column{{Name: "a", Type: types.TypeInt}},
		Stats:   catalog.TableStats{RowCount: 1, PageCount: 1},
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		stmt, err := sql.ParseOne("SELECT " + c.expr + " FROM t")
		if err != nil {
			t.Errorf("%s: parse: %v", c.expr, err)
			continue
		}
		sel := stmt.(*sql.SelectStmt)
		b := NewBinder(cat, lookupFor(cat))
		node, err := b.Bind(sel)
		if err != nil {
			t.Errorf("%s: bind: %v", c.expr, err)
			continue
		}
		proj := node.(*Project)
		got, err := Eval(proj.Exprs[0], &EvalCtx{Row: c.row})
		if err != nil {
			t.Errorf("%s: eval: %v", c.expr, err)
			continue
		}
		if got.T != c.want.T || types.Compare(got, c.want) != 0 {
			t.Errorf("%s = %v (%s), want %v (%s)", c.expr, got, got.T, c.want, c.want.T)
		}
	}
}

func TestEvalErrors(t *testing.T) {
	for _, expr := range []string{"1 / 0", "1 % 0", "9223372036854775807 + 1"} {
		stmt, _ := sql.ParseOne("SELECT " + expr)
		sel := stmt.(*sql.SelectStmt)
		b := NewBinder(catalog.New(), func(*catalog.Table) *TableInfo { return nil })
		node, err := b.Bind(sel)
		if err != nil {
			// Rejected at bind time, which is also fine.
			continue
		}
		proj := node.(*Project)
		if _, err := Eval(proj.Exprs[0], &EvalCtx{}); err == nil {
			t.Errorf("%s should fail at run time", expr)
		}
	}
}

// ---- test catalog ----

func testCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat := catalog.New()
	users := &catalog.Table{
		ID:   1,
		Name: "users",
		Columns: []catalog.Column{
			{Name: "id", Type: types.TypeInt, NotNull: true, PrimaryKey: true},
			{Name: "name", Type: types.TypeString},
			{Name: "age", Type: types.TypeInt},
			{Name: "city", Type: types.TypeString},
		},
		Indexes: []catalog.Index{
			{Name: "users_pkey", TableID: 1, Columns: []int{0}, Unique: true, Primary: true, MetaPage: 10},
			{Name: "users_city_idx", TableID: 1, Columns: []int{3, 1}, MetaPage: 11},
		},
		FirstPage: 5,
		Stats:     catalog.TableStats{RowCount: 10000, PageCount: 100, Analyzed: true},
	}
	orders := &catalog.Table{
		ID:   2,
		Name: "orders",
		Columns: []catalog.Column{
			{Name: "id", Type: types.TypeInt, NotNull: true, PrimaryKey: true},
			{Name: "user_id", Type: types.TypeInt},
			{Name: "amount", Type: types.TypeFloat},
			{Name: "created", Type: types.TypeTimestamp},
		},
		Indexes: []catalog.Index{
			{Name: "orders_pkey", TableID: 2, Columns: []int{0}, Unique: true, Primary: true, MetaPage: 20},
			{Name: "orders_user_idx", TableID: 2, Columns: []int{1}, MetaPage: 21},
		},
		FirstPage: 6,
		Stats:     catalog.TableStats{RowCount: 100000, PageCount: 1000, Analyzed: true},
	}
	if err := cat.Add(users); err != nil {
		t.Fatal(err)
	}
	if err := cat.Add(orders); err != nil {
		t.Fatal(err)
	}
	return cat
}

func lookupFor(cat *catalog.Catalog) TableLookup {
	return func(tbl *catalog.Table) *TableInfo {
		info := &TableInfo{
			ID:    tbl.ID,
			Name:  tbl.Name,
			Rows:  float64(tbl.Stats.RowCount),
			Pages: float64(tbl.Stats.PageCount),
			Stats: &ColumnStats{Analyzed: tbl.Stats.Analyzed},
		}
		for _, c := range tbl.Columns {
			info.Cols = append(info.Cols, ColMeta{Name: c.Name, Type: c.Type, Table: tbl.Name})
		}
		for _, idx := range tbl.Indexes {
			info.Indexes = append(info.Indexes, &IndexInfo{
				Name: idx.Name, Cols: append([]int(nil), idx.Columns...), Unique: idx.Unique, Primary: idx.Primary,
			})
		}
		return info
	}
}

func planOf(t *testing.T, cat *catalog.Catalog, src string) Node {
	t.Helper()
	stmt, err := sql.ParseOne(src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	b := NewBinder(cat, lookupFor(cat))
	node, err := b.Bind(stmt)
	if err != nil {
		t.Fatalf("bind %q: %v", src, err)
	}
	return Optimize(node)
}

// find returns the first node of the given type in a plan tree.
func findScan(n Node) *Scan {
	switch x := n.(type) {
	case *Scan:
		return x
	}
	for _, c := range n.Children() {
		if s := findScan(c); s != nil {
			return s
		}
	}
	return nil
}

func collectScans(n Node) []*Scan {
	var out []*Scan
	if s, ok := n.(*Scan); ok {
		out = append(out, s)
	}
	for _, c := range n.Children() {
		out = append(out, collectScans(c)...)
	}
	return out
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func findSort(n Node) *Sort {
	if s, ok := n.(*Sort); ok {
		return s
	}
	for _, c := range n.Children() {
		if s := findSort(c); s != nil {
			return s
		}
	}
	return nil
}

func findJoin(n Node) *Join {
	if j, ok := n.(*Join); ok {
		return j
	}
	for _, c := range n.Children() {
		if j := findJoin(c); j != nil {
			return j
		}
	}
	return nil
}

func TestBindShapes(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT name, age FROM users WHERE age > 30`)
	proj, ok := node.(*Project)
	if !ok || len(proj.Exprs) != 2 || proj.Schema().Len() != 2 {
		t.Fatalf("expected a two column projection, got %T", node)
	}
	if proj.Schema().Cols[0].Name != "name" || proj.Schema().Cols[1].Name != "age" {
		t.Fatalf("schema: %s", proj.Schema())
	}
	// The predicate is pushed into the scan.
	scan := findScan(node)
	if scan == nil || scan.Filter == nil {
		t.Fatal("predicate was not pushed into the scan")
	}
	if !strings.Contains(ExprString(scan.Filter), "age > 30") {
		t.Fatalf("scan filter: %s", ExprString(scan.Filter))
	}
}

func TestBindStarExpansion(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT * FROM users`)
	if node.Schema().Len() != 4 {
		t.Fatalf("SELECT * produced %d columns", node.Schema().Len())
	}
	node = planOf(t, cat, `SELECT u.* FROM users u JOIN orders o ON u.id = o.user_id`)
	// The projection selects only the users columns.
	if node.Schema().Len() != 4 || node.Schema().Cols[0].Name != "id" {
		t.Fatalf("qualified star produced %s", node.Schema())
	}
}

func TestBindErrors(t *testing.T) {
	cat := testCatalog(t)
	bad := []string{
		`SELECT nope FROM users`,
		`SELECT users.nope FROM users`,
		`SELECT * FROM nonesuch`,
		`SELECT name, count(*) FROM users GROUP BY age`,
		`SELECT name FROM users WHERE count(*) > 1`,
		`SELECT name FROM users HAVING age > 1`,
		`SELECT * FROM users WHERE name`,
		`SELECT id + 'x' FROM users`,
		`SELECT * FROM users u JOIN orders o ON u.id = o.user_id WHERE nope = 1`,
		`SELECT sum(name) FROM users`,
		`SELECT * FROM (SELECT id FROM users)`,
		`SELECT id FROM users ORDER BY nope`,
		`SELECT id FROM users LIMIT 'x'`,
		`INSERT INTO users (id, nope) VALUES (1, 2)`,
		`UPDATE users SET nope = 1`,
		`SELECT row_number() FROM users`,
	}
	for _, src := range bad {
		stmt, err := sql.ParseOne(src)
		if err != nil {
			continue
		}
		b := NewBinder(cat, lookupFor(cat))
		if _, err := b.Bind(stmt); err == nil {
			t.Errorf("expected a binding error for %q", src)
		}
	}
}

func TestAggregatePlan(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT city, count(*) AS n, sum(age) FROM users GROUP BY city HAVING count(*) > 5`)
	proj, ok := node.(*Project)
	if !ok {
		t.Fatalf("top node is %T", node)
	}
	filter, ok := proj.Input.(*Filter)
	if !ok {
		t.Fatalf("expected HAVING above the aggregate, got %T", proj.Input)
	}
	agg, ok := filter.Input.(*Aggregate)
	if !ok {
		t.Fatalf("expected an aggregate, got %T", filter.Input)
	}
	if len(agg.GroupBy) != 1 || len(agg.Aggs) != 2 {
		t.Fatalf("aggregate: %d group keys, %d aggregates", len(agg.GroupBy), len(agg.Aggs))
	}
	if agg.Aggs[0].Name != "count" || agg.Aggs[0].Arg != nil {
		t.Fatalf("first aggregate: %+v", agg.Aggs[0])
	}
	if agg.Aggs[1].Name != "sum" || agg.Aggs[1].Typ != types.TypeInt {
		t.Fatalf("second aggregate: %+v", agg.Aggs[1])
	}
	if proj.Schema().Cols[1].Name != "n" {
		t.Fatalf("alias lost: %s", proj.Schema())
	}
}

func TestIndexSelection(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT name FROM users WHERE id = 42`)
	scan := findScan(node)
	if scan == nil || scan.Index == nil {
		t.Fatal("expected an index scan")
	}
	if scan.Index.Index.Name != "users_pkey" {
		t.Fatalf("used index %s", scan.Index.Index.Name)
	}
	if len(scan.Index.EqValues) != 1 {
		t.Fatalf("expected one equality key, got %d", len(scan.Index.EqValues))
	}

	node = planOf(t, cat, `SELECT name FROM users WHERE city = 'Beijing' AND name = 'Ann'`)
	scan = findScan(node)
	if scan == nil || scan.Index == nil || scan.Index.Index.Name != "users_city_idx" {
		t.Fatalf("expected the composite index, got %+v", scan)
	}
	if len(scan.Index.EqValues) != 2 {
		t.Fatalf("expected two equality keys, got %d", len(scan.Index.EqValues))
	}

	node = planOf(t, cat, `SELECT name FROM users WHERE id > 100 AND id < 200`)
	scan = findScan(node)
	if scan == nil || scan.Index == nil || !scan.Index.HasLower || !scan.Index.HasUpper {
		t.Fatalf("expected a range scan, got %+v", scan)
	}

	// A predicate on a non-leading column cannot use the index.
	node = planOf(t, cat, `SELECT name FROM users WHERE name = 'Ann'`)
	scan = findScan(node)
	if scan != nil && scan.Index != nil {
		t.Fatalf("unexpected index %s for a non-leading column", scan.Index.Index.Name)
	}
}

func TestHashJoinAndPushdown(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT u.name, o.amount FROM users u JOIN orders o ON u.id = o.user_id WHERE u.city = 'Beijing' AND o.amount > 100`)
	join := findJoin(node)
	if join == nil {
		t.Fatal("no join in plan")
	}
	if len(join.Keys) != 1 {
		t.Fatalf("expected one join key, got %d", len(join.Keys))
	}
	if join.Algo != AlgoHash && join.Algo != AlgoIndexNestedLoop {
		t.Fatalf("expected a hash or index nested loop join, got %s", join.Algo)
	}
	// Each side must carry its own predicate, either as a scan filter or as
	// the residual of an index probe. Which table ends up on which side is up
	// to the join ordering.
	preds := map[string]bool{}
	for _, sc := range collectScans(node) {
		if sc.Filter != nil {
			preds[ExprString(sc.Filter)] = true
		}
		if sc.Index != nil && sc.Index.Residual != nil {
			preds[ExprString(sc.Index.Residual)] = true
		}
	}
	if join.Probe != nil && join.Probe.Index.Residual != nil {
		preds[ExprString(join.Probe.Index.Residual)] = true
	}
	joined := strings.Join(keysOf(preds), " ; ")
	if !strings.Contains(joined, "Beijing") || !strings.Contains(joined, "amount") {
		t.Fatalf("predicates were not pushed to the scans: %s", joined)
	}
}

func TestOuterJoinBecomesInner(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT u.name FROM users u LEFT JOIN orders o ON u.id = o.user_id WHERE o.amount > 100`)
	join := findJoin(node)
	if join == nil {
		t.Fatal("no join")
	}
	if join.Kind != JoinInner {
		t.Fatalf("a null-rejecting predicate should turn the left join inner, got %s", join.Kind)
	}
	// A null-tolerant predicate must not convert it.
	node = planOf(t, cat, `SELECT u.name FROM users u LEFT JOIN orders o ON u.id = o.user_id WHERE o.amount > 100 OR o.amount IS NULL`)
	join = findJoin(node)
	if join.Kind != JoinLeft {
		t.Fatalf("join was converted although the predicate accepts NULL: %s", join.Kind)
	}
}

func TestTopNAndSortElimination(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT name FROM users ORDER BY age DESC LIMIT 10`)
	sort := findSort(node)
	if sort == nil || sort.TopN != 10 {
		t.Fatalf("expected a top-n sort, got %+v", sort)
	}

	// An index scan on the primary key already provides ORDER BY id.
	node = planOf(t, cat, `SELECT name FROM users WHERE id > 0 ORDER BY id`)
	if findSort(node) != nil {
		t.Fatalf("sort was not eliminated by the index order:\n%s", Explain(node))
	}
}

func TestConstantFolding(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT name FROM users WHERE age > 20 + 10 AND 1 = 1`)
	scan := findScan(node)
	if scan == nil || scan.Filter == nil {
		t.Fatal("no scan filter")
	}
	if !strings.Contains(ExprString(scan.Filter), "30") {
		t.Fatalf("constant was not folded: %s", ExprString(scan.Filter))
	}
	if strings.Contains(ExprString(scan.Filter), "1 = 1") {
		t.Fatalf("tautology was not removed: %s", ExprString(scan.Filter))
	}
}

func TestSetOperationPlan(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT id FROM users UNION ALL SELECT id FROM orders`)
	set, ok := node.(*SetOp)
	if !ok || set.Op != SetUnionAll {
		t.Fatalf("expected UNION ALL, got %T", node)
	}
	if set.Schema().Len() != 1 || set.Schema().Cols[0].Type != types.TypeInt {
		t.Fatalf("schema: %s", set.Schema())
	}
	// ORDER BY over a set operation resolves by output name.
	node = planOf(t, cat, `SELECT id FROM users UNION SELECT user_id FROM orders ORDER BY id LIMIT 5`)
	limit, ok := node.(*Limit)
	if !ok {
		t.Fatalf("top node is %T", node)
	}
	if _, ok := limit.Input.(*Sort); !ok {
		t.Fatalf("expected a sort under the limit, got %T", limit.Input)
	}
}

func TestSubqueryPlans(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT name FROM users WHERE id IN (SELECT user_id FROM orders WHERE amount > 100)`)
	proj := node.(*Project)
	// A subquery must stay above the scan: it is evaluated by the thread that
	// pulls rows, not by the scan's producer.
	filter, ok := proj.Input.(*Filter)
	if !ok || !hasSubquery(filter.Expr) {
		t.Fatalf("expected a filter holding the IN subquery, got %T", proj.Input)
	}
	if scan := findScan(filter.Input); scan == nil || scan.Filter != nil {
		t.Fatal("the subquery predicate leaked into the scan")
	}

	node = planOf(t, cat, `SELECT name, (SELECT count(*) FROM orders o WHERE o.user_id = u.id) AS n FROM users u`)
	proj = node.(*Project)
	sub, ok := proj.Exprs[1].(*ScalarSub)
	if !ok || !sub.Correlated {
		t.Fatalf("expected a correlated scalar subquery, got %T", proj.Exprs[1])
	}
}

func TestJoinReordering(t *testing.T) {
	cat := testCatalog(t)
	// The small filtered table should be on the build side of the join.
	node := planOf(t, cat, `SELECT * FROM orders o JOIN users u ON u.id = o.user_id WHERE u.city = 'Beijing'`)
	join := findJoin(node)
	if join == nil {
		t.Fatal("no join")
	}
	// Whichever side ends up first, the plan must stay correct: the join
	// condition has to reference the new ordinals.
	if join.Cond == nil {
		t.Fatal("join condition lost during reordering")
	}
	cols := ColumnsOf(join.Cond)
	if len(cols) != 2 {
		t.Fatalf("join condition references %d columns", len(cols))
	}
	lo, hi := cols[0], cols[1]
	if lo > hi {
		lo, hi = hi, lo
	}
	if hi < join.Left.Schema().Len() || lo >= join.Left.Schema().Len() {
		t.Fatalf("join condition does not straddle the join: %v", cols)
	}
}

func TestExplainOutput(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `SELECT u.name, count(*) FROM users u JOIN orders o ON u.id = o.user_id GROUP BY u.name ORDER BY 2 DESC LIMIT 5`)
	text := Explain(node)
	for _, want := range []string{"Project", "Aggregate", "join", "Sort", "Limit", "rows="} {
		if !strings.Contains(text, want) {
			t.Errorf("EXPLAIN output is missing %q:\n%s", want, text)
		}
	}
}

func TestDMLPlans(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `INSERT INTO users (id, name) VALUES (1, 'a'), (2, 'b')`)
	ins, ok := node.(*Insert)
	if !ok {
		t.Fatalf("expected an insert, got %T", node)
	}
	if len(ins.Cols) != 2 || ins.Cols[0] != 0 || ins.Cols[1] != 1 {
		t.Fatalf("column mapping: %v", ins.Cols)
	}
	if _, ok := ins.Input.(*Values); !ok {
		t.Fatalf("input is %T", ins.Input)
	}

	node = planOf(t, cat, `UPDATE users SET age = age + 1 WHERE city = 'Beijing'`)
	upd, ok := node.(*Update)
	if !ok {
		t.Fatalf("expected an update, got %T", node)
	}
	if len(upd.Assignments) != 1 || upd.Assignments[0].Col != 2 {
		t.Fatalf("assignments: %+v", upd.Assignments)
	}
	if upd.RIDCol != 4 {
		t.Fatalf("row id column is %d", upd.RIDCol)
	}

	node = planOf(t, cat, `DELETE FROM users WHERE id = 1`)
	del, ok := node.(*Delete)
	if !ok {
		t.Fatalf("expected a delete, got %T", node)
	}
	scan := findScan(del.Input)
	if scan == nil || scan.Index == nil {
		t.Fatal("delete by primary key should use the index")
	}
	if !scan.WithRID {
		t.Fatal("delete input must expose the row id")
	}
}

func TestRecursiveCTEPlan(t *testing.T) {
	cat := testCatalog(t)
	node := planOf(t, cat, `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 10) SELECT * FROM c`)
	proj, ok := node.(*Project)
	if !ok {
		t.Fatalf("top node is %T", node)
	}
	mat, ok := proj.Input.(*Materialize)
	if !ok {
		t.Fatalf("CTE is not materialised: %T", proj.Input)
	}
	rec, ok := mat.Input.(*RecursiveUnion)
	if !ok {
		t.Fatalf("expected a recursive union, got %T", mat.Input)
	}
	if !rec.All {
		t.Fatal("UNION ALL should be preserved")
	}
	if rec.Schema().Cols[0].Name != "n" {
		t.Fatalf("column name: %s", rec.Schema())
	}
	// The recursive term must read the working table.
	if !containsWorkingTable(rec.Rec) {
		t.Fatal("recursive term does not read the working table")
	}
}

func containsWorkingTable(n Node) bool {
	if _, ok := n.(*WorkingTable); ok {
		return true
	}
	for _, c := range n.Children() {
		if containsWorkingTable(c) {
			return true
		}
	}
	return false
}

func TestCatalogStatsConversion(t *testing.T) {
	// The planner's TableInfo must be able to carry statistics.
	cat := testCatalog(t)
	tbl, _ := cat.Get("users")
	info := lookupFor(cat)(tbl)
	if info.Rows != 10000 || len(info.Indexes) != 2 {
		t.Fatalf("table info: %+v", info)
	}
}
