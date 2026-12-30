package ora

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Catalog is the catalog reader for owner's schema. It reads the USER_*
// views, which answer for the session user and not for CURRENT_SCHEMA
// (TestCatalog_OwnerSession shows it live), so every call first checks that
// both the session user and the current schema are the owner.
func (Dialect) Catalog(owner string) dialect.Catalog { return catalog{owner: strings.ToUpper(owner)} }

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

const oraSessionUser = `SELECT SYS_CONTEXT('USERENV', 'SESSION_USER'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM dual`

// The tables, without the recycle bin's and the secondary ones, which a text
// index makes for itself (DR$...).
const oraTables = `SELECT table_name FROM user_tables WHERE dropped = 'NO' AND secondary = 'N'`

// USER_TAB_COLUMNS leaves out hidden columns (USER_TAB_COLS lists them).
const oraColumns = `SELECT c.table_name, c.column_name, c.data_type, NVL(c.data_precision, -1), NVL(c.data_scale, -1),
	NVL(c.char_used, ' '), c.data_length, c.nullable, c.identity_column
FROM user_tab_columns c JOIN user_tables t ON t.table_name = c.table_name AND t.dropped = 'NO' AND t.secondary = 'N'
ORDER BY c.table_name, c.column_id`

// The indexes on the tables, with their key columns in order; LOB indexes
// are the engine's own. A text index is a CTXSYS.CONTEXT index whose build
// succeeded: a failed or cut-off one stays behind under its name, and both
// statuses must say VALID. It must also hold the unlimited prefix expansion and
// a lexer whose MIXED_CASE was set, as the applier's are, so one rebuilt by
// hand without the two preferences is not taken for it. The CTX_USER_ views answer for the session
// user, which is the owner.
const oraIndexes = `SELECT i.table_name, i.index_name, i.uniqueness,
	CASE WHEN i.ityp_owner = 'CTXSYS' AND i.ityp_name = 'CONTEXT'
		AND i.status = 'VALID' AND i.domidx_opstatus = 'VALID'
		AND EXISTS (SELECT 1 FROM ctx_user_index_values v WHERE v.ixv_index_name = i.index_name
			AND v.ixv_class = 'WORDLIST' AND v.ixv_attribute = 'WILDCARD_MAXTERMS' AND v.ixv_value = '0')
		AND EXISTS (SELECT 1 FROM ctx_user_index_values v WHERE v.ixv_index_name = i.index_name
			AND v.ixv_class = 'LEXER' AND v.ixv_attribute = 'MIXED_CASE') THEN 1 ELSE 0 END,
	ic.column_name, ic.column_position
FROM user_indexes i
JOIN user_ind_columns ic ON ic.index_name = i.index_name
JOIN user_tables t ON t.table_name = i.table_name AND t.dropped = 'NO' AND t.secondary = 'N'
WHERE i.index_type <> 'LOB'
ORDER BY i.table_name, i.index_name, ic.column_position`

// The constraints with their columns in order and, for a foreign key, the
// referenced constraint's table and column at the same position. A NOT NULL
// constraint is a check here, as the engine keeps it.
const oraConstraints = `SELECT c.table_name, c.constraint_name, c.constraint_type, cc.column_name,
	NVL(r.table_name, ' '), NVL(rc.column_name, ' '), NVL(cc.position, 1)
FROM user_constraints c
JOIN user_cons_columns cc ON cc.constraint_name = c.constraint_name AND cc.table_name = c.table_name
JOIN user_tables t ON t.table_name = c.table_name AND t.dropped = 'NO' AND t.secondary = 'N'
LEFT JOIN user_constraints r ON r.constraint_name = c.r_constraint_name AND r.owner = c.r_owner
LEFT JOIN user_cons_columns rc ON rc.constraint_name = c.r_constraint_name AND rc.position = cc.position
WHERE c.constraint_type IN ('P', 'U', 'R', 'C')
ORDER BY c.table_name, c.constraint_name, NVL(cc.position, 1), cc.column_name`

