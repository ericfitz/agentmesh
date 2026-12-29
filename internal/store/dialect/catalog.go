package dialect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Kind is a schema statement's header kind.
type Kind string

// The twelve header kinds.
const (
	KindTable          Kind = "table"
	KindColumn         Kind = "column"
	KindNotNull        Kind = "not-null"
	KindNull           Kind = "null"
	KindIndex          Kind = "index"
	KindConstraint     Kind = "constraint"
	KindSeed           Kind = "seed"
	KindGrant          Kind = "grant"
	KindDropTable      Kind = "drop-table"
	KindDropColumn     Kind = "drop-column"
	KindDropConstraint Kind = "drop-constraint"
	KindDropIndex      Kind = "drop-index"
)

// Kinds lists the twelve header kinds.
var Kinds = []Kind{KindTable, KindColumn, KindNotNull, KindNull, KindIndex, KindConstraint,
	KindSeed, KindGrant, KindDropTable, KindDropColumn, KindDropConstraint, KindDropIndex}

// Valid reports whether k is one of the twelve header kinds.
func (k Kind) Valid() bool { return slices.Contains(Kinds, k) }

// The constraint kinds of a constraint header and of a snapshot.
const (
	PrimaryKey = "primary-key"
	UniqueKey  = "unique"
	Check      = "check"
	ForeignKey = "foreign-key"
)

// Object is the expected object a schema statement's header names. Which
// fields are set depends on the kind; Type is a logical type (id, integer,
// boolean, string(n), time, text).
type Object struct {
	Table, Column, Index, Constraint, ConstraintKind, RefTable, Type string
	Columns, RefColumns                                              []string
	Unique, Text                                                     bool
}

// Catalog reads one owner's schema from the engine's catalog. Every call
// must run on a connection of the owner (on Oracle a session of another
// user is ErrNotOwnerSession).
type Catalog interface {
	// Has reports whether the object o of a statement of kind k is in the
	// schema as described or, for a drop kind, whether it is gone. seed and
	// grant name no object: ErrNoObject. An unknown kind is an error.
	Has(ctx context.Context, q Queryer, k Kind, o Object) (bool, error)
	// Snapshot is the schema in a form that is equal on both engines.
	Snapshot(ctx context.Context, q Queryer) (Snapshot, error)
}

// ErrNotOwnerSession is a catalog read on a session that is not the owner's
// (Oracle's USER_* views answer for the session user, not CURRENT_SCHEMA).
var ErrNotOwnerSession = errors.New("dialect: the catalog session is not the owner's")

// ErrNoObject is Has for a kind that names no object (seed, grant).
var ErrNoObject = errors.New("dialect: the statement kind names no catalog object")

// Snapshot is a schema's tables, sorted by name. Check constraints are left
// out, and nullability is only a column property.
type Snapshot struct {
	Tables []TableInfo
}

// TableInfo is a table with its columns in column order, its indexes and its
// named primary-key, unique and foreign-key constraints, both sorted by name.
type TableInfo struct {
	Name        string
	Columns     []ColumnInfo
	Indexes     []IndexInfo
	Constraints []ConstraintInfo
}

// ColumnInfo is a column with its logical type; "words" is a column of
// prepared words (a tsvector on Postgres, on Oracle a CLOB that a text index
// covers). A type outside the mapping is
// "other:" and the engine's own description, which matches no header.
type ColumnInfo struct {
	Name     string
	Type     string
	Nullable bool
}

// IndexInfo is an index with its key columns in order. Text is a usable text
// index: GIN on a tsvector column (Postgres), a valid CTXSYS.CONTEXT index
// (Oracle).
type IndexInfo struct {
	Name    string
	Columns []string
	Unique  bool
	Text    bool
}

// ConstraintInfo is a named constraint; RefTable and RefColumns are set for a
// foreign key.
type ConstraintInfo struct {
	Name       string
	Kind       string
	Columns    []string
	RefTable   string
	RefColumns []string
}

// Table returns the table named name.
func (s Snapshot) Table(name string) (TableInfo, bool) {
	for _, t := range s.Tables {
		if t.Name == name {
			return t, true
		}
	}
	return TableInfo{}, false
}

func (t TableInfo) column(name string) (ColumnInfo, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return ColumnInfo{}, false
}

// Checks are the check constraints of each table (by table name), which a
// Snapshot leaves out and Has needs for a check constraint.
type Checks map[string][]ConstraintInfo

// HasIn is Catalog.Has answered from a snapshot and the schema's checks; the
// engines' catalogs call it with what they read.
func HasIn(s Snapshot, checks Checks, k Kind, o Object) (bool, error) {
	t, tok := s.Table(o.Table)
	switch k {
	case KindTable:
		if !tok {
			return false, nil
		}
		names := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			names[i] = c.Name
		}
		return slices.Equal(names, o.Columns), nil
	case KindColumn:
		c, ok := t.column(o.Column)
		return tok && ok && c.Type == o.Type, nil
	case KindNotNull, KindNull:
		c, ok := t.column(o.Column)
		return tok && ok && c.Nullable == (k == KindNull), nil
	case KindIndex:
		for _, ix := range t.Indexes {
			if ix.Name == o.Index {
				return ix.Unique == o.Unique && ix.Text == o.Text && slices.Equal(ix.Columns, o.Columns), nil
			}
		}
		return false, nil
	case KindConstraint:
		c, ok := findConstraint(t, checks, o.Table, o.Constraint)
		if !ok || c.Kind != o.ConstraintKind {
			return false, nil
		}
		want := o.Columns
		if c.Kind == Check {
			want = slices.Sorted(slices.Values(o.Columns))
		}
		if !slices.Equal(c.Columns, want) {
			return false, nil
		}
		if c.Kind == ForeignKey {
			return c.RefTable == o.RefTable && slices.Equal(c.RefColumns, o.RefColumns), nil
		}
		return true, nil
	case KindDropTable:
		return !tok, nil
	case KindDropColumn:
		_, ok := t.column(o.Column)
		return !ok, nil
	case KindDropConstraint:
		_, ok := findConstraint(t, checks, o.Table, o.Constraint)
		return !ok, nil
	case KindDropIndex:
		return !slices.ContainsFunc(t.Indexes, func(ix IndexInfo) bool { return ix.Name == o.Index }), nil
	case KindSeed, KindGrant:
		return false, ErrNoObject
	}
	return false, fmt.Errorf("dialect: unknown statement kind %q", k)
}

func findConstraint(t TableInfo, checks Checks, table, name string) (ConstraintInfo, bool) {
	for _, c := range t.Constraints {
		if c.Name == name {
			return c, true
		}
	}
	for _, c := range checks[table] {
		if c.Name == name {
			return c, true
		}
	}
	return ConstraintInfo{}, false
}

// SortSnapshot orders the tables, and each table's indexes and constraints,
// by name; columns keep their column order.
func SortSnapshot(s *Snapshot) {
	slices.SortFunc(s.Tables, func(a, b TableInfo) int { return strings.Compare(a.Name, b.Name) })
	for i := range s.Tables {
		t := &s.Tables[i]
		slices.SortFunc(t.Indexes, func(a, b IndexInfo) int { return strings.Compare(a.Name, b.Name) })
		slices.SortFunc(t.Constraints, func(a, b ConstraintInfo) int { return strings.Compare(a.Name, b.Name) })
	}
}
