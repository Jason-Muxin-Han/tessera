package storage

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoFreeFrame is returned when every buffer frame is pinned.
var ErrNoFreeFrame = errors.New("storage: all buffer frames are pinned")

// ErrChecksum reports a page whose contents do not match its stored checksum.
var ErrChecksum = errors.New("storage: page checksum mismatch")

// ErrPageNotFound reports a fetch of a page that was never written.
var ErrPageNotFound = errors.New("storage: page does not exist")

// errNeedsFlush asks the caller to log and write the dirty pages, then retry.
var errNeedsFlush = errors.New("storage: dirty pages must be flushed first")

// errLatchTimeout reports a page latch that could not be taken in time.
var errLatchTimeout = errors.New("storage: a page latch is still held")

// frame is one buffer pool slot. dirty, needsLog and loggedLSN are guarded by
// the frame's latch; pin, ref and idx by the pool mutex.
type frame struct {
	page      *Page
	pin       int
	dirty     bool // differs from the data file
	needsLog  bool // differs from the last write-ahead log image
	loggedLSN uint64
	ref       bool // clock reference bit
	idx       int  // position in the clock ring
	dead      atomic.Bool
	latch     sync.RWMutex
}

// Stats counts buffer pool activity.
type Stats struct {
	Hits        uint64
	Misses      uint64
	Evictions   uint64
	DiskReads   uint64
	DiskWrites  uint64
	LoggedPages uint64
}

// poolStats holds the counters atomically: they are updated while page latches
// are held, and taking the pool mutex there would invert the lock order.
type poolStats struct {
	hits, misses, evictions, diskReads, diskWrites, loggedPages atomic.Uint64
}

// BufferPool caches pages in memory and mediates all page access. Each cached
// page is protected by its own reader-writer latch, handed to callers through
// a Handle.
//
// Locking rules:
//   - A caller holds a page latch only between Fetch/NewPage and Release.
//   - A caller never holds two page latches at once, which is what lets the
//     pool latch a whole set of pages in page id order.
//   - Callers must not call back into the pool while holding a page latch, so
//     the lock order is always pool mutex -> page latch and never the reverse.
//
// Durability rules:
//   - A page reaches the data file only when its contents equal the last image
//     written to the log. Anything newer would put unlogged bytes on disk.
//   - Images are appended in batches that recovery applies as a unit, so a
//     crash in the middle of a commit cannot leave half a transaction behind.
type BufferPool struct {
	mu       sync.Mutex
	batchMu  sync.Mutex // serialises batch appends
	disk     *DiskManager
	wal      *WAL
	capacity int
	frames   map[PageID]*frame
	clock    []*frame
	hand     int
	stats    poolStats
}

// NewBufferPool creates a pool holding at most capacity pages.
func NewBufferPool(disk *DiskManager, wal *WAL, capacity int) *BufferPool {
	if capacity < 8 {
		capacity = 8
	}
	return &BufferPool{
		disk:     disk,
		wal:      wal,
		capacity: capacity,
		frames:   make(map[PageID]*frame),
	}
}

// Handle is a pinned reference to a page. Its latch is held from the moment it
// is returned until Release is called.
type Handle struct {
	pool      *BufferPool
	f         *frame
	exclusive bool
}

// Page returns the underlying page. It must not be used after Release.
func (h *Handle) Page() *Page { return h.f.page }

// MarkDirty records that the page was modified. The handle must hold the
// exclusive latch.
func (h *Handle) MarkDirty() {
	h.f.dirty = true
	h.f.needsLog = true
}

// Release drops the page latch and unpins the page.
func (h *Handle) Release() {
	if h.exclusive {
		h.f.latch.Unlock()
	} else {
		h.f.latch.RUnlock()
	}
	h.pool.unpin(h.f)
}

func (bp *BufferPool) unpin(f *frame) {
	bp.mu.Lock()
	f.pin--
	bp.mu.Unlock()
}

// FetchShared pins a page and takes its shared latch, allowing concurrent
// readers but no writers.
func (bp *BufferPool) FetchShared(id PageID) (*Handle, error) {
	return bp.acquire(id, nil, false)
}

// FetchExclusive pins a page and takes its exclusive latch.
func (bp *BufferPool) FetchExclusive(id PageID) (*Handle, error) {
	return bp.acquire(id, nil, true)
}

// NewPage creates a page with the given id and type, replacing any stale
// cached copy. The returned handle holds the exclusive latch.
func (bp *BufferPool) NewPage(id PageID, typ PageType) (*Handle, error) {
	return bp.acquire(id, NewPage(id, typ), true)
}

