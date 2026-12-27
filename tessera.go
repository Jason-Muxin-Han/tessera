// Package tessera is the public API of the Tessera database engine.
//
// Tessera is a relational database written from scratch in Go: it parses SQL,
// plans and optimises queries, executes them against an MVCC storage engine
// with B+tree indexes, and recovers from crashes with a write-ahead log. It
// has no dependencies outside the standard library.
//
//	db, err := tessera.Open("app.tessera", tessera.Options{Sync: true})
//	if err != nil { ... }
//	defer db.Close()
//
//	conn := db.Conn()
//	defer conn.Close()
//	if _, err := conn.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`); err != nil { ... }
//	res, err := conn.Query(`SELECT name FROM users WHERE id = 1`)
//	for _, row := range res.Rows {
//		fmt.Println(row[0])
//	}
//
// The database/sql driver lives in the driver subpackage, and a TCP client in
// the client subpackage.
package tessera

import (
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/engine"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Options configures a database.
type Options struct {
	// BufferPoolPages is the number of pages cached in memory (default 4096).
	BufferPoolPages int
	// Sync makes commits durable against power loss. Turning it off keeps
	// commits safe against a process crash but not against an OS crash.
	Sync bool
	// MemLimit is the memory an operator may use before spilling to disk.
	MemLimit int64
	// TempDir is where sorts spill; it defaults to the database's directory.
	TempDir string
}

// Column describes a result column.
type Column struct {
	Name string
	// Type is the SQL type name: INTEGER, FLOAT, TEXT, BOOLEAN, TIMESTAMP,
	// DATE or BLOB.
	Type string
}

// Result is the outcome of a statement.
type Result struct {
	Columns      []Column
	Rows         [][]any
	RowsAffected int64
	// Tag is the command tag, such as "SELECT 3" or "INSERT 0 2".
	Tag string
	// Plan holds the output of EXPLAIN.
	Plan string
}

// CheckReport summarises what the consistency checker found.
type CheckReport struct {
	Pages        int
	Tables       int
	Versions     int
	LiveVersions int
	IndexEntries int
	Errors       []string
	Warnings     []string
}

// DB is an open database. It is safe for concurrent use.
type DB struct {
	inner *engine.DB
}

// Open opens or creates a database file.
func Open(path string, opts Options) (*DB, error) {
	db, err := engine.Open(path, engine.Options{
		BufferPoolPages: opts.BufferPoolPages,
		Sync:            opts.Sync,
		MemLimit:        opts.MemLimit,
		TempDir:         opts.TempDir,
	})
	if err != nil {
		return nil, err
	}
	return &DB{inner: db}, nil
}

// Close checkpoints and closes the database.
func (db *DB) Close() error { return db.inner.Close() }

// Conn opens a session. Statements run in autocommit mode unless a
// transaction block is opened with BEGIN.
func (db *DB) Conn() *Conn { return &Conn{inner: db.inner.Conn()} }

// Checkpoint writes a consistent snapshot of the database to the data file.
func (db *DB) Checkpoint() error { return db.inner.Checkpoint() }

// Check verifies the physical and logical consistency of the database.
func (db *DB) Check() (*CheckReport, error) {
	rep, err := db.inner.Check()
	if err != nil {
		return nil, err
	}
	return &CheckReport{
		Pages: rep.Pages, Tables: rep.Tables, Versions: rep.Versions,
		LiveVersions: rep.LiveVersions, IndexEntries: rep.IndexEntries,
		Errors: rep.Errors, Warnings: rep.Warnings,
	}, nil
}

// Conn is a session. It is not safe for concurrent use.
type Conn struct {
	inner *engine.Conn
}

// Close rolls back any open transaction and closes the session.
func (c *Conn) Close() error { return c.inner.Close() }

// Exec runs every statement in a script and returns the result of the last
// one.
func (c *Conn) Exec(sql string) (*Result, error) {
	results, err := c.inner.Exec(sql)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return &Result{}, nil
	}
	return convert(results[len(results)-1]), nil
}

// Query runs a single statement.
func (c *Conn) Query(sql string) (*Result, error) {
	res, err := c.inner.Query(sql)
	if err != nil {
		return nil, err
	}
	return convert(res), nil
}

// Begin opens a transaction block.
func (c *Conn) Begin() error { return c.inner.Begin() }

// Commit commits the current transaction.
func (c *Conn) Commit() error { return c.inner.Commit() }

// Rollback rolls the current transaction back.
func (c *Conn) Rollback() error { return c.inner.Rollback() }

// InTransaction reports whether a transaction block is open.
func (c *Conn) InTransaction() bool { return c.inner.InTransaction() }

func convert(r *engine.Result) *Result {
	out := &Result{RowsAffected: r.RowsAffected, Tag: r.Tag, Plan: r.Plan}
	for _, col := range r.Columns {
		out.Columns = append(out.Columns, Column{Name: col.Name, Type: col.Type.String()})
	}
	for _, row := range r.Rows {
		vals := make([]any, len(row))
		for i, v := range row {
			vals[i] = ToGo(v)
		}
		out.Rows = append(out.Rows, vals)
	}
	return out
}

// ToGo converts an internal value into the Go value the public API exposes.
// It is exported so that the client and the driver can share it.
func ToGo(v types.Value) any {
	switch v.T {
	case types.TypeNull:
		return nil
	case types.TypeBool:
		return v.I != 0
	case types.TypeInt:
		return v.I
	case types.TypeFloat:
		return v.F
	case types.TypeString:
		return v.S
	case types.TypeBytes:
		out := make([]byte, len(v.B))
		copy(out, v.B)
		return out
	case types.TypeTimestamp:
		return time.UnixMicro(v.I).UTC()
	case types.TypeDate:
		return time.Unix(v.I*86400, 0).UTC()
	}
	return nil
}
