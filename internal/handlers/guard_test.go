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
	"reflect"
	"runtime"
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
//	principal-field      a selector .Admin or .ScopeID that resolves to access.Principal's field (embedding included), or on a
//	                     receiver whose type does not resolve
//	permission-bit       a name of access.Permissions: the type, a constant of it, a field of that type, a key of a composite
//	                     literal that names such a field, or an unkeyed access.Entry literal
//	facts-literal        an access.Facts composite literal
//	facts-constructor    access.ChannelFacts or access.SessionFacts (handlers call DecideChannel and DecideSession)
//	forbidden-call       access.Effective or access.OutsideScope
//	can-see-identity     access.CanSeeIdentity outside the method of a list operation
//	unclassified-access  an access function the guard has no rule for
//	decide-missing       an exported method that is an operation of api.StrictServerInterface (by name, on any receiver type)
//	                     or any exported method of a type named Handlers, that never calls Decide, DecideChannel or DecideSession
//	decide-name          a decision call whose operation is not the method's own snake_case name, or is not a constant
//	decide-bare-row      access.Decide for a channel or session row (DecideChannel and DecideSession carry those)
//	decide-row-kind      DecideChannel for a row that is not a channel row, or DecideSession for one that is not a session row
//	decide-discarded     the first decision's result is not assigned to a variable
//	decide-ungated       the first decision is not tested by an if that returns before the method's first write, or the
//	                     test is not "!x.Allowed" (alone, or or-ed with error tests)
//	view-literal         a composite literal of access.Principal, access.Decision or an access view type
//	principal-convert    a conversion to or from access.Principal
//	forbidden-import     reflect or unsafe in a non-test handler file
//	lock-unrevalidated   a kit.LockCaller call whose returned principal no later gated decision uses
const (
	modPath    = "github.com/ericfitz/agentmesh"
	accessPath = modPath + "/internal/access"
)

// exemptPackages are directories under internal/handlers the guard skips, by
// exact path relative to internal/handlers. handlerstest is the HTTP tests' stub: it reads Principal.Admin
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
	// viewTypes are the access types a handler never builds: it receives them
	// from the stores and from kit.
	viewTypes = []string{"Principal", "Decision", "IdentityView", "ChannelView", "SessionView", "RegTokenView", "ServerTokenView"}
	// trustedBuilders are the directories (relative to internal/handlers) that
	// build Principals and views: kit makes the principal from the context and
	// from a locked row.
	trustedBuilders = []string{"kit"}
	// forbiddenImports are packages a non-test handler file never imports.
	forbiddenImports = []string{"reflect", "unsafe"}
	// noDecision are operations that touch nothing and decide nothing.
	noDecision = []string{"GetLiveness"}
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
	g := &guard{fset: fset, info: info, ops: operationNames(t), builder: slices.Contains(trustedBuilders, filepath.ToSlash(dir))}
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
	ops  map[string]bool
	// builder: the directory may build views (trustedBuilders).
	builder bool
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
		if path := strings.Trim(imp.Path.Value, `"`); slices.Contains(forbiddenImports, path) {
			g.add(imp, "forbidden-import", "import of %s", path)
		}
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
			g.literal(n)
		case *ast.CallExpr:
			g.conversion(n)
		}
		return true
	})
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && g.checked(fd) {
			g.method(fd)
		}
	}
}

// literal checks a composite literal: Facts and the view types are never built
// in a handler, and an Entry's Permissions are never set there.
func (g *guard) literal(n *ast.CompositeLit) {
	var tn string
	if tv, ok := g.info.Types[n]; ok {
		t := tv.Type
		if nt, ok := t.(*types.Named); ok && nt.Obj().Pkg() != nil && nt.Obj().Pkg().Path() == accessPath {
			tn = nt.Obj().Name()
		}
	}
	if tn == "" {
		if se, ok := n.Type.(*ast.SelectorExpr); ok && g.isAccessPkg(se.X) {
			tn = se.Sel.Name
		}
	}
	switch {
	case tn == "Facts":
		g.add(n, "facts-literal", "an access.Facts literal")
	case slices.Contains(viewTypes, tn) && !g.builder:
		g.add(n, "view-literal", "an access.%s literal: handlers take it from kit and the stores", tn)
	}
	for _, el := range n.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			if tn == "Entry" {
				g.add(el, "permission-bit", "an unkeyed access.Entry literal sets its Permissions")
			}
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok {
			if v, ok := g.info.Uses[id].(*types.Var); ok && v.IsField() && isNamed(v.Type(), accessPath, "Permissions") {
				g.add(kv, "permission-bit", "the literal key %s holds access.Permissions", id.Name)
			}
		}
	}
}

