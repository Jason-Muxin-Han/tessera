package engine

import (
	"fmt"
	"math/rand"
	"sort"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/sql"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/txn"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// decodePhysical turns a stored payload into the full physical row.
func (rt *tableRuntime) decodePhysical(payload []byte) ([]types.Value, error) {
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
	return vals, nil
}

// ---- VACUUM ----

func (c *Conn) vacuumStmt(s *sql.VacuumStmt) (*Result, error) {
	if c.failed {
		return nil, ErrTxnAborted
	}
	t, err := c.ensureTxn()
	if err != nil {
		return nil, err
	}
	cat := c.currentCatalog()
	var tables []*catalog.Table
	if s.Table != "" {
		tbl, ok := cat.Get(s.Table)
		if !ok {
			c.fail()
			return nil, fmt.Errorf("relation %s does not exist", s.Table)
		}
		if tbl.IsView() {
			c.fail()
			return nil, fmt.Errorf("cannot vacuum view %s", s.Table)
		}
		tables = []*catalog.Table{tbl}
	} else {
		for _, tbl := range cat.Tables() {
			if !tbl.IsView() {
				tables = append(tables, tbl)
			}
		}
	}
	safe := c.db.mgr.SafeCSN()
	removed := 0
	for _, tbl := range tables {
		n, err := c.db.vacuumTable(t, tbl, safe)
		if err != nil {
			c.fail()
			return nil, err
		}
		removed += n
	}
	if s.Table == "" {
		// Only a full pass may forget commit records: every version that
		// refers to them has now been resolved.
		c.db.mgr.PruneBelow(safe)
	}
	if !c.inTxn {
		if err := c.commitTxn(); err != nil {
			return nil, err
		}
	}
	return &Result{RowsAffected: int64(removed), Tag: "VACUUM"}, nil
}

type deadVersion struct {
	rid  storage.RID
	full []types.Value
}

// vacuumTable reclaims the row versions that no snapshot can see any more and
// removes their index entries.
func (db *DB) vacuumTable(t *txn.Txn, tbl *catalog.Table, safe uint64) (int, error) {
	if err := db.mgr.LockTable(t, tbl.ID, txn.LockX); err != nil {
		return 0, err
	}
	rt, err := db.runtime(tbl.ID)
	if err != nil {
		return 0, err
	}
	ids, err := rt.heap.PageIDs()
	if err != nil {
		return 0, err
	}
	var dead []deadVersion
	for _, pid := range ids {
		var pageDead []deadVersion
		err := rt.heap.EditPage(pid, func(pg *storage.Page) error {
			for s := 0; s < pg.SlotCount(); s++ {
				cell := pg.Cell(s)
				if cell == nil {
					continue
				}
				hdr, payload, err := storage.ParseVersion(cell)
				if err != nil {
					return err
				}
				newHdr, res := db.mgr.Resolve(hdr, safe)
				switch res {
				case txn.GCRemove:
					full, err := rt.decodePhysical(payload)
					if err != nil {
						return err
					}
					pageDead = append(pageDead, deadVersion{
						rid:  storage.RID{Page: pid, Slot: uint16(s), Gen: pg.CellGen(s)},
						full: full,
					})
				case txn.GCUpdate:
					storage.PutVersionHeader(cell, newHdr)
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		dead = append(dead, pageDead...)
	}

	// Index entries first, then the versions: a crash in between leaves a
	// dead version behind (harmless, cleaned by the next pass) rather than an
	// index entry pointing at a freed slot.
	for _, d := range dead {
		for _, idx := range rt.indexes {
			tree := rt.trees[idx.Name]
			if tree == nil {
				continue
			}
			if _, err := tree.Delete(rt.indexKey(idx, d.full), d.rid.Pack()); err != nil {
				return 0, err
			}
		}
		if err := rt.heap.DeleteVersion(d.rid); err != nil {
			return 0, err
		}
	}

	// Pages that lost every version are returned to the free list.
	after, err := rt.heap.PageIDs()
	if err != nil {
		return 0, err
	}
	first := rt.heap.FirstPage()
	for _, pid := range after {
		if pid == first {
			continue
		}
		empty := false
		if err := rt.heap.EditPage(pid, func(pg *storage.Page) error {
			empty = pg.LiveCells() == 0
			return nil
		}); err != nil {
			return 0, err
		}
		if empty {
			if err := rt.heap.UnlinkPage(pid); err != nil {
				return 0, err
			}
		}
	}
	return len(dead), nil
}

// ---- ANALYZE ----

const (
	analyzeDistinctCap = 100000
	analyzeSampleSize  = 10000
	histogramBuckets   = 32
)

func (c *Conn) analyzeStmt(s *sql.AnalyzeStmt) (*Result, error) {
	if c.failed {
		return nil, ErrTxnAborted
	}
	t, err := c.ensureTxn()
	if err != nil {
		return nil, err
	}
	snap := c.db.mgr.StatementSnapshot(t)
	cat := c.currentCatalog()
	var tables []*catalog.Table
	if s.Table != "" {
		tbl, ok := cat.Get(s.Table)
		if !ok {
			c.fail()
			return nil, fmt.Errorf("relation %s does not exist", s.Table)
		}
		tables = []*catalog.Table{tbl}
	} else {
		tables = cat.Tables()
	}
	analyzed := 0
	for _, tbl := range tables {
		if tbl.IsView() {
			continue
		}
		stats, err := c.db.analyzeTable(tbl, snap)
		if err != nil {
			c.fail()
			return nil, err
		}
		c.db.mu.Lock()
		tbl.Stats = stats
		c.db.mu.Unlock()
		analyzed++
	}
	if !c.inTxn {
		if err := c.commitTxn(); err != nil {
			return nil, err
		}
	}
	return &Result{RowsAffected: int64(analyzed), Tag: "ANALYZE"}, nil
}

func (db *DB) analyzeTable(tbl *catalog.Table, snap *txn.Snapshot) (catalog.TableStats, error) {
	rt, err := db.runtime(tbl.ID)
	if err != nil {
		return catalog.TableStats{}, err
	}
	n := len(tbl.Columns)
	nulls := make([]int64, n)
	distinct := make([]map[string]bool, n)
	samples := make([][]types.Value, n)
	mins := make([]types.Value, n)
	maxs := make([]types.Value, n)
	hasMin := make([]bool, n)
	for i := 0; i < n; i++ {
		distinct[i] = map[string]bool{}
	}
	var rows int64
	err = rt.heap.Scan(func(rid storage.RID, hdr storage.VersionHeader, payload []byte) error {
		if !db.mgr.Visible(hdr, snap) {
			return nil
		}
		full, err := rt.decodePhysical(payload)
		if err != nil {
			return err
		}
		rows++
		for i, v := range full {
			if v.IsNull() {
				nulls[i]++
				continue
			}
			if len(distinct[i]) < analyzeDistinctCap {
				distinct[i][valueKey(v)] = true
			}
			if !hasMin[i] {
				mins[i], maxs[i], hasMin[i] = v, v, true
			} else {
				if types.Compare(v, mins[i]) < 0 {
					mins[i] = v
				}
				if types.Compare(v, maxs[i]) > 0 {
					maxs[i] = v
				}
			}
			if len(samples[i]) < analyzeSampleSize {
				samples[i] = append(samples[i], v)
			} else {
				j := rand.Int63n(rows)
				if j < analyzeSampleSize {
					samples[i][j] = v
				}
			}
		}
		return nil
	})
	if err != nil {
		return catalog.TableStats{}, err
	}
	pages, err := rt.heap.PageCount()
	if err != nil {
		return catalog.TableStats{}, err
	}
	stats := catalog.TableStats{RowCount: rows, PageCount: int64(pages), Analyzed: true}
	for i := 0; i < n; i++ {
		cs := catalog.ColumnStats{NullCount: nulls[i], NDV: int64(len(distinct[i]))}
		if hasMin[i] {
			lo, hi := mins[i].Clone(), maxs[i].Clone()
			cs.Min, cs.Max = &lo, &hi
		}
		sort.Slice(samples[i], func(a, b int) bool { return types.Compare(samples[i][a], samples[i][b]) < 0 })
		buckets := histogramBuckets
		if len(samples[i]) < buckets {
			buckets = len(samples[i])
		}
		for k := 1; k < buckets; k++ {
			cs.Bounds = append(cs.Bounds, samples[i][k*len(samples[i])/buckets].Clone())
		}
		stats.Columns = append(stats.Columns, cs)
	}
	return stats, nil
}

func valueKey(v types.Value) string {
	switch v.T {
	case types.TypeNull:
		return ""
	case types.TypeString:
		return "s" + v.S
	case types.TypeBytes:
		return "b" + string(v.B)
	case types.TypeFloat:
		return fmt.Sprintf("f%v", v.F)
	default:
		return fmt.Sprintf("i%d", v.I)
	}
}

// ---- consistency check ----

// CheckReport summarises what the consistency checker found.
type CheckReport struct {
	Pages        int
	Tables       int
	Versions     int
	LiveVersions int
	IndexEntries int
	Errors       []string
	Warnings     []string
}

// Check verifies the physical and logical consistency of the database: page
// checksums, heap chains, index structure and agreement between every index
// and the heap.
func (db *DB) Check() (*CheckReport, error) {
	rep := &CheckReport{}
	pages := db.pager.NumPages()
	rep.Pages = int(pages)
	for id := storage.PageID(0); uint32(id) < pages; id++ {
		if id == storage.MetaPageA || id == storage.MetaPageB {
			continue
		}
		pg := &storage.Page{}
		exists, err := db.pager.Disk.ReadPage(id, pg.Bytes())
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("page %d: %v", id, err))
			continue
		}
		if !exists || pg.IsZero() {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("page %d is allocated but empty", id))
			continue
		}
		if !pg.VerifyChecksum() {
			rep.Errors = append(rep.Errors, fmt.Sprintf("page %d fails its checksum", id))
		}
		if pg.PageID() != id {
			rep.Errors = append(rep.Errors, fmt.Sprintf("page %d stores id %d", id, pg.PageID()))
		}
	}

	cat := db.catalog()
	for _, tbl := range cat.Tables() {
		if tbl.IsView() {
			continue
		}
		rep.Tables++
		rt, err := db.runtime(tbl.ID)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: %v", tbl.Name, err))
			continue
		}
		live := map[uint64]bool{}
		err = rt.heap.Scan(func(rid storage.RID, hdr storage.VersionHeader, payload []byte) error {
			rep.Versions++
			if !db.mgr.IsLive(hdr, 0) {
				return nil
			}
			rep.LiveVersions++
			live[rid.Pack()] = true
			full, err := rt.decodePhysical(payload)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: version %s cannot be decoded: %v", tbl.Name, rid, err))
				return nil
			}
			for _, idx := range rt.indexes {
				tree := rt.trees[idx.Name]
				if tree == nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: index %s has no tree", tbl.Name, idx.Name))
					continue
				}
				rids, err := tree.Get(rt.indexKey(idx, full))
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: index %s: %v", tbl.Name, idx.Name, err))
					continue
				}
				found := false
				for _, packed := range rids {
					if packed == rid.Pack() {
						found = true
						break
					}
				}
				if !found {
					rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: live version %s is missing from index %s",
						tbl.Name, rid, idx.Name))
				}
			}
			return nil
		})
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("table %s: heap scan failed: %v", tbl.Name, err))
			continue
		}
		for _, idx := range rt.indexes {
			tree := rt.trees[idx.Name]
			if tree == nil {
				continue
			}
			for _, problem := range tree.Check() {
				rep.Errors = append(rep.Errors, fmt.Sprintf("index %s: %s", idx.Name, problem))
			}
			err := tree.Scan(storage.Bounds{}, false, func(key []byte, packed uint64) (bool, error) {
				rep.IndexEntries++
				rid := storage.UnpackRID(packed)
				_, _, ok, err := rt.heap.FetchIf(rid, func(storage.VersionHeader) bool { return true })
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("index %s: entry %s: %v", idx.Name, rid, err))
					return true, nil
				}
				if !ok {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("index %s: entry %s points at a version that no longer exists", idx.Name, rid))
					return true, nil
				}
				if !live[packed] {
					// An entry for a version that is not live is normal: it is
					// what an older snapshot may still need.
					return true, nil
				}
				return true, nil
			})
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("index %s: scan failed: %v", idx.Name, err))
			}
		}
	}
	return rep, nil
}
