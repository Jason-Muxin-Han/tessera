package txn

import (
	"sync"
	"time"
)

// GlobalLock is the pseudo table used to serialise writers under SERIALIZABLE.
const GlobalLock uint32 = 0

// LockMode is a table lock mode.
type LockMode uint8

const (
	// LockS is a shared (read) lock.
	LockS LockMode = 1
	// LockX is an exclusive (write) lock.
	LockX LockMode = 2
)

func (m LockMode) String() string {
	if m == LockX {
		return "X"
	}
	return "S"
}

type lockEntry struct {
	table     uint32
	shared    map[uint64]bool
	exclusive uint64 // 0 when the lock is not held exclusively
	waiters   []*waiter
}

type waiter struct {
	xid      uint64
	mode     LockMode
	granted  bool
	deadline time.Time
}

type waitInfo struct {
	table uint32
	mode  LockMode
}

// LockManager implements table level strict two-phase locking.
//
// Only writers take table locks: MVCC gives readers a consistent snapshot
// without them, so readers never block writers and writers never block
// readers. Writers take an exclusive lock on every table they modify and hold
// it until commit or rollback.
//
// Waiting is first come, first served, with lock upgrades jumping to the head
// of the queue so that a transaction holding a shared lock cannot be starved
// by a stream of new readers. Because writers can touch several tables in one
// transaction, waits can deadlock; the manager keeps the wait-for graph and
// aborts a transaction the moment it would close a cycle.
type LockManager struct {
	mu      sync.Mutex
	cond    *sync.Cond
	locks   map[uint32]*lockEntry
	held    map[uint64]map[uint32]LockMode
	waiting map[uint64]waitInfo
	timeout time.Duration
	stop    chan struct{}
	once    sync.Once
}

// NewLockManager creates a lock manager with a 30 second wait timeout.
func NewLockManager() *LockManager {
	lm := &LockManager{
		locks:   map[uint32]*lockEntry{},
		held:    map[uint64]map[uint32]LockMode{},
		waiting: map[uint64]waitInfo{},
		timeout: 30 * time.Second,
		stop:    make(chan struct{}),
	}
	lm.cond = sync.NewCond(&lm.mu)
	go lm.tick()
	return lm
}

// tick wakes waiters periodically so that they can notice their deadline.
func (lm *LockManager) tick() {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-lm.stop:
			return
		case <-t.C:
			lm.mu.Lock()
			lm.cond.Broadcast()
			lm.mu.Unlock()
		}
	}
}

// Close stops the background ticker.
func (lm *LockManager) Close() { lm.once.Do(func() { close(lm.stop) }) }

// SetTimeout sets how long a transaction waits for a lock.
func (lm *LockManager) SetTimeout(d time.Duration) {
	lm.mu.Lock()
	lm.timeout = d
	lm.mu.Unlock()
}

func (lm *LockManager) entry(table uint32) *lockEntry {
	e := lm.locks[table]
	if e == nil {
		e = &lockEntry{table: table, shared: map[uint64]bool{}}
		lm.locks[table] = e
	}
	return e
}

// compatible reports whether xid could hold mode given the current holders.
func compatible(e *lockEntry, xid uint64, mode LockMode) bool {
	if e.exclusive != 0 && e.exclusive != xid {
		return false
	}
	if mode == LockS {
		return true
	}
	for h := range e.shared {
		if h != xid {
			return false
		}
	}
	return true
}

func (lm *LockManager) grant(e *lockEntry, xid uint64, mode LockMode) {
	if mode == LockX {
		e.exclusive = xid
		delete(e.shared, xid) // an upgrade replaces our shared lock
	} else {
		e.shared[xid] = true
	}
	if lm.held[xid] == nil {
		lm.held[xid] = map[uint32]LockMode{}
	}
	lm.held[xid][e.table] = mode
}

// processQueue grants waiters in order for as long as they are compatible.
func (lm *LockManager) processQueue(e *lockEntry) {
	for len(e.waiters) > 0 {
		w := e.waiters[0]
		if !compatible(e, w.xid, w.mode) {
			return
		}
		e.waiters = e.waiters[1:]
		lm.grant(e, w.xid, w.mode)
		w.granted = true
		delete(lm.waiting, w.xid)
	}
}

func (lm *LockManager) removeWaiter(e *lockEntry, xid uint64) {
	for i, w := range e.waiters {
		if w.xid == xid {
			e.waiters = append(e.waiters[:i], e.waiters[i+1:]...)
			break
		}
	}
	delete(lm.waiting, xid)
}

