// Package engine ties the storage layer, the transaction manager, the catalog,
// the planner and the executor together into a database.
package engine

import (
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/codec"
	"github.com/Jason-Muxin-Han/tessera/internal/exec"
	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/txn"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Options configures a database.
type Options struct {
	// BufferPoolPages is the number of pages cached in memory.
	BufferPoolPages int
	// Sync makes commits and checkpoints durable against power loss.
	Sync bool
	// MemLimit is the memory an operator may use before spilling to disk.
	MemLimit int64
	// TempDir is where sorts spill; it defaults to the database's directory.
	TempDir string
	// Fault injects crashes into the write-ahead log (testing only).
	Fault *storage.Fault
}

// ConstraintError reports a violated constraint.
type ConstraintError struct {
	Kind   string // NOT NULL, UNIQUE, CHECK
	Detail string
}

func (e *ConstraintError) Error() string { return e.Kind + " constraint violated: " + e.Detail }

// DB is an open database.
type DB struct {
	path  string
	opts  Options
	pager *storage.Pager
	mgr   *txn.Manager

	mu       sync.RWMutex
	cat      *catalog.Catalog
	version  uint64
	runtimes map[uint32]*tableRuntime
	heaps    map[uint32]*storage.Heap
	trees    map[uint32]map[string]*storage.BTree

	ckMu   sync.Mutex
	closed bool
}

// Open opens or creates a database file and recovers it.
func Open(path string, opts Options) (*DB, error) {
	if opts.MemLimit <= 0 {
		opts.MemLimit = 64 << 20
	}
	if opts.TempDir == "" {
		opts.TempDir = filepath.Dir(path)
	}
	pager, rec, err := storage.Open(path, storage.Options{
		BufferPoolPages: opts.BufferPoolPages,
		Sync:            opts.Sync,
		Fault:           opts.Fault,
	})
	if err != nil {
		return nil, err
	}
	cat, err := catalog.Decode(rec.State.Catalog)
	if err != nil {
		pager.Close()
		return nil, err
	}
	db := &DB{
		path:     path,
		opts:     opts,
		pager:    pager,
		cat:      cat,
		runtimes: map[uint32]*tableRuntime{},
		heaps:    map[uint32]*storage.Heap{},
		trees:    map[uint32]map[string]*storage.BTree{},
	}
	db.mgr = txn.NewManager(pager, rec.NextXID, rec.MaxCSN, rec.GCCS, rec.State.Committed)
	return db, nil
}

// Path returns the database file path.
func (db *DB) Path() string { return db.path }

// Manager exposes the transaction manager (used by tests and tools).
func (db *DB) Manager() *txn.Manager { return db.mgr }

// Pager exposes the pager (used by tests and tools).
func (db *DB) Pager() *storage.Pager { return db.pager }

// Close checkpoints and closes the database.
func (db *DB) Close() error {
	db.mu.Lock()
	if db.closed {
		db.mu.Unlock()
		return nil
	}
	db.closed = true
	db.mu.Unlock()
	db.mgr.Locks().Close()
	if err := db.Checkpoint(); err != nil {
		db.pager.Close()
		return err
	}
	return db.pager.Close()
}

// Abort closes the files without flushing, modelling a crash.
func (db *DB) Abort() {
	db.mu.Lock()
	if db.closed {
		db.mu.Unlock()
		return
	}
	db.closed = true
	db.mu.Unlock()
	db.mgr.Locks().Close()
	db.pager.Abort()
}

// Checkpoint writes a consistent snapshot of the whole database to the data
// file and resets the log.
func (db *DB) Checkpoint() error {
	db.ckMu.Lock()
	defer db.ckMu.Unlock()
	// The pager captures the state itself, with appends frozen, so that the
	// commit records it truncates cannot outrun the state it writes.
	return db.pager.Checkpoint(db.checkpointState)
}

// persistState makes the catalog durable without truncating the log. DDL uses
// it at commit time.
func (db *DB) persistState() error {
	db.ckMu.Lock()
	defer db.ckMu.Unlock()
	st, nextXID, gc, err := db.checkpointState()
	if err != nil {
		return err
	}
	return db.pager.PersistState(nextXID, gc, st)
}

func (db *DB) checkpointState() (*storage.CheckpointState, uint64, uint64, error) {
	nextXID, _, gc, committed := db.mgr.CheckpointState()
	db.mu.RLock()
	data, err := db.cat.Encode()
	db.mu.RUnlock()
	if err != nil {
		return nil, 0, 0, err
	}
	return &storage.CheckpointState{Catalog: data, Committed: committed}, nextXID, gc, nil
}

// catalog returns the current catalog.
func (db *DB) catalog() *catalog.Catalog {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.cat
}

// swapCatalog installs a new catalog, invalidating cached table runtimes.
func (db *DB) swapCatalog(c *catalog.Catalog) {
	db.mu.Lock()
	db.cat = c
	db.version++
	db.mu.Unlock()
}

// ---- table runtime ----

type tableRuntime struct {
	db      *DB
	id      uint32
	heap    *storage.Heap
	trees   map[string]*storage.BTree
	cols    []catalog.Column // physical layout, including dropped columns
	visible []int            // physical ordinals of the visible columns
	checks  []plan.Expr      // bound against the visible layout
	indexes []catalog.Index
	version uint64
}

func defaultValue(col catalog.Column) types.Value {
	if col.Default == nil {
		return types.Null()
	}
	if col.Default.Now {
		return types.Timestamp(time.Now().UnixMicro())
	}
	if col.Default.Literal != nil {
		return col.Default.Literal.Clone()
	}
	return types.Null()
}

// runtime returns the runtime of a table as the committed catalog sees it.
func (db *DB) runtime(id uint32) (*tableRuntime, error) {
	db.mu.RLock()
	rt := db.runtimes[id]
	ver := db.version
	cat := db.cat
	db.mu.RUnlock()
	if rt != nil && rt.version == ver {
		return rt, nil
	}
	return db.runtimeIn(cat, id, true)
}

// runtimeIn builds a runtime against a specific catalog. A runtime built from
// an uncommitted catalog is never cached, so that a later lookup against the
// committed catalog rebuilds it.
func (db *DB) runtimeIn(cat *catalog.Catalog, id uint32, cache bool) (*tableRuntime, error) {
	db.mu.RLock()
	ver := db.version
	heap := db.heaps[id]
	trees := db.trees[id]
	db.mu.RUnlock()
	tbl, ok := cat.GetByID(id)
	if !ok {
		return nil, fmt.Errorf("table %d does not exist", id)
	}
	if heap == nil {
		heap = storage.OpenHeap(db.pager, tbl.FirstPage)
	}
	if trees == nil {
		trees = map[string]*storage.BTree{}
	}
	for _, idx := range tbl.Indexes {
		if _, ok := trees[idx.Name]; !ok {
			trees[idx.Name] = storage.OpenBTree(db.pager, idx.MetaPage)
		}
	}
	rt := &tableRuntime{
		db: db, id: id, heap: heap, trees: trees, version: ver,
		cols:    append([]catalog.Column(nil), tbl.Columns...),
		indexes: append([]catalog.Index(nil), tbl.Indexes...),
	}
	visibleCols := make([]plan.ColMeta, 0, len(tbl.Columns))
	for i, c := range tbl.Columns {
		if c.Dropped {
			continue
		}
		rt.visible = append(rt.visible, i)
		visibleCols = append(visibleCols, plan.ColMeta{Name: c.Name, Type: c.Type, Table: tbl.Name})
	}
	for _, c := range tbl.Columns {
		if c.Dropped || c.Check == "" {
			continue
		}
		e, err := plan.BindStandalone(c.Check, visibleCols)
		if err != nil {
			return nil, fmt.Errorf("table %s: invalid CHECK constraint on %s: %w", tbl.Name, c.Name, err)
		}
		rt.checks = append(rt.checks, e)
	}
	for _, text := range tbl.Checks {
		e, err := plan.BindStandalone(text, visibleCols)
		if err != nil {
			return nil, fmt.Errorf("table %s: invalid CHECK constraint: %w", tbl.Name, err)
		}
		rt.checks = append(rt.checks, e)
	}
	db.mu.Lock()
	db.heaps[id] = heap
	db.trees[id] = trees
	if cache {
		rt.version = ver
		db.runtimes[id] = rt
	}
	db.mu.Unlock()
	return rt, nil
}

// visibleRow projects a physical row onto the visible columns.
func (rt *tableRuntime) visibleRow(full []types.Value) exec.Row {
	out := make(exec.Row, len(rt.visible))
	for i, ord := range rt.visible {
		out[i] = full[ord]
	}
	return out
}

// physicalRow expands a visible row into the stored layout.
func (rt *tableRuntime) physicalRow(row exec.Row) []types.Value {
	full := make([]types.Value, len(rt.cols))
	for i, c := range rt.cols {
		full[i] = defaultValue(c)
	}
	for i, ord := range rt.visible {
		if i < len(row) {
			full[ord] = row[i]
		}
	}
	return full
}

// decode turns a stored payload into a visible row, padding columns that were
// added after the row was written.
func (rt *tableRuntime) decode(payload []byte) (exec.Row, error) {
	vals, err := rt.heap.DecodeRow(payload)
	if err != nil {
		return nil, err
	}
	for len(vals) < len(rt.cols) {
		vals = append(vals, defaultValue(rt.cols[len(vals)]))
	}
	if len(vals) > len(rt.cols) {
		vals = vals[:len(rt.cols)]
	}
	return rt.visibleRow(vals), nil
}

func (rt *tableRuntime) indexKey(idx catalog.Index, full []types.Value) []byte {
	vals := make([]types.Value, len(idx.Columns))
	for i, c := range idx.Columns {
		vals[i] = full[c]
	}
	return codec.AppendKeyTuple(nil, vals)
}

// validate checks NOT NULL and CHECK constraints.
func (rt *tableRuntime) validate(full []types.Value) error {
	for i, c := range rt.cols {
		if c.Dropped {
			continue
		}
		if c.NotNull && full[i].IsNull() {
			return &ConstraintError{Kind: "NOT NULL", Detail: c.Name}
		}
	}
	if len(rt.checks) == 0 {
		return nil
	}
	row := rt.visibleRow(full)
	ec := &plan.EvalCtx{Row: row}
	for _, e := range rt.checks {
		v, err := plan.Eval(e, ec)
		if err != nil {
			return err
		}
		if !v.IsNull() && !v.AsBool() {
			return &ConstraintError{Kind: "CHECK", Detail: plan.ExprString(e)}
		}
	}
	return nil
}

// checkUnique verifies the unique indexes for a row. skip names the version
// being updated, which is allowed to collide with itself.
func (rt *tableRuntime) checkUnique(self uint64, full []types.Value, skip *storage.RID) error {
	for _, idx := range rt.indexes {
		if !idx.Unique {
			continue
		}
		null := false
		for _, c := range idx.Columns {
			if full[c].IsNull() {
				null = true
				break
			}
		}
		if null {
			continue // NULLs never collide in a unique index
		}
		tree := rt.trees[idx.Name]
		if tree == nil {
			continue
		}
		rids, err := tree.Get(rt.indexKey(idx, full))
		if err != nil {
			return err
		}
		for _, packed := range rids {
			rid := storage.UnpackRID(packed)
			if skip != nil && *skip == rid {
				continue
			}
			_, _, live, err := rt.heap.FetchIf(rid, func(h storage.VersionHeader) bool {
				return rt.db.mgr.IsLive(h, self)
			})
			if err != nil {
				return err
			}
			if live {
				names := make([]string, len(idx.Columns))
				for i, c := range idx.Columns {
					names[i] = rt.cols[c].Name
				}
				return &ConstraintError{Kind: "UNIQUE", Detail: fmt.Sprintf("duplicate key (%s) in index %s",
					joinNames(names), idx.Name)}
			}
		}
	}
	return nil
}

// requireCurrent fails when the version a statement is about to change is no
// longer the current one. That happens when a transaction reads a row under
// its snapshot and a transaction that committed afterwards supersedes it:
// writing anyway would silently lose that update. Reporting a retryable error
// instead is what keeps snapshot isolation honest.
func (rt *tableRuntime) requireCurrent(t *txn.Txn, rid storage.RID) error {
	_, _, ok, err := rt.heap.FetchIf(rid, func(h storage.VersionHeader) bool {
		return rt.db.mgr.IsLive(h, t.ID)
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: row %s was changed by a concurrent transaction", txn.ErrSerialization, rid)
	}
	return nil
}

func joinNames(names []string) string {
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ", "
		}
		out += n
	}
	return out
}

