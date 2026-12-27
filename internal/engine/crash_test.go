package engine

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/storage"
)

const (
	crashBatches = 20
	crashRows    = 5
)

// crashOutcome records how far a workload got before the injected crash.
type crashOutcome struct {
	created   bool // both CREATE statements committed
	committed int  // insert batches whose COMMIT returned success
	updated   bool // the update/delete transaction committed
	crashed   bool // some statement failed
}

func (o crashOutcome) String() string {
	return fmt.Sprintf("created=%v committed=%d updated=%v crashed=%v",
		o.created, o.committed, o.updated, o.crashed)
}

// crashWorkload runs a fixed workload, stopping at the first failure.
func crashWorkload(c *Conn, db *DB, checkpoint bool) crashOutcome {
	var out crashOutcome
	step := func(src string) bool {
		if out.crashed {
			return false
		}
		if _, err := c.Query(src); err != nil {
			out.crashed = true
			return false
		}
		return true
	}
	if !step(`CREATE TABLE t (id INT PRIMARY KEY, v TEXT NOT NULL, n INT)`) {
		return out
	}
	if !step(`CREATE INDEX t_v ON t (v)`) {
		return out
	}
	out.created = true
	for b := 0; b < crashBatches; b++ {
		if !step(`BEGIN`) {
			return out
		}
		for i := 0; i < crashRows; i++ {
			id := b*crashRows + i
			if !step(fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d', %d)`, id, id, i)) {
				return out
			}
		}
		if !step(`COMMIT`) {
			return out
		}
		out.committed++
		if checkpoint && b == crashBatches/2 {
			if err := db.Checkpoint(); err != nil {
				out.crashed = true
				return out
			}
		}
	}
	if !step(`BEGIN`) {
		return out
	}
	if !step(`UPDATE t SET n = n + 100 WHERE id < 5`) {
		return out
	}
	if !step(`DELETE FROM t WHERE id = 90`) {
		return out
	}
	if !step(`COMMIT`) {
		return out
	}
	out.updated = true
	return out
}

// verifyAfterCrash reopens the database and checks that it holds exactly the
// transactions that reported a successful commit.
func verifyAfterCrash(t *testing.T, path string, want crashOutcome) {
	t.Helper()
	db, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	rep, err := db.Check()
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check failed: %v", rep.Errors)
	}
	c := db.Conn()
	if !want.created {
		// Either the table is missing or it exists without its index; both are
		// consistent outcomes of a crash between the two CREATE statements.
		return
	}

	live := want.committed * crashRows
	deleted := want.updated
	rows := live
	if deleted {
		rows--
	}
	if got := query(t, c, `SELECT count(*) FROM t`); got != fmt.Sprintf("%d\n", rows) {
		t.Fatalf("count(*) = %q, want %d", strings.TrimSpace(got), rows)
	}

	var ids []string
	for id := 0; id < live; id++ {
		if deleted && id == 90 {
			continue
		}
		ids = append(ids, fmt.Sprint(id))
	}
	wantIDs := strings.Join(ids, "\n")
	if len(ids) > 0 {
		wantIDs += "\n"
	}
	if got := query(t, c, `SELECT id FROM t ORDER BY id`); got != wantIDs {
		t.Fatalf("rows after recovery:\n%s\nwant:\n%s", got, wantIDs)
	}

	// The secondary index must agree with the heap for every probed key.
	for _, id := range []int{0, 3, 17, 55, 89, 90, 99} {
		want := ""
		if id < live && !(deleted && id == 90) {
			want = fmt.Sprintf("%d\n", id)
		}
		got := query(t, c, fmt.Sprintf(`SELECT id FROM t WHERE v = 'v%d'`, id))
		if got != want {
			t.Fatalf("index lookup of v%d returned %q, want %q", id, got, want)
		}
	}

	// The update transaction is all or nothing.
	offset := 0
	if want.updated {
		offset = 100
	}
	if want.committed == crashBatches {
		var wantN []string
		for i := 0; i < 5; i++ {
			wantN = append(wantN, fmt.Sprint(i+offset))
		}
		got := query(t, c, `SELECT n FROM t WHERE id < 5 ORDER BY id`)
		if want := strings.Join(wantN, "\n") + "\n"; got != want {
			t.Fatalf("updated rows: %q, want %q", got, want)
		}
		got = query(t, c, `SELECT count(*) FROM t WHERE id = 90`)
		wantCount := "1\n"
		if deleted {
			wantCount = "0\n"
		}
		if got != wantCount {
			t.Fatalf("row 90: %q, want %q", got, wantCount)
		}
	}

	// The recovered database must be writable.
	if _, err := c.Query(`INSERT INTO t VALUES (100000, 'after', 0)`); err != nil {
		t.Fatalf("insert after recovery: %v", err)
	}
}

