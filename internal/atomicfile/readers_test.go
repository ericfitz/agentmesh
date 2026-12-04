package atomicfile

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestReadersGoThroughAtomicfile fails when a package that writes through
// atomicfile reads one of its files with os.ReadFile or os.Open (issue #58).
// The scan sees only the literal call forms os.ReadFile( and os.Open(: an
// os.OpenFile(path, os.O_RDONLY, 0), a function value (Read: os.ReadFile) or an
// aliased import of os is not counted.
func TestReadersGoThroughAtomicfile(t *testing.T) {
	stay := map[string]int{
		// The .lock file, opened read-only when the directory is not writable.
		"../trust/store.go os.Open": 1,
		// internal/cli: none of these reads a file atomicfile.Write replaces.
		// .gitignore, which config edits in place.
		"../cli/config.go os.ReadFile": 1,
		// Harness configuration files (hooks JSON, Codex TOML, the grok check) that the
		// harness owns and the installer rewrites whole.
		"../cli/install.go os.ReadFile": 4,
		// uninstall reads the same harness-owned hooks files, once.
		"../cli/uninstall.go os.ReadFile": 1,
		// Diagnostic log files are written by lumberjack, never replaced through
		// atomicfile.Write, so the Windows rename retry does not apply.
		"../cli/logs.go os.ReadFile": 1,
		"../cli/logs.go os.Open":     1,
		// internal/deploy/ca.go: a CSR or certificate file the operator names.
		"../deploy/ca.go os.ReadFile": 1,
	}
	dirs := []string{"../profile", "../repoconfig", "../auth/keys", "../credential", "../pki/rootca", "../sessionstate", "../trust", "../cli", "../deploy"}
	found := map[string]int{}
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			n++
			path := dir + "/" + name
			file, err := parser.ParseFile(token.NewFileSet(), filepath.FromSlash(path), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(nd ast.Node) bool {
				call, ok := nd.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if ok && id.Name == "os" && (sel.Sel.Name == "ReadFile" || sel.Sel.Name == "Open") {
					found[path+" os."+sel.Sel.Name]++
				}
				return true
			})
		}
		if n == 0 {
			t.Fatalf("%s: no Go file found", dir)
		}
	}
	var keys []string
	for k := range found {
		keys = append(keys, k)
	}
	for k := range stay {
		if _, ok := found[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		switch got, want := found[k], stay[k]; {
		case got > want:
			t.Errorf("%s: %d found, %d allowed: read through atomicfile.Read or Open, or add the site with its reason", k, got, want)
		case got < want:
			t.Errorf("%s: stale table entry (%d found, want %d)", k, got, want)
		}
	}
}
