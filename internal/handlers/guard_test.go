package handlers

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// The guard parses and type-checks every non-test file under internal/handlers
// and fails closed: a name it cannot resolve is a violation, not a pass. It
// proves the gate is there; Task C.9 proves each operation's refusal through
// the API.
//
// Rules (the names fixtures assert):
//
//	principal-field      a selector .Admin or .ScopeID on an access.Principal, or on a receiver whose type does not resolve
//	permission-bit       a name of access.Permissions: the type, a constant of it, or a field of that type
//	facts-literal        an access.Facts composite literal
//	facts-constructor    access.ChannelFacts or access.SessionFacts (handlers call DecideChannel and DecideSession)
//	forbidden-call       access.Effective or access.OutsideScope
//	can-see-identity     access.CanSeeIdentity outside the method of a list operation
//	unclassified-access  an access function the guard has no rule for
//	decide-missing       an exported Handlers method that never calls Decide, DecideChannel or DecideSession
//	decide-name          a decision call whose operation is not the method's own snake_case name, or is not a constant
//	decide-bare-row      access.Decide for a channel or session row (DecideChannel and DecideSession carry those)
//	decide-row-kind      DecideChannel for a row that is not a channel row, or DecideSession for one that is not a session row
//	decide-discarded     the first decision's result is not assigned to a variable
//	decide-ungated       the first decision is not tested by an if that returns before the method's first write
const (
	modPath    = "github.com/ericfitz/agentmesh"
	accessPath = modPath + "/internal/access"
)

// exemptPackages are directories under internal/handlers the guard skips, by
// exact name. handlerstest is the HTTP tests' stub: it reads Principal.Admin
// to answer whoami and is linked only into tests.
var exemptPackages = []string{"handlerstest"}

// What a handler package may call in internal/access. Anything else exported
// as a function is unclassified and fails.
var (
	allowedAccessFuncs = []string{"Decide", "DecideChannel", "DecideSession", "FilterChannel", "MayRead", "ServerFacts", "CreationFacts", "ClientUpdateFacts", "RevocationFacts", "WithPrincipal", "PrincipalFrom"}
	factsConstructors  = []string{"ChannelFacts", "SessionFacts"}
	forbiddenFuncs     = []string{"Effective", "OutsideScope"}
	listOnlyFuncs      = []string{"CanSeeIdentity"}
	permissionNames    = []string{"Read", "Write", "Admin", "Relay", "Permissions"}
	decisionFuncs      = []string{"Decide", "DecideChannel", "DecideSession"}
)

type violation struct{ rule, where, msg string }

func (v violation) String() string { return v.where + ": " + v.rule + ": " + v.msg }

var (
	exportOnce sync.Once
	exportMap  map[string]string
	exportErr  error
)

// exportData maps import paths to compiled export data files, from the go
// tool, for the packages fixtures and handlers import.
func exportData(t *testing.T) map[string]string {
	t.Helper()
	exportOnce.Do(func() {
		cmd := exec.CommandContext(t.Context(), "go", "list", "-export", "-deps", "-f", "{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}",
			"./internal/handlers/...", "./internal/access", "./internal/api", "./internal/problem", "./internal/store/ports")
		cmd.Dir = filepath.Join("..", "..")
		out, err := cmd.Output()
		if err != nil {
			exportErr = fmt.Errorf("go list -export: %w", err)
			return
		}
		exportMap = map[string]string{}
		sc := bufio.NewScanner(strings.NewReader(string(out)))
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if p, f, ok := strings.Cut(sc.Text(), "="); ok {
				exportMap[p] = f
			}
		}
	})
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	return exportMap
}

func newImporter(t *testing.T, fset *token.FileSet) types.Importer {
	exports := exportData(t)
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		f, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("guard: no export data for %s", path)
		}
		return os.Open(f) //nolint:gosec // a path the go tool printed
	})
}

// checkDir parses and type-checks the non-test files of one directory as one
// package and returns the violations and the type errors.
func checkDir(t *testing.T, dir string) (vs []violation, typeErrs []error, files int) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var parsed []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		parsed = append(parsed, f)
	}
	if len(parsed) == 0 {
		return nil, nil, 0
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	conf := types.Config{Importer: newImporter(t, fset), Error: func(err error) { typeErrs = append(typeErrs, err) }}
	_, _ = conf.Check(parsed[0].Name.Name, fset, parsed, info)
	g := &guard{fset: fset, info: info}
	for _, f := range parsed {
		g.file(f)
	}
	return g.vs, typeErrs, len(parsed)
}