// infoFor builds the planner's view of a table as the committed catalog sees
// it.
func (db *DB) infoFor(tbl *catalog.Table) *plan.TableInfo {
	return db.infoForIn(db.catalog(), tbl)
}

// infoForIn builds the planner's view of a table in a specific catalog, which
// may be a transaction's uncommitted copy.
func (db *DB) infoForIn(cat *catalog.Catalog, tbl *catalog.Table) *plan.TableInfo {
	info := &plan.TableInfo{ID: tbl.ID, Name: tbl.Name}
	if rt, err := db.runtimeIn(cat, tbl.ID, cat == db.catalog()); err == nil {
		info.Runtime = rt
	}
	physToVisible := map[int]int{}
	for i, c := range tbl.Columns {
		if c.Dropped {
			continue
		}
		physToVisible[i] = len(info.Cols)
		info.Cols = append(info.Cols, plan.ColMeta{Name: c.Name, Type: c.Type, Table: tbl.Name})
		info.Ordinals = append(info.Ordinals, i)
	}
	// Statistics are updated in place by writers and by ANALYZE, so they are
	// read under the same lock that guards those updates.
	db.mu.RLock()
	trees := db.trees[tbl.ID]
	info.Rows = float64(tbl.Stats.RowCount)
	info.Pages = float64(tbl.Stats.PageCount)
	info.Stats = statsFor(tbl, info.Ordinals)
	db.mu.RUnlock()
	for _, idx := range tbl.Indexes {
		ii := &plan.IndexInfo{Name: idx.Name, Unique: idx.Unique, Primary: idx.Primary,
			Cols: make([]int, 0, len(idx.Columns)), PhysCols: append([]int(nil), idx.Columns...)}
		for _, c := range idx.Columns {
			v, ok := physToVisible[c]
			if !ok {
				v = 0
			}
			ii.Cols = append(ii.Cols, v)
		}
		if trees != nil {
			ii.Handle = trees[idx.Name]
		}
		info.Indexes = append(info.Indexes, ii)
	}
	return info
}

