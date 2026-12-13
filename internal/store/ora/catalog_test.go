package ora

import (
	"context"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestLogicalType(t *testing.T) {
	cases := []struct {
		typ         string
		prec, scale int
		charUsed    string
		length      int
		identity    bool
		want        string
	}{
		{"NUMBER", 16, 0, " ", 22, true, "id"},
		{"NUMBER", 16, 0, " ", 22, false, "integer"},
		{"NUMBER", 1, 0, " ", 22, false, "boolean"},
		{"NUMBER", 1, 0, " ", 22, true, "other:NUMBER"},
		{"NUMBER", 15, 0, " ", 22, false, "other:NUMBER"},
		{"NUMBER", 16, 2, " ", 22, false, "other:NUMBER"},
		{"TIMESTAMP(3)", -1, 3, " ", 11, false, "time"},
		{"TIMESTAMP(6)", -1, 6, " ", 11, false, "other:TIMESTAMP(6)"},
		{"VARCHAR2", -1, -1, "B", 63, false, "string(63)"},
		{"VARCHAR2", -1, -1, "C", 252, false, "other:VARCHAR2"},
		{"CLOB", -1, -1, " ", 4000, false, "text"},
		{"CLOB", -1, -1, " ", 4000, true, "other:CLOB"},
		{"NCLOB", -1, -1, " ", 4000, false, "other:NCLOB"},
		{"BLOB", -1, -1, " ", 4000, false, "other:BLOB"},
		{"LONG", -1, -1, " ", 0, false, "other:LONG"},
	}
	for _, c := range cases {
		if got := logicalType(c.typ, c.prec, c.scale, c.charUsed, c.length, c.identity); got != c.want {
			t.Errorf("logicalType(%+v) = %q, want %q", c, got, c.want)
		}
	}
	for stored, want := range map[string]string{"IDENTITIES": "identities", "SYS_C0012": "sys_c0012", "Mixed": "Mixed", "A-B": "A-B"} {
		if got := fold(stored); got != want {
			t.Errorf("fold(%q) = %q, want %q", stored, got, want)
		}
	}
}

// TestCatalog_TextMapping: a CLOB column is the logical type "text".
func TestCatalog_TextMapping(t *testing.T) {
	if got := logicalType("CLOB", -1, -1, " ", 4000, false); got != "text" {
		t.Errorf("CLOB = %q, want text", got)
	}
	if got := logicalType("NCLOB", -1, -1, " ", 4000, false); got != "other:NCLOB" {
		t.Errorf("NCLOB = %q, want other:NCLOB", got)
	}
}

// TestHas_NoObjectBeforeRead: seed and grant answer ErrNoObject without a
// catalog read (the Queryer is nil).
func TestHas_NoObjectBeforeRead(t *testing.T) {
	c := Dialect{}.Catalog("am_owner")
	for _, k := range []dialect.Kind{dialect.KindSeed, dialect.KindGrant} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s read the catalog: %v", k, r)
				}
			}()
			if _, err := c.Has(context.Background(), nil, k, dialect.Object{}); !errors.Is(err, dialect.ErrNoObject) {
				t.Errorf("%s: %v, want ErrNoObject", k, err)
			}
		}()
	}
}
