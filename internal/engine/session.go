package engine

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/exec"
	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/sql"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/txn"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// ErrTxnAborted is returned by every statement once a transaction block has
// hit an error, until it is rolled back.
var ErrTxnAborted = errors.New("current transaction is aborted, commands ignored until end of transaction block")

// ErrClosed is returned by a closed connection.
var ErrClosed = errors.New("connection is closed")

// Column describes a result column.
type Column struct {
	Name string
	Type types.Type
}

// Result is the outcome of one statement.
type Result struct {
	Columns      []Column
	Rows         [][]types.Value
	RowsAffected int64
	Tag          string
	Plan         string
}

// Conn is a session. Statements run in autocommit mode unless a transaction
// block was opened with BEGIN.
type Conn struct {
	db *DB

	mu     sync.Mutex
	txn    *txn.Txn
	iso    txn.Isolation
	inTxn  bool
	failed bool
	closed bool

	// pendingCat holds the schema changes of the current transaction; it is
	// installed when the transaction commits.
	pendingCat   *catalog.Catalog
	pendingFree  []func()
	pendingAlloc []func()
}

// Conn opens a new session.
func (db *DB) Conn() *Conn { return &Conn{db: db, iso: txn.RepeatableRead} }

// Close rolls back any open transaction and closes the session.
func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.txn != nil {
		c.rollbackLocked()
	}
	return nil
}

// InTransaction reports whether a transaction block is open.
func (c *Conn) InTransaction() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inTxn
}

// Exec runs every statement in a script and returns their results.
func (c *Conn) Exec(text string) ([]*Result, error) {
	stmts, err := sql.Parse(text)
	if err != nil {
		return nil, err
	}
	var out []*Result
	for _, s := range stmts {
		res, err := c.execOne(s)
		out = append(out, res)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Query runs a single statement and returns its result.
func (c *Conn) Query(text string) (*Result, error) {
	stmts, err := sql.Parse(text)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, errors.New("Query expects exactly one statement")
	}
	return c.execOne(stmts[0])
}

// Begin opens a transaction block.
func (c *Conn) Begin() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beginLocked("")
}

// Commit commits the current transaction.
func (c *Conn) Commit() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.commitLocked()
	return err
}

// Rollback rolls the current transaction back.
func (c *Conn) Rollback() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rollbackLocked()
	return nil
}

func (c *Conn) execOne(stmt sql.Statement) (*Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	switch s := stmt.(type) {
	case *sql.BeginStmt:
		return c.beginStmt(s)
	case *sql.CommitStmt:
		return c.commitLocked()
	case *sql.RollbackStmt:
		c.rollbackLocked()
		return &Result{Tag: "ROLLBACK"}, nil
	case *sql.SetStmt:
		return c.setStmt(s)
	case *sql.ExplainStmt:
		return c.explain(s)
	case *sql.AnalyzeStmt:
		return c.analyzeStmt(s)
	case *sql.VacuumStmt:
		return c.vacuumStmt(s)
	case *sql.ShowStmt:
		return c.show(s)
	case *sql.CreateTableStmt, *sql.CreateIndexStmt, *sql.CreateViewStmt, *sql.DropStmt, *sql.AlterTableStmt:
		return c.execDDL(stmt)
	}
	return c.execPlan(stmt)
}

// ---- transactions ----

func (c *Conn) ensureTxn() (*txn.Txn, error) {
	if c.txn != nil {
		return c.txn, nil
	}
	t, err := c.db.mgr.Begin(c.iso)
	if err != nil {
		return nil, err
	}
	c.txn = t
	c.failed = false
	return t, nil
}

func (c *Conn) beginStmt(s *sql.BeginStmt) (*Result, error) {
	iso := c.iso
	if s.Isolation != "" {
		parsed, ok := txn.ParseIsolation(s.Isolation)
		if !ok {
			return nil, fmt.Errorf("unknown isolation level %q", s.Isolation)
		}
		iso = parsed
	}
	if err := c.beginLocked(s.Isolation); err != nil {
		return nil, err
	}
	c.iso = iso
	return &Result{Tag: "BEGIN"}, nil
}