func statsFor(tbl *catalog.Table, ordinals []int) *plan.ColumnStats {
	st := &plan.ColumnStats{Analyzed: tbl.Stats.Analyzed}
	for _, ord := range ordinals {
		var cs catalog.ColumnStats
		if ord < len(tbl.Stats.Columns) {
			cs = tbl.Stats.Columns[ord]
		}
		st.NDV = append(st.NDV, float64(cs.NDV))
		st.Nulls = append(st.Nulls, float64(cs.NullCount))
		if cs.Min != nil {
			st.Min = append(st.Min, *cs.Min)
			st.HasMin = append(st.HasMin, true)
		} else {
			st.Min = append(st.Min, types.Null())
			st.HasMin = append(st.HasMin, false)
		}
		if cs.Max != nil {
			st.Max = append(st.Max, *cs.Max)
			st.HasMax = append(st.HasMax, true)
		} else {
			st.Max = append(st.Max, types.Null())
			st.HasMax = append(st.HasMax, false)
		}
		st.Bounds = append(st.Bounds, append([]types.Value(nil), cs.Bounds...))
	}
	return st
}

// bumpRows keeps the row count estimate current.
func (db *DB) bumpRows(id uint32, delta int64) {
	db.mu.Lock()
	if t, ok := db.cat.GetByID(id); ok {
		t.Stats.RowCount += delta
		if t.Stats.RowCount < 0 {
			t.Stats.RowCount = 0
		}
	}
	db.mu.Unlock()
}