// TestCrashAtEveryLogRecord sweeps the crash point over every record the
// workload writes to the log, once with clean truncations and once with torn
// writes. Each iteration must recover to exactly the committed transactions.
func TestCrashAtEveryLogRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("the full sweep takes a while; run without -short to cover every record")
	}
	for _, torn := range []bool{false, true} {
		for after := 0; ; after++ {
			path := filepath.Join(t.TempDir(), "crash.tessera")
			fault := storage.NewFault(after, torn, int64(after)+1)
			db, err := Open(path, Options{Sync: false, Fault: fault})
			if err != nil {
				// The crash landed before the database was even initialised.
				verifyAfterCrash(t, path, crashOutcome{crashed: true})
				continue
			}
			out := crashWorkload(db.Conn(), db, true)
			db.Abort()
			if !out.crashed {
				if after > 0 {
					t.Logf("torn=%v: %d log records cover the whole workload", torn, after)
				}
				break
			}
			t.Run(fmt.Sprintf("torn=%v/after=%d", torn, after), func(t *testing.T) {
				verifyAfterCrash(t, path, out)
			})
		}
	}
}

// TestCrashWhileIdleKeepsEverything checks the other extreme: a crash long
// after the last commit must not lose committed data.
func TestCrashWhileIdleKeepsEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idle.tessera")
	db, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	c := db.Conn()
	run(t, c, `CREATE TABLE t (id INT PRIMARY KEY, v TEXT)`)
	for i := 0; i < 100; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d')`, i, i))
	}
	// A checkpoint followed by more work, so that recovery has to replay a
	// log that starts after a checkpoint.
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	for i := 100; i < 150; i++ {
		run(t, c, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d')`, i, i))
	}
	db.Abort()

	db2, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	c2 := db2.Conn()
	expectRows(t, c2, `SELECT count(*) FROM t`, "150\n")
	expectRows(t, c2, `SELECT v FROM t WHERE id = 149`, "v149\n")
	expectRows(t, c2, `SELECT v FROM t WHERE id = 0`, "v0\n")
	rep, err := db2.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check: %v", rep.Errors)
	}
}

// TestDoubleOpenIsRejected checks that a second opener cannot corrupt a
// database that is already open.
func TestDoubleOpenIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.tessera")
	db, err := Open(path, Options{Sync: false})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Open(path, Options{Sync: false}); err == nil {
		t.Fatal("opening the same database twice succeeded")
	}
}

// reuseStep is one transaction of the page-reuse workload: it inserts,
// deletes, updates or vacuums a range of ids.
type reuseStep struct {
	kind string // insert, delete, update, vacuum
	lo   int
	hi   int
}

func reuseScript() []reuseStep {
	var steps []reuseStep
	for lo := 0; lo < 200; lo += 20 {
		steps = append(steps, reuseStep{"insert", lo, lo + 20})
	}
	for lo := 0; lo < 100; lo += 20 {
		steps = append(steps, reuseStep{"delete", lo, lo + 20})
	}
	steps = append(steps, reuseStep{"vacuum", 0, 0})
	// Re-inserting ids that were deleted and vacuumed must work: their index
	// entries have to be gone by then.
	steps = append(steps, reuseStep{"insert", 0, 20})
	for lo := 200; lo < 400; lo += 20 {
		steps = append(steps, reuseStep{"insert", lo, lo + 20})
	}
	steps = append(steps, reuseStep{"update", 250, 300})
	steps = append(steps, reuseStep{"delete", 300, 350})
	steps = append(steps, reuseStep{"vacuum", 0, 0})
	for lo := 400; lo < 500; lo += 20 {
		steps = append(steps, reuseStep{"insert", lo, lo + 20})
	}
	return steps
}

type reuseOutcome struct {
	table   bool
	index   bool
	crashed bool
	model   map[int]string
}

