// Command affected decides what `make check` runs for a set of changed files,
// so a change never runs a test it cannot affect (ADR 0007, amended
// 2026-12-30):
//
//	CHANGED="<paths>" go run ./tools/affected --store "<patterns>" --api "<patterns>"
//
// It prints one word per decision, for make to filter:
//
//	step:<name>       a step to run: generate-check, unit, vuln, store-test, api-test, cats, image,
//	                  store-test-oracle (the same store packages on Oracle: SQL dialect code changed)
//	unit:<package>    a package whose unit tests run
//	store:<package>   a package of the store suite to run
//	api:<package>     a package of the API suite to run
//	catsop:<id>       an operation CATS fuzzes; none means every operation
//
// The rules, in order:
//
//  1. Documentation (docs/, *.md, LICENSE, .gitignore) and the CI workflow
//     select nothing: lint always runs and covers them.
//  2. A file inside a Go package's directory (embedded files and testdata
//     too: another package's tests may read them) changes that package. A
//     test package runs when it or a package it imports, directly or not,
//     changed. A _test.go file changes only
//     its own package's tests: nothing imports it.
//  3. A test package that reads Go source (its tests import go/ast or
//     go/parser: the guard tests that scan the module) runs for every
//     change to a .go file, wherever it is.
//  4. An area's API tests (internal/apitest/<area>, beside
//     internal/handlers/<area>) run when the change is in what that area's
//     handlers import, in the tests themselves, or in shared code: what
//     the HTTP chain (internal/httpserver) imports, and what no single
//     area owns (the wiring, the configuration, the harness). Code that
//     only another area's handlers import does not run them. The other API
//     packages (cross-cutting rules, the server command) run for every
//     change to the server.
//  5. CATS runs when code of the server binary changed, and fuzzes only the
//     operations of the areas the change reaches, or every operation when
//     the change is in shared code, the contract or the CATS files.
//  6. A path in the table infra (infrastructure files, the tools and scripts
//     the gates run, SQL dialect code) selects the suites it feeds, beside
//     what its package selects. An unnamed script selects the three database
//     suites; any other unnamed path outside every package selects everything.
//
// make release-check runs everything whatever changed: it is the net under
// rule 4, which cannot see one area reaching another through an interface.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const module = "github.com/ericfitz/agentmesh"

type pkg struct {
	ImportPath, Dir                    string
	GoFiles                            []string
	Imports, TestImports, XTestImports []string
	TestGoFiles, XTestGoFiles          []string
}

// graph is the module's packages under one set of build tags.
type graph map[string]*pkg

// infra maps a path pattern to what it selects, beside what the file's
// package does. A pattern ending in / covers the directory; any other is a
// path.Match glob of the whole path. The first match wins.
var infra = []struct {
	pattern string
	selects []string
}{
	{"docs/", nil}, {"LICENSE", nil}, {".gitignore", nil}, {".github/", nil},
	{"tools.mod", []string{"generate-check", "vuln"}}, {"tools.sum", []string{"generate-check", "vuln"}},
	{"api/openapi.yaml", []string{"generate-check", "cats"}}, {"api/oapi-codegen.yaml", []string{"generate-check"}},
	{"api/vacuum-ruleset.yaml", nil},
	{"api/cats*", []string{"cats"}}, {"scripts/cats*", []string{"cats"}},
	{"scripts/generate-check.sh", []string{"generate-check"}},
	{"deploy/Dockerfile", []string{"image"}}, {".dockerignore", []string{"image"}},
	{"deploy/compose.yaml", []string{"store", "api", "cats"}},
	{"scripts/api-test-dispatch.sh", []string{"api"}},
	{"Makefile", []string{"unit", "store", "api", "cats"}},
	// Scripts no step of make check runs: lint covers them.
	{"scripts/release-check.sh", nil}, {"scripts/unit-linux.sh", nil}, {"scripts/dev-up.sh", nil},
	{"scripts/dev-up-smoke.sh", nil}, {"scripts/dev-down.sh", nil}, {"scripts/local-tls.sh", nil},
	{"scripts/provision-test-adb.sh", nil}, {"scripts/public-scan.sh", nil},
	{"scripts/docker-endpoint.sh", []string{"store", "api", "cats", "image"}},
	{"scripts/lib/pg-target.sh", []string{"store", "api", "cats", "image"}},
	{"scripts/check-base.sh", nil},
	// Every other script feeds the database suites (dev-db.sh, db-reset.sh,
	// with-keys.sh, test-preflight.sh, sentinel-scan.sh, check-tools.sh,
	// steps.sh, lib/).
	{"scripts/", []string{"store", "api", "cats"}},
	// The commands the gates run.
	{"tools/catsrun/", []string{"cats"}},
	{"tools/pgscram/", []string{"store", "api", "cats"}},
	{"tools/dbreset/", []string{"store", "api", "cats"}},
	{"tools/adbsetup/", []string{"store"}},
	{"tools/shardtest/", []string{"unit", "store", "api"}},
	{"tools/affected/", []string{"everything"}},
	// Code with a gate of its own; oracle: SQL dialect code, whose affected
	// store packages also run on Oracle.
	{"internal/api/", []string{"generate-check"}},
	{"internal/store/ora/", []string{"oracle"}}, {"internal/store/pg/", []string{"oracle"}},
	{"internal/store/dialect/", []string{"oracle"}}, {"internal/store/dialect*", []string{"oracle"}},
	{"internal/store/schema/", []string{"oracle"}}, {"internal/words/", []string{"oracle"}},
}