// runtimeFor resolves the runtime a plan's table info points at.
func (db *DB) runtimeFor(info *plan.TableInfo) (*tableRuntime, error) {
	if rt, ok := info.Runtime.(*tableRuntime); ok && rt != nil {
		return rt, nil
	}
	return db.runtime(info.ID)
}

// ---- exec.Storage ----

// ScanVisible implements exec.Storage.
func (db *DB) ScanVisible(info *plan.TableInfo, snap *txn.Snapshot, fn func(storage.RID, exec.Row) error) error {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return err
	}
	return rt.heap.Scan(func(rid storage.RID, hdr storage.VersionHeader, payload []byte) error {
		if !db.mgr.Visible(hdr, snap) {
			return nil
		}
		row, err := rt.decode(payload)
		if err != nil {
			return err
		}
		return fn(rid, row)
	})
}

// FetchVisible implements exec.Storage.
func (db *DB) FetchVisible(info *plan.TableInfo, rid storage.RID, snap *txn.Snapshot) (exec.Row, bool, error) {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return nil, false, err
	}
	_, payload, ok, err := rt.heap.FetchIf(rid, func(h storage.VersionHeader) bool { return db.mgr.Visible(h, snap) })
	if err != nil || !ok {
		return nil, false, err
	}
	row, err := rt.decode(payload)
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

