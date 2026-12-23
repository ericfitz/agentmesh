package delivery_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Keep the two production paths explicit. Adding a writer must include a
// decision about the identity lock and delivery-45, even in the same file.
func TestSubscriptionCap_InsertSites(t *testing.T) {
	checkWriteSites(t, "subscriptions", subscriptionWrite, map[string]int{
		"store/delivery/store.go:ProvisionInbox":    1, // Only the owner's inbox, exempt.
		"store/delivery/subscriptions.go:Subscribe": 1, // Counted under the identity lock.
	})
}

func checkWriteSites(t *testing.T, table string, write *regexp.Regexp, want map[string]int) {
	t.Helper()
	checkSQLSites(t, table+" writes", func(file *ast.File) []string { return writeSites(file, table, write) }, want)
}

func checkSQLSites(t *testing.T, label string, scan func(*ast.File) []string, want map[string]int) {
	t.Helper()
	found := map[string]int{}
	root := filepath.Join("..", "..", "..")
	for _, dir := range []string{"internal", "cmd", "tools"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, name := range scan(file) {
				found[strings.TrimPrefix(filepath.ToSlash(rel), "internal/")+":"+name]++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(found, want) {
		t.Fatalf("%s %v, want %v", label, found, want)
	}
}

var subscriptionWrite = regexp.MustCompile(`(?i)\b(?:insert|merge)\s+into\s+(?:[\w"]+\.)?"?subscriptions\b`)

// Fold concatenated literals, treating each placeholder or expression as
// unknown. Check the dialect Upsert helper as well as literal SQL.
func writeSQL(expr ast.Expr) string {
	switch v := expr.(type) {
	case *ast.BasicLit:
		if v.Kind == token.STRING {
			s, _ := strconv.Unquote(v.Value)
			return s
		}
	case *ast.BinaryExpr:
		if v.Op == token.ADD {
			return writeSQL(v.X) + writeSQL(v.Y)
		}
	case *ast.ParenExpr:
		return writeSQL(v.X)
	}
	return "?"
}

func writeSites(file *ast.File, table string, write *regexp.Regexp) []string {
	var sites []string
	for _, decl := range file.Decls {
		name := "package"
		if fn, ok := decl.(*ast.FuncDecl); ok {
			name = fn.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CallExpr:
				if sel, ok := v.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Upsert" && len(v.Args) > 0 && strings.EqualFold(strings.Trim(writeSQL(v.Args[0]), `"`), table) {
					sites = append(sites, name)
					return false // The first argument already identified the table.
				}
			case *ast.BinaryExpr, *ast.BasicLit:
				sql := writeSQL(n.(ast.Expr))
				if hits := write.FindAllStringIndex(sql, -1); len(hits) > 0 {
					for range hits {
						sites = append(sites, name)
					}
					return false // Do not count nested literals of this statement twice.
				}
			}
			return true
		})
	}
	return sites
}

func TestSubscriptionCap_RecognizesWrites(t *testing.T) {
	const src = `package p
var q="INSERT " + "INTO subscriptions (id) VALUES (" + bind(1) + ")"
func newRow() { _=d.Upsert("subscriptions",nil,nil) }
func another() { _="merge Into \n app.subscriptions"; _="insert into subscriptions_archive" }
func read() { _="SELECT * FROM subscriptions" }
`
	file, err := parser.ParseFile(token.NewFileSet(), "synthetic.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(writeSites(file, "subscriptions", subscriptionWrite), ","); got != "package,newRow,another" {
		t.Fatalf("writers: %s", got)
	}
}