// conversion flags T(x) where T or x is access.Principal: a copy under another
// type would carry Admin and ScopeID past the field rule.
func (g *guard) conversion(c *ast.CallExpr) {
	tv, ok := g.info.Types[c.Fun]
	if !ok || !tv.IsType() || len(c.Args) != 1 {
		return
	}
	if isNamed(tv.Type, accessPath, "Principal") {
		g.add(c, "principal-convert", "a conversion to access.Principal")
		return
	}
	if at, ok := g.info.Types[c.Args[0]]; ok && isNamed(at.Type, accessPath, "Principal") {
		g.add(c, "principal-convert", "a conversion from access.Principal")
	}
}

// fieldOwner is the named type that declares the field sel selects, following
// the embedded fields of the index path.
func fieldOwner(sel *types.Selection) types.Type {
	cur := sel.Recv()
	idx := sel.Index()
	for _, i := range idx[:len(idx)-1] {
		for {
			p, ok := cur.(*types.Pointer)
			if !ok {
				break
			}
			cur = p.Elem()
		}
		st, ok := cur.Underlying().(*types.Struct)
		if !ok || i >= st.NumFields() {
			return nil
		}
		cur = st.Field(i).Type()
	}
	return cur
}

var (
	opOnce  sync.Once
	opNames map[string]bool
)

// operationNames are the methods of api.StrictServerInterface.
func operationNames(t *testing.T) map[string]bool {
	t.Helper()
	opOnce.Do(func() {
		pkg, err := newImporter(t, token.NewFileSet()).Import(modPath + "/internal/api")
		if err != nil {
			return
		}
		obj := pkg.Scope().Lookup("StrictServerInterface")
		if obj == nil {
			return
		}
		it, ok := obj.Type().Underlying().(*types.Interface)
		if !ok {
			return
		}
		opNames = map[string]bool{}
		for m := range it.Methods() {
			opNames[m.Name()] = true
		}
	})
	if len(opNames) == 0 {
		t.Fatal("guard: no operations found in api.StrictServerInterface")
	}
	return opNames
}

// checked reports whether the guard holds fd to the decision rules: an
// exported method that is an operation, whatever its receiver's name, or any
// exported method of a type named Handlers.
func (g *guard) checked(fd *ast.FuncDecl) bool {
	if fd.Body == nil || fd.Recv == nil || !fd.Name.IsExported() {
		return false
	}
	if isUnimplemented(g.fset.Position(fd.Pos()).Filename, fd) {
		return false // answers not_implemented and touches nothing
	}
	if isHandlersRecv(fd) {
		return true
	}
	return g.ops[fd.Name.Name] && !slices.Contains(noDecision, fd.Name.Name)
}

// isUnimplemented reports a method of Unimplemented in unimplemented.go, the
// one place that answers not_implemented for every operation no stream has.
func isUnimplemented(file string, fd *ast.FuncDecl) bool {
	if filepath.Base(file) != "unimplemented.go" || len(fd.Recv.List) != 1 {
		return false
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == "Unimplemented"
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
		case sel != nil && sel.Kind() == types.FieldVal && fieldOwner(sel) != nil && isNamed(fieldOwner(sel), accessPath, "Principal"):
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
	gate := g.gateAfter(fd, as, id.Name)
	if gate == nil {
		g.add(first, "decide-ungated", "no if statement that returns on !%s.Allowed (alone or or-ed with error tests) follows the decision", id.Name)
		return
	}
	if len(writes) > 0 && gate.End() > slices.Min(writes) {
		g.add(gate, "decide-ungated", "the decision is tested after the method's first write (%s)", g.fset.Position(slices.Min(writes)))
	}
	g.locks(fd, decisions, assigned)
}

// gateAfter finds the first if statement after as whose condition refuses on
// !name.Allowed, alone or or-ed with error tests, and whose body returns.
func (g *guard) gateAfter(fd *ast.FuncDecl, as *ast.AssignStmt, name string) ast.Node {
	var gate ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		is, ok := n.(*ast.IfStmt)
		if !ok || gate != nil || is.Pos() < as.End() {
			return gate == nil
		}
		if g.refuses(is.Cond, name) && returns(is.Body) {
			gate = is
		}
		return gate == nil
	})
	return gate
}