type guard struct {
	fset *token.FileSet
	info *types.Info
	vs   []violation
	fn   *ast.FuncDecl // the function being walked
}

func (g *guard) add(n ast.Node, rule, format string, args ...any) {
	g.vs = append(g.vs, violation{rule: rule, where: g.fset.Position(n.Pos()).String(), msg: fmt.Sprintf(format, args...)})
}

// isAccessPkg reports whether e names the internal/access package.
func (g *guard) isAccessPkg(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	pn, ok := g.info.Uses[id].(*types.PkgName)
	return ok && pn.Imported().Path() == accessPath
}

func isNamed(t types.Type, pkg, name string) bool {
	for {
		p, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

func (g *guard) file(f *ast.File) {
	for _, imp := range f.Imports {
		if imp.Name != nil && imp.Name.Name == "." && strings.Trim(imp.Path.Value, `"`) == accessPath {
			g.add(imp, "unclassified-access", "dot-import of internal/access hides its names from the guard")
		}
	}
	// Every selector, in every declaration.
	g.fn = nil
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			g.fn = n
		case *ast.GenDecl:
			g.fn = nil
		case *ast.SelectorExpr:
			g.selector(n)
		case *ast.CompositeLit:
			if tv, ok := g.info.Types[n]; ok && isNamed(tv.Type, accessPath, "Facts") {
				g.add(n, "facts-literal", "an access.Facts literal")
			} else if se, ok := n.Type.(*ast.SelectorExpr); ok && g.isAccessPkg(se.X) && se.Sel.Name == "Facts" {
				g.add(n, "facts-literal", "an access.Facts literal")
			}
		}
		return true
	})
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil && fd.Recv != nil && fd.Name.IsExported() && isHandlersRecv(fd) {
			g.method(fd)
		}
	}
}

func isHandlersRecv(fd *ast.FuncDecl) bool {
	if len(fd.Recv.List) != 1 {
		return false
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == "Handlers"
}

func (g *guard) selector(se *ast.SelectorExpr) {
	name := se.Sel.Name
	if g.isAccessPkg(se.X) {
		switch {
		case slices.Contains(factsConstructors, name):
			g.add(se, "facts-constructor", "access.%s: handlers call DecideChannel and DecideSession", name)
		case slices.Contains(forbiddenFuncs, name):
			g.add(se, "forbidden-call", "access.%s", name)
		case slices.Contains(listOnlyFuncs, name):
			if g.fn == nil || g.fn.Recv == nil || !strings.HasPrefix(g.fn.Name.Name, "List") {
				g.add(se, "can-see-identity", "access.%s outside a list operation", name)
			}
		case slices.Contains(permissionNames, name):
			g.add(se, "permission-bit", "access.%s", name)
		default:
			if _, isFunc := g.info.Uses[se.Sel].(*types.Func); isFunc && !slices.Contains(allowedAccessFuncs, name) {
				g.add(se, "unclassified-access", "access.%s has no guard rule", name)
			}
		}
		return
	}
	sel := g.info.Selections[se]
	if name == "Admin" || name == "ScopeID" {
		switch {
		case sel != nil && isNamed(sel.Recv(), accessPath, "Principal"):
			g.add(se, "principal-field", "%s of an access.Principal", name)
		case sel == nil && !g.isPkgIdent(se.X):
			g.add(se, "principal-field", "%s on a receiver whose type does not resolve", name)
		}
		return
	}
	if sel != nil && sel.Kind() == types.FieldVal && isNamed(sel.Obj().Type(), accessPath, "Permissions") {
		g.add(se, "permission-bit", "the field %s holds access.Permissions", name)
	}
}

func (g *guard) isPkgIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	_, ok = g.info.Uses[id].(*types.PkgName)
	return ok
}