func (c catalog) read(ctx context.Context, q dialect.Queryer) (dialect.Snapshot, dialect.Checks, error) {
	var user, schema string
	if err := q.QueryRowContext(ctx, oraSessionUser).Scan(&user, &schema); err != nil {
		return dialect.Snapshot{}, nil, Describe("catalog session user", err)
	}
	if user != c.owner || schema != c.owner {
		return dialect.Snapshot{}, nil, dialect.ErrNotOwnerSession
	}
	tables := map[string]*dialect.TableInfo{}
	var order []string
	get := func(stored string) *dialect.TableInfo {
		name := fold(stored)
		t, ok := tables[name]
		if !ok {
			t = &dialect.TableInfo{Name: name}
			tables[name] = t
			order = append(order, name)
		}
		return t
	}
	if err := each(ctx, q, "catalog tables", oraTables, func(r *sql.Rows) error {
		var name string
		if err := r.Scan(&name); err != nil {
			return err
		}
		get(name)
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	if err := each(ctx, q, "catalog columns", oraColumns, func(r *sql.Rows) error {
		var table, name, typ, charUsed, nullable, identity string
		var prec, scale, length int
		if err := r.Scan(&table, &name, &typ, &prec, &scale, &charUsed, &length, &nullable, &identity); err != nil {
			return err
		}
		t := get(table)
		t.Columns = append(t.Columns, dialect.ColumnInfo{
			Name: fold(name), Type: logicalType(typ, prec, scale, charUsed, length, identity == "YES"), Nullable: nullable == "Y",
		})
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	if err := each(ctx, q, "catalog indexes", oraIndexes, func(r *sql.Rows) error {
		var table, name, uniqueness, col string
		var text, pos int
		if err := r.Scan(&table, &name, &uniqueness, &text, &col, &pos); err != nil {
			return err
		}
		t := get(table)
		name = fold(name)
		if n := len(t.Indexes); n == 0 || t.Indexes[n-1].Name != name {
			t.Indexes = append(t.Indexes, dialect.IndexInfo{Name: name, Unique: uniqueness == "UNIQUE", Text: text == 1})
		}
		ix := &t.Indexes[len(t.Indexes)-1]
		ix.Columns = append(ix.Columns, fold(col))
		if ix.Text {
			// A CLOB that a text index covers holds prepared words.
			for i := range t.Columns {
				if t.Columns[i].Name == fold(col) && t.Columns[i].Type == "text" {
					t.Columns[i].Type = "words"
				}
			}
		}
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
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
	if err := each(ctx, q, "catalog constraints", oraConstraints, func(r *sql.Rows) error {
		var table, name, typ, col, refTable, refCol string
		var pos int
		if err := r.Scan(&table, &name, &typ, &col, &refTable, &refCol, &pos); err != nil {
			return err
		}
		table, name = fold(table), fold(name)
		if cur == nil || curTable != table || cur.Name != name {
			flush()
			curTable = table
			cur = &dialect.ConstraintInfo{Name: name, Kind: conKind(typ)}
			if cur.Kind == dialect.ForeignKey {
				cur.RefTable = fold(refTable)
			}
		}
		cur.Columns = append(cur.Columns, fold(col))
		if cur.Kind == dialect.ForeignKey {
			cur.RefColumns = append(cur.RefColumns, fold(refCol))
		}
		return nil
	}); err != nil {
		return dialect.Snapshot{}, nil, err
	}
	flush()
	s := dialect.Snapshot{}
	for _, name := range order {
		s.Tables = append(s.Tables, *tables[name])
	}
	dialect.SortSnapshot(&s)
	return s, checks, nil
}

var storedIdent = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,29}$`)

// fold gives a stored name in the schema files' lower case. A name that an
// unquoted identifier cannot have stored (quoted, mixed case) is kept as
// stored, so it matches no header.
func fold(stored string) string {
	if storedIdent.MatchString(stored) {
		return strings.ToLower(stored)
	}
	return stored
}

func conKind(t string) string {
	switch t {
	case "P":
		return dialect.PrimaryKey
	case "U":
		return dialect.UniqueKey
	case "R":
		return dialect.ForeignKey
	case "C":
		return dialect.Check
	}
	return "other:" + t
}

// logicalType maps a column to the type mapping's logical type; any other
// column is "other:" and its data type. A VARCHAR2 counts only in bytes
// (CHAR_USED = 'B').
func logicalType(typ string, prec, scale int, charUsed string, length int, identity bool) string {
	switch {
	case typ == "NUMBER" && prec == 16 && scale == 0 && identity:
		return "id"
	case typ == "NUMBER" && prec == 16 && scale == 0:
		return "integer"
	case typ == "NUMBER" && prec == 1 && scale == 0 && !identity:
		return "boolean"
	case typ == "TIMESTAMP(3)" && !identity:
		return "time"
	case typ == "VARCHAR2" && charUsed == "B" && !identity:
		return "string(" + strconv.Itoa(length) + ")"
	case typ == "CLOB" && !identity:
		return "text"
	}
	return "other:" + typ
}

// each runs query and calls fn for each row; its error is described (no
// driver text).
func each(ctx context.Context, q dialect.Queryer, op, query string, fn func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query)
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
