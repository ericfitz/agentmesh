package schema

import (
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func caseFS(t *testing.T, name string) fs.FS {
	t.Helper()
	sub, err := fs.Sub(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func headers(files []File) [][]Statement {
	out := make([][]Statement, len(files))
	for i, f := range files {
		for _, s := range f.Statements {
			s.SQL = ""
			out[i] = append(out[i], s)
		}
	}
	return out
}

func TestLoad_Product(t *testing.T) {
	pg, err := Load(dialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	ora, err := Load(dialect.Oracle)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"0001_foundation.sql", "0002_part2.sql", "0003_reg_token_grace.sql", "0004_unclosed_sessions.sql", "0005_drop_sess_identity_ix.sql"}
	for _, c := range []struct {
		engine dialect.Engine
		files  []File
	}{{dialect.Postgres, pg}, {dialect.Oracle, ora}} {
		if len(c.files) != len(names) {
			t.Fatalf("%s files: %d, want %d", c.engine, len(c.files), len(names))
		}
		for i, f := range c.files {
			if f.Version != i+1 || f.Name != names[i] {
				t.Fatalf("%s file %d: %d %s, want %d %s", c.engine, i, f.Version, f.Name, i+1, names[i])
			}
		}
	}
	if !reflect.DeepEqual(headers(pg), headers(ora)) {
		t.Fatalf("header sequences differ:\npostgres %+v\noracle   %+v", headers(pg), headers(ora))
	}
	if got := Version(); got != 5 {
		t.Fatalf("Version() = %d, want 5", got)
	}
	for i, f := range pg {
		kinds := map[dialect.Kind]int{}
		for _, s := range f.Statements {
			kinds[s.Kind]++
			if strings.HasSuffix(strings.TrimSpace(s.SQL), ";") || strings.TrimSpace(s.SQL) == "" {
				t.Fatalf("%s statement %d: %q", f.Name, s.Index, s.SQL)
			}
		}
		var want map[dialect.Kind]int
		switch i {
		case 0:
			want = map[dialect.Kind]int{dialect.KindTable: 4, dialect.KindSeed: 1, dialect.KindIndex: 2, dialect.KindGrant: 4}
		case 1:
			// 21 new tables, each granted; the identities-to-scopes foreign
			// key; the counters column and its not-null; three seeds (the
			// counters clock, the server identity, the lock rows).
			want = map[dialect.Kind]int{dialect.KindTable: 21, dialect.KindGrant: 21, dialect.KindColumn: 1, dialect.KindNotNull: 1,
				dialect.KindConstraint: 1, dialect.KindSeed: 3}
			want[dialect.KindIndex] = kinds[dialect.KindIndex]
			if kinds[dialect.KindIndex] < 1 {
				t.Fatalf("%s has no index statement", f.Name)
			}
		case 3:
			want = map[dialect.Kind]int{dialect.KindIndex: 1}
		case 4:
			// sess_identity_id_ix is a prefix of 0004's sess_unclosed_ix.
			want = map[dialect.Kind]int{dialect.KindDropIndex: 1}
		case 2:
			// The registration access token's window: the column and its index.
			want = map[dialect.Kind]int{dialect.KindColumn: 1, dialect.KindIndex: 1}
		}
		if !reflect.DeepEqual(kinds, want) {
			t.Fatalf("%s kinds %v, want %v", f.Name, kinds, want)
		}
	}
}

func TestSchema_ParseText(t *testing.T) {
	if got, err := parseType("text"); err != nil || got != "text" {
		t.Fatalf("parseType(text) = %q, %v", got, err)
	}
	for _, bad := range []string{"text(10)", "TEXT", "text ", "texts", "clob", "text()"} {
		if got, err := parseType(bad); err == nil {
			t.Errorf("parseType(%q) = %q, want an error", bad, got)
		}
	}
	// A header may declare a text column.
	if _, err := parseHeader("column messages.content text"); err != nil {
		t.Errorf("column header with text: %v", err)
	}
}

func TestLoad_Good(t *testing.T) {
	files, err := LoadFS(caseFS(t, "good"), dialect.Oracle)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Version != 1 || files[1].Version != 2 {
		t.Fatalf("files %+v", files)
	}
	want := []Statement{
		{Index: 1, Kind: dialect.KindTable, Object: dialect.Object{Table: "t", Columns: []string{"a"}},
			SQL: "CREATE TABLE t (a NUMBER(16))"},
		{Index: 2, Kind: dialect.KindConstraint, Object: dialect.Object{Table: "t", Constraint: "t_fk",
			ConstraintKind: dialect.ForeignKey, Columns: []string{"a"}, RefTable: "u", RefColumns: []string{"b"}},
			SQL: "ALTER TABLE t ADD CONSTRAINT t_fk FOREIGN KEY (a) REFERENCES u (b)"},
		{Index: 3, Kind: dialect.KindGrant, SQL: "GRANT SELECT ON t TO " + RoleToken},
	}
	if !reflect.DeepEqual(files[0].Statements, want) {
		t.Fatalf("statements\n got %+v\nwant %+v", files[0].Statements, want)
	}
	if got := files[1].Statements; len(got) != 1 || got[0].Kind != dialect.KindDropTable || got[0].Object.Table != "t" {
		t.Fatalf("0002: %+v", got)
	}
}

func TestLoad_Headers(t *testing.T) {
	cases := map[string]Statement{
		"table t(a,b)":                     {Kind: dialect.KindTable, Object: dialect.Object{Table: "t", Columns: []string{"a", "b"}}},
		"column t.c string(63)":            {Kind: dialect.KindColumn, Object: dialect.Object{Table: "t", Column: "c", Type: "string(63)"}},
		"column t.c id":                    {Kind: dialect.KindColumn, Object: dialect.Object{Table: "t", Column: "c", Type: "id"}},
		"column t.c text":                  {Kind: dialect.KindColumn, Object: dialect.Object{Table: "t", Column: "c", Type: "text"}},
		"not-null t.c":                     {Kind: dialect.KindNotNull, Object: dialect.Object{Table: "t", Column: "c"}},
		"null t.c":                         {Kind: dialect.KindNull, Object: dialect.Object{Table: "t", Column: "c"}},
		"index t_ix t(a,b) unique":         {Kind: dialect.KindIndex, Object: dialect.Object{Index: "t_ix", Table: "t", Columns: []string{"a", "b"}, Unique: true}},
		"index t_ix t(a)":                  {Kind: dialect.KindIndex, Object: dialect.Object{Index: "t_ix", Table: "t", Columns: []string{"a"}}},
		"constraint t.t_pk primary-key(a)": {Kind: dialect.KindConstraint, Object: dialect.Object{Table: "t", Constraint: "t_pk", ConstraintKind: "primary-key", Columns: []string{"a"}}},
		"constraint t.t_ck check(a)":       {Kind: dialect.KindConstraint, Object: dialect.Object{Table: "t", Constraint: "t_ck", ConstraintKind: "check", Columns: []string{"a"}}},
		"seed":                             {Kind: dialect.KindSeed},
		"grant":                            {Kind: dialect.KindGrant},
		"drop-table t":                     {Kind: dialect.KindDropTable, Object: dialect.Object{Table: "t"}},
		"drop-column t.c":                  {Kind: dialect.KindDropColumn, Object: dialect.Object{Table: "t", Column: "c"}},
		"drop-index t.t_ix":                {Kind: dialect.KindDropIndex, Object: dialect.Object{Table: "t", Index: "t_ix"}},
		"drop-constraint t.t_pk":           {Kind: dialect.KindDropConstraint, Object: dialect.Object{Table: "t", Constraint: "t_pk"}},
		"constraint t.t_fk foreign-key(a,b) u(c,d)": {Kind: dialect.KindConstraint, Object: dialect.Object{Table: "t", Constraint: "t_fk", ConstraintKind: "foreign-key", Columns: []string{"a", "b"}, RefTable: "u", RefColumns: []string{"c", "d"}}},
	}
	for h, want := range cases {
		got, err := parseHeader(h)
		if err != nil {
			t.Errorf("%q: %v", h, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q:\n got %+v\nwant %+v", h, got, want)
		}
	}
	for _, h := range []string{"", "table", "table t", "table t()", "table t(a,)", "table t(a) x", "column t.c", "column t.c text(10)", "column t.c TEXT",
		"column t.c string(0)", "column t.c string(4001)", "column t c id", "not-null t", "not-null t.c x", "index t_ix t(a) uniq",
		"index t_ix", "constraint t.k", "constraint t.k foreign-key(a)", "constraint t.k unique(a) u(b)", "seed x", "grant t",
		"drop-table t.c", "drop-column t", "drop-constraint t", "drop-index t", "drop-index t.i x", "table t(a,a)",
		"table schema_version(a)", "column schema_lease.c integer", "drop-table schema_progress", "index i schema_lease(a)",
		"constraint t.k foreign-key(a) schema_version(id)", "drop-constraint schema_lease.schema_lease_pk", "table t(" + strings.Repeat("a", 31) + ")"} {
		if _, err := parseHeader(h); err == nil {
			t.Errorf("%q: accepted", h)
		}
	}
}

func TestLoad_Rejects(t *testing.T) {
	cases := map[string]string{ //nolint:gosec // G101: fixture names and file:line, no credentials
		"unknown_kind":            "postgres/0001_a.sql:3",
		"text_before_header":      "postgres/0001_a.sql:1",
		"empty_statement":         "postgres/0001_a.sql:3",
		"bad_file_name":           "postgres/0001_A.sql:1",
		"gap":                     "postgres/0003_c.sql:1",
		"one_engine":              "postgres/0002_b.sql:1",
		"sequences_differ":        "oracle/0001_a.sql:1",
		"constraint_no_kind":      "postgres/0001_a.sql:3",
		"constraint_unknown_kind": "postgres/0001_a.sql:3",
		"bad_object_name":         "postgres/0001_a.sql:3",
		"trailing_semicolon":      "postgres/0001_a.sql:2",
		"other_substitution":      "postgres/0001_a.sql:3",
		"bad_type":                "postgres/0001_a.sql:3",
		"semicolon_in_body":       "postgres/0001_a.sql:3",
		"indented_header":         "postgres/0001_a.sql:3",
		"near_miss_header":        "postgres/0001_a.sql:3",
		"near_miss_upper":         "postgres/0001_a.sql:3",
		"near_miss_spaced":        "postgres/0001_a.sql:3",
		"grant_grammar":           "postgres/0001_a.sql:3",
		"grant_two_tables":        "postgres/0001_a.sql:3",
		"token_in_table":          "postgres/0001_a.sql:1",
		"non_ascii":               "postgres/0001_a.sql:2",
		"reserved_name":           "postgres/0001_a.sql:3",
		"applier_table":           "postgres/0001_a.sql:3",
		"applier_grant":           "postgres/0001_a.sql:3",
	}
	for name, where := range cases {
		t.Run(name, func(t *testing.T) {
			for _, e := range []dialect.Engine{dialect.Postgres, dialect.Oracle} {
				_, err := LoadFS(caseFS(t, name), e)
				if err == nil {
					t.Fatalf("%s: accepted", e)
				}
				if !strings.Contains(err.Error(), where+":") {
					t.Fatalf("%s: error %q does not name %s", e, err, where)
				}
			}
		})
	}
}

func TestLoad_RejectsEngine(t *testing.T) {
	if _, err := LoadFS(caseFS(t, "good"), "mysql"); err == nil {
		t.Fatal("an unknown engine was accepted")
	}
}

func TestLoad_RejectsEmptyDirectory(t *testing.T) {
	fsys := fstest.MapFS{"postgres/README": {Data: []byte("x")}, "oracle/0001_a.sql": {Data: []byte("-- +stmt grant\nGRANT x\n")}}
	if _, err := LoadFS(fsys, dialect.Postgres); err == nil {
		t.Fatal("accepted")
	}
	if _, err := LoadFS(fstest.MapFS{}, dialect.Postgres); err == nil {
		t.Fatal("no files accepted")
	}
}

func TestChecksum(t *testing.T) {
	a := []byte("-- +stmt grant\nGRANT SELECT ON t TO ${RUNTIME_ROLE}\n")
	b := append([]byte(nil), a...)
	mk := func(d []byte) fs.FS {
		return fstest.MapFS{"postgres/0001_a.sql": {Data: d}, "oracle/0001_a.sql": {Data: a}}
	}
	fa, err := LoadFS(mk(a), dialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := LoadFS(mk(b), dialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if fa[0].Checksum != fb[0].Checksum || len(fa[0].Checksum) != 64 {
		t.Fatalf("equal bytes: %q vs %q", fa[0].Checksum, fb[0].Checksum)
	}
	b[strings.Index(string(b), " t ")+1] = 'u'
	fc, err := LoadFS(mk(b), dialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if fc[0].Checksum == fa[0].Checksum {
		t.Fatal("one changed byte kept the checksum")
	}
}

func TestLoad_ReservedWords(t *testing.T) {
	for _, w := range []string{"session", "user", "comment", "level", "mode", "size", "table", "order", "select", "limit", "offset", "authorization", "public", "position", "bigint", "time", "json", "interval", "boolean", "overlay"} {
		if _, err := parseHeader("table t(" + w + ")"); err == nil {
			t.Errorf("column %q accepted", w)
		}
		if _, err := parseHeader("drop-table " + w); err == nil {
			t.Errorf("table %q accepted", w)
		}
	}
	for _, w := range []string{"name", "value", "kind", "admin", "scope_id", "token_hash"} {
		if _, err := parseHeader("table t(" + w + ")"); err != nil {
			t.Errorf("column %q refused: %v", w, err)
		}
	}
}

func TestSubstitute(t *testing.T) {
	q := "GRANT SELECT ON t TO " + RoleToken
	got, err := Substitute(q, "amtest_r0123456789a_g")
	if err != nil || got != "GRANT SELECT ON t TO amtest_r0123456789a_g" {
		t.Fatalf("Substitute = %q, %v", got, err)
	}
	if got, err := Substitute(q, "agentmesh_runtime"); err != nil || !strings.HasSuffix(got, " agentmesh_runtime") {
		t.Fatalf("product role: %q, %v", got, err)
	}
	for _, r := range []string{"", "public", "PUBLIC", "Public", "Role", "r;drop", "r x", `"r"`, "1r", "select", "user", strings.Repeat("r", 31)} {
		if _, err := Substitute(q, r); err == nil {
			t.Errorf("role %q accepted", r)
		}
	}
}
