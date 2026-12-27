package engine

import (
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/txn"
)

// backoff pauses a little before retrying, so that a session which keeps
// losing a conflict does not starve the others.
func backoff(rng *rand.Rand) {
	time.Sleep(time.Duration(rng.Intn(2000)) * time.Microsecond)
}

// tryTxn runs fn inside a transaction and reports whether it committed. A
// deadlock or a lock timeout rolls the transaction back, and the caller
// decides whether to try again.
func tryTxn(c *Conn, fn func() error) (bool, error) {
	if err := c.Begin(); err != nil {
		return false, err
	}
	if err := fn(); err != nil {
		c.Rollback()
		return false, err
	}
	if err := c.Commit(); err != nil {
		c.Rollback()
		return false, err
	}
	return true, nil
}

// TestConcurrentTransfers moves money between accounts from several sessions.
// Every transfer writes two tables, and half of the sessions take the tables
// in the opposite order, so the lock manager has deadlocks to detect. No
// amount may be created or destroyed, and a reader must never observe a
// transfer that is half applied.
func TestConcurrentTransfers(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "bank.tessera"), Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	setup := db.Conn()
	run(t, setup, `CREATE TABLE accounts (id INT PRIMARY KEY, balance INT NOT NULL)`)
	run(t, setup, `CREATE TABLE ledger (id INT PRIMARY KEY, from_id INT, to_id INT, amount INT)`)
	const accounts = 10
	for i := 1; i <= accounts; i++ {
		run(t, setup, fmt.Sprintf(`INSERT INTO accounts VALUES (%d, 100)`, i))
	}

	const workers, perWorker = 8, 40
	var committed, retries, deadlocks, conflicts atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			c := db.Conn()
			defer c.Close()
			for i := 0; i < perWorker; i++ {
				from := 1 + (w+i)%accounts
				to := 1 + (w*3+i*7)%accounts
				if from == to {
					continue
				}
				move := func() error {
					if _, err := c.Query(fmt.Sprintf(`UPDATE accounts SET balance = balance - 10 WHERE id = %d`, from)); err != nil {
						return err
					}
					if _, err := c.Query(fmt.Sprintf(`UPDATE accounts SET balance = balance + 10 WHERE id = %d`, to)); err != nil {
						return err
					}
					_, err := c.Query(fmt.Sprintf(`INSERT INTO ledger VALUES (%d, %d, %d, 10)`, w*1000+i, from, to))
					return err
				}
				reverse := func() error {
					if _, err := c.Query(fmt.Sprintf(`INSERT INTO ledger VALUES (%d, %d, %d, 10)`, w*1000+i, from, to)); err != nil {
						return err
					}
					if _, err := c.Query(fmt.Sprintf(`UPDATE accounts SET balance = balance - 10 WHERE id = %d`, from)); err != nil {
						return err
					}
					_, err := c.Query(fmt.Sprintf(`UPDATE accounts SET balance = balance + 10 WHERE id = %d`, to))
					return err
				}
				fn := move
				if w%2 == 1 {
					fn = reverse
				}
				rng := rand.New(rand.NewSource(int64(w)*7919 + int64(i)))
				for attempt := 0; attempt < 2000; attempt++ {
					ok, err := tryTxn(c, fn)
					if err == nil && ok {
						committed.Add(1)
						break
					}
					retries.Add(1)
					if errors.Is(err, txn.ErrDeadlock) {
						deadlocks.Add(1)
					} else if errors.Is(err, txn.ErrSerialization) {
						conflicts.Add(1)
					}
					if attempt == 1999 {
						t.Errorf("worker %d gave up after %d attempts: %v", w, attempt+1, err)
					}
					backoff(rng)
				}
			}
		}(w)
	}

	// Readers run against the same rows and must always see a consistent
	// total: a statement reads one snapshot, and every committed transfer
	// moves the same amount out of one account and into another.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 2; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			c := db.Conn()
			defer c.Close()
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := c.Query(`SELECT sum(balance) FROM accounts`)
				if err != nil {
					t.Errorf("reader: %v", err)
					return
				}
				if got := res.Rows[0][0].I; got != accounts*100 {
					t.Errorf("sum(balance) = %d, want %d", got, accounts*100)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(stop)
	readers.Wait()

	c := db.Conn()
	expectRows(t, c, `SELECT sum(balance) FROM accounts`, fmt.Sprintf("%d\n", accounts*100))
	expectRows(t, c, `SELECT count(*) FROM accounts WHERE balance < 0`, "0\n")
	expectRows(t, c, `SELECT count(*) FROM ledger`, fmt.Sprintf("%d\n", committed.Load()))
	expectRows(t, c, `SELECT sum(amount) FROM ledger`, fmt.Sprintf("%d\n", committed.Load()*10))
	rep, err := db.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check: %v", rep.Errors)
	}
	t.Logf("%d transfers committed; %d attempts rolled back (%d deadlocks, %d write conflicts)",
		committed.Load(), retries.Load(), deadlocks.Load(), conflicts.Load())
}

