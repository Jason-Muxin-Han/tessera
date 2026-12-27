package server

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Jason-Muxin-Han/tessera/client"
	"github.com/Jason-Muxin-Han/tessera/internal/engine"
)

func startServer(t *testing.T) *Server {
	t.Helper()
	db, err := engine.Open(filepath.Join(t.TempDir(), "srv.tessera"), engine.Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Serve(db, "127.0.0.1:0")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		db.Close()
	})
	return s
}

func dial(t *testing.T, s *Server) *client.Client {
	t.Helper()
	c, err := client.Connect(s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestServerRoundTrip(t *testing.T) {
	s := startServer(t)
	c := dial(t, s)

	if _, err := c.Query(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, score FLOAT, ok BOOLEAN, ts TIMESTAMP, d DATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(`INSERT INTO t VALUES (1, 'ann', 9.5, true, '2024-01-02 03:04:05', '2024-01-02'), (2, 'bob', NULL, false, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	res, err := c.Query(`SELECT id, name, score, ok, ts, d FROM t ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(res.Rows))
	}
	if len(res.Columns) != 6 || res.Columns[0].Name != "id" || res.Columns[1].Type != "TEXT" {
		t.Fatalf("unexpected column description: %+v", res.Columns)
	}

	first := res.Rows[0]
	if id, ok := first[0].(int64); !ok || id != 1 {
		t.Errorf("id = %#v, want int64(1)", first[0])
	}
	if name, ok := first[1].(string); !ok || name != "ann" {
		t.Errorf("name = %#v, want \"ann\"", first[1])
	}
	if score, ok := first[2].(float64); !ok || score != 9.5 {
		t.Errorf("score = %#v, want 9.5", first[2])
	}
	if ok, isBool := first[3].(bool); !isBool || !ok {
		t.Errorf("ok = %#v, want true", first[3])
	}
	want := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if ts, ok := first[4].(time.Time); !ok || !ts.Equal(want) {
		t.Errorf("ts = %#v, want %v", first[4], want)
	}
	if d, ok := first[5].(time.Time); !ok || !d.Equal(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("d = %#v, want 2024-01-02", first[5])
	}

	second := res.Rows[1]
	for _, i := range []int{2, 4, 5} {
		if second[i] != nil {
			t.Errorf("column %d = %#v, want nil", i, second[i])
		}
	}
	if ok, isBool := second[3].(bool); !isBool || ok {
		t.Errorf("ok = %#v, want false", second[3])
	}

	// A statement that changes rows reports how many.
	res, err = c.Query(`UPDATE t SET score = 1.5 WHERE id = 2`)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 1 {
		t.Errorf("rows affected = %d, want 1", res.RowsAffected)
	}
}

func TestServerTransactions(t *testing.T) {
	s := startServer(t)
	c := dial(t, s)
	if _, err := c.Query(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Query(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(`INSERT INTO t VALUES (1, 'rolled back')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	res, err := c.Query(`SELECT count(*) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Rows[0][0].(int64); got != 0 {
		t.Fatalf("count after rollback = %d, want 0", got)
	}

	if _, err := c.Query(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(`INSERT INTO t VALUES (2, 'kept')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Query(`COMMIT`); err != nil {
		t.Fatal(err)
	}
	res, err = c.Query(`SELECT v FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "kept" {
		t.Fatalf("after commit: %+v", res.Rows)
	}
}

func TestServerErrorsAndScripts(t *testing.T) {
	s := startServer(t)
	c := dial(t, s)
	if _, err := c.Query(`CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Query(`SELECT * FROM missing`); err == nil {
		t.Fatal("querying a missing table succeeded")
	}
	// The connection stays usable after an error.
	if _, err := c.Query(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("insert after an error: %v", err)
	}

	// Several statements in one request: the result of the last one that
	// produced rows comes back.
	res, err := c.Query(`INSERT INTO t VALUES (2); INSERT INTO t VALUES (3); SELECT count(*) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].(int64) != 3 {
		t.Fatalf("script result: %+v", res.Rows)
	}
}

func TestServerConcurrentClients(t *testing.T) {
	s := startServer(t)
	setup := dial(t, s)
	if _, err := setup.Query(`CREATE TABLE t (id INTEGER PRIMARY KEY, w INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	const clients, perClient = 4, 25
	var wg sync.WaitGroup
	for w := 0; w < clients; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			c, err := client.Connect(s.Addr())
			if err != nil {
				t.Errorf("connect: %v", err)
				return
			}
			defer c.Close()
			for i := 0; i < perClient; i++ {
				stmt := fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, w*perClient+i, w)
				for attempt := 0; ; attempt++ {
					_, err := c.Query(stmt)
					if err == nil {
						break
					}
					if attempt > 100 {
						t.Errorf("insert: %v", err)
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
		}(w)
	}
	wg.Wait()

	res, err := setup.Query(`SELECT count(*) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Rows[0][0].(int64); got != clients*perClient {
		t.Fatalf("count = %d, want %d", got, clients*perClient)
	}
}

func TestServerReconnect(t *testing.T) {
	s := startServer(t)
	first, err := client.Connect(s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Query(`CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := client.Connect(s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.Query(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	res, err := second.Query(`SELECT count(*) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Rows[0][0].(int64); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
}