func main() {
	storePatterns := flag.String("store", "", "the store suite's package patterns")
	apiPatterns := flag.String("api", "", "the API suite's package patterns")
	flag.Parse()
	if *storePatterns == "" || *apiPatterns == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, `usage: CHANGED="<paths>" affected --store "<patterns>" --api "<patterns>"`)
		os.Exit(2)
	}
	if err := run(strings.Fields(os.Getenv("CHANGED")), strings.Fields(*storePatterns), strings.Fields(*apiPatterns)); err != nil {
		fmt.Fprintln(os.Stderr, "affected:", err)
		os.Exit(1)
	}
}

func run(changed, storePatterns, apiPatterns []string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	unit, err := load(root, "", "./...")
	if err != nil {
		return err
	}
	// One graph for both database suites; a pattern only picks names from it.
	const suiteTags = "store,apitest"
	all, err := load(root, suiteTags, "./...")
	if err != nil {
		return err
	}
	storeSuite, err := load(root, suiteTags, storePatterns...)
	if err != nil {
		return err
	}
	apiSuite, err := load(root, suiteTags, apiPatterns...)
	if err != nil {
		return err
	}

	// What changed: packages, and what the infrastructure files select.
	pkgs := map[string]bool{} // import paths whose code changed
	self := map[string]bool{} // import paths whose tests alone changed
	selects := map[string]bool{}
	goChanged := false
	for _, file := range changed {
		file = path.Clean(filepath.ToSlash(file))
		goChanged = goChanged || strings.HasSuffix(file, ".go")
		if strings.HasSuffix(file, ".md") {
			continue
		}
		known := false
		for _, row := range infra {
			match, _ := path.Match(row.pattern, file)
			if match || (strings.HasSuffix(row.pattern, "/") && strings.HasPrefix(file, row.pattern)) {
				for _, s := range row.selects {
					selects[s] = true
				}
				known = true
				break
			}
		}
		switch p := all.owner(root, file); {
		case p != "" && strings.HasSuffix(file, "_test.go"):
			self[p] = true
		case p != "":
			pkgs[p] = true
		case !known:
			selects["everything"] = true
		}
	}
	everything := selects["everything"]
	var out []string
	step := func(name string) { out = append(out, "step:"+name) }

	// Unit tests: by the import graph.
	var units []string
	for name, p := range unit {
		if len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 && (everything || selects["unit"] || self[name] || (goChanged && scans(p)) || unit.reaches(p, pkgs)) {
			units = append(units, name)
		}
	}
	// The store suite: by the import graph.
	var stores []string
	for name, p := range storeSuite {
		if len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 && (everything || selects["store"] || self[name] || (goChanged && scans(p)) || all.reaches(p, pkgs)) {
			stores = append(stores, name)
		}
	}
	// The API suite: by area.
	chainPkg := all[module+"/internal/httpserver"]
	if chainPkg == nil {
		return fmt.Errorf("no package %s/internal/httpserver", module)
	}
	chain := all.closure(chainPkg.Imports) // the HTTP chain: shared by every area
	chain[chainPkg.ImportPath] = true
	areas := map[string]map[string]bool{} // area: its handlers and what they import
	owned := map[string]bool{}            // what some area's handlers import outside the chain
	for name := range apiSuite {
		area, ok := strings.CutPrefix(name, module+"/internal/apitest/")
		handlers := all[module+"/internal/handlers/"+area]
		if !ok || handlers == nil {
			continue
		}
		areas[area] = all.closure(handlers.Imports)
		areas[area][handlers.ImportPath] = true
		for p := range areas[area] {
			owned[p] = !chain[p]
		}
	}
	var apis []string
	for name, p := range apiSuite {
		if len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 {
			continue
		}
		run := everything || selects["api"] || self[name]
		area := strings.TrimPrefix(name, module+"/internal/apitest/")
		if deps, ok := areas[area]; ok {
			for c := range pkgs {
				// Shared code is what the tests reach that no area owns.
				shared := !owned[c] && all.reaches(p, map[string]bool{c: true})
				run = run || deps[c] || shared
			}
		} else {
			run = run || all.reaches(p, pkgs)
		}
		if run {
			apis = append(apis, name)
		}
	}

	// CATS: when the server binary's code changed, for the operations of the
	// areas the change reaches.
	server := all[module+"/cmd/agentmesh-server"]
	if server == nil {
		return fmt.Errorf("no package %s/cmd/agentmesh-server", module)
	}
	binary := all.closure(server.Imports)
	binary[server.ImportPath] = true
	cats, allOps := everything || selects["cats"], everything || selects["cats"]
	ops := map[string]bool{}
	for c := range pkgs {
		if !binary[c] {
			continue
		}
		cats = true
		reached := 0
		for area, deps := range areas {
			if !deps[c] {
				continue
			}
			reached++
			ids, err := implemented(all[module+"/internal/handlers/"+area])
			if err != nil {
				return err
			}
			for _, id := range ids {
				ops[id] = true
			}
		}
		// Code of the chain, of every area, or of none, is shared: every operation.
		allOps = allOps || reached == 0 || reached == len(areas) || chain[c]
	}

	code := len(pkgs) > 0 || everything
	if selects["generate-check"] || everything {
		step("generate-check")
	}
	if len(units) > 0 {
		step("unit")
	}
	if code || selects["vuln"] {
		step("vuln")
	}
	if len(stores) > 0 {
		step("store-test")
		if selects["oracle"] {
			step("store-test-oracle")
		}
	}
	if len(apis) > 0 {
		step("api-test")
	}
	if cats {
		step("cats")
	}
	if selects["image"] || everything {
		step("image")
	}
	rel := func(kind string, names []string) {
		sort.Strings(names)
		for _, n := range names {
			out = append(out, kind+":./"+strings.TrimPrefix(n, module+"/"))
		}
	}
	rel("unit", units)
	rel("store", stores)
	rel("api", apis)
	if cats && !allOps {
		ids := make([]string, 0, len(ops))
		for id := range ops {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			out = append(out, "catsop:"+id)
		}
	}
	fmt.Println(strings.Join(out, " "))
	return nil
}

