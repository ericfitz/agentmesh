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
// place: an UPDATE or MERGE of either, or an upsert helper's table argument
// (checked separately). Case is ignored; any whitespace may separate the
// words, and "?" stands for a part of the text that is not a literal.
var writes = regexp.MustCompile(`(?is)\b(update|merge\s+into)\s+(only\s+)?"?(messages|message_metadata)\b`)

// violations returns the places of src (a Go source file) that build SQL
// changing a message row in place: every string literal, every concatenation
// of literals (a non-literal part reads as "?"), and every call of a method
// named Upsert whose first argument is one of the two tables.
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
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Upsert" && len(n.Args) > 0 {
				if tbl := strings.Trim(fold(n.Args[0]), `"`); tbl == "messages" || tbl == "message_metadata" {
					report(n, "Upsert of a message table")
				}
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

// TestRule_message_03_CheckerSeesUpdates: the check above fails on each way
// a source can write an update, and passes on reads and inserts.
func TestRule_message_03_CheckerSeesUpdates(t *testing.T) {
	bad := map[string]string{
		"literal":        "package p\nvar q = \"UPDATE messages SET content = 'x'\"\n",
		"lower case":     "package p\nvar q = \"update  messages set redacted = 1\"\n",
		"concatenated":   "package p\nvar q = \"UPDATE \" + \"messages SET x = 1\"\n",
		"raw string":     "package p\nvar q = `UPDATE\n\tmessages SET x = 1`\n",
		"metadata":       "package p\nvar q = \"UPDATE message_metadata SET meta_value = ''\"\n",
		"merge":          "package p\nvar q = \"MERGE INTO messages m USING dual ON (1=1)\"\n",
		"upsert":         "package p\nfunc f(d D) { d.Upsert(\"messages\", nil, nil) }\n",
		"upsert (const)": "package p\nfunc f(d D) { _ = d.Upsert(\"message_metadata\", nil, nil) }\n",
	}
	for name, src := range bad {
		if len(violations(t, name+".go", src)) == 0 {
			t.Errorf("%s: not detected", name)
		}
	}
	good := map[string]string{
		"select":        "package p\nvar q = \"SELECT seq FROM messages WHERE seq = 1\"\n",
		"insert":        "package p\nvar q = \"INSERT INTO messages (seq) VALUES (1)\"\n",
		"other table":   "package p\nvar q = \"UPDATE counters SET value = 1\"\n",
		"similar name":  "package p\nvar q = \"UPDATE messages_archive SET x = 1\"\n",
		"upsert other":  "package p\nfunc f(d D) { d.Upsert(\"counters\", nil, nil) }\n",
		"comment only":  "package p\n// UPDATE messages is never issued\nvar x = 1\n",
		"select update": "package p\nvar q = \"SELECT 1 FROM messages FOR UPDATE\"\n",
	}
	for name, src := range good {
		if v := violations(t, name+".go", src); len(v) != 0 {
			t.Errorf("%s: flagged: %v", name, v)
		}
	}
}
