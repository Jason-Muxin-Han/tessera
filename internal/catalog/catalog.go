// Package catalog stores Tessera's schema: tables, columns, indexes, views
// and the statistics the optimizer uses. It is serialised as JSON into the
// checkpoint state, so every exported field is plain data.
package catalog

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/Jason-Muxin-Han/tessera/internal/codec"
	"github.com/Jason-Muxin-Han/tessera/internal/storage"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// Errors reported by the catalog.
var (
	ErrTableExists    = errors.New("catalog: table already exists")
	ErrTableNotFound  = errors.New("catalog: table does not exist")
	ErrIndexExists    = errors.New("catalog: index already exists")
	ErrIndexNotFound  = errors.New("catalog: index does not exist")
	ErrColumnNotFound = errors.New("catalog: column does not exist")
)

// Default is a column default. Either a literal or CURRENT_TIMESTAMP.
type Default struct {
	Literal *types.Value
	Now     bool
}

// Column is a table column. A dropped column keeps its slot so that the
// physical layout of existing rows never shifts; it is simply hidden.
type Column struct {
	Name       string
	Type       types.Type
	NotNull    bool
	PrimaryKey bool
	Unique     bool
	Default    *Default
	Check      string // SQL text of a CHECK constraint, empty if none
	Dropped    bool
}

// Index is a B+tree index over one or more columns.
type Index struct {
	Name     string
	TableID  uint32
	Columns  []int // column ordinals
	Unique   bool
	Primary  bool
	MetaPage storage.PageID
}

// ColumnStats holds the statistics ANALYZE collects for one column.
type ColumnStats struct {
	NullCount int64
	NDV       int64
	Min       *types.Value
	Max       *types.Value
	// Bounds are the interior boundaries of an equi-depth histogram, which
	// splits the non-null values into Bounds+1 buckets of equal population.
	Bounds []types.Value
}

// TableStats holds table level statistics.
type TableStats struct {
	RowCount  int64
	PageCount int64
	Analyzed  bool
	Columns   []ColumnStats
}

// Table is a table or a view. A view has a non-empty View field holding the
// SELECT text it expands to.
type Table struct {
	ID        uint32
	Name      string
	Columns   []Column
	Indexes   []Index
	FirstPage storage.PageID
	Stats     TableStats
	View      string
	// Checks holds table level CHECK constraints as SQL text.
	Checks []string
}

// IsView reports whether the entry is a view.
func (t *Table) IsView() bool { return t.View != "" }

// ColumnIndex returns the ordinal of a column, or -1.
func (t *Table) ColumnIndex(name string) int {
	for i := range t.Columns {
		if strings.EqualFold(t.Columns[i].Name, name) {
			return i
		}
	}
	return -1
}

// Column returns a column by name.
func (t *Table) Column(name string) (*Column, bool) {
	if i := t.ColumnIndex(name); i >= 0 {
		return &t.Columns[i], true
	}
	return nil, false
}

// Index returns an index by name.
func (t *Table) Index(name string) (*Index, bool) {
	for i := range t.Indexes {
		if strings.EqualFold(t.Indexes[i].Name, name) {
			return &t.Indexes[i], true
		}
	}
	return nil, false
}

// PrimaryKey returns the primary key index, if any.
func (t *Table) PrimaryKey() (*Index, bool) {
	for i := range t.Indexes {
		if t.Indexes[i].Primary {
			return &t.Indexes[i], true
		}
	}
	return nil, false
}

// Catalog is the in-memory schema. It is safe for concurrent use.
type Catalog struct {
	mu     sync.RWMutex
	tables map[string]*Table // keyed by lower-cased name
	nextID uint32
}

// New returns an empty catalog.
func New() *Catalog {
	return &Catalog{tables: map[string]*Table{}, nextID: 1}
}

func key(name string) string { return strings.ToLower(name) }

// NextID allocates an identifier for a new table.
func (c *Catalog) NextID() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	return id
}

// Get returns a table by name. The returned pointer must be treated as
// read-only; mutating the schema goes through the methods below.
func (c *Catalog) Get(name string) (*Table, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.tables[key(name)]
	return t, ok
}

// GetByID returns a table by identifier.
func (c *Catalog) GetByID(id uint32) (*Table, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, t := range c.tables {
		if t.ID == id {
			return t, true
		}
	}
	return nil, false
}

// Exists reports whether a table or view exists.
func (c *Catalog) Exists(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.tables[key(name)]
	return ok
}

// Tables returns every table and view, ordered by name.
func (c *Catalog) Tables() []*Table {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*Table, 0, len(c.tables))
	for _, t := range c.tables {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Add inserts a table. The caller must have filled in ID.
func (c *Catalog) Add(t *Table) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.tables[key(t.Name)]; ok {
		return fmt.Errorf("%w: %s", ErrTableExists, t.Name)
	}
	for _, other := range c.tables {
		for _, idx := range other.Indexes {
			if strings.EqualFold(idx.Name, t.Name) {
				return fmt.Errorf("%w: %s is already an index on %s", ErrIndexExists, t.Name, other.Name)
			}
		}
	}
	c.tables[key(t.Name)] = t
	if t.ID >= c.nextID {
		c.nextID = t.ID + 1
	}
	return nil
}

