package pg

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Catalog is the catalog reader for owner's schema. Every query filters by
// the schema name as a bound value, never through search_path.
func (Dialect) Catalog(owner string) dialect.Catalog { return catalog{owner: owner} }

type catalog struct{ owner string }

func (c catalog) Has(ctx context.Context, q dialect.Queryer, k dialect.Kind, o dialect.Object) (bool, error) {
	if !k.Valid() || k == dialect.KindSeed || k == dialect.KindGrant {
		// An unknown kind, a seed and a grant name no object: HasIn answers
		// without a catalog read.
		return dialect.HasIn(dialect.Snapshot{}, nil, k, o)
	}
	s, checks, err := c.read(ctx, q)
	if err != nil {
		return false, err
	}
	return dialect.HasIn(s, checks, k, o)
}

func (c catalog) Snapshot(ctx context.Context, q dialect.Queryer) (dialect.Snapshot, error) {
	s, _, err := c.read(ctx, q)
	return s, err
}

// The tables and columns of the schema, in column order. format_type gives
// the declared type; attidentity is 'a' or 'd' for an identity column.
const pgColumns = `SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attidentity <> '',
	a.attnotnull, coalesce(co.collname, ''), a.attnum
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
LEFT JOIN pg_collation co ON co.oid = a.attcollation
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
ORDER BY c.relname, a.attnum`

// The tables of the schema, so a table without columns is still listed.
const pgTables = `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')`

// Each index's key columns in order; an expression key has no attribute. A
// text index is a GIN index on a tsvector column.
const pgIndexes = `SELECT t.relname, i.relname, ix.indisunique,
	am.amname = 'gin' AND coalesce(a.atttypid = 'pg_catalog.tsvector'::regtype, false), coalesce(a.attname, ''), k.ord
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_am am ON am.oid = i.relam
JOIN pg_class t ON t.oid = ix.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
CROSS JOIN LATERAL unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord)
LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum AND k.attnum <> 0
WHERE n.nspname = $1 AND k.ord <= ix.indnkeyatts
ORDER BY t.relname, i.relname, k.ord`

// Each constraint's columns in order, with the referenced table and column
// of a foreign key, and the definition of a check. A check that names no
// column (an empty conkey) still gives one row, with ord 0 and no column, so
// a drop of it is never reported done while it exists. contype 'n' (the
// NOT NULL rows of Postgres 18) is left out: nullability is a column
// property here (attnotnull), and Oracle's NOT NULL checks are system-named,
// so neither engine's NOT NULL constraints can be compared by name.
const pgConstraints = `SELECT t.relname, con.conname, con.contype, coalesce(a.attname, ''),
	coalesce(rt.relname, ''), coalesce(ra.attname, ''), pg_get_constraintdef(con.oid), coalesce(k.ord, 0)
FROM pg_constraint con
JOIN pg_class t ON t.oid = con.conrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
LEFT JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
LEFT JOIN pg_class rt ON rt.oid = con.confrelid
LEFT JOIN pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = con.confkey[k.ord]
WHERE n.nspname = $1 AND con.contype IN ('p', 'u', 'f', 'c')
ORDER BY t.relname, con.conname, k.ord`

// lengthCheck is the form Postgres gives back for the type mapping's byte
// bound, CHECK (octet_length(c) <= n). Only this exact form makes a text
// column a string(n); any other leaves it "other:". The column name is
// matched unquoted: pg_get_constraintdef quotes a name only when it is not
// a plain lower-case identifier or is a key word that is not unreserved, and
// the loader refuses both as object names (schema/reserved.go holds every
// pg_get_keywords() word with catcode <> 'U'). This holds under the default
// quote_all_identifiers = off; with it on every name is quoted. A name it
// quotes would leave the column "other:", not wrongly a string(n).
var lengthCheck = regexp.MustCompile(`^CHECK \(\(octet_length\(([a-z][a-z0-9_]*)\) <= ([1-9][0-9]*)\)\)$`)

