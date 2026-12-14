package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// CatalogTables is the number of tables the applied schema holds on each
// engine: part 1's four, 0002's 21 and the applier's three. A later schema file
// that adds tables raises it here, the one place both parity checks read.
const CatalogTables = 28

// Facts say which tree a run was taken on; make exports them as CHECK_HEAD,
// CHECK_MERGE_BASE, CHECK_TREE and CHECK_STATE (Makefile). Two runs prove one change only
// when their facts are equal.
type Facts struct {
	Head      string `json:"head"`
	MergeBase string `json:"merge_base"`
	Tree      string `json:"tree"`  // "clean" or "dirty"
	State     string `json:"state"` // scripts/check-state.sh: the digest of the uncommitted changes
}

var (
	sha1Pattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// FactsFromEnv reads the facts from the CHECK_* variables of getenv.
func FactsFromEnv(getenv func(string) string) Facts {
	return Facts{Head: getenv("CHECK_HEAD"), MergeBase: getenv("CHECK_MERGE_BASE"), Tree: getenv("CHECK_TREE"), State: getenv("CHECK_STATE")}
}

// Valid reports why f cannot identify a tree, or nil.
func (f Facts) Valid() error {
	switch {
	case !sha1Pattern.MatchString(f.Head):
		return errors.New("the head commit is not known (CHECK_HEAD; was CHANGED given on the make command line?)")
	case !sha1Pattern.MatchString(f.MergeBase):
		return errors.New("the merge base is not known (CHECK_MERGE_BASE; was CHANGED given on the make command line?)")
	case f.Tree != "clean" && f.Tree != "dirty":
		return errors.New("the tree state is not clean or dirty (CHECK_TREE)")
	case !sha256Pattern.MatchString(f.State):
		return errors.New("the working-state digest is not known (CHECK_STATE)")
	}
	return nil
}

// CatalogFile is one engine's applied catalog and the facts of the run that read it.
type CatalogFile struct {
	Engine   string           `json:"engine"`
	Facts    Facts            `json:"facts"`
	Snapshot dialect.Snapshot `json:"snapshot"`
}

// CatalogFileName is the file of engine e's snapshot in a run's output directory.
func CatalogFileName(e dialect.Engine) string { return "catalog-" + string(e) + ".json" }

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

// WriteCatalog writes engine e's snapshot, with its facts, under dir.
func WriteCatalog(dir string, e dialect.Engine, f Facts, s dialect.Snapshot) error {
	raw, err := json.MarshalIndent(CatalogFile{Engine: string(e), Facts: f, Snapshot: s}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, CatalogFileName(e)), append(raw, '\n'), 0o600)
}

// ReadCatalog reads engine e's snapshot file under dir.
func ReadCatalog(dir string, e dialect.Engine) (CatalogFile, error) {
	var c CatalogFile
	p := filepath.Join(dir, CatalogFileName(e))
	raw, err := os.ReadFile(p) //nolint:gosec // a fixed file name under the run's own output directory
	if err != nil {
		return c, fmt.Errorf("the %s snapshot is missing: %w (run the %s half of the gate first)", e, err, e)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", p, err)
	}
	if c.Engine != string(e) {
		return c, fmt.Errorf("%s holds the %q snapshot, want %q", p, c.Engine, e)
	}
	return c, nil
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

// CompareCatalogDirs is make check-parity: it reads the Postgres snapshot under
// pgDir and the Oracle snapshot under oraDir, requires both to carry the facts
// of the tree being gated (now) and compares them with CompareCatalogs. A
// missing file, a file of another commit, merge base or tree state, or any
// difference fails.
func CompareCatalogDirs(pgDir, oraDir string, now Facts) error {
	if err := now.Valid(); err != nil {
		return err
	}
	pg, err := ReadCatalog(pgDir, dialect.Postgres)
	if err != nil {
		return err
	}
	ora, err := ReadCatalog(oraDir, dialect.Oracle)
	if err != nil {
		return err
	}
	for _, c := range []CatalogFile{pg, ora} {
		if c.Facts != now {
			return fmt.Errorf("the %s snapshot was taken on another tree (head %s, merge base %s, %s, state %s) than this one (head %s, merge base %s, %s, state %s): rerun that half",
				c.Engine, c.Facts.Head, c.Facts.MergeBase, c.Facts.Tree, c.Facts.State, now.Head, now.MergeBase, now.Tree, now.State)
		}
	}
	return CompareCatalogs(pg.Snapshot, ora.Snapshot)
}
