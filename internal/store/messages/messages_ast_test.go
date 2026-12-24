package messages_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// writes matches SQL that changes the messages or message_metadata table in
// place: an UPDATE or MERGE of either. Case is ignored; any whitespace may
// separate the words, and "?" stands for a part of the text that is not a
// literal.
var writes = regexp.MustCompile(`(?is)\b(update|merge\s+into)\s+(only\s+)?"?(messages|message_metadata)\b`)

// violations returns the places of src (a Go source file) that build SQL
// changing a message row in place: every string literal and every concatenation
// of literals (a non-literal part reads as "?").
func violations(t *testing.T, name string, src any) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	report := func(n ast.Node, why string) {
		out = append(out, fset.Position(n.Pos()).String()+": "+why)
	}
	var fold func(e ast.Expr) string
	fold = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				if s, err := strconv.Unquote(e.Value); err == nil {
					return s
				}
			}
			return "?"
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				return fold(e.X) + fold(e.Y)
			}
		case *ast.ParenExpr:
			return fold(e.X)
		}
		return "?"
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr:
			if n.Op == token.ADD && writes.MatchString(fold(n)) {
				report(n, "SQL that updates a message")
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && writes.MatchString(fold(n)) {
				report(n, "SQL that updates a message")
			}
		}
		return true
	})
	return out
}

// TestRule_message_03_NoUpdatePath: no SQL of the package updates messages
// (message-03; redaction, message-34, lands with its own task and rule).
func TestRule_message_03_NoUpdatePath(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f) //nolint:gosec // f comes from a glob of this directory
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, v := range violations(t, f, src) {
			t.Error(v)
		}
	}
	if checked < 2 {
		t.Fatalf("checked %d source files, want store.go and history.go at least", checked)
	}
}
