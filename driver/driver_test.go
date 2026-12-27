package driver

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("tessera", filepath.Join(t.TempDir(), "drv.tessera"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestDriverBasics(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT, n FLOAT)`); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`INSERT INTO t VALUES (1, 'ann', 1.5), (2, 'bob', 2.5)`)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 2 {
		t.Fatalf("rows affected = %d, err = %v", n, err)
	}

	rows, err := db.Query(`SELECT id, v, n FROM t ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 3 || cols[0] != "id" || cols[2] != "n" {
		t.Fatalf("columns = %v", cols)
	}
	var got []string
	for rows.Next() {
		var id int64
		var v string
		var n float64
		if err := rows.Scan(&id, &v, &n); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d:%s:%g", id, v, n))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if len(got) != 2 || got[0] != "1:ann:1.5" || got[1] != "2:bob:2.5" {
		t.Fatalf("rows = %v", got)
	}

	var count int64
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}

	if _, err := db.Query(`SELECT * FROM missing`); err == nil {
		t.Fatal("querying a missing table succeeded")
	}
	if _, err := db.Exec(`INSERT INTO t VALUES (1, 'duplicate', 0)`); err == nil {
		t.Fatal("duplicate primary key was accepted")
	}
}

func TestDriverTransactions(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (1, 'kept')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (2, 'dropped')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	var v string
	if err := db.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != "kept" {
		t.Fatalf("v = %q, want kept", v)
	}
	var count int64
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
}

// TestDriverPool opens several connections at once. They all share a single
// database file, which the driver has to open only once.
func TestDriverPool(t *testing.T) {
	db := openDB(t)
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, w INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				stmt := fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, w*100+i, w)
				for attempt := 0; ; attempt++ {
					if _, err := db.Exec(stmt); err == nil {
						break
					} else if attempt > 100 {
						t.Errorf("insert: %v", err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()

	var count int64
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 80 {
		t.Fatalf("count = %d, want 80", count)
	}
}

// TestDriverReopen checks that closing the pool releases the database file, so
// that a later pool can open it again.
func TestDriverReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.tessera")
	db, err := sql.Open("tessera", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := sql.Open("tessera", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var count int64
	if err := db2.QueryRow(`SELECT count(*) FROM t`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
}
