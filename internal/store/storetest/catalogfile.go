package storetest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// CatalogTables is the number of tables the applied schema holds on each
// engine: part 1's four, 0002's 21 and the applier's three. A later schema file
// that adds tables raises it here, the one place both parity checks read.
const CatalogTables = 28

// OutDir is the directory the make recipe names in AGENTMESH_TEST_OUT: this
// run's own output directory (.local/test-out/<engine>). It is "" when unset,
// and an error when set to anything but an absolute path.
func OutDir() (string, error) {
	d := os.Getenv("AGENTMESH_TEST_OUT")
	if d == "" {
		return "", nil
	}
	if !filepath.IsAbs(d) {
		return "", fmt.Errorf("AGENTMESH_TEST_OUT is not an absolute path")
	}
	return filepath.Clean(d), nil
}

// CompareCatalogs is the parity check on two applied snapshots: each holds
// CatalogTables tables, none holds a type outside the mapping, and they are equal.
func CompareCatalogs(pg, ora dialect.Snapshot) error {
	if len(pg.Tables) != CatalogTables {
		return fmt.Errorf("postgres snapshot has %d tables, want %d: %+v", len(pg.Tables), CatalogTables, pg)
	}
	var bad []string
	for _, tb := range pg.Tables {
		for _, c := range tb.Columns {
			if strings.HasPrefix(c.Type, "other:") {
				bad = append(bad, fmt.Sprintf("%s.%s reads as %q, outside the type mapping", tb.Name, c.Name, c.Type))
			}
		}
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	if !reflect.DeepEqual(pg, ora) {
		return fmt.Errorf("snapshots differ:\npostgres %+v\noracle   %+v", pg, ora)
	}
	return nil
}