func (c *Conn) beginLocked(isolation string) error {
	if c.inTxn {
		return errors.New("a transaction is already in progress")
	}
	if isolation != "" {
		parsed, ok := txn.ParseIsolation(isolation)
		if !ok {
			return fmt.Errorf("unknown isolation level %q", isolation)
		}
		c.iso = parsed
	}
	t, err := c.db.mgr.Begin(c.iso)
	if err != nil {
		return err
	}
	c.txn = t
	c.inTxn = true
	c.failed = false
	return nil
}

func (c *Conn) commitLocked() (*Result, error) {
	if !c.inTxn {
		return &Result{Tag: "COMMIT"}, nil
	}
	if c.failed {
		c.rollbackLocked()
		return nil, errors.New("transaction was aborted")
	}
	if err := c.commitTxn(); err != nil {
		return nil, err
	}
	return &Result{Tag: "COMMIT"}, nil
}

// commitTxn commits the current transaction, installing any schema changes.
func (c *Conn) commitTxn() error {
	t := c.txn
	if t == nil {
		return nil
	}
	if c.pendingCat != nil {
		// Make the new schema durable before the commit record, so that a
		// crash cannot leave a committed transaction whose schema is lost.
		if err := c.db.pager.LogDirtyPages(); err != nil {
			return err
		}
		if err := c.db.persistStateWith(c.pendingCat); err != nil {
			return err
		}
	}
	if err := c.db.mgr.Commit(t); err != nil {
		return err
	}
	if c.pendingCat != nil {
		c.db.swapCatalog(c.pendingCat)
		c.pendingCat = nil
		for _, f := range c.pendingFree {
			f()
		}
		c.pendingFree = nil
		c.pendingAlloc = nil
	}
	c.txn = nil
	c.inTxn = false
	c.failed = false
	return nil
}

func (c *Conn) rollbackLocked() {
	if c.txn != nil {
		c.db.mgr.Abort(c.txn)
	}
	c.txn = nil
	c.inTxn = false
	c.failed = false
	c.pendingCat = nil
	for _, f := range c.pendingAlloc {
		f()
	}
	c.pendingAlloc = nil
	c.pendingFree = nil
}

// fail aborts the transaction after an error. Inside a transaction block the
// block stays open but rejects further statements until ROLLBACK, which is
// what gives statements atomicity: nothing a failed statement wrote survives.
func (c *Conn) fail() {
	if c.txn == nil {
		return
	}
	c.db.mgr.Abort(c.txn)
	c.txn = nil
	for _, f := range c.pendingAlloc {
		f()
	}
	c.pendingAlloc = nil
	c.pendingCat = nil
	c.pendingFree = nil
	if c.inTxn {
		c.failed = true
	}
}

func (c *Conn) setStmt(s *sql.SetStmt) (*Result, error) {
	switch strings.ToLower(s.Name) {
	case "transaction_isolation", "transaction isolation level":
		iso, ok := txn.ParseIsolation(s.Value)
		if !ok {
			return nil, fmt.Errorf("unknown isolation level %q", s.Value)
		}
		if c.inTxn && c.txn != nil && c.txn.Iso != iso {
			return nil, errors.New("the isolation level cannot change inside a transaction")
		}
		c.iso = iso
	case "synchronous_commit":
		// Accepted for compatibility; durability is configured at open time.
	default:
		return nil, fmt.Errorf("unknown setting %s", s.Name)
	}
	return &Result{Tag: "SET"}, nil
}

// ---- queries and DML ----

func (c *Conn) currentCatalog() *catalog.Catalog {
	if c.pendingCat != nil {
		return c.pendingCat
	}
	return c.db.catalog()
}

