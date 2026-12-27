// Package txn implements Tessera's transaction manager: transaction ids,
// commit sequence numbers, snapshot visibility and table level locking.
//
// # Visibility model
//
// Every row version records the transaction that created it (xmin) and the one
// that deleted or superseded it (xmax). Commits are stamped with a commit
// sequence number (csn) that increases monotonically, and a snapshot is simply
// the csn current when it was taken. A version is visible when its creator
// committed before the snapshot and its deleter did not:
//
//	xmin committed with csn < snapshot.csn   AND   xmax is 0 or committed with csn >= snapshot.csn
//
// plus the two special cases of a transaction reading its own writes. Because
// the csn is assigned at commit time, commit order and visibility order agree
// even though transaction ids are assigned at begin time.
//
// Garbage collection resolves versions whose xmin or xmax committed before the
// oldest active snapshot and records the outcome in the version's flags, so
// that the commit records explaining old versions can eventually be pruned.
package txn

import (
	"errors"
	"sync"

	"github.com/Jason-Muxin-Han/tessera/internal/storage"
)

// Isolation levels.
type Isolation uint8

const (
	// ReadCommitted takes a fresh snapshot for every statement.
	ReadCommitted Isolation = iota
	// RepeatableRead is snapshot isolation: one snapshot per transaction.
	// It is the default.
	RepeatableRead
	// Serializable additionally serialises all writers by holding a global
	// exclusive lock for the duration of the transaction.
	Serializable
)

func (i Isolation) String() string {
	switch i {
	case ReadCommitted:
		return "READ COMMITTED"
	case RepeatableRead:
		return "REPEATABLE READ"
	case Serializable:
		return "SERIALIZABLE"
	}
	return "UNKNOWN"
}

// ParseIsolation maps a SQL isolation level name.
func ParseIsolation(s string) (Isolation, bool) {
	switch normalize(s) {
	case "readcommitted", "readuncommitted":
		return ReadCommitted, true
	case "repeatableread", "snapshot", "default":
		return RepeatableRead, true
	case "serializable":
		return Serializable, true
	}
	return RepeatableRead, false
}

