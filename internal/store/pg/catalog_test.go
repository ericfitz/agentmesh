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
		{"tsvector", false, "", "a", "words"},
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

// TestCatalog_TextMapping: a "C"-collated text column is "text" only with
// the byte bound of exactly 65536 or 262144, string(n) with a bound of at most 4000,
// and "other:" with any other bound or none.
func TestCatalog_TextMapping(t *testing.T) {
	lengths := map[string]int{"big": 65536, "event": 262144, "max": 4000, "small": 63, "gap": 4001, "short": 65535, "over": 65537, "dup": -1}
	for col, want := range map[string]string{
		"big":   "text",
		"event": "text",
		"max":   "string(4000)",
		"small": "string(63)",
		"gap":   "other:text",
		"short": "other:text",
		"over":  "other:text",
		"dup":   "other:text",
		"none":  "other:text",
	} {
		if got := logicalType("text", false, "C", lengths, col); got != want {
			t.Errorf("text bounded %d (%s) = %q, want %q", lengths[col], col, got, want)
		}
	}
	// Another collation is never the logical type, bound or not.
	if got := logicalType("text", false, "default", lengths, "big"); got != "other:text" {
		t.Errorf("text with the default collation = %q, want other:text", got)
	}
	// The inline check Postgres gives back for a 65536 bound is the form the reader accepts.
	if !lengthCheck.MatchString("CHECK ((octet_length(content) <= 65536))") {
		t.Error("the 65536-byte check is not read as a length check")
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