// IndexScan implements exec.Storage.
func (db *DB) IndexScan(info *plan.TableInfo, idx *plan.IndexInfo, eq []types.Value,
	hasLower bool, lower types.Value, lowerIncl bool,
	hasUpper bool, upper types.Value, upperIncl bool,
	snap *txn.Snapshot, fn func(storage.RID, exec.Row) error) error {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return err
	}
	tree := rt.trees[idx.Name]
	if tree == nil {
		return fmt.Errorf("index %s does not exist", idx.Name)
	}
	// The tree appends the row id to a bound itself, so bounds are built from
	// the key columns alone. Encoded keys are prefix free, which is what makes
	// an equality prefix an exact upper bound as well.
	prefix := codec.AppendKeyTuple(nil, eq)
	var lo, hi []byte
	loIncl, hiIncl := true, true
	switch {
	case hasLower:
		lo = append(append([]byte(nil), prefix...), codec.AppendKey(nil, lower)...)
		loIncl = lowerIncl
	case len(eq) > 0:
		lo = prefix
	}
	switch {
	case hasUpper:
		hi = append(append([]byte(nil), prefix...), codec.AppendKey(nil, upper)...)
		hiIncl = upperIncl
	case len(eq) > 0:
		hi = prefix
	}
	return tree.Scan(storage.Bounds{Lo: lo, Hi: hi, LoIncl: loIncl, HiIncl: hiIncl}, false,
		func(key []byte, packed uint64) (bool, error) {
			rid := storage.UnpackRID(packed)
			_, payload, ok, err := rt.heap.FetchIf(rid, func(h storage.VersionHeader) bool {
				return db.mgr.Visible(h, snap)
			})
			if err != nil || !ok {
				return true, err
			}
			row, err := rt.decode(payload)
			if err != nil {
				return false, err
			}
			return true, fn(rid, row)
		})
}

// Insert implements exec.Storage.
func (db *DB) Insert(t *txn.Txn, info *plan.TableInfo, cols []int, values exec.Row) (storage.RID, exec.Row, error) {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return storage.RID{}, nil, err
	}
	full := make([]types.Value, len(rt.cols))
	for i, c := range rt.cols {
		full[i] = defaultValue(c)
	}
	for i, ord := range cols {
		if ord < 0 || ord >= len(full) {
			return storage.RID{}, nil, fmt.Errorf("column ordinal %d is out of range", ord)
		}
		if i < len(values) {
			full[ord] = values[i]
		}
	}
	if err := rt.validate(full); err != nil {
		return storage.RID{}, nil, err
	}
	if err := rt.checkUnique(t.ID, full, nil); err != nil {
		return storage.RID{}, nil, err
	}
	payload, err := rt.heap.EncodeRow(full)
	if err != nil {
		return storage.RID{}, nil, err
	}
	rid, err := rt.heap.Insert(payload, t.ID)
	if err != nil {
		return storage.RID{}, nil, err
	}
	for _, idx := range rt.indexes {
		tree := rt.trees[idx.Name]
		if tree == nil {
			continue
		}
		if err := tree.Insert(rt.indexKey(idx, full), rid.Pack()); err != nil {
			return storage.RID{}, nil, err
		}
	}
	db.bumpRows(info.ID, 1)
	return rid, rt.visibleRow(full), nil
}

// Update implements exec.Storage.
func (db *DB) Update(t *txn.Txn, info *plan.TableInfo, rid storage.RID, oldRow, newRow exec.Row) error {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return err
	}
	full := rt.physicalRow(newRow)
	if err := rt.validate(full); err != nil {
		return err
	}
	if err := rt.requireCurrent(t, rid); err != nil {
		return err
	}
	if err := rt.checkUnique(t.ID, full, &rid); err != nil {
		return err
	}
	hdr, _, err := rt.heap.Fetch(rid)
	if err != nil {
		return err
	}
	hdr.XMax = t.ID
	hdr.Flags &^= storage.FlagXMaxCommitted
	if err := rt.heap.SetHeader(rid, hdr); err != nil {
		return err
	}
	payload, err := rt.heap.EncodeRow(full)
	if err != nil {
		return err
	}
	newRid, err := rt.heap.Insert(payload, t.ID)
	if err != nil {
		return err
	}
	for _, idx := range rt.indexes {
		tree := rt.trees[idx.Name]
		if tree == nil {
			continue
		}
		if err := tree.Insert(rt.indexKey(idx, full), newRid.Pack()); err != nil {
			return err
		}
	}
	return nil
}

// Delete implements exec.Storage.
func (db *DB) Delete(t *txn.Txn, info *plan.TableInfo, rid storage.RID, oldRow exec.Row) error {
	rt, err := db.runtimeFor(info)
	if err != nil {
		return err
	}
	if err := rt.requireCurrent(t, rid); err != nil {
		return err
	}
	hdr, _, err := rt.heap.Fetch(rid)
	if err != nil {
		return err
	}
	hdr.XMax = t.ID
	hdr.Flags &^= storage.FlagXMaxCommitted
	if err := rt.heap.SetHeader(rid, hdr); err != nil {
		return err
	}
	db.bumpRows(info.ID, -1)
	return nil
}