// refuses reports whether cond is "!name.Allowed" or a chain of || whose every
// term is that or an error test (x != nil, x an error), with at least one
// "!name.Allowed": nothing else (dec.Allowed || true, a conjunction, a call)
// is a gate.
func (g *guard) refuses(cond ast.Expr, name string) bool {
	var terms []ast.Expr
	var flat func(e ast.Expr)
	flat = func(e ast.Expr) {
		switch e := e.(type) {
		case *ast.ParenExpr:
			flat(e.X)
		case *ast.BinaryExpr:
			if e.Op == token.LOR {
				flat(e.X)
				flat(e.Y)
				return
			}
			terms = append(terms, e)
		default:
			terms = append(terms, e)
		}
	}
	flat(cond)
	denied := false
	for _, t := range terms {
		switch {
		case isNotAllowed(t, name):
			denied = true
		case g.isErrTest(t):
		default:
			return false
		}
	}
	return denied
}

func isNotAllowed(e ast.Expr, name string) bool {
	for {
		pe, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = pe.X
	}
	u, ok := e.(*ast.UnaryExpr)
	if !ok || u.Op != token.NOT {
		return false
	}
	x := u.X
	for {
		pe, ok := x.(*ast.ParenExpr)
		if !ok {
			break
		}
		x = pe.X
	}
	se, ok := x.(*ast.SelectorExpr)
	if !ok || se.Sel.Name != "Allowed" {
		return false
	}
	id, ok := se.X.(*ast.Ident)
	return ok && id.Name == name
}

// isErrTest reports "x != nil" with x of an error type.
func (g *guard) isErrTest(e ast.Expr) bool {
	be, ok := e.(*ast.BinaryExpr)
	if !ok || be.Op != token.NEQ {
		return false
	}
	isNil := func(x ast.Expr) bool {
		id, ok := x.(*ast.Ident)
		return ok && id.Name == "nil"
	}
	x := be.X
	if isNil(be.X) {
		x = be.Y
	} else if !isNil(be.Y) {
		return false
	}
	tv, ok := g.info.Types[x]
	return ok && tv.Type != nil && types.Implements(tv.Type, errorType())
}

func errorType() *types.Interface {
	return types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
}

// locks checks that each kit.LockCaller call's returned principal is used by a
// later decision that is itself gated: the locked row's flags decide, not the
// token's.
func (g *guard) locks(fd *ast.FuncDecl, decisions []*ast.CallExpr, assigned map[*ast.CallExpr]*ast.AssignStmt) {
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || !g.isLockCaller(c) {
			return true
		}
		as := lockAssign(fd, c)
		if as == nil || len(as.Lhs) == 0 {
			g.add(c, "lock-unrevalidated", "kit.LockCaller's principal is not assigned")
			return true
		}
		id, ok := as.Lhs[0].(*ast.Ident)
		if !ok || id.Name == "_" {
			g.add(c, "lock-unrevalidated", "kit.LockCaller's principal is discarded")
			return true
		}
		for _, d := range decisions {
			if d.Pos() < c.End() || len(d.Args) == 0 || !mentions(d.Args[0], id.Name) {
				continue
			}
			da := assigned[d]
			if da == nil || len(da.Lhs) == 0 {
				continue
			}
			did, ok := da.Lhs[0].(*ast.Ident)
			if !ok || did.Name == "_" {
				continue
			}
			if g.gateAfter(fd, da, did.Name) != nil {
				return true
			}
		}
		g.add(c, "lock-unrevalidated", "no gated decision after kit.LockCaller uses the principal %s it returns", id.Name)
		return true
	})
}

// lockAssign finds the assignment whose single right-hand side is c.
func lockAssign(fd *ast.FuncDecl, c *ast.CallExpr) *ast.AssignStmt {
	var out *ast.AssignStmt
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && as.Rhs[0] == c {
			out = as
		}
		return out == nil
	})
	return out
}

