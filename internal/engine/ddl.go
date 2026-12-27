package engine

import (
	"fmt"
	"strings"

	"github.com/Jason-Muxin-Han/tessera/internal/catalog"
	"github.com/Jason-Muxin-Han/tessera/internal/sql"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/txn"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// execDDL runs a schema change inside the current transaction. Changes are
// applied to a private copy of the catalog and become visible to other
// sessions when the transaction commits.
func (c *Conn) execDDL(stmt sql.Statement) (*Result, error) {
	if c.failed {
		return nil, ErrTxnAborted
	}
	t, err := c.ensureTxn()
	if err != nil {
		return nil, err
	}
	if c.pendingCat == nil {
		c.pendingCat = c.db.catalog().Clone()
	}
	var tag string
	switch s := stmt.(type) {
	case *sql.CreateTableStmt:
		err, tag = c.createTable(s, t), "CREATE TABLE"
	case *sql.CreateIndexStmt:
		err, tag = c.createIndex(s, t), "CREATE INDEX"
	case *sql.CreateViewStmt:
		err, tag = c.createView(s), "CREATE VIEW"
	case *sql.DropStmt:
		tag, err = c.drop(s, t)
	case *sql.AlterTableStmt:
		err, tag = c.alterTable(s, t), "ALTER TABLE"
	default:
		err = fmt.Errorf("unsupported DDL statement %T", stmt)
	}
	if err != nil {
		c.fail()
		return nil, err
	}
	if !c.inTxn {
		if err := c.commitTxn(); err != nil {
			return nil, err
		}
	}
	return &Result{Tag: tag}, nil
}

func defaultFromExpr(e sql.Expr) (*catalog.Default, error) {
	switch x := e.(type) {
	case *sql.Literal:
		v := x.Value.Clone()
		if v.IsNull() {
			return &catalog.Default{Literal: &v}, nil
		}
		return &catalog.Default{Literal: &v}, nil
	case *sql.FuncCall:
		switch strings.ToLower(x.Name) {
		case "current_timestamp", "now":
			if len(x.Args) == 0 {
				return &catalog.Default{Now: true}, nil
			}
		}
	case *sql.UnaryExpr:
		if x.Op == "-" {
			if lit, ok := x.Expr.(*sql.Literal); ok && lit.Value.T.IsNumeric() {
				v := lit.Value.Clone()
				if v.T == types.TypeInt {
					v.I = -v.I
				} else {
					v.F = -v.F
				}
				return &catalog.Default{Literal: &v}, nil
			}
		}
	}
	return nil, fmt.Errorf("column defaults must be literals or CURRENT_TIMESTAMP")
}

func (c *Conn) indexNameTaken(name string) bool {
	for _, t := range c.pendingCat.Tables() {
		if _, ok := t.Index(name); ok {
			return true
		}
	}
	return false
}

func (c *Conn) uniqueIndexName(table string, cols []string, primary bool) string {
	base := table + "_" + strings.Join(cols, "_")
	if primary {
		base = table + "_pkey"
	} else {
		base += "_key"
	}
	name := base
	for i := 2; c.indexNameTaken(name); i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	return name
}

func (c *Conn) createTable(s *sql.CreateTableStmt, t *txn.Txn) error {
	if _, exists := c.pendingCat.Get(s.Table); exists {
		if s.IfNotExists {
			return nil
		}
		return fmt.Errorf("relation %s already exists", s.Table)
	}
	tbl := &catalog.Table{ID: c.pendingCat.NextID(), Name: s.Table}
	seen := map[string]bool{}
	for _, cd := range s.Columns {
		lower := strings.ToLower(cd.Name)
		if seen[lower] {
			return fmt.Errorf("column %s is defined twice", cd.Name)
		}
		seen[lower] = true
		typ, err := types.ParseTypeName(cd.Type)
		if err != nil {
			return err
		}
		if cd.References != nil {
			return fmt.Errorf("FOREIGN KEY constraints are not supported")
		}
		col := catalog.Column{
			Name:       cd.Name,
			Type:       typ,
			NotNull:    cd.NotNull,
			PrimaryKey: cd.PrimaryKey,
			Unique:     cd.Unique,
			Check:      cd.CheckText,
		}
		if cd.Default != nil {
			d, err := defaultFromExpr(cd.Default)
			if err != nil {
				return err
			}
			col.Default = d
		}
		tbl.Columns = append(tbl.Columns, col)
	}

	// Index definitions come from column and table constraints.
	type indexSpec struct {
		cols    []int
		primary bool
	}
	var specs []indexSpec
	for i, col := range tbl.Columns {
		if col.PrimaryKey {
			specs = append(specs, indexSpec{cols: []int{i}, primary: true})
		} else if col.Unique {
			specs = append(specs, indexSpec{cols: []int{i}})
		}
	}
	var pkCols []int
	for _, tc := range s.Constraints {
		switch tc.Kind {
		case "PRIMARY KEY", "UNIQUE":
			var cols []int
			var names []string
			for _, name := range tc.Columns {
				i := tbl.ColumnIndex(name)
				if i < 0 {
					return fmt.Errorf("column %s does not exist in table %s", name, s.Table)
				}
				cols = append(cols, i)
				names = append(names, tbl.Columns[i].Name)
			}
			if len(cols) == 0 {
				return fmt.Errorf("%s constraint needs at least one column", tc.Kind)
			}
			if tc.Kind == "PRIMARY KEY" {
				if pkCols != nil {
					return fmt.Errorf("table %s has more than one primary key", s.Table)
				}
				pkCols = cols
				for _, i := range cols {
					tbl.Columns[i].PrimaryKey = true
					tbl.Columns[i].NotNull = true
				}
				specs = append(specs, indexSpec{cols: cols, primary: true})
			} else {
				specs = append(specs, indexSpec{cols: cols})
			}
		case "CHECK":
			tbl.Checks = append(tbl.Checks, tc.CheckText)
		case "FOREIGN KEY":
			return fmt.Errorf("FOREIGN KEY constraints are not supported")
		}
	}

	heap, err := storage.CreateHeap(c.db.pager)
	if err != nil {
		return err
	}
	tbl.FirstPage = heap.FirstPage()
	c.pendingAlloc = append(c.pendingAlloc, func() { heap.Drop() })
	c.db.mu.Lock()
	c.db.heaps[tbl.ID] = heap
	c.db.mu.Unlock()

	for _, spec := range specs {
		names := make([]string, len(spec.cols))
		for i, col := range spec.cols {
			names[i] = tbl.Columns[col].Name
		}
		tree, err := storage.CreateBTree(c.db.pager)
		if err != nil {
			return err
		}
		c.pendingAlloc = append(c.pendingAlloc, func() { tree.Drop() })
		c.db.mu.Lock()
		if c.db.trees[tbl.ID] == nil {
			c.db.trees[tbl.ID] = map[string]*storage.BTree{}
		}
		c.db.trees[tbl.ID][c.uniqueIndexNameFor(tbl, names, spec.primary)] = tree
		c.db.mu.Unlock()
		tbl.Indexes = append(tbl.Indexes, catalog.Index{
			Name:     c.uniqueIndexNameFor(tbl, names, spec.primary),
			TableID:  tbl.ID,
			Columns:  append([]int(nil), spec.cols...),
			Unique:   true,
			Primary:  spec.primary,
			MetaPage: tree.MetaPage(),
		})
	}
	return c.pendingCat.Add(tbl)
}

// uniqueIndexNameFor builds an index name that is unique across the catalog.
func (c *Conn) uniqueIndexNameFor(tbl *catalog.Table, cols []string, primary bool) string {
	base := tbl.Name + "_" + strings.Join(cols, "_")
	if primary {
		base = tbl.Name + "_pkey"
	} else {
		base += "_key"
	}
	name := base
	for i := 2; ; i++ {
		taken := false
		for _, t := range c.pendingCat.Tables() {
			if _, ok := t.Index(name); ok {
				taken = true
				break
			}
		}
		if _, ok := tbl.Index(name); ok {
			taken = true
		}
		if !taken {
			return name
		}
		name = fmt.Sprintf("%s%d", base, i)
	}
}

func (c *Conn) createIndex(s *sql.CreateIndexStmt, t *txn.Txn) error {
	tbl, ok := c.pendingCat.Get(s.Table)
	if !ok {
		return fmt.Errorf("relation %s does not exist", s.Table)
	}
	if tbl.IsView() {
		return fmt.Errorf("cannot create an index on view %s", s.Table)
	}
	if _, dup := tbl.Index(s.Name); dup {
		if s.IfNotExists {
			return nil
		}
		return fmt.Errorf("index %s already exists", s.Name)
	}
	cols := make([]int, len(s.Columns))
	if len(cols) == 0 {
		return fmt.Errorf("an index needs at least one column")
	}
	for i, name := range s.Columns {
		idx := tbl.ColumnIndex(name)
		if idx < 0 || tbl.Columns[idx].Dropped {
			return fmt.Errorf("column %s does not exist in table %s", name, tbl.Name)
		}
		cols[i] = idx
	}
	if err := c.db.mgr.LockTable(t, tbl.ID, txn.LockX); err != nil {
		return err
	}
	tree, err := storage.CreateBTree(c.db.pager)
	if err != nil {
		return err
	}
	c.pendingAlloc = append(c.pendingAlloc, func() { tree.Drop() })
	c.db.mu.Lock()
	if c.db.trees[tbl.ID] == nil {
		c.db.trees[tbl.ID] = map[string]*storage.BTree{}
	}
	c.db.trees[tbl.ID][s.Name] = tree
	c.db.mu.Unlock()

	rt, err := c.db.runtimeIn(c.pendingCat, tbl.ID, false)
	if err != nil {
		return err
	}
	snap := c.db.mgr.StatementSnapshot(t)
	idx := catalog.Index{Name: s.Name, TableID: tbl.ID, Columns: cols, Unique: s.Unique}
	seen := map[string]bool{}
	err = rt.heap.Scan(func(rid storage.RID, hdr storage.VersionHeader, payload []byte) error {
		if !c.db.mgr.Visible(hdr, snap) {
			return nil
		}
		full, err := rt.decodePhysical(payload)
		if err != nil {
			return err
		}
		key := rt.indexKey(idx, full)
		if s.Unique {
			null := false
			for _, col := range cols {
				if full[col].IsNull() {
					null = true
					break
				}
			}
			if !null {
				if seen[string(key)] {
					return fmt.Errorf("could not create unique index %s: duplicate key", s.Name)
				}
				seen[string(key)] = true
			}
		}
		return tree.Insert(key, rid.Pack())
	})
	if err != nil {
		return err
	}
	idx.MetaPage = tree.MetaPage()
	tbl.Indexes = append(tbl.Indexes, idx)
	return nil
}

func (c *Conn) createView(s *sql.CreateViewStmt) error {
	if _, exists := c.pendingCat.Get(s.Name); exists {
		if !s.Replace {
			return fmt.Errorf("relation %s already exists", s.Name)
		}
		c.pendingCat.Remove(s.Name)
	}
	view := &catalog.Table{ID: c.pendingCat.NextID(), Name: s.Name, View: s.QueryText}
	if len(s.Columns) > 0 {
		view.Columns = make([]catalog.Column, len(s.Columns))
		for i, name := range s.Columns {
			view.Columns[i] = catalog.Column{Name: name, Type: types.TypeNull}
		}
	}
	return c.pendingCat.Add(view)
}

func (c *Conn) drop(s *sql.DropStmt, t *txn.Txn) (string, error) {
	tag := "DROP " + s.Kind
	switch s.Kind {
	case "TABLE", "VIEW":
		tbl, ok := c.pendingCat.Get(s.Name)
		if !ok {
			if s.IfExists {
				return tag, nil
			}
			return "", fmt.Errorf("relation %s does not exist", s.Name)
		}
		if tbl.IsView() != (s.Kind == "VIEW") {
			return "", fmt.Errorf("%s is not a %s", s.Name, strings.ToLower(s.Kind))
		}
		if !tbl.IsView() {
			if err := c.db.mgr.LockTable(t, tbl.ID, txn.LockX); err != nil {
				return "", err
			}
			rt, err := c.db.runtimeIn(c.pendingCat, tbl.ID, false)
			if err != nil {
				return "", err
			}
			heap, trees, id := rt.heap, rt.trees, tbl.ID
			c.pendingFree = append(c.pendingFree, func() {
				heap.Drop()
				for _, tree := range trees {
					tree.Drop()
				}
				c.db.mu.Lock()
				delete(c.db.heaps, id)
				delete(c.db.trees, id)
				delete(c.db.runtimes, id)
				c.db.mu.Unlock()
			})
		}
		c.pendingCat.Remove(s.Name)
		return tag, nil
	case "INDEX":
		for _, tbl := range c.pendingCat.Tables() {
			idx, ok := tbl.Index(s.Name)
			if !ok {
				continue
			}
			if err := c.db.mgr.LockTable(t, tbl.ID, txn.LockX); err != nil {
				return "", err
			}
			rt, err := c.db.runtimeIn(c.pendingCat, tbl.ID, false)
			if err != nil {
				return "", err
			}
			tree := rt.trees[s.Name]
			keep := tbl.Indexes[:0]
			for _, other := range tbl.Indexes {
				if other.Name != idx.Name {
					keep = append(keep, other)
				}
			}
			tbl.Indexes = keep
			c.pendingFree = append(c.pendingFree, func() {
				if tree != nil {
					tree.Drop()
				}
			})
			return tag, nil
		}
		if s.IfExists {
			return tag, nil
		}
		return "", fmt.Errorf("index %s does not exist", s.Name)
	}
	return "", fmt.Errorf("cannot drop %s", s.Kind)
}

func (c *Conn) alterTable(s *sql.AlterTableStmt, t *txn.Txn) error {
	tbl, ok := c.pendingCat.Get(s.Table)
	if !ok {
		return fmt.Errorf("relation %s does not exist", s.Table)
	}
	if tbl.IsView() {
		return fmt.Errorf("cannot alter view %s", s.Table)
	}
	if err := c.db.mgr.LockTable(t, tbl.ID, txn.LockX); err != nil {
		return err
	}
	switch s.Action {
	case "ADD COLUMN":
		for _, col := range tbl.Columns {
			if strings.EqualFold(col.Name, s.Column.Name) && !col.Dropped {
				return fmt.Errorf("column %s already exists in table %s", s.Column.Name, tbl.Name)
			}
		}
		typ, err := types.ParseTypeName(s.Column.Type)
		if err != nil {
			return err
		}
		if s.Column.References != nil {
			return fmt.Errorf("FOREIGN KEY constraints are not supported")
		}
		col := catalog.Column{
			Name:       s.Column.Name,
			Type:       typ,
			NotNull:    s.Column.NotNull,
			PrimaryKey: s.Column.PrimaryKey,
			Unique:     s.Column.Unique,
			Check:      s.Column.CheckText,
		}
		if s.Column.Default != nil {
			d, err := defaultFromExpr(s.Column.Default)
			if err != nil {
				return err
			}
			col.Default = d
		}
		ordinal := len(tbl.Columns)
		tbl.Columns = append(tbl.Columns, col)
		if col.PrimaryKey || col.Unique {
			return c.createIndex(&sql.CreateIndexStmt{
				Name:    c.uniqueIndexNameFor(tbl, []string{col.Name}, col.PrimaryKey),
				Table:   tbl.Name,
				Columns: []string{col.Name},
				Unique:  true,
			}, t)
		}
		_ = ordinal
		return nil
	case "DROP COLUMN":
		i := tbl.ColumnIndex(s.OldName)
		if i < 0 || tbl.Columns[i].Dropped {
			if s.IfExists {
				return nil
			}
			return fmt.Errorf("column %s does not exist in table %s", s.OldName, tbl.Name)
		}
		for _, idx := range tbl.Indexes {
			for _, col := range idx.Columns {
				if col == i {
					return fmt.Errorf("cannot drop column %s: index %s depends on it", s.OldName, idx.Name)
				}
			}
		}
		tbl.Columns[i].Dropped = true
		return nil
	case "RENAME TO":
		if _, exists := c.pendingCat.Get(s.NewName); exists {
			return fmt.Errorf("relation %s already exists", s.NewName)
		}
		c.pendingCat.Remove(tbl.Name)
		tbl.Name = s.NewName
		return c.pendingCat.Add(tbl)
	case "RENAME COLUMN":
		i := tbl.ColumnIndex(s.OldName)
		if i < 0 || tbl.Columns[i].Dropped {
			return fmt.Errorf("column %s does not exist in table %s", s.OldName, tbl.Name)
		}
		for j, col := range tbl.Columns {
			if j != i && !col.Dropped && strings.EqualFold(col.Name, s.NewName) {
				return fmt.Errorf("column %s already exists in table %s", s.NewName, tbl.Name)
			}
		}
		tbl.Columns[i].Name = s.NewName
		return nil
	}
	return fmt.Errorf("unsupported ALTER TABLE action %s", s.Action)
}