func (c catalog) read(ctx context.Context, q dialect.Queryer) (dialect.Snapshot, dialect.Checks, error) {
	tables := map[string]*dialect.TableInfo{}
	var order []string
	get := func(name string) *dialect.TableInfo {
		t, ok := tables[name]
		if !ok {
			t = &dialect.TableInfo{Name: name}
			tables[name] = t
			order = append(order, name)
		}
		return t
	}
	if err := each(ctx, q, "catalog tables", pgTables, c.owner, func(r *sql.Rows) error {
		var name string
		if err := r.Scan(&name); err != nil {
			return err
		}
		get(name)
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	type rawCol struct {
		table, name, typ, coll string
		identity, notNull      bool
	}
	var cols []rawCol
	if err := each(ctx, q, "catalog columns", pgColumns, c.owner, func(r *sql.Rows) error {
		var rc rawCol
		var num int
		if err := r.Scan(&rc.table, &rc.name, &rc.typ, &rc.identity, &rc.notNull, &rc.coll, &num); err != nil {
			return err
		}
		cols = append(cols, rc)
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	// lengths[table][column] is the byte bound of a column's length check.
	lengths := map[string]map[string]int{}
	checks := dialect.Checks{}
	var cur *dialect.ConstraintInfo
	var curTable string
	flush := func() {
		if cur == nil {
			return
		}
		if cur.Kind == dialect.Check {
			slices.Sort(cur.Columns)
			checks[curTable] = append(checks[curTable], *cur)
		} else {
			t := get(curTable)
			t.Constraints = append(t.Constraints, *cur)
		}
		cur = nil
	}
	if err := each(ctx, q, "catalog constraints", pgConstraints, c.owner, func(r *sql.Rows) error {
		var table, name, typ, col, refTable, refCol, def string
		var ord int
		if err := r.Scan(&table, &name, &typ, &col, &refTable, &refCol, &def, &ord); err != nil {
			return err
		}
		if cur == nil || curTable != table || cur.Name != name {
			flush()
			curTable = table
			cur = &dialect.ConstraintInfo{Name: name, Kind: conKind(typ)}
			if cur.Kind == dialect.ForeignKey {
				cur.RefTable = refTable
			}
			if m := lengthCheck.FindStringSubmatch(def); m != nil && typ == "c" && m[1] == col && ord == 1 {
				n, err := strconv.Atoi(m[2])
				if err == nil {
					if lengths[table] == nil {
						lengths[table] = map[string]int{}
					}
					if _, dup := lengths[table][col]; dup {
						n = -1 // two bounds on one column: not the mapping's form
					}
					lengths[table][col] = n
				}
			}
		}
		if ord == 0 {
			return nil // a check without columns
		}
		cur.Columns = append(cur.Columns, col)
		if cur.Kind == dialect.ForeignKey {
			cur.RefColumns = append(cur.RefColumns, refCol)
		}
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	flush()
	for _, rc := range cols {
		t := get(rc.table)
		t.Columns = append(t.Columns, dialect.ColumnInfo{
			Name: rc.name, Type: logicalType(rc.typ, rc.identity, rc.coll, lengths[rc.table], rc.name), Nullable: !rc.notNull,
		})
	}
	if err := each(ctx, q, "catalog indexes", pgIndexes, c.owner, func(r *sql.Rows) error {
		var table, name, col string
		var unique, text bool
		var ord int
		if err := r.Scan(&table, &name, &unique, &text, &col, &ord); err != nil {
			return err
		}
		t := get(table)
		if n := len(t.Indexes); n == 0 || t.Indexes[n-1].Name != name {
			t.Indexes = append(t.Indexes, dialect.IndexInfo{Name: name, Unique: unique, Text: text})
		}
		ix := &t.Indexes[len(t.Indexes)-1]
		if col == "" {
			col = "(expression)"
		}
		ix.Columns = append(ix.Columns, col)
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	s := dialect.Snapshot{}
	for _, name := range order {
		s.Tables = append(s.Tables, *tables[name])
	}
	dialect.SortSnapshot(&s)
	return s, checks, nil
}

func conKind(t string) string {
	switch t {
	case "p":
		return dialect.PrimaryKey
	case "u":
		return dialect.UniqueKey
	case "f":
		return dialect.ForeignKey
	case "c":
		return dialect.Check
	}
	return "other:" + t
}

// logicalType maps a column's declared type to the type mapping's logical
// type; any other type is "other:" and the declared type.
func logicalType(typ string, identity bool, coll string, lengths map[string]int, col string) string {
	switch {
	case typ == "bigint" && identity:
		return "id"
	case typ == "bigint":
		return "integer"
	case typ == "boolean":
		return "boolean"
	case typ == "timestamp(3) with time zone":
		return "time"
	case typ == "tsvector":
		return "words"
	case typ == "text" && coll == "C":
		// The byte bound is what makes a text column a logical type: at most
		// 4000 is string(n), exactly 65536 (content) or 262144 (an event's
		// detail) is text, any other bound or none is not in the mapping.
		if n, ok := lengths[col]; ok && n > 0 {
			switch {
			case n <= 4000:
				return "string(" + strconv.Itoa(n) + ")"
			case n == 65536, n == 262144:
				return "text"
			}
		}
	}
	return "other:" + typ
}

// each runs query with the owner bound and calls fn for each row; its error
// is described (no driver text).
func each(ctx context.Context, q dialect.Queryer, op, query, owner string, fn func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, owner)
	if err != nil {
		return Describe(op, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return Describe(op, err)
		}
	}
	if err := rows.Err(); err != nil {
		return Describe(op, err)
	}
	return nil
}