// Replace swaps in a new definition of an existing table.
func (c *Catalog) Replace(t *Table) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.tables[key(t.Name)]; !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, t.Name)
	}
	c.tables[key(t.Name)] = t
	return nil
}

// Remove drops a table or view and returns its definition.
func (c *Catalog) Remove(name string) (*Table, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tables[key(name)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTableNotFound, name)
	}
	delete(c.tables, key(name))
	return t, nil
}

// Clone returns a deep copy, which is how transactional DDL works: a
// transaction mutates its own copy and installs it on commit.
func (c *Catalog) Clone() *Catalog {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := &Catalog{tables: make(map[string]*Table, len(c.tables)), nextID: c.nextID}
	for k, t := range c.tables {
		out.tables[k] = cloneTable(t)
	}
	return out
}

func cloneTable(t *Table) *Table {
	n := *t
	n.Columns = append([]Column(nil), t.Columns...)
	for i := range n.Columns {
		if d := n.Columns[i].Default; d != nil {
			dd := *d
			if d.Literal != nil {
				v := d.Literal.Clone()
				dd.Literal = &v
			}
			n.Columns[i].Default = &dd
		}
	}
	n.Indexes = append([]Index(nil), t.Indexes...)
	for i := range n.Indexes {
		n.Indexes[i].Columns = append([]int(nil), t.Indexes[i].Columns...)
	}
	n.Checks = append([]string(nil), t.Checks...)
	n.Stats.Columns = append([]ColumnStats(nil), t.Stats.Columns...)
	for i := range n.Stats.Columns {
		cs := &n.Stats.Columns[i]
		if cs.Min != nil {
			v := cs.Min.Clone()
			cs.Min = &v
		}
		if cs.Max != nil {
			v := cs.Max.Clone()
			cs.Max = &v
		}
		cs.Bounds = append([]types.Value(nil), cs.Bounds...)
	}
	return &n
}

// ---- serialisation ----

type jsonDefault struct {
	Literal *string `json:"literal,omitempty"`
	Now     bool    `json:"now,omitempty"`
}

type jsonColumn struct {
	Name       string       `json:"name"`
	Type       string       `json:"type"`
	NotNull    bool         `json:"not_null,omitempty"`
	PrimaryKey bool         `json:"pk,omitempty"`
	Unique     bool         `json:"unique,omitempty"`
	Default    *jsonDefault `json:"default,omitempty"`
	Check      string       `json:"check,omitempty"`
	Dropped    bool         `json:"dropped,omitempty"`
}

type jsonIndex struct {
	Name     string `json:"name"`
	TableID  uint32 `json:"table_id"`
	Columns  []int  `json:"columns"`
	Unique   bool   `json:"unique,omitempty"`
	Primary  bool   `json:"primary,omitempty"`
	MetaPage uint32 `json:"meta_page"`
}

type jsonColumnStats struct {
	NullCount int64    `json:"nulls"`
	NDV       int64    `json:"ndv"`
	Min       *string  `json:"min,omitempty"`
	Max       *string  `json:"max,omitempty"`
	Bounds    []string `json:"bounds,omitempty"`
}

type jsonStats struct {
	RowCount  int64             `json:"rows"`
	PageCount int64             `json:"pages"`
	Analyzed  bool              `json:"analyzed,omitempty"`
	Columns   []jsonColumnStats `json:"columns,omitempty"`
}

type jsonTable struct {
	ID        uint32       `json:"id"`
	Name      string       `json:"name"`
	Columns   []jsonColumn `json:"columns"`
	Indexes   []jsonIndex  `json:"indexes,omitempty"`
	FirstPage uint32       `json:"first_page"`
	Stats     jsonStats    `json:"stats"`
	View      string       `json:"view,omitempty"`
	Checks    []string     `json:"checks,omitempty"`
}

type jsonCatalog struct {
	Version int          `json:"version"`
	NextID  uint32       `json:"next_id"`
	Tables  []*jsonTable `json:"tables"`
}

func encodeValue(v types.Value) string {
	return hex.EncodeToString(codec.AppendValue(nil, v))
}

func decodeValue(s string) (types.Value, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return types.Value{}, err
	}
	v, n, err := codec.DecodeValue(b)
	if err != nil {
		return types.Value{}, err
	}
	if n != len(b) {
		return types.Value{}, errors.New("catalog: trailing bytes in encoded value")
	}
	return v, nil
}

func encodeOpt(v *types.Value) *string {
	if v == nil {
		return nil
	}
	s := encodeValue(*v)
	return &s
}