// TestConcurrentInsertsAndScans has writers fill disjoint id ranges while
// readers scan. A reader's row count may only grow, and the final count has to
// match the number of inserts that were acknowledged.
func TestConcurrentInsertsAndScans(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "inserts.tessera"), Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run(t, db.Conn(), `CREATE TABLE t (id INT PRIMARY KEY, w INT NOT NULL, v TEXT NOT NULL)`)
	run(t, db.Conn(), `CREATE INDEX t_w ON t (w)`)

	const writers, perWriter, batch = 4, 200, 10
	var inserted atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			c := db.Conn()
			defer c.Close()
			for done := 0; done < perWriter; done += batch {
				fn := func() error {
					var values []string
					for i := done; i < done+batch; i++ {
						values = append(values, fmt.Sprintf("(%d, %d, 'v%d')", w*perWriter+i, w, i))
					}
					stmt := "INSERT INTO t VALUES " + joinValues(values)
					_, err := c.Query(stmt)
					return err
				}
				rng := rand.New(rand.NewSource(int64(w)))
				for attempt := 0; ; attempt++ {
					ok, err := tryTxn(c, fn)
					if err == nil && ok {
						inserted.Add(batch)
						break
					}
					if attempt > 2000 {
						t.Errorf("writer %d gave up: %v", w, err)
						return
					}
					backoff(rng)
				}
			}
		}(w)
	}

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 2; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			c := db.Conn()
			defer c.Close()
			last := int64(0)
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := c.Query(`SELECT count(*) FROM t`)
				if err != nil {
					t.Errorf("reader: %v", err)
					return
				}
				got := res.Rows[0][0].I
				if got < last {
					t.Errorf("row count went backwards: %d after %d", got, last)
					return
				}
				last = got
			}
		}()
	}

	wg.Wait()
	close(stop)
	readers.Wait()

	c := db.Conn()
	expectRows(t, c, `SELECT count(*) FROM t`, fmt.Sprintf("%d\n", inserted.Load()))
	expectRows(t, c, `SELECT count(DISTINCT w) FROM t`, fmt.Sprintf("%d\n", writers))
	for w := 0; w < writers; w++ {
		expectRows(t, c, fmt.Sprintf(`SELECT count(*) FROM t WHERE w = %d`, w), fmt.Sprintf("%d\n", perWriter))
	}
	rep, err := db.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check: %v", rep.Errors)
	}
}

// TestVacuumDuringWrites runs garbage collection against concurrent writers.
// Updates leave dead versions behind for it to reclaim, and the checker has to
// find the table and its index consistent afterwards.
func TestVacuumDuringWrites(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "vacuum.tessera"), Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run(t, db.Conn(), `CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`)
	run(t, db.Conn(), `CREATE INDEX t_v ON t (v)`)
	const rows = 200
	for i := 0; i < rows; i++ {
		run(t, db.Conn(), fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, i, i))
	}

	var writers sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			c := db.Conn()
			defer c.Close()
			for round := 0; round < 30; round++ {
				lo := (w * 50) + (round%10)*5
				fn := func() error {
					_, err := c.Query(fmt.Sprintf(`UPDATE t SET v = v + 1 WHERE id >= %d AND id < %d`, lo, lo+5))
					return err
				}
				rng := rand.New(rand.NewSource(int64(w)))
				for attempt := 0; ; attempt++ {
					ok, err := tryTxn(c, fn)
					if err == nil && ok {
						break
					}
					if attempt > 2000 {
						t.Errorf("writer %d gave up: %v", w, err)
						return
					}
					backoff(rng)
				}
			}
		}(w)
	}

	var vac sync.WaitGroup
	vac.Add(1)
	go func() {
		defer vac.Done()
		c := db.Conn()
		defer c.Close()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := c.Query(`VACUUM`); err != nil {
				t.Errorf("vacuum: %v", err)
				return
			}
		}
	}()

	writers.Wait()
	close(stop)
	vac.Wait()

	c := db.Conn()
	expectRows(t, c, `SELECT count(*) FROM t`, fmt.Sprintf("%d\n", rows))
	rep, err := db.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check: %v", rep.Errors)
	}
}

func joinValues(values []string) string {
	out := values[0]
	for _, v := range values[1:] {
		out += ", " + v
	}
	return out
}