func (bp *BufferPool) acquire(id PageID, fresh *Page, exclusive bool) (*Handle, error) {
	for {
		f, err := bp.fetch(id, fresh)
		if err != nil {
			return nil, err
		}
		if exclusive {
			f.latch.Lock()
		} else {
			f.latch.RLock()
		}
		if f.dead.Load() {
			// The page was dropped (freed and possibly recycled) between the
			// pin and the latch. Start over with a fresh lookup.
			if exclusive {
				f.latch.Unlock()
			} else {
				f.latch.RUnlock()
			}
			bp.unpin(f)
			continue
		}
		return &Handle{pool: bp, f: f, exclusive: exclusive}, nil
	}
}

// fetch returns a pinned frame for id, loading it from disk or installing the
// supplied fresh page. The page latch is not taken here.
func (bp *BufferPool) fetch(id PageID, fresh *Page) (*frame, error) {
	bp.mu.Lock()
	if f, ok := bp.frames[id]; ok {
		if fresh == nil {
			f.pin++
			f.ref = true
			bp.stats.hits.Add(1)
			bp.mu.Unlock()
			return f, nil
		}
		// A page is being (re)created under an id that is still cached: retire
		// the stale frame so nobody can observe the old contents again.
		f.dead.Store(true)
		delete(bp.frames, id)
		bp.removeFromClockLocked(f)
	}
	bp.mu.Unlock()

	var page *Page
	if fresh != nil {
		page = fresh
	} else {
		page = &Page{}
		exists, err := bp.disk.ReadPage(id, page.buf[:])
		if err != nil {
			return nil, fmt.Errorf("storage: reading page %d: %w", id, err)
		}
		if !exists {
			return nil, fmt.Errorf("%w: page %d", ErrPageNotFound, id)
		}
		if !page.VerifyChecksum() {
			return nil, fmt.Errorf("%w: page %d", ErrChecksum, id)
		}
		page.ID = id
	}

	for attempt := 0; ; attempt++ {
		bp.mu.Lock()
		if f, ok := bp.frames[id]; ok {
			// Another goroutine won the race; keep its copy.
			f.pin++
			f.ref = true
			bp.stats.hits.Add(1)
			bp.mu.Unlock()
			return f, nil
		}
		bp.stats.misses.Add(1)
		if fresh == nil {
			bp.stats.diskReads.Add(1)
		}
		var f *frame
		if len(bp.frames) >= bp.capacity {
			var err error
			f, err = bp.evictLocked()
			if err == errNeedsFlush && attempt < 4 {
				bp.mu.Unlock()
				if ferr := bp.FlushDirty(); ferr != nil {
					return nil, ferr
				}
				continue
			}
			if err != nil {
				bp.mu.Unlock()
				return nil, err
			}
			bp.stats.evictions.Add(1)
		} else {
			f = &frame{}
		}
		// An evicted frame was taken out of the clock ring; put it back.
		f.idx = len(bp.clock)
		bp.clock = append(bp.clock, f)
		f.page = page
		f.pin = 1
		f.ref = true
		f.dirty = fresh != nil
		f.needsLog = fresh != nil
		f.loggedLSN = 0
		bp.frames[id] = f
		bp.mu.Unlock()
		return f, nil
	}
}

// evictLocked frees one unpinned frame using the clock algorithm. The pool
// mutex must be held. An unpinned frame has no latch holder, so waiting for
// its latch here cannot deadlock.
//
// A frame whose newest contents are not in the log yet is never evicted: the
// images around it are what make it consistent, so the caller has to flush
// first.
func (bp *BufferPool) evictLocked() (*frame, error) {
	n := len(bp.clock)
	if n == 0 {
		return nil, ErrNoFreeFrame
	}
	sawUnlogged := false
	for i := 0; i < 2*n+2; i++ {
		f := bp.clock[bp.hand]
		bp.hand = (bp.hand + 1) % n
		if f.pin > 0 {
			continue
		}
		if f.ref {
			f.ref = false
			continue
		}
		f.latch.RLock()
		needsLog, dirty := f.needsLog, f.dirty
		f.latch.RUnlock()
		if needsLog {
			sawUnlogged = true
			continue
		}
		if dirty {
			f.latch.Lock()
			err := bp.writeFrameNoLogLocked(f)
			f.latch.Unlock()
			if err != nil {
				return nil, err
			}
		}
		delete(bp.frames, f.page.ID)
		bp.removeFromClockLocked(f)
		return f, nil
	}
	if sawUnlogged {
		return nil, errNeedsFlush
	}
	return nil, ErrNoFreeFrame
}

func (bp *BufferPool) removeFromClockLocked(f *frame) {
	last := len(bp.clock) - 1
	if f.idx != last {
		bp.clock[f.idx] = bp.clock[last]
		bp.clock[f.idx].idx = f.idx
	}
	bp.clock = bp.clock[:last]
	if bp.hand >= len(bp.clock) {
		bp.hand = 0
	}
}