func decodeOpt(s *string) (*types.Value, error) {
	if s == nil {
		return nil, nil
	}
	v, err := decodeValue(*s)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Encode serialises the catalog.
func (c *Catalog) Encode() ([]byte, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	jc := jsonCatalog{Version: 1, NextID: c.nextID}
	for _, t := range c.tables {
		jt := &jsonTable{
			ID:        t.ID,
			Name:      t.Name,
			FirstPage: uint32(t.FirstPage),
			View:      t.View,
			Checks:    append([]string(nil), t.Checks...),
			Stats: jsonStats{
				RowCount:  t.Stats.RowCount,
				PageCount: t.Stats.PageCount,
				Analyzed:  t.Stats.Analyzed,
			},
		}
		for _, col := range t.Columns {
			jcol := jsonColumn{
				Name:       col.Name,
				Type:       col.Type.String(),
				NotNull:    col.NotNull,
				PrimaryKey: col.PrimaryKey,
				Unique:     col.Unique,
				Check:      col.Check,
				Dropped:    col.Dropped,
			}
			if col.Default != nil {
				jcol.Default = &jsonDefault{Now: col.Default.Now}
				if col.Default.Literal != nil {
					s := encodeValue(*col.Default.Literal)
					jcol.Default.Literal = &s
				}
			}
			jt.Columns = append(jt.Columns, jcol)
		}
		for _, idx := range t.Indexes {
			jt.Indexes = append(jt.Indexes, jsonIndex{
				Name:     idx.Name,
				TableID:  idx.TableID,
				Columns:  append([]int(nil), idx.Columns...),
				Unique:   idx.Unique,
				Primary:  idx.Primary,
				MetaPage: uint32(idx.MetaPage),
			})
		}
		for _, cs := range t.Stats.Columns {
			jcs := jsonColumnStats{NullCount: cs.NullCount, NDV: cs.NDV}
			jcs.Min = encodeOpt(cs.Min)
			jcs.Max = encodeOpt(cs.Max)
			for _, b := range cs.Bounds {
				jcs.Bounds = append(jcs.Bounds, encodeValue(b))
			}
			jt.Stats.Columns = append(jt.Stats.Columns, jcs)
		}
		jc.Tables = append(jc.Tables, jt)
	}
	sort.Slice(jc.Tables, func(i, j int) bool { return jc.Tables[i].Name < jc.Tables[j].Name })
	return json.Marshal(&jc)
}

// Decode parses a catalog written by Encode.
func Decode(data []byte) (*Catalog, error) {
	if len(data) == 0 {
		return New(), nil
	}
	var jc jsonCatalog
	if err := json.Unmarshal(data, &jc); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	if jc.Version != 1 {
		return nil, fmt.Errorf("catalog: unsupported version %d", jc.Version)
	}
	c := New()
	c.nextID = jc.NextID
	for _, jt := range jc.Tables {
		t := &Table{
			ID:        jt.ID,
			Name:      jt.Name,
			FirstPage: storage.PageID(jt.FirstPage),
			View:      jt.View,
			Checks:    append([]string(nil), jt.Checks...),
			Stats: TableStats{
				RowCount:  jt.Stats.RowCount,
				PageCount: jt.Stats.PageCount,
				Analyzed:  jt.Stats.Analyzed,
			},
		}
		for _, jcol := range jt.Columns {
			typ, err := types.ParseTypeName(jcol.Type)
			if err != nil {
				return nil, fmt.Errorf("catalog: table %s: %w", jt.Name, err)
			}
			col := Column{
				Name:       jcol.Name,
				Type:       typ,
				NotNull:    jcol.NotNull,
				PrimaryKey: jcol.PrimaryKey,
				Unique:     jcol.Unique,
				Check:      jcol.Check,
				Dropped:    jcol.Dropped,
			}
			if jcol.Default != nil {
				d := &Default{Now: jcol.Default.Now}
				if jcol.Default.Literal != nil {
					v, err := decodeValue(*jcol.Default.Literal)
					if err != nil {
						return nil, err
					}
					d.Literal = &v
				}
				col.Default = d
			}
			t.Columns = append(t.Columns, col)
		}
		for _, jidx := range jt.Indexes {
			t.Indexes = append(t.Indexes, Index{
				Name:     jidx.Name,
				TableID:  jidx.TableID,
				Columns:  append([]int(nil), jidx.Columns...),
				Unique:   jidx.Unique,
				Primary:  jidx.Primary,
				MetaPage: storage.PageID(jidx.MetaPage),
			})
		}
		for _, jcs := range jt.Stats.Columns {
			cs := ColumnStats{NullCount: jcs.NullCount, NDV: jcs.NDV}
			var err error
			if cs.Min, err = decodeOpt(jcs.Min); err != nil {
				return nil, err
			}
			if cs.Max, err = decodeOpt(jcs.Max); err != nil {
				return nil, err
			}
			for _, b := range jcs.Bounds {
				v, err := decodeValue(b)
				if err != nil {
					return nil, err
				}
				cs.Bounds = append(cs.Bounds, v)
			}
			t.Stats.Columns = append(t.Stats.Columns, cs)
		}
		c.tables[key(t.Name)] = t
		if t.ID >= c.nextID {
			c.nextID = t.ID + 1
		}
	}
	return c, nil
}