// blockers lists the transactions that xid is waiting for: holders that
// conflict with its request, and every transaction queued ahead of it.
func (lm *LockManager) blockers(e *lockEntry, xid uint64, mode LockMode) []uint64 {
	var out []uint64
	if e.exclusive != 0 && e.exclusive != xid {
		out = append(out, e.exclusive)
	}
	if mode == LockX {
		for h := range e.shared {
			if h != xid {
				out = append(out, h)
			}
		}
	}
	for _, w := range e.waiters {
		if w.xid == xid {
			break
		}
		out = append(out, w.xid)
	}
	return out
}

// hasCycle reports whether xid is waiting, directly or indirectly, for itself.
func (lm *LockManager) hasCycle(start uint64) bool {
	visited := map[uint64]bool{start: true}
	var dfs func(x uint64) bool
	dfs = func(x uint64) bool {
		info, ok := lm.waiting[x]
		if !ok {
			return false
		}
		e := lm.locks[info.table]
		if e == nil {
			return false
		}
		for _, b := range lm.blockers(e, x, info.mode) {
			if b == start {
				return true
			}
			if visited[b] {
				continue
			}
			visited[b] = true
			if dfs(b) {
				return true
			}
		}
		return false
	}
	return dfs(start)
}

// Acquire blocks until xid holds mode on table. It returns ErrDeadlock when
// waiting would close a cycle (in which case nothing is held on this table)
// and ErrLockTimeout when the wait exceeds the timeout.
func (lm *LockManager) Acquire(xid uint64, table uint32, mode LockMode) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	if cur, ok := lm.held[xid][table]; ok && (cur == LockX || mode == LockS) {
		return nil
	}
	e := lm.entry(table)
	_, upgrade := lm.held[xid][table]

	if len(e.waiters) == 0 && compatible(e, xid, mode) {
		lm.grant(e, xid, mode)
		return nil
	}
	w := &waiter{xid: xid, mode: mode, deadline: time.Now().Add(lm.timeout)}
	if upgrade {
		// Jump the queue: otherwise new shared locks, which are compatible
		// with ours, could keep arriving and starve the upgrade.
		e.waiters = append([]*waiter{w}, e.waiters...)
	} else {
		e.waiters = append(e.waiters, w)
	}
	lm.waiting[xid] = waitInfo{table: table, mode: mode}
	lm.processQueue(e)

	for !w.granted {
		if lm.hasCycle(xid) {
			lm.removeWaiter(e, xid)
			lm.processQueue(e)
			lm.cond.Broadcast()
			return ErrDeadlock
		}
		if time.Now().After(w.deadline) {
			lm.removeWaiter(e, xid)
			lm.processQueue(e)
			lm.cond.Broadcast()
			return ErrLockTimeout
		}
		lm.cond.Wait()
	}
	return nil
}

// Release drops every lock held by xid and wakes transactions that can now
// proceed.
func (lm *LockManager) Release(xid uint64, table uint32) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if _, ok := lm.held[xid][table]; !ok {
		return
	}
	delete(lm.held[xid], table)
	if len(lm.held[xid]) == 0 {
		delete(lm.held, xid)
	}
	e := lm.locks[table]
	if e == nil {
		return
	}
	delete(e.shared, xid)
	if e.exclusive == xid {
		e.exclusive = 0
	}
	if len(e.shared) == 0 && e.exclusive == 0 && len(e.waiters) == 0 {
		delete(lm.locks, table)
	} else {
		lm.processQueue(e)
	}
	lm.cond.Broadcast()
}

// ReleaseAll drops every lock held by xid. Commit and rollback call it.
func (lm *LockManager) ReleaseAll(xid uint64) {
	lm.mu.Lock()
	tables := make([]uint32, 0, len(lm.held[xid]))
	for t := range lm.held[xid] {
		tables = append(tables, t)
	}
	lm.mu.Unlock()
	for _, t := range tables {
		lm.Release(xid, t)
	}
}

// Held reports the mode xid holds on table.
func (lm *LockManager) Held(xid uint64, table uint32) (LockMode, bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	m, ok := lm.held[xid][table]
	return m, ok
}

// WaitingCount returns how many transactions are blocked on locks.
func (lm *LockManager) WaitingCount() int {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return len(lm.waiting)
}
