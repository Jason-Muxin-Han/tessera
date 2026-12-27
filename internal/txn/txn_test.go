package txn

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/storage"
)

func newTestManager(t *testing.T) (*Manager, *storage.Pager) {
	t.Helper()
	p, rec, err := storage.Open(filepath.Join(t.TempDir(), "txn.db"), storage.Options{BufferPoolPages: 64})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	m := NewManager(p, rec.NextXID, rec.MaxCSN, rec.GCCS, rec.State.Committed)
	t.Cleanup(m.Locks().Close)
	return m, p
}

func hdr(xmin, xmax uint64) storage.VersionHeader {
	return storage.VersionHeader{XMin: xmin, XMax: xmax}
}

func TestVisibilityBasics(t *testing.T) {
	m, _ := newTestManager(t)
	t1, err := m.Begin(RepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	// Uncommitted own write is visible to itself.
	if !m.Visible(hdr(t1.ID, 0), t1.Snapshot()) {
		t.Fatal("own insert must be visible")
	}
	if m.Visible(hdr(t1.ID+100, 0), t1.Snapshot()) {
		t.Fatal("a future transaction must not be visible")
	}
	if err := m.Commit(t1); err != nil {
		t.Fatal(err)
	}

	t2, err := m.Begin(RepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Visible(hdr(t1.ID, 0), t2.Snapshot()) {
		t.Fatal("a committed row must be visible to a later transaction")
	}
	if m.Visible(hdr(t1.ID, t2.ID), t2.Snapshot()) {
		t.Fatal("a row deleted by ourselves must be invisible")
	}
	if err := m.Commit(t2); err != nil {
		t.Fatal(err)
	}

	t3, _ := m.Begin(RepeatableRead)
	if m.Visible(hdr(t1.ID, t2.ID), t3.Snapshot()) {
		t.Fatal("a row deleted by a committed transaction is still visible")
	}
	if !m.Visible(hdr(t1.ID, 0), t3.Snapshot()) {
		t.Fatal("the version before the deletion should still be visible to nobody")
	}
	m.Abort(t3)
}

func TestSnapshotIsolation(t *testing.T) {
	m, _ := newTestManager(t)
	reader, _ := m.Begin(RepeatableRead)
	writer, _ := m.Begin(RepeatableRead)

	// The writer commits after the reader took its snapshot.
	if err := m.Commit(writer); err != nil {
		t.Fatal(err)
	}
	if m.Visible(hdr(writer.ID, 0), reader.Snapshot()) {
		t.Fatal("snapshot isolation violated: a later commit became visible")
	}
	m.Abort(reader)

	// READ COMMITTED takes a new snapshot per statement, so a commit that
	// lands between two statements becomes visible to the second.
	rc, _ := m.Begin(ReadCommitted)
	writer2, _ := m.Begin(RepeatableRead)
	if err := m.Commit(writer2); err != nil {
		t.Fatal(err)
	}
	if m.Visible(hdr(writer2.ID, 0), rc.Snapshot()) {
		t.Fatal("read committed saw the commit before its next statement")
	}
	after := m.StatementSnapshot(rc)
	if !m.Visible(hdr(writer2.ID, 0), after) {
		t.Fatal("read committed did not see the commit on the next statement")
	}
	m.Abort(rc)
}

func TestRollbackIsFree(t *testing.T) {
	m, _ := newTestManager(t)
	t1, _ := m.Begin(RepeatableRead)
	if err := m.Abort(t1); err != nil {
		t.Fatal(err)
	}
	t2, _ := m.Begin(RepeatableRead)
	if m.Visible(hdr(t1.ID, 0), t2.Snapshot()) {
		t.Fatal("a rolled back insert is visible")
	}
	if !m.Visible(hdr(t2.ID, t1.ID), t2.Snapshot()) {
		t.Fatal("a rolled back delete still hides the row")
	}
	if !m.IsLive(hdr(t2.ID, t1.ID), t2.ID) {
		t.Fatal("a version stamped by a rolled back transaction must stay live")
	}
	if m.IsLive(hdr(t1.ID, 0), t2.ID) {
		t.Fatal("a rolled back insert must not be live")
	}
	m.Abort(t2)
	if err := m.Commit(t2); !errors.Is(err, ErrTxnDone) {
		t.Fatalf("committing twice: %v", err)
	}
}

func TestCommitIsDurableAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "durable.db")
	p, rec, err := storage.Open(path, storage.Options{BufferPoolPages: 32})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(p, rec.NextXID, rec.MaxCSN, rec.GCCS, rec.State.Committed)
	t1, _ := m.Begin(RepeatableRead)
	// Dirty a page so that the commit has something to log.
	h, id, err := p.NewPage(storage.PageTypeHeap)
	if err != nil {
		t.Fatal(err)
	}
	h.Page().InsertCell([]byte("committed"))
	h.MarkDirty()
	h.Release()
	if err := m.Commit(t1); err != nil {
		t.Fatal(err)
	}
	nextXID, csn, gc, committed := m.CheckpointState()
	p.Abort() // crash: no checkpoint, no flush

	p2, rec2, err := storage.Open(path, storage.Options{BufferPoolPages: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if rec2.State.Committed[t1.ID] != csn {
		t.Fatalf("commit record lost: %v", rec2.State.Committed)
	}
	if rec2.NextXID < nextXID || rec2.MaxCSN < csn || rec2.GCCS != gc {
		t.Fatalf("recovered counters %d/%d/%d, want >= %d/%d/%d", rec2.NextXID, rec2.MaxCSN, rec2.GCCS, nextXID, csn, gc)
	}
	m2 := NewManager(p2, rec2.NextXID, rec2.MaxCSN, rec2.GCCS, rec2.State.Committed)
	defer m2.Locks().Close()
	t2, _ := m2.Begin(RepeatableRead)
	if !m2.Visible(hdr(t1.ID, 0), t2.Snapshot()) {
		t.Fatal("committed row is invisible after recovery")
	}
	if t2.ID <= t1.ID {
		t.Fatalf("transaction id %d reused after recovery (was %d)", t2.ID, t1.ID)
	}
	h2, err := p2.Pool.FetchShared(id)
	if err != nil {
		t.Fatal(err)
	}
	if string(h2.Page().Cell(0)) != "committed" {
		t.Fatal("committed page content lost")
	}
	h2.Release()
	m2.Abort(t2)
	_ = committed
}

func TestGarbageCollectionResolution(t *testing.T) {
	m, _ := newTestManager(t)
	old, _ := m.Begin(RepeatableRead)
	if err := m.Commit(old); err != nil {
		t.Fatal(err)
	}
	// With no other transaction active, the safe point covers the commit.
	safe := m.SafeCSN()

	// A committed creator below the safe point gets flagged.
	got, res := m.Resolve(hdr(old.ID, 0), safe)
	if res != GCUpdate || got.Flags&storage.FlagXMinCommitted == 0 {
		t.Fatalf("expected the creator to be resolved, got %v %+v", res, got)
	}
	// A committed deleter below the safe point makes the version removable.
	got, res = m.Resolve(hdr(old.ID, old.ID), safe)
	if res != GCRemove {
		t.Fatalf("expected removal, got %v %+v", res, got)
	}
	// An in-flight deleter is left alone: the creator may be resolved, but the
	// version must survive with its xmax intact.
	running, _ := m.Begin(RepeatableRead)
	got, res = m.Resolve(hdr(old.ID, running.ID), safe)
	if res == GCRemove || got.XMax != running.ID {
		t.Fatalf("in-flight deleter must be kept, got %v %+v", res, got)
	}
	// An aborted deleter is cleared.
	if err := m.Abort(running); err != nil {
		t.Fatal(err)
	}
	got, res = m.Resolve(hdr(old.ID, running.ID), safe)
	if res != GCUpdate || got.XMax != 0 {
		t.Fatalf("aborted deleter must be cleared, got %v %+v", res, got)
	}
	// An aborted creator makes the version removable.
	if _, res = m.Resolve(hdr(running.ID, 0), safe); res != GCRemove {
		t.Fatalf("aborted creator must be removed, got %v", res)
	}
	// An active reader lowers the safe point, so a recent commit stays open.
	reader, _ := m.Begin(RepeatableRead)
	late, _ := m.Begin(RepeatableRead)
	if err := m.Commit(late); err != nil {
		t.Fatal(err)
	}
	if safe2 := m.SafeCSN(); safe2 > reader.Snapshot().CSN {
		t.Fatalf("safe point %d ignores the active reader at %d", safe2, reader.Snapshot().CSN)
	}
	if _, res = m.Resolve(hdr(late.ID, 0), m.SafeCSN()); res != GCKeep {
		t.Fatalf("a commit the reader cannot see must not be resolved, got %v", res)
	}
	m.Abort(reader)

	// Pruning forgets commits below the safe point.
	m.PruneBelow(m.SafeCSN())
	if m.IsCommitted(old.ID) {
		t.Fatal("old commit was not pruned")
	}
}

func TestTableLockConflict(t *testing.T) {
	lm := NewLockManager()
	defer lm.Close()
	if err := lm.Acquire(1, 10, LockX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- lm.Acquire(2, 10, LockS) }()
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("shared lock was granted while an exclusive lock is held: %v", err)
	default:
	}
	lm.Release(1, 10)
	if err := <-done; err != nil {
		t.Fatalf("waiter was not granted after release: %v", err)
	}
	if mode, ok := lm.Held(2, 10); !ok || mode != LockS {
		t.Fatal("shared lock not held")
	}
}

func TestLockQueueIsFIFO(t *testing.T) {
	lm := NewLockManager()
	defer lm.Close()
	if err := lm.Acquire(1, 10, LockS); err != nil {
		t.Fatal(err)
	}
	writerDone := make(chan error, 1)
	go func() { writerDone <- lm.Acquire(2, 10, LockX) }()
	time.Sleep(30 * time.Millisecond)
	readerDone := make(chan error, 1)
	go func() { readerDone <- lm.Acquire(3, 10, LockS) }()
	time.Sleep(30 * time.Millisecond)

	// The reader queued behind the writer must not jump ahead of it.
	lm.Release(1, 10)
	select {
	case err := <-readerDone:
		t.Fatalf("later reader was granted before the queued writer: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	if err := <-writerDone; err != nil {
		t.Fatalf("writer was not granted: %v", err)
	}
	lm.Release(2, 10)
	if err := <-readerDone; err != nil {
		t.Fatalf("reader was not granted after the writer released: %v", err)
	}
}

func TestLockUpgrade(t *testing.T) {
	lm := NewLockManager()
	defer lm.Close()
	if err := lm.Acquire(1, 10, LockS); err != nil {
		t.Fatal(err)
	}
	if err := lm.Acquire(2, 10, LockS); err != nil {
		t.Fatal(err)
	}
	up := make(chan error, 1)
	go func() { up <- lm.Acquire(1, 10, LockX) }()
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-up:
		t.Fatalf("upgrade was granted while another shared lock is held: %v", err)
	default:
	}
	lm.Release(2, 10)
	if err := <-up; err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if mode, _ := lm.Held(1, 10); mode != LockX {
		t.Fatal("lock was not upgraded")
	}
	// A second upgrade request on a held exclusive lock is a no-op.
	if err := lm.Acquire(1, 10, LockX); err != nil {
		t.Fatal(err)
	}
}

func TestDeadlockDetection(t *testing.T) {
	lm := NewLockManager()
	defer lm.Close()
	lm.SetTimeout(10 * time.Second)
	if err := lm.Acquire(1, 10, LockX); err != nil {
		t.Fatal(err)
	}
	if err := lm.Acquire(2, 20, LockX); err != nil {
		t.Fatal(err)
	}
	type result struct {
		xid uint64
		err error
	}
	results := make(chan result, 2)
	go func() { results <- result{1, lm.Acquire(1, 20, LockX)} }()
	go func() { results <- result{2, lm.Acquire(2, 10, LockX)} }()

	// Exactly one of the two must be told to give way.
	first := <-results
	if !errors.Is(first.err, ErrDeadlock) {
		t.Fatalf("expected a deadlock report, got %v", first.err)
	}
	// The engine rolls the victim back, which releases its locks.
	lm.ReleaseAll(first.xid)
	second := <-results
	if second.err != nil {
		t.Fatalf("the survivor should proceed once the victim rolled back: %v", second.err)
	}
	if second.xid == first.xid {
		t.Fatal("both results came from the same transaction")
	}
	if lm.WaitingCount() != 0 {
		t.Fatalf("%d transactions are still registered as waiting", lm.WaitingCount())
	}
}

func TestLockTimeout(t *testing.T) {
	lm := NewLockManager()
	defer lm.Close()
	lm.SetTimeout(60 * time.Millisecond)
	if err := lm.Acquire(1, 10, LockX); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := lm.Acquire(2, 10, LockX)
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("expected a timeout, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout took far too long")
	}
}

func TestSerializableSerialisesWriters(t *testing.T) {
	m, _ := newTestManager(t)
	a, err := m.Begin(Serializable)
	if err != nil {
		t.Fatal(err)
	}
	bDone := make(chan *Txn, 1)
	go func() {
		b, err := m.Begin(Serializable)
		if err != nil {
			t.Error(err)
			bDone <- nil
			return
		}
		bDone <- b
	}()
	time.Sleep(30 * time.Millisecond)
	select {
	case b := <-bDone:
		if b != nil {
			t.Fatal("a second serializable transaction started concurrently")
		}
	default:
	}
	if err := m.Commit(a); err != nil {
		t.Fatal(err)
	}
	b := <-bDone
	if b == nil {
		t.Fatal("second serializable transaction never started")
	}
	if b.Snapshot().CSN < a.Snapshot().CSN {
		t.Fatal("second transaction's snapshot precedes the first")
	}
	m.Abort(b)
}