// rowKind probes the access table through the package's own entry points:
// DecideChannel and DecideSession with no principal answer without error only
// for rows of their own kind.
func rowKind(op string) string {
	if _, err := access.DecideChannel(nil, op, access.ChannelView{}, nil, false, access.Settings{}); err == nil {
		return "channel"
	}
	if _, err := access.DecideSession(nil, op, access.SessionView{}); err == nil {
		return "session"
	}
	return "other"
}

func (g *guard) method(fd *ast.FuncDecl) {
	own := opmeta.SnakeName(strings.ToLower(fd.Name.Name[:1]) + fd.Name.Name[1:])
	var decisions []*ast.CallExpr
	assigned := map[*ast.CallExpr]*ast.AssignStmt{}
	var writes []token.Pos
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Rhs) == 1 {
				if c, ok := n.Rhs[0].(*ast.CallExpr); ok {
					assigned[c] = n
				}
			}
		case *ast.CallExpr:
			if se, ok := n.Fun.(*ast.SelectorExpr); ok && g.isAccessPkg(se.X) && slices.Contains(decisionFuncs, se.Sel.Name) {
				decisions = append(decisions, n)
			}
			if g.isWrite(n) {
				writes = append(writes, n.Pos())
			}
		}
		return true
	})
	if len(decisions) == 0 {
		g.add(fd, "decide-missing", "%s never calls Decide, DecideChannel or DecideSession", fd.Name.Name)
		return
	}
	for _, c := range decisions {
		fn := c.Fun.(*ast.SelectorExpr).Sel.Name
		op, ok := g.constString(c.Args, 1)
		switch {
		case !ok:
			g.add(c, "decide-name", "the operation passed to %s is not a constant string", fn)
			continue
		case op != own:
			g.add(c, "decide-name", "%s decides %q, want its own name %q", fd.Name.Name, op, own)
			continue
		}
		switch kind := rowKind(op); {
		case fn == "Decide" && kind != "other":
			g.add(c, "decide-bare-row", "access.Decide for the %s row %s: use DecideChannel or DecideSession", kind, op)
		case fn == "DecideChannel" && kind != "channel", fn == "DecideSession" && kind != "session":
			g.add(c, "decide-row-kind", "%s for %s, a %s row", fn, op, kind)
		}
	}
	first := decisions[0]
	as := assigned[first]
	if as == nil || len(as.Lhs) == 0 {
		g.add(first, "decide-discarded", "the first decision's result is not assigned")
		return
	}
	id, ok := as.Lhs[0].(*ast.Ident)
	if !ok || id.Name == "_" {
		g.add(first, "decide-discarded", "the first decision's result is discarded")
		return
	}
	var gate ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		is, ok := n.(*ast.IfStmt)
		if !ok || gate != nil || is.Pos() < as.End() {
			return gate == nil
		}
		if mentions(is.Cond, id.Name) && returns(is.Body) {
			gate = is
		}
		return gate == nil
	})
	if gate == nil {
		g.add(first, "decide-ungated", "no if statement that returns tests the result %s", id.Name)
		return
	}
	if len(writes) > 0 && gate.End() > slices.Min(writes) {
		g.add(gate, "decide-ungated", "the decision is tested after the method's first write (%s)", g.fset.Position(slices.Min(writes)))
	}
}

func (g *guard) constString(args []ast.Expr, i int) (string, bool) {
	if i >= len(args) {
		return "", false
	}
	if tv, ok := g.info.Types[args[i]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value), true
	}
	return "", false
}

