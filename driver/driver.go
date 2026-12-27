// Package driver registers Tessera with database/sql:
//
//	import _ "github.com/Jason-Muxin-Han/tessera/driver"
//
//	db, err := sql.Open("tessera", "app.tessera")
//
// The data source name is the path of the database file, optionally prefixed
// with "file:". A connection corresponds to one Tessera session, so
// transactions started with db.Begin() map onto Tessera transactions.
package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Jason-Muxin-Han/tessera"
)

func init() { sql.Register("tessera", &Driver{}) }

// Driver implements database/sql/driver.Driver.
type Driver struct{}

func dsnPath(name string) string { return strings.TrimPrefix(name, "file:") }

// A database/sql pool may open several connections to one data source, and a
// database file may only be open once, so connections share a single
// *tessera.DB per path and the last one to close shuts it down.
var (
	registryMu sync.Mutex
	registry   = map[string]*sharedDB{}
)

type sharedDB struct {
	db   *tessera.DB
	refs int
}

func acquire(path string) (*sharedDB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if s, ok := registry[abs]; ok {
		s.refs++
		return s, nil
	}
	db, err := tessera.Open(abs, tessera.Options{})
	if err != nil {
		return nil, err
	}
	s := &sharedDB{db: db, refs: 1}
	registry[abs] = s
	return s, nil
}

func (s *sharedDB) release() error {
	registryMu.Lock()
	s.refs--
	last := s.refs == 0
	if last {
		for path, other := range registry {
			if other == s {
				delete(registry, path)
			}
		}
	}
	registryMu.Unlock()
	if !last {
		return nil
	}
	return s.db.Close()
}

// Open opens a database and returns a new session.
func (d *Driver) Open(name string) (driver.Conn, error) {
	s, err := acquire(dsnPath(name))
	if err != nil {
		return nil, err
	}
	return &Conn{shared: s, conn: s.db.Conn()}, nil
}

// Conn is a database/sql connection backed by a Tessera session.
type Conn struct {
	shared *sharedDB
	conn   *tessera.Conn
}

// Prepare is not supported: Tessera plans each statement when it runs.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("tessera: prepared statements are not supported")
}

func (c *Conn) Close() error {
	err1 := c.conn.Close()
	err2 := c.shared.release()
	if err1 != nil {
		return err1
	}
	return err2
}

func (c *Conn) Begin() (driver.Tx, error) { return c.BeginTx(context.Background(), driver.TxOptions{}) }

// BeginTx starts a transaction. Isolation levels are accepted but only affect
// the next transaction opened on the session.
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.conn.Begin(); err != nil {
		return nil, err
	}
	return &Tx{conn: c.conn}, nil
}

// ExecContext runs a statement that returns no rows.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) > 0 {
		return nil, errors.New("tessera: query parameters are not supported")
	}
	res, err := c.conn.Exec(query)
	if err != nil {
		return nil, err
	}
	return result{rows: res.RowsAffected}, nil
}

// QueryContext runs a query.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) > 0 {
		return nil, errors.New("tessera: query parameters are not supported")
	}
	res, err := c.conn.Query(query)
	if err != nil {
		return nil, err
	}
	return &Rows{res: res}, nil
}

type result struct{ rows int64 }

func (r result) LastInsertId() (int64, error) {
	return 0, errors.New("tessera: LastInsertId is not supported")
}
func (r result) RowsAffected() (int64, error) { return r.rows, nil }

// Tx is a transaction.
type Tx struct{ conn *tessera.Conn }

func (t *Tx) Commit() error   { return t.conn.Commit() }
func (t *Tx) Rollback() error { return t.conn.Rollback() }

// Rows iterates a result set.
type Rows struct {
	res *tessera.Result
	pos int
}

func (r *Rows) Columns() []string {
	out := make([]string, len(r.res.Columns))
	for i, c := range r.res.Columns {
		out[i] = c.Name
	}
	return out
}

func (r *Rows) Close() error { return nil }

func (r *Rows) Next(dest []driver.Value) error {
	if r.pos >= len(r.res.Rows) {
		return io.EOF
	}
	row := r.res.Rows[r.pos]
	r.pos++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}
