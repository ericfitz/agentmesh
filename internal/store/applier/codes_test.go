package applier

import (
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestCodes(t *testing.T) {
	create := map[dialect.Engine][]string{
		dialect.Oracle: {"ORA-00955", "ORA-01430", "ORA-01408", "ORA-02260", "ORA-02261", "ORA-02264",
			"ORA-02275", "ORA-01442", "ORA-01451"},
		dialect.Postgres: {"42P07", "42701", "42710", "42P16"},
	}
	drop := map[dialect.Engine][]string{
		dialect.Oracle:   {"ORA-00942", "ORA-00904", "ORA-02443", "ORA-01418"},
		dialect.Postgres: {"42P01", "42703", "42704"},
	}
	want := map[dialect.Kind]map[dialect.Engine][]string{
		dialect.KindTable: create, dialect.KindColumn: create, dialect.KindNotNull: create,
		dialect.KindNull: create, dialect.KindIndex: create, dialect.KindConstraint: create,
		dialect.KindDropTable: drop, dialect.KindDropColumn: drop, dialect.KindDropConstraint: drop, dialect.KindDropIndex: drop,
		dialect.KindSeed: {}, dialect.KindGrant: {},
	}
	if len(want) != len(dialect.Kinds) {
		t.Fatalf("the test covers %d kinds, want %d", len(want), len(dialect.Kinds))
	}
	for _, e := range []dialect.Engine{dialect.Postgres, dialect.Oracle} {
		for _, k := range dialect.Kinds {
			got := slices.Sorted(slices.Values(tolerated(e, k)))
			exp := slices.Sorted(slices.Values(want[k][e]))
			if !slices.Equal(got, exp) {
				t.Errorf("tolerated(%s, %s) = %v, want %v", e, k, got, exp)
			}
		}
		if got := tolerated(e, dialect.Kind("bogus")); len(got) != 0 {
			t.Errorf("tolerated(%s, bogus) = %v, want none", e, got)
		}
	}
	if got := tolerated(dialect.Engine("mysql"), dialect.KindTable); len(got) != 0 {
		t.Errorf("tolerated(mysql, table) = %v, want none", got)
	}
}

func TestBuiltinRole(t *testing.T) {
	cases := []struct {
		e    dialect.Engine
		role string
		want bool
	}{
		{dialect.Postgres, "pg_write_all_data", true},
		{dialect.Postgres, "pg_monitor", true},
		{dialect.Postgres, "amtest_r1_g", false},
		{dialect.Postgres, "dba", false},
		{dialect.Oracle, "dba", true},
		{dialect.Oracle, "resource", true},
		{dialect.Oracle, "connect", true},
		{dialect.Oracle, "select_catalog_role", true},
		{dialect.Oracle, "amtest_r1_g", false},
		{dialect.Oracle, "pg_monitor", false},
	}
	for _, c := range cases {
		if got := builtinRole(c.e, c.role); got != c.want {
			t.Errorf("builtinRole(%s, %q) = %v, want %v", c.e, c.role, got, c.want)
		}
	}
}

func TestNewHolder(t *testing.T) {
	a, b := NewHolder(), NewHolder()
	for _, h := range []string{a, b} {
		if !holderPattern.MatchString(h) {
			t.Errorf("NewHolder() = %q, not %s", h, holderPattern)
		}
	}
	if a == b {
		t.Errorf("two NewHolder() calls gave %q", a)
	}
}