// writeFrameNoLogLocked writes a page whose contents still equal its last
// logged image. The frame latch must be held exclusively.
func (bp *BufferPool) writeFrameNoLogLocked(f *frame) error {
	if !f.dirty || f.needsLog {
		return nil
	}
	f.page.Seal()
	if err := bp.disk.WritePage(f.page.ID, f.page.Bytes()); err != nil {
		return err
	}
	f.dirty = false
	bp.stats.diskWrites.Add(1)
	return nil
}

// pinWhere pins every cached frame and returns those matching pred. pred runs
// under the frame's shared latch.
func (bp *BufferPool) pinWhere(pred func(*frame) bool) []*frame {
	bp.mu.Lock()
	candidates := make([]*frame, 0, len(bp.frames))
	for _, f := range bp.frames {
		f.pin++
		candidates = append(candidates, f)
	}
	bp.mu.Unlock()

	out := candidates[:0]
	for _, f := range candidates {
		f.latch.RLock()
		keep := pred(f)
		f.latch.RUnlock()
		if keep {
			out = append(out, f)
			continue
		}
		bp.unpin(f)
	}
	return out
}

// lockFrames takes the exclusive latch of every frame, in the order given.
// It reports false when a latch could not be taken before the deadline; the
// latches it did take are released again. A zero deadline waits forever.
func lockFrames(frames []*frame, deadline time.Time) bool {
	locked := make([]*frame, 0, len(frames))
	for _, f := range frames {
		for !f.latch.TryLock() {
			if !deadline.IsZero() && time.Now().After(deadline) {
				for _, g := range locked {
					g.latch.Unlock()
				}
				return false
			}
			time.Sleep(200 * time.Microsecond)
		}
		locked = append(locked, f)
	}
	return true
}

// logDirty appends one batch holding an image of every page modified since its
// last image. Recovery applies a batch as a unit or not at all, which is what
// keeps a crash in the middle of a commit from leaving half a transaction's
// pages behind.
func (bp *BufferPool) logDirty(deadline time.Time) error {
	bp.batchMu.Lock()
	defer bp.batchMu.Unlock()

	pending := bp.pinWhere(func(f *frame) bool { return f.needsLog })
	if len(pending) == 0 {
		return nil
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].page.ID < pending[j].page.ID })
	// Every latch is taken before anything is appended: the batch has to hold
	// one consistent set of images, and no page may change while it is being
	// written. No caller holds two page latches, so latching in page id order
	// cannot deadlock.
	if !lockFrames(pending, deadline) {
		for _, f := range pending {
			bp.unpin(f)
		}
		return errLatchTimeout
	}
	release := func() {
		for _, f := range pending {
			f.latch.Unlock()
		}
		for _, f := range pending {
			bp.unpin(f)
		}
	}
	if bp.wal == nil {
		for _, f := range pending {
			f.needsLog = false
		}
		release()
		return nil
	}
	// A batch that fails part way through is discarded by recovery, so every
	// frame in it has to be treated as unlogged again.
	fail := func(err error) error {
		for _, f := range pending {
			f.needsLog = true
		}
		release()
		return err
	}
	count := uint32(len(pending))
	if _, err := bp.wal.AppendBatchBegin(count); err != nil {
		return fail(err)
	}
	for _, f := range pending {
		lsn, err := bp.wal.LogPage(f.page.ID, f.page.Bytes())
		if err != nil {
			return fail(err)
		}
		f.page.SetLSN(lsn)
		f.loggedLSN = lsn
		f.needsLog = false
		bp.stats.loggedPages.Add(1)
	}
	if _, err := bp.wal.AppendBatchEnd(count); err != nil {
		return fail(err)
	}
	release()
	return nil
}

// LogDirtyPages appends a page image for every page modified since its last
// image. Commit calls this so that a commit record is never durable before the
// pages it depends on.
func (bp *BufferPool) LogDirtyPages() error { return bp.logDirty(time.Time{}) }