func normalize(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '_' || c == '-':
		case c >= 'A' && c <= 'Z':
			out = append(out, c+('a'-'A'))
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

// Errors reported by the transaction manager.
var (
	// ErrTxnDone is returned when a transaction is used after it committed or
	// rolled back.
	ErrTxnDone = errors.New("txn: transaction is already finished")
	// ErrDeadlock is returned when a lock wait would deadlock. The
	// transaction has not been rolled back; the caller must do so.
	ErrDeadlock = errors.New("txn: deadlock detected")
	// ErrLockTimeout is returned when a lock cannot be acquired in time.
	ErrLockTimeout = errors.New("txn: timed out waiting for a lock")
	// ErrSerialization is a generic retryable conflict.
	ErrSerialization = errors.New("txn: could not serialize access")
)

// State is the lifecycle state of a transaction.
type State uint8

const (
	Active State = iota
	Committed
	Aborted
)

// Snapshot is the read view of a transaction. A commit is visible when its
// sequence number is below CSN, which is why a snapshot records the current
// sequence number plus one.
type Snapshot struct {
	XID uint64 // the owning transaction
	CSN uint64 // commits with a lower csn are visible
}

// Txn is a transaction handle. It is not safe for concurrent use.
type Txn struct {
	ID    uint64
	Iso   Isolation
	state State
	snap  *Snapshot
	mgr   *Manager

	locks map[uint32]LockMode

	// The engine stores per-transaction schema and page bookkeeping here; the
	// transaction manager only owns the fields above.
	Pending any
	Pages   []storage.PageID
}

// State returns the lifecycle state.
func (t *Txn) State() State { return t.state }

// Snapshot returns the transaction's current read view.
func (t *Txn) Snapshot() *Snapshot { return t.snap }

// Manager owns transaction ids, commit sequence numbers and locks.
type Manager struct {
	pager *storage.Pager
	wal   *storage.WAL

	// commitMu serialises the commit critical section so that commit records
	// reach the log, and become visible, in csn order.
	commitMu sync.Mutex

	mu      sync.Mutex
	nextXID uint64
	csn     uint64
	gcCSN   uint64
	active  map[uint64]*Txn

	cmMu      sync.RWMutex
	committed map[uint64]uint64 // xid -> csn, pruned as garbage collection advances

	locks *LockManager
}

// NewManager creates a transaction manager from recovered state. nextXID must
// exceed every transaction id that ever reached the log, maxCSN every commit
// sequence number, and committed holds the commits that have not been pruned.
func NewManager(pager *storage.Pager, nextXID, maxCSN, gcCSN uint64, committed map[uint64]uint64) *Manager {
	if nextXID == 0 {
		nextXID = 1
	}
	if committed == nil {
		committed = map[uint64]uint64{}
	}
	return &Manager{
		pager:     pager,
		wal:       pager.WAL,
		nextXID:   nextXID,
		csn:       maxCSN,
		gcCSN:     gcCSN,
		active:    map[uint64]*Txn{},
		committed: committed,
		locks:     NewLockManager(),
	}
}

// Locks returns the lock manager.
func (m *Manager) Locks() *LockManager { return m.locks }

// Begin starts a transaction.
func (m *Manager) Begin(iso Isolation) (*Txn, error) {
	m.mu.Lock()
	xid := m.nextXID
	m.nextXID++
	t := &Txn{ID: xid, Iso: iso, state: Active, mgr: m, locks: map[uint32]LockMode{}}
	t.snap = &Snapshot{XID: xid, CSN: m.csn + 1}
	m.active[xid] = t
	m.mu.Unlock()

	if _, err := m.wal.AppendBegin(xid); err != nil {
		m.forget(t)
		return nil, err
	}
	if iso == Serializable {
		// All writers are serialised, and the snapshot is taken once the global
		// lock is held, so the transaction observes exactly the commits that
		// precede it in the serial order.
		if err := m.locks.Acquire(xid, GlobalLock, LockX); err != nil {
			m.Abort(t)
			return nil, err
		}
		m.mu.Lock()
		t.snap = &Snapshot{XID: xid, CSN: m.csn + 1}
		m.mu.Unlock()
	}
	return t, nil
}

func (m *Manager) forget(t *Txn) {
	m.mu.Lock()
	delete(m.active, t.ID)
	m.mu.Unlock()
}

// Commit makes the transaction's changes durable and visible.
//
// The order is: log every dirty page, write the commit record, sync the log,
// and only then publish the commit. A crash before the commit record leaves
// the changes on disk but invisible, which is exactly what rollback would
// have done.
func (m *Manager) Commit(t *Txn) error {
	if t.state != Active {
		return ErrTxnDone
	}
	m.commitMu.Lock()
	defer m.commitMu.Unlock()

	if err := m.pager.LogDirtyPages(); err != nil {
		return err
	}
	m.mu.Lock()
	m.csn++
	csn := m.csn
	m.mu.Unlock()

	if _, err := m.wal.AppendCommit(t.ID, csn); err != nil {
		return err
	}
	if err := m.wal.Sync(); err != nil {
		return err
	}

	m.cmMu.Lock()
	m.committed[t.ID] = csn
	m.cmMu.Unlock()
	m.mu.Lock()
	delete(m.active, t.ID)
	m.mu.Unlock()
	m.locks.ReleaseAll(t.ID)
	t.state = Committed
	return nil
}

// Abort rolls the transaction back. Because row versions are only ever
// appended and stamped, rolling back needs no undo: versions created by the
// transaction stay invisible forever and versions it stamped with xmax stay
// visible, and garbage collection removes both later.
func (m *Manager) Abort(t *Txn) error {
	if t.state != Active {
		return ErrTxnDone
	}
	if _, err := m.wal.AppendAbort(t.ID); err != nil {
		return err
	}
	m.forget(t)
	m.locks.ReleaseAll(t.ID)
	t.state = Aborted
	return nil
}

// StatementSnapshot returns the snapshot a statement should read with. Under
// READ COMMITTED every statement gets a fresh one.
func (m *Manager) StatementSnapshot(t *Txn) *Snapshot {
	if t.Iso != ReadCommitted {
		return t.snap
	}
	m.mu.Lock()
	t.snap = &Snapshot{XID: t.ID, CSN: m.csn + 1}
	m.mu.Unlock()
	return t.snap
}

func (m *Manager) committedCSN(xid uint64) (uint64, bool) {
	m.cmMu.RLock()
	csn, ok := m.committed[xid]
	m.cmMu.RUnlock()
	return csn, ok
}

// Visible reports whether a row version is visible to a snapshot. Callers must
// evaluate it while holding the page latch of the version, so that the answer
// cannot race with garbage collection pruning commit records.
func (m *Manager) Visible(h storage.VersionHeader, s *Snapshot) bool {
	if h.XMin != s.XID && h.Flags&storage.FlagXMinCommitted == 0 {
		csn, ok := m.committedCSN(h.XMin)
		if !ok || csn >= s.CSN {
			return false
		}
	}
	if h.XMax != 0 {
		if h.XMax == s.XID {
			return false
		}
		if h.Flags&storage.FlagXMaxCommitted != 0 {
			return false
		}
		if csn, ok := m.committedCSN(h.XMax); ok && csn < s.CSN {
			return false
		}
	}
	return true
}

// IsLive reports whether a version is the current one for its row, ignoring
// snapshots: its creator has committed (or is the given transaction) and its
// deleter has not. Unique constraint checks use it while holding the table's
// exclusive lock, so no other writer can be in flight.
func (m *Manager) IsLive(h storage.VersionHeader, self uint64) bool {
	if h.XMax != 0 {
		if h.XMax == self {
			return false
		}
		if h.Flags&storage.FlagXMaxCommitted != 0 {
			return false
		}
		if _, ok := m.committedCSN(h.XMax); ok {
			return false
		}
	}
	if h.XMin == self {
		return true
	}
	if h.Flags&storage.FlagXMinCommitted != 0 {
		return true
	}
	_, ok := m.committedCSN(h.XMin)
	return ok
}

// IsActive reports whether a transaction is still running.
func (m *Manager) IsActive(xid uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.active[xid]
	return ok
}

// IsCommitted reports whether a transaction committed and whether its commit
// record is still known (not yet pruned).
func (m *Manager) IsCommitted(xid uint64) bool {
	_, ok := m.committedCSN(xid)
	return ok
}

// NextXID returns the next transaction id to be allocated.
func (m *Manager) NextXID() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextXID
}