// load lists the module's packages matching patterns under tags.
func load(root, tags string, patterns ...string) (graph, error) {
	cmd := exec.CommandContext(context.Background(), "go", append([]string{"list", "-tags=" + tags, "-json=ImportPath,Dir,GoFiles,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles"}, patterns...)...) //nolint:gosec // the tags are this file's constants, the patterns the Makefile's
	cmd.Dir, cmd.Stderr = root, os.Stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	g := graph{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	for dec.More() {
		p := &pkg{}
		if err := dec.Decode(p); err != nil {
			return nil, err
		}
		g[p.ImportPath] = p
	}
	return g, nil
}

// owner is the package whose directory holds file: the deepest one.
func (g graph) owner(root, file string) string {
	best, depth := "", -1
	for name, p := range g {
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if (file == rel || strings.HasPrefix(file, rel+"/")) && len(rel) > depth {
			best, depth = name, len(rel)
		}
	}
	return best
}

// closure is every package of the module that from imports, directly or not.
func (g graph) closure(from []string) map[string]bool {
	seen := map[string]bool{}
	var walk func([]string)
	walk = func(names []string) {
		for _, n := range names {
			if p := g[n]; p != nil && !seen[n] {
				seen[n] = true
				walk(p.Imports)
			}
		}
	}
	walk(from)
	return seen
}

// reaches reports whether p's tests can see a package of set: p itself, or
// one it or its test files import, directly or not.
func (g graph) reaches(p *pkg, set map[string]bool) bool {
	if len(set) == 0 {
		return false
	}
	if set[p.ImportPath] {
		return true
	}
	for dep := range g.closure(slices.Concat(p.Imports, p.TestImports, p.XTestImports)) {
		if set[dep] {
			return true
		}
	}
	return false
}

// scans reports whether p's tests read Go source.
func scans(p *pkg) bool {
	return slices.ContainsFunc(slices.Concat(p.TestImports, p.XTestImports), func(i string) bool {
		return i == "go/ast" || i == "go/parser" || i == "golang.org/x/tools/go/packages"
	})
}

// implemented reads the operationIds of a handlers package: the strings of
// its Implemented variable.
func implemented(p *pkg) ([]string, error) {
	var ids []string
	for _, name := range p.GoFiles {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "Implemented" || len(spec.Values) != 1 {
				return true
			}
			ast.Inspect(spec.Values[0], func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil {
						ids = append(ids, s)
					}
				}
				return true
			})
			return false
		})
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%s: no Implemented operations found", p.Dir)
	}
	return ids, nil
}