// WriteLogged writes to the data file every page that is dirty and whose
// contents still equal its last logged image.
func (bp *BufferPool) WriteLogged() error {
	pending := bp.pinWhere(func(f *frame) bool { return f.dirty && !f.needsLog })
	var firstErr error
	for _, f := range pending {
		f.latch.Lock()
		err := bp.writeFrameNoLogLocked(f)
		f.latch.Unlock()
		bp.unpin(f)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FlushDirty logs every modified page and writes the ones that are safe to
// write. It is what eviction falls back on when the pool is full of pages that
// cannot be dropped one at a time.
func (bp *BufferPool) FlushDirty() error {
	if err := bp.LogDirtyPages(); err != nil {
		return err
	}
	return bp.WriteLogged()
}

// AnyDirty reports whether any cached page differs from the data file or from
// its last logged image.
func (bp *BufferPool) AnyDirty() bool {
	pending := bp.pinWhere(func(f *frame) bool { return f.dirty || f.needsLog })
	for _, f := range pending {
		bp.unpin(f)
	}
	return len(pending) > 0
}

// FlushPage writes one page to the data file if it is dirty and logged.
func (bp *BufferPool) FlushPage(id PageID) error {
	if err := bp.LogDirtyPages(); err != nil {
		return err
	}
	pending := bp.pinWhere(func(f *frame) bool { return f.page.ID == id })
	var firstErr error
	for _, f := range pending {
		f.latch.Lock()
		err := bp.writeFrameNoLogLocked(f)
		f.latch.Unlock()
		bp.unpin(f)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FlushAll logs the modified pages, writes what it safely can and syncs the
// data file. Pages modified while it runs stay in memory with their images in
// the log, which is safe: the data file is simply not current for them.
func (bp *BufferPool) FlushAll() error {
	for round := 0; round < 8; round++ {
		if err := bp.LogDirtyPages(); err != nil {
			return err
		}
		if err := bp.WriteLogged(); err != nil {
			return err
		}
		if !bp.AnyDirty() {
			break
		}
	}
	return bp.disk.Sync()
}

// FlushAllBounded is FlushAll with a deadline. It gives up instead of hanging
// forever when a page latch has been leaked, which is a programming error but
// should never wedge a process that is trying to shut down.
func (bp *BufferPool) FlushAllBounded(d time.Duration) error {
	deadline := time.Now().Add(d)
	for round := 0; round < 8; round++ {
		if err := bp.logDirty(deadline); err != nil {
			return err
		}
		pending := bp.pinWhere(func(f *frame) bool { return f.dirty && !f.needsLog })
		for i, f := range pending {
			for !f.latch.TryLock() {
				if time.Now().After(deadline) {
					for _, g := range pending[i:] {
						bp.unpin(g)
					}
					return errLatchTimeout
				}
				time.Sleep(time.Millisecond)
			}
			err := bp.writeFrameNoLogLocked(f)
			f.latch.Unlock()
			bp.unpin(f)
			if err != nil {
				for _, g := range pending[i+1:] {
					bp.unpin(g)
				}
				return err
			}
		}
		if !bp.AnyDirty() {
			break
		}
	}
	return bp.disk.Sync()
}

// DirtyPages returns the ids of pages that differ from the data file.
func (bp *BufferPool) DirtyPages() []PageID {
	pending := bp.pinWhere(func(f *frame) bool { return f.dirty || f.needsLog })
	out := make([]PageID, 0, len(pending))
	for _, f := range pending {
		out = append(out, f.page.ID)
		bp.unpin(f)
	}
	return out
}

// DropPage retires the cached frame for a page that is being freed. Handles
// still referencing the frame observe the dead flag and re-fetch.
func (bp *BufferPool) DropPage(id PageID) {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if f, ok := bp.frames[id]; ok {
		f.dead.Store(true)
		delete(bp.frames, id)
		bp.removeFromClockLocked(f)
	}
}

// Cached returns the number of pages currently in the pool.
func (bp *BufferPool) Cached() int {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	return len(bp.frames)
}

// Stats returns a snapshot of the pool counters.
func (bp *BufferPool) Stats() Stats {
	return Stats{
		Hits:        bp.stats.hits.Load(),
		Misses:      bp.stats.misses.Load(),
		Evictions:   bp.stats.evictions.Load(),
		DiskReads:   bp.stats.diskReads.Load(),
		DiskWrites:  bp.stats.diskWrites.Load(),
		LoggedPages: bp.stats.loggedPages.Load(),
	}
}

// Abort discards every cached page without writing it, modelling a crash.
// The pool must not be used afterwards.
func (bp *BufferPool) Abort() {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	bp.frames = make(map[PageID]*frame)
	bp.clock = nil
	bp.hand = 0
}

// EvictAll drops every unpinned, clean frame, returning memory to the pool.
func (bp *BufferPool) EvictAll() {
	bp.mu.Lock()
	candidates := append([]*frame(nil), bp.clock...)
	for _, f := range candidates {
		f.pin++
	}
	bp.mu.Unlock()

	clean := make(map[*frame]bool, len(candidates))
	for _, f := range candidates {
		f.latch.RLock()
		clean[f] = !f.dirty && !f.needsLog
		f.latch.RUnlock()
	}

	bp.mu.Lock()
	keep := bp.clock[:0]
	for _, f := range bp.clock {
		if clean[f] && f.pin == 1 {
			delete(bp.frames, f.page.ID)
			continue
		}
		f.idx = len(keep)
		keep = append(keep, f)
	}
	bp.clock = keep
	bp.hand = 0
	for _, f := range candidates {
		f.pin--
	}
	bp.mu.Unlock()
}
