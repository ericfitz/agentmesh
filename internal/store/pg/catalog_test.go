package pg

import (
	"context"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestLogicalType(t *testing.T) {
	lengths := map[string]int{"s": 63, "bad": -1}
	cases := []struct {
		typ      string
		identity bool
		coll     string
		col      string
		want     string
	}{
		{"bigint", true, "", "a", "id"},
		{"bigint", false, "", "a", "integer"},
		{"boolean", false, "", "a", "boolean"},
		{"timestamp(3) with time zone", false, "", "a", "time"},
		{"timestamp(6) with time zone", false, "", "a", "other:timestamp(6) with time zone"},
		{"text", false, "C", "s", "string(63)"},
		{"text", false, "default", "s", "other:text"},
		{"text", false, "C", "none", "other:text"},
		{"text", false, "C", "bad", "other:text"},
		{"integer", false, "", "a", "other:integer"},
	}
	for _, c := range cases {
		if got := logicalType(c.typ, c.identity, c.coll, lengths, c.col); got != c.want {
			t.Errorf("logicalType(%q, %v, %q, %q) = %q, want %q", c.typ, c.identity, c.coll, c.col, got, c.want)
		}
	}
	for def, ok := range map[string]bool{
		"CHECK ((octet_length(name) <= 63))":                          true,
		"CHECK ((octet_length(name) < 63))":                           false,
		"CHECK ((char_length(name) <= 63))":                           false,
		"CHECK (((octet_length(name) <= 63) AND (name <> ''::text)))": false,
	} {
		if got := lengthCheck.MatchString(def); got != ok {
			t.Errorf("%q: %v, want %v", def, got, ok)
		}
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