// CurrentCSN returns the most recent commit sequence number.
func (m *Manager) CurrentCSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.csn
}

// SafeCSN returns a commit sequence number such that every commit below it is
// visible to every active transaction and to every transaction that starts
// from now on. Garbage collection may resolve versions and prune commit
// records below this point.
func (m *Manager) SafeCSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	safe := m.csn + 1
	for _, t := range m.active {
		if t.snap.CSN < safe {
			safe = t.snap.CSN
		}
	}
	return safe
}

// ActiveCount returns the number of running transactions.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

// CheckpointState returns the state a checkpoint must persist.
func (m *Manager) CheckpointState() (nextXID, csn, gcCSN uint64, committed map[uint64]uint64) {
	m.cmMu.RLock()
	committed = make(map[uint64]uint64, len(m.committed))
	for k, v := range m.committed {
		committed[k] = v
	}
	m.cmMu.RUnlock()
	m.mu.Lock()
	nextXID, csn, gcCSN = m.nextXID, m.csn, m.gcCSN
	m.mu.Unlock()
	return nextXID, csn, gcCSN, committed
}

// GCResult describes what garbage collection decided about a version.
type GCResult uint8

const (
	// GCKeep leaves the version alone.
	GCKeep GCResult = iota
	// GCUpdate keeps the version with a normalised header.
	GCUpdate
	// GCRemove means the version is invisible to every present and future
	// snapshot and may be deleted.
	GCRemove
)

// Resolve decides what garbage collection should do with a version, given the
// safe commit sequence number. The returned header has flags filled in for
// everything that could be resolved.
//
// A version is removed when its creator aborted (it was never visible), or
// when its deleter committed before the safe point (every snapshot that could
// still be active sees the deletion). An xmax belonging to an aborted
// transaction is cleared, which makes the version live again.
func (m *Manager) Resolve(h storage.VersionHeader, safeCSN uint64) (storage.VersionHeader, GCResult) {
	out := h
	result := GCKeep

	resolveXID := func(xid uint64, committedFlag uint8) (committed, aborted bool) {
		if h.Flags&committedFlag != 0 {
			return true, false
		}
		if csn, ok := m.committedCSN(xid); ok {
			if csn < safeCSN {
				out.Flags |= committedFlag
				return true, false
			}
			return false, false // committed, but some active snapshot predates it
		}
		if m.IsActive(xid) {
			return false, false // still in flight
		}
		return false, true // never committed and never will
	}

	if h.XMax != 0 {
		committed, aborted := resolveXID(h.XMax, storage.FlagXMaxCommitted)
		if committed && out.Flags&storage.FlagXMaxCommitted != 0 {
			return out, GCRemove
		}
		if aborted {
			out.XMax = 0
			out.Flags &^= storage.FlagXMaxCommitted
			result = GCUpdate
		}
	}
	if h.XMin != 0 {
		committed, aborted := resolveXID(h.XMin, storage.FlagXMinCommitted)
		if aborted {
			return out, GCRemove
		}
		if committed && out.Flags&storage.FlagXMinCommitted != 0 {
			result = GCUpdate
		}
	}
	if out.Flags != h.Flags {
		result = GCUpdate
	}
	return out, result
}

// PruneBelow forgets commit records below the given sequence number. The
// caller must have resolved every version that refers to them.
func (m *Manager) PruneBelow(csn uint64) {
	m.cmMu.Lock()
	for xid, c := range m.committed {
		if c < csn {
			delete(m.committed, xid)
		}
	}
	m.cmMu.Unlock()
	m.mu.Lock()
	if csn > m.gcCSN {
		m.gcCSN = csn
	}
	m.mu.Unlock()
}

// LockTable acquires a table level lock for the transaction. Writers take an
// exclusive lock and hold it until commit; readers take none, because MVCC
// gives them a consistent view without blocking anyone.
func (m *Manager) LockTable(t *Txn, table uint32, mode LockMode) error {
	if t.state != Active {
		return ErrTxnDone
	}
	if err := m.locks.Acquire(t.ID, table, mode); err != nil {
		return err
	}
	t.locks[table] = mode
	return nil
}

// HoldsLock reports the lock mode the transaction holds on a table.
func (t *Txn) HoldsLock(table uint32) (LockMode, bool) {
	mode, ok := t.locks[table]
	return mode, ok
}