func (g *guard) isLockCaller(c *ast.CallExpr) bool {
	se, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || se.Sel.Name != "LockCaller" {
		return false
	}
	obj, ok := g.info.Uses[se.Sel].(*types.Func)
	return ok && obj.Pkg() != nil && obj.Pkg().Path() == modPath+"/internal/handlers/kit"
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
		if d.Name() == "testdata" || slices.Contains(exemptPackages, filepath.ToSlash(path)) {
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
		vs, typeErrs, n := checkDir(t, dir)
		total += n
		for _, te := range typeErrs {
			// A package that does not type-check is not proved: fail closed.
			t.Errorf("%s: type error: %v", dir, te)
		}
		for _, v := range vs {
			t.Errorf("%s", v)
		}
	}
	if total < 5 {
		t.Errorf("the guard looked at %d files: the walk is broken", total)
	}
	for _, name := range exemptPackages {
		if st, err := os.Stat(name); err != nil || !st.IsDir() {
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
		"view_literal_principal":  "view-literal",
		"view_literal_decision":   "view-literal",
		"view_literal_channel":    "view-literal",
		"principal_embedded":      "principal-field",
		"principal_convert":       "principal-convert",
		"principal_convert_to":    "principal-convert",
		"gate_or_true":            "decide-ungated",
		"gate_not_negated":        "decide-ungated",
		"gate_and":                "decide-ungated",
		"entry_permissions_key":   "permission-bit",
		"entry_positional":        "permission-bit",
		"renamed_receiver":        "decide-missing",
		"import_reflect":          "forbidden-import",
		"import_unsafe":           "forbidden-import",
		"lock_discarded":          "lock-unrevalidated",
		"lock_other_principal":    "lock-unrevalidated",
		"lock_ungated":            "lock-unrevalidated",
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

// handlerOrigins: every operation method of Server is declared in a stream
// package, in this package (GetLiveness) or in internal/api (Unimplemented),
// whatever the stream calls its receiver: a method promoted from anywhere else
// would carry no decision the guard has seen.
func TestHandlers_Guard_ServerMethodOrigins(t *testing.T) {
	ops := operationNames(t)
	st := reflect.TypeOf(Server{})
	n := 0
	for m := range st.Methods() {
		if !ops[m.Name] {
			continue
		}
		n++
		name := runtime.FuncForPC(m.Func.Pointer()).Name()
		ok := false
		for _, prefix := range []string{
			modPath + "/internal/handlers/identity.", modPath + "/internal/handlers/chat.", modPath + "/internal/handlers/delivery.",
			modPath + "/internal/handlers.", modPath + "/internal/api.",
		} {
			ok = ok || strings.HasPrefix(name, prefix)
		}
		if !ok {
			t.Errorf("Server.%s is declared at %s, outside the packages the guard walks", m.Name, name)
		}
	}
	if n == 0 {
		t.Error("Server has no operation methods: the origin check looked at nothing")
	}
}

// forbiddenAccessRefs lists the files under root that name one of names in
// internal/access (by selector on the package's import name), skipping
// internal/access itself and testdata directories.
func forbiddenAccessRefs(root string, names []string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", ".git", ".claude", ".local", "node_modules", "vendor":
				if path != root {
					return filepath.SkipDir
				}
			}
			if filepath.ToSlash(path) == filepath.ToSlash(filepath.Join(root, "internal", "access")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		local := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) != accessPath {
				continue
			}
			local = "access"
			if imp.Name != nil {
				local = imp.Name.Name
			}
			if local == "." {
				out = append(out, path+": dot-import of internal/access")
			}
		}
		if local == "" || local == "." || local == "_" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if se, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := se.X.(*ast.Ident); ok && id.Name == local && slices.Contains(names, se.Sel.Name) {
					out = append(out, path+": access."+se.Sel.Name)
				}
			}
			return true
		})
		return nil
	})
	return out, err
}

// Only internal/access builds the facts and takes the effective permissions:
// no other package of the module, a test or a tool included, names them.
func TestModule_OnlyAccessUsesFactsAndEffective(t *testing.T) {
	names := []string{"ChannelFacts", "SessionFacts", "Effective", "OutsideScope"}
	got, err := forbiddenAccessRefs(filepath.Join("..", ".."), names)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range got {
		t.Errorf("%s: only internal/access may use it", g)
	}
	// The scanner sees a use, an aliased import and a dot-import, and skips testdata.
	got, err = forbiddenAccessRefs(filepath.Join("testdata", "modscan"), names)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{
		filepath.Join("testdata", "modscan", "alias", "a.go") + ": access.Effective",
		filepath.Join("testdata", "modscan", "dot", "a.go") + ": dot-import of internal/access",
		filepath.Join("testdata", "modscan", "use", "a.go") + ": access.ChannelFacts",
	}
	if !slices.Equal(got, want) {
		t.Errorf("scanner found %v, want %v", got, want)
	}
}

// A directory that does not type-check reports its errors, so TestHandlers_Guard
// cannot pass over a package it could not resolve.
func TestHandlers_Guard_TypeErrorsSurface(t *testing.T) {
	dir := t.TempDir()
	src := "package bad\n\nvar x int = \"not an int\"\n"
	if err := os.WriteFile(filepath.Join(dir, "bad.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	_, typeErrs, n := checkDir(t, dir)
	if n != 1 || len(typeErrs) == 0 {
		t.Errorf("files %d, type errors %v: want the error reported", n, typeErrs)
	}
}
