package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func snap(n int, typ string) dialect.Snapshot {
	var s dialect.Snapshot
	for i := range n {
		s.Tables = append(s.Tables, dialect.TableInfo{
			Name:    "t" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Columns: []dialect.ColumnInfo{{Name: "id", Type: typ}},
		})
	}
	return s
}

var (
	sha1a = strings.Repeat("a", 40)
	sha1b = strings.Repeat("b", 40)
	facts = Facts{Head: sha1a, MergeBase: sha1b, Tree: "clean", State: strings.Repeat("c", 64)}
)

func writePair(t *testing.T, pg, ora dialect.Snapshot, pf, of Facts) (string, string) {
	t.Helper()
	base := t.TempDir()
	pgDir, oraDir := filepath.Join(base, "postgres"), filepath.Join(base, "oracle")
	if err := WriteCatalog(pgDir, dialect.Postgres, pf, pg); err != nil {
		t.Fatal(err)
	}
	if err := WriteCatalog(oraDir, dialect.Oracle, of, ora); err != nil {
		t.Fatal(err)
	}
	return pgDir, oraDir
}

func TestCompareCatalogDirs(t *testing.T) {
	good := snap(CatalogTables, "text")
	other := facts
	other.Head = sha1b
	dirty := facts
	dirty.Tree = "dirty"
	diff := snap(CatalogTables, "text")
	diff.Tables[3].Columns[0].Type = "int"
	edited := facts
	edited.Tree, edited.State = "dirty", strings.Repeat("d", 64)
	moreEdited := edited
	moreEdited.State = strings.Repeat("e", 64)
	cases := []struct {
		name     string
		pg, ora  dialect.Snapshot
		pf, of   Facts
		now      Facts
		wantFail string // "" passes
	}{
		{"equal snapshots of this tree", good, good, facts, facts, facts, ""},
		{"different content", good, diff, facts, facts, facts, "snapshots differ"},
		{"a table is missing on both", snap(CatalogTables-1, "text"), snap(CatalogTables-1, "text"), facts, facts, facts, "tables, want"},
		{"a type outside the mapping", snap(CatalogTables, "other:x"), snap(CatalogTables, "other:x"), facts, facts, facts, "outside the type mapping"},
		{"the halves ran on different commits", good, good, facts, other, facts, "another tree"},
		{"both halves are of an older commit than this tree", good, good, other, other, facts, "another tree"},
		{"one half was clean and the other dirty", good, good, facts, dirty, facts, "another tree"},
		{"two dirty states of one commit", good, good, edited, moreEdited, edited, "another tree"},
		{"both halves on the same dirty state", good, good, edited, edited, edited, ""},
		{"no digest for this tree", good, good, facts, facts, Facts{Head: sha1a, MergeBase: sha1b, Tree: "clean"}, "digest is not known"},
		{"no facts for this tree", good, good, facts, facts, Facts{}, "head commit is not known"},
		{"a tree state that is neither clean nor dirty", good, good, facts, facts, Facts{Head: sha1a, MergeBase: sha1b, Tree: "?", State: facts.State}, "clean or dirty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pg, ora := writePair(t, c.pg, c.ora, c.pf, c.of)
			err := CompareCatalogDirs(pg, ora, c.now)
			switch {
			case c.wantFail == "" && err != nil:
				t.Fatalf("want a pass, got %v", err)
			case c.wantFail != "" && (err == nil || !strings.Contains(err.Error(), c.wantFail)):
				t.Fatalf("want a failure containing %q, got %v", c.wantFail, err)
			}
		})
	}
}

func TestCompareCatalogDirs_MissingAndMisfiled(t *testing.T) {
	good := snap(CatalogTables, "text")
	pg, ora := writePair(t, good, good, facts, facts)
	if err := os.Remove(filepath.Join(ora, CatalogFileName(dialect.Oracle))); err != nil {
		t.Fatal(err)
	}
	if err := CompareCatalogDirs(pg, ora, facts); err == nil || !strings.Contains(err.Error(), "oracle snapshot is missing") {
		t.Fatalf("a missing Oracle snapshot: got %v", err)
	}
	if err := CompareCatalogDirs(filepath.Join(pg, "nowhere"), ora, facts); err == nil || !strings.Contains(err.Error(), "postgres snapshot is missing") {
		t.Fatalf("a missing Postgres snapshot: got %v", err)
	}
	// A snapshot of the wrong engine under the Oracle name is refused.
	raw, err := os.ReadFile(filepath.Join(pg, CatalogFileName(dialect.Postgres))) //nolint:gosec // a temporary directory of this test
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ora, CatalogFileName(dialect.Oracle)), raw, 0o600); err != nil { //nolint:gosec // a temporary directory of this test
		t.Fatal(err)
	}
	if err := CompareCatalogDirs(pg, ora, facts); err == nil || !strings.Contains(err.Error(), "holds the") {
		t.Fatalf("a misfiled snapshot: got %v", err)
	}
}

func TestOutDir(t *testing.T) {
	t.Setenv("AGENTMESH_TEST_OUT", "")
	if d, err := OutDir(); d != "" || err != nil {
		t.Fatalf("unset: %q, %v", d, err)
	}
	t.Setenv("AGENTMESH_TEST_OUT", "relative/dir")
	if _, err := OutDir(); err == nil {
		t.Fatal("a relative path is accepted")
	}
	abs := t.TempDir()
	t.Setenv("AGENTMESH_TEST_OUT", abs)
	if d, err := OutDir(); d != abs || err != nil {
		t.Fatalf("absolute: %q, %v", d, err)
	}
}

// The goroutine dump goes to the run's output directory when make names one.
func TestDumpGoroutines_UsesTheRunsOutputDirectory(t *testing.T) {
	out := t.TempDir()
	t.Setenv("AGENTMESH_TEST_OUT", out)
	DumpGoroutines(t)
	if _, err := os.Stat(filepath.Join(out, "TestDumpGoroutines_UsesTheRunsOutputDirectory.goroutines.txt")); err != nil {
		t.Fatalf("no dump in the output directory: %v", err)
	}
}
