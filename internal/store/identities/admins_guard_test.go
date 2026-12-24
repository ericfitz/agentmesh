package identities_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// writeIdentitiesAdminRe matches any UPDATE, INSERT, or MERGE writing identities.admin.
var writeIdentitiesAdminRe = regexp.MustCompile(`(?is)(\bupdate\s+identities\b.*\bset\b.*\badmin\s*=|\binsert\s+into\s+identities\b[^;]*\([^)]*\badmin\b|\bmerge\s+into\s+identities\b.*\badmin\b)`)

// findSQL returns "position: text" for every string literal of f, or + chain of
// literals, that match accepts.
func findSQL(fset *token.FileSet, f *ast.File, match func(string) bool) []string {
	var hits []string
	var flatten func(ast.Expr) string
	flatten = func(e ast.Expr) string {
		switch n := e.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if s, err := strconv.Unquote(n.Value); err == nil {
					return s
				}
			}
		case *ast.BinaryExpr:
			if n.Op == token.ADD {
				return flatten(n.X) + " " + flatten(n.Y)
			}
		case *ast.ParenExpr:
			return flatten(n.X)
		}
		return ""
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.ADD {
				if s := flatten(node); match(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
				return false
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if s, err := strconv.Unquote(node.Value); err == nil && match(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
			}
		}
		return true
	})
	return hits
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found walking up from working directory")
		}
		dir = parent
	}
}

// TestRule_identity_06_OnlyThroughList is an accident guard, not a proof: it
// reads string literals and their + concatenations, so SQL built with
// fmt.Sprintf, += or split across variables gets past it.
func TestRule_identity_06_OnlyThroughList(t *testing.T) {
	root := findModuleRoot(t)
	allowed := map[string]bool{
		"internal/store/identities/admins.go": true,
		"internal/store/identities/store.go":  true, // INSERT only: Create inserts admin = false
		"internal/store/identities/retire.go": true, // retirement clears admin
		"internal/store/storetest/seed.go":    true, // seed helper for tests; only test packages import it
	}
	updatesRe := regexp.MustCompile(`(?i)\b(update|merge)\b`)

	fset := token.NewFileSet()
	checked := 0
	foundAdmins := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", ".local", "vendor", "testdata", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		checked++
		hits := findSQL(fset, f, writeIdentitiesAdminRe.MatchString)
		if len(hits) > 0 {
			if !allowed[rel] {
				t.Errorf("disallowed SQL write to identities.admin in %s: %v", rel, hits)
			}
			if rel == "internal/store/identities/store.go" && slices.ContainsFunc(hits, updatesRe.MatchString) {
				t.Errorf("%s may only insert identities.admin: %v", rel, hits)
			}
			if rel == "internal/store/identities/admins.go" {
				foundAdmins = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
	if checked == 0 {
		t.Fatal("AST check inspected 0 production Go files")
	}
	if !foundAdmins {
		t.Fatal("AST check did not detect expected identities.admin update in admins.go")
	}

	// Self-test against synthetic UPDATE, INSERT, and MERGE violations.
	for name, src := range map[string]string{
		"update": `package p; func f(p func(int) string) string { return "UPDATE identities SET admin = " + p(1) + " WHERE id = " + p(2) }`,
		"insert": `package p; func f(p func(int) string) string { return "INSERT INTO identities (name, kind, admin) VALUES (" + p(1) + ", 'agent', true)" }`,
		"merge":  `package p; func f(p func(int) string) string { return "MERGE INTO identities USING dual ON (id = 1) WHEN MATCHED THEN UPDATE SET admin = 1" }`,
	} {
		synthFset := token.NewFileSet()
		synthFile, err := parser.ParseFile(synthFset, name+".go", src, 0)
		if err != nil {
			t.Fatalf("parse synthetic %s: %v", name, err)
		}
		if hits := findSQL(synthFset, synthFile, writeIdentitiesAdminRe.MatchString); len(hits) == 0 {
			t.Fatalf("AST checker failed to detect synthetic %s write to identities.admin", name)
		}
	}
}