// reuseWorkload frees and reallocates pages: it deletes half of the rows,
// vacuums, and fills the space again.
func reuseWorkload(c *Conn) reuseOutcome {
	out := reuseOutcome{model: map[int]string{}}
	step := func(src string) bool {
		if out.crashed {
			return false
		}
		if _, err := c.Query(src); err != nil {
			out.crashed = true
			return false
		}
		return true
	}
	if !step(`CREATE TABLE t (id INT PRIMARY KEY, v TEXT NOT NULL, n INT)`) {
		return out
	}
	out.table = true
	if !step(`CREATE INDEX t_v ON t (v)`) {
		return out
	}
	out.index = true
	for _, st := range reuseScript() {
		if !step(`BEGIN`) {
			return out
		}
		switch st.kind {
		case "insert":
			for id := st.lo; id < st.hi; id++ {
				if !step(fmt.Sprintf(`INSERT INTO t VALUES (%d, 'v%d', %d)`, id, id, id%7)) {
					return out
				}
			}
		case "delete":
			if !step(fmt.Sprintf(`DELETE FROM t WHERE id >= %d AND id < %d`, st.lo, st.hi)) {
				return out
			}
		case "update":
			if !step(fmt.Sprintf(`UPDATE t SET v = 'x' WHERE id >= %d AND id < %d`, st.lo, st.hi)) {
				return out
			}
		case "vacuum":
			if !step(`VACUUM`) {
				return out
			}
		}
		if !step(`COMMIT`) {
			return out
		}
		// The model moves only once the commit has been acknowledged.
		switch st.kind {
		case "insert":
			for id := st.lo; id < st.hi; id++ {
				out.model[id] = fmt.Sprintf("v%d", id)
			}
		case "delete":
			for id := st.lo; id < st.hi; id++ {
				delete(out.model, id)
			}
		case "update":
			for id := st.lo; id < st.hi; id++ {
				if _, ok := out.model[id]; ok {
					out.model[id] = "x"
				}
			}
		}
	}
	return out
}

func verifyReuse(t *testing.T, path string, want reuseOutcome) {
	t.Helper()
	db, err := Open(path, Options{Sync: false, BufferPoolPages: 16})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	rep, err := db.Check()
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("consistency check failed: %v", rep.Errors)
	}
	if !want.table {
		return
	}
	c := db.Conn()

	ids := make([]int, 0, len(want.model))
	for id := range want.model {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var sb strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&sb, "%d|%s\n", id, want.model[id])
	}
	if got := query(t, c, `SELECT id, v FROM t ORDER BY id`); got != sb.String() {
		t.Fatalf("rows after recovery:\n%s\nwant:\n%s", got, sb.String())
	}
	if !want.index {
		return
	}
	// Keys are unique apart from the updated ones, so an index probe has a
	// single expected answer.
	for _, id := range []int{0, 19, 20, 55, 99, 100, 199, 250, 299, 300, 349, 350, 399, 450} {
		wantRow := ""
		if v, ok := want.model[id]; ok && v != "x" {
			wantRow = fmt.Sprintf("%d\n", id)
		}
		got := query(t, c, fmt.Sprintf(`SELECT id FROM t WHERE v = 'v%d'`, id))
		if got != wantRow {
			t.Fatalf("index lookup of v%d returned %q, want %q", id, got, wantRow)
		}
	}
}

// TestCrashWithPageReuse sweeps the crash point over a workload that frees and
// reallocates pages with a buffer pool small enough to force evictions, so that
// recovery has to rebuild the free list and replay batches written by flushes.
func TestCrashWithPageReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("the full sweep takes a while; run without -short to cover every record")
	}
	for _, torn := range []bool{false, true} {
		for after := 0; ; {
			path := filepath.Join(t.TempDir(), "reuse.tessera")
			fault := storage.NewFault(after, torn, int64(after)+1)
			db, err := Open(path, Options{Sync: false, BufferPoolPages: 16, Fault: fault})
			out := reuseOutcome{crashed: true, model: map[int]string{}}
			if err == nil {
				out = reuseWorkload(db.Conn())
				db.Abort()
			}
			if !out.crashed {
				t.Logf("torn=%v: %d log records cover the whole workload", torn, after)
				break
			}
			t.Run(fmt.Sprintf("torn=%v/after=%d", torn, after), func(t *testing.T) {
				verifyReuse(t, path, out)
			})
			if after < 120 {
				after++
			} else {
				after += 11
			}
		}
	}
}