func (c *Conn) execPlan(stmt sql.Statement) (*Result, error) {
	if c.failed {
		return nil, ErrTxnAborted
	}
	t, err := c.ensureTxn()
	if err != nil {
		return nil, err
	}
	snap := c.db.mgr.StatementSnapshot(t)
	cat := c.currentCatalog()
	node, err := c.plan(stmt, cat)
	if err != nil {
		c.fail()
		return nil, err
	}
	if err := c.lockWrites(node, t); err != nil {
		c.fail()
		return nil, err
	}
	ctx := exec.NewContext(t, snap, c.db, c.db.opts.MemLimit, c.db.opts.TempDir)
	op, err := exec.Build(node, ctx)
	if err != nil {
		c.fail()
		return nil, err
	}
	rows, err := exec.Collect(op)
	if err != nil {
		c.fail()
		return nil, err
	}
	res := &Result{Columns: columnsOf(node.Schema()), Rows: rows}
	switch node.(type) {
	case *plan.Insert:
		res.RowsAffected = affected(op)
		res.Tag = fmt.Sprintf("INSERT 0 %d", res.RowsAffected)
	case *plan.Update:
		res.RowsAffected = affected(op)
		res.Tag = fmt.Sprintf("UPDATE %d", res.RowsAffected)
	case *plan.Delete:
		res.RowsAffected = affected(op)
		res.Tag = fmt.Sprintf("DELETE %d", res.RowsAffected)
	default:
		res.Tag = fmt.Sprintf("SELECT %d", len(rows))
	}
	if !c.inTxn {
		if err := c.commitTxn(); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func affected(op exec.Operator) int64 {
	if a, ok := op.(exec.Affected); ok {
		return a.Affected()
	}
	return 0
}

func (c *Conn) plan(stmt sql.Statement, cat *catalog.Catalog) (plan.Node, error) {
	binder := plan.NewBinder(catAdapter{cat, c.db}, func(tbl *catalog.Table) *plan.TableInfo {
		return c.db.infoForIn(cat, tbl)
	})
	node, err := binder.Bind(stmt)
	if err != nil {
		return nil, err
	}
	return plan.Optimize(node), nil
}

// catAdapter lets the binder see the connection's (possibly uncommitted)
// catalog.
type catAdapter struct {
	cat *catalog.Catalog
	db  *DB
}

func (a catAdapter) Get(name string) (*catalog.Table, bool) { return a.cat.Get(name) }

func columnsOf(s *plan.Schema) []Column {
	if s == nil {
		return nil
	}
	out := make([]Column, len(s.Cols))
	for i, c := range s.Cols {
		out[i] = Column{Name: c.Name, Type: c.Type}
	}
	return out
}

// lockWrites takes exclusive table locks for every table a plan modifies.
func (c *Conn) lockWrites(n plan.Node, t *txn.Txn) error {
	ids := map[uint32]bool{}
	var walk func(plan.Node)
	walk = func(n plan.Node) {
		switch x := n.(type) {
		case *plan.Insert:
			ids[x.Table.ID] = true
		case *plan.Update:
			ids[x.Table.ID] = true
		case *plan.Delete:
			ids[x.Table.ID] = true
		}
		for _, ch := range n.Children() {
			walk(ch)
		}
	}
	walk(n)
	if len(ids) == 0 {
		return nil
	}
	ordered := make([]uint32, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	for _, id := range ordered {
		if err := c.db.mgr.LockTable(t, id, txn.LockX); err != nil {
			return err
		}
	}
	return nil
}

// ---- EXPLAIN, SHOW ----

func (c *Conn) explain(s *sql.ExplainStmt) (*Result, error) {
	if c.failed {
		return nil, ErrTxnAborted
	}
	switch s.Stmt.(type) {
	case *sql.SelectStmt, *sql.SetOpStmt, *sql.InsertStmt, *sql.UpdateStmt, *sql.DeleteStmt:
	default:
		return nil, errors.New("EXPLAIN supports queries and DML only")
	}
	t, err := c.ensureTxn()
	if err != nil {
		return nil, err
	}
	snap := c.db.mgr.StatementSnapshot(t)
	node, err := c.plan(s.Stmt, c.currentCatalog())
	if err != nil {
		c.fail()
		return nil, err
	}
	text := plan.Explain(node)
	if s.Analyze {
		start := time.Now()
		if err := c.lockWrites(node, t); err != nil {
			c.fail()
			return nil, err
		}
		ctx := exec.NewContext(t, snap, c.db, c.db.opts.MemLimit, c.db.opts.TempDir)
		op, err := exec.Build(node, ctx)
		if err != nil {
			c.fail()
			return nil, err
		}
		rows, err := exec.Collect(op)
		if err != nil {
			c.fail()
			return nil, err
		}
		text += fmt.Sprintf("\nExecution time: %.3f ms, rows: %d", float64(time.Since(start).Microseconds())/1000, len(rows))
		if !c.inTxn {
			if err := c.commitTxn(); err != nil {
				return nil, err
			}
		}
	} else if !c.inTxn {
		c.rollbackLocked()
	}
	lines := strings.Split(text, "\n")
	out := make([][]types.Value, len(lines))
	for i, l := range lines {
		out[i] = []types.Value{types.Str(l)}
	}
	return &Result{Columns: []Column{{Name: "plan", Type: types.TypeString}}, Rows: out, Tag: "EXPLAIN", Plan: text}, nil
}

func (c *Conn) show(s *sql.ShowStmt) (*Result, error) {
	cat := c.currentCatalog()
	switch s.Kind {
	case "TABLES":
		var rows [][]types.Value
		for _, t := range cat.Tables() {
			kind := "table"
			if t.IsView() {
				kind = "view"
			}
			rows = append(rows, []types.Value{types.Str(t.Name), types.Str(kind)})
		}
		return &Result{
			Columns: []Column{{Name: "name", Type: types.TypeString}, {Name: "type", Type: types.TypeString}},
			Rows:    rows, Tag: "SHOW",
		}, nil
	case "COLUMNS":
		t, ok := cat.Get(s.Table)
		if !ok {
			return nil, fmt.Errorf("relation %s does not exist", s.Table)
		}
		var rows [][]types.Value
		for _, col := range t.Columns {
			if col.Dropped {
				continue
			}
			rows = append(rows, []types.Value{
				types.Str(col.Name), types.Str(col.Type.String()), types.Bool(col.NotNull),
				types.Bool(col.PrimaryKey), types.Bool(col.Unique),
			})
		}
		return &Result{
			Columns: []Column{
				{Name: "column", Type: types.TypeString}, {Name: "type", Type: types.TypeString},
				{Name: "not_null", Type: types.TypeBool}, {Name: "primary_key", Type: types.TypeBool},
				{Name: "unique", Type: types.TypeBool},
			},
			Rows: rows, Tag: "SHOW",
		}, nil
	case "INDEXES":
		t, ok := cat.Get(s.Table)
		if !ok {
			return nil, fmt.Errorf("relation %s does not exist", s.Table)
		}
		var rows [][]types.Value
		for _, idx := range t.Indexes {
			names := make([]types.Value, len(idx.Columns))
			for i, c := range idx.Columns {
				names[i] = types.Str(t.Columns[c].Name)
			}
			rows = append(rows, []types.Value{
				types.Str(idx.Name), types.Bool(idx.Unique), types.Bool(idx.Primary),
				types.Str(strings.Join(valueStrings(names), ", ")),
			})
		}
		return &Result{
			Columns: []Column{
				{Name: "index", Type: types.TypeString}, {Name: "unique", Type: types.TypeBool},
				{Name: "primary", Type: types.TypeBool}, {Name: "columns", Type: types.TypeString},
			},
			Rows: rows, Tag: "SHOW",
		}, nil
	}
	return nil, fmt.Errorf("unsupported SHOW %s", s.Kind)
}

func valueStrings(vs []types.Value) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Display()
	}
	return out
}

// persistStateWith writes a specific catalog into the checkpoint state.
func (db *DB) persistStateWith(cat *catalog.Catalog) error {
	db.ckMu.Lock()
	defer db.ckMu.Unlock()
	nextXID, _, gc, committed := db.mgr.CheckpointState()
	data, err := cat.Encode()
	if err != nil {
		return err
	}
	return db.pager.PersistState(nextXID, gc, &storage.CheckpointState{Catalog: data, Committed: committed})
}