func mentions(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

func returns(b *ast.BlockStmt) bool {
	for _, s := range b.List {
		if _, ok := s.(*ast.ReturnStmt); ok {
			return true
		}
	}
	return false
}

// isWrite reports a call that may write: kit.LockCaller, a call to Run on an
// idempotency seam, InTx or InSerializableTx, or any function that takes a
// *sql.Tx.
func (g *guard) isWrite(c *ast.CallExpr) bool {
	name := ""
	switch f := c.Fun.(type) {
	case *ast.SelectorExpr:
		name = f.Sel.Name
		if name == "Run" {
			if tv, ok := g.info.Types[f.X]; ok && isNamed(tv.Type, modPath+"/internal/store/ports", "Idempotency") {
				return true
			}
			if x, ok := f.X.(*ast.SelectorExpr); ok && x.Sel.Name == "Idem" {
				return true
			}
		}
	case *ast.Ident:
		name = f.Name
	}
	if name == "LockCaller" || name == "InTx" || name == "InSerializableTx" {
		return true
	}
	if tv, ok := g.info.Types[c.Fun]; ok {
		if sig, ok := tv.Type.(*types.Signature); ok {
			for v := range sig.Params().Variables() {
				if p, ok := v.Type().(*types.Pointer); ok && isNamed(p.Elem(), "database/sql", "Tx") {
					return true
				}
			}
		}
	}
	return false
}

func rules(vs []violation) []string {
	set := map[string]bool{}
	for _, v := range vs {
		set[v.rule] = true
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// Every non-test file under internal/handlers obeys the rules, except the
// exempt packages.
func TestHandlers_Guard(t *testing.T) {
	var dirs []string
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if d.Name() == "testdata" || (path != "." && slices.Contains(exemptPackages, d.Name())) {
			return filepath.SkipDir
		}
		dirs = append(dirs, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, dir := range dirs {
		vs, _, n := checkDir(t, dir)
		total += n
		for _, v := range vs {
			t.Errorf("%s", v)
		}
	}
	if total < 5 {
		t.Errorf("the guard looked at %d files: the walk is broken", total)
	}
	for _, name := range exemptPackages {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("exempt package %s: %v", name, err)
		}
	}
}

// The fixtures each break one rule and the guard names it; the one written as
// the real handlers are passes. A fixture must also type-check, so it fails
// for its rule and not for a typo.
func TestHandlers_Guard_Fixtures(t *testing.T) {
	want := map[string]string{
		"principal_admin":         "principal-field",
		"principal_scope":         "principal-field",
		"decide_wrong_name":       "decide-name",
		"decide_non_constant":     "decide-name",
		"decide_missing":          "decide-missing",
		"decide_discarded":        "decide-discarded",
		"decide_untested":         "decide-ungated",
		"decide_after_lock":       "decide-ungated",
		"facts_channel":           "facts-constructor",
		"facts_session":           "facts-constructor",
		"facts_literal":           "facts-literal",
		"bare_decide_channel":     "decide-bare-row",
		"bare_decide_session":     "decide-bare-row",
		"effective":               "forbidden-call",
		"outside_scope":           "forbidden-call",
		"can_see_outside_list":    "can-see-identity",
		"permission_bit":          "permission-bit",
		"permission_field":        "permission-bit",
		"channel_op_on_session":   "decide-row-kind",
		"pass":                    "",
		"pass_list_and_open_rows": "",
	}
	entries, err := os.ReadDir(filepath.Join("testdata", "guard"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Name()] = true
		rule, ok := want[e.Name()]
		if !ok {
			t.Errorf("fixture %s has no expected rule", e.Name())
			continue
		}
		vs, typeErrs, n := checkDir(t, filepath.Join("testdata", "guard", e.Name()))
		if n == 0 {
			t.Errorf("%s: no files", e.Name())
		}
		for _, te := range typeErrs {
			t.Errorf("%s: type error: %v", e.Name(), te)
		}
		got := rules(vs)
		switch {
		case rule == "" && len(got) != 0:
			t.Errorf("%s must pass: %v", e.Name(), vs)
		case rule != "" && !slices.Equal(got, []string{rule}):
			t.Errorf("%s: rules %v, want only %s (%v)", e.Name(), got, rule, vs)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("fixture %s is missing", name)
		}
	}
}

// Every function internal/access exports is classified, so a new one is a
// decision and not a silent pass.
func TestHandlers_Guard_AccessFuncsClassified(t *testing.T) {
	fset := token.NewFileSet()
	pkg, err := newImporter(t, fset).Import(accessPath)
	if err != nil {
		t.Fatal(err)
	}
	classified := slices.Concat(allowedAccessFuncs, factsConstructors, forbiddenFuncs, listOnlyFuncs)
	for _, n := range pkg.Scope().Names() {
		if _, ok := pkg.Scope().Lookup(n).(*types.Func); ok && token.IsExported(n) && !slices.Contains(classified, n) {
			t.Errorf("access.%s is not classified by the guard", n)
		}
	}
	for _, n := range classified {
		if pkg.Scope().Lookup(n) == nil {
			t.Errorf("the guard classifies access.%s, which does not exist", n)
		}
	}
}
