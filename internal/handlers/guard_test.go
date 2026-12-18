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
// (the exempt packages aside) and fails closed: a name it cannot resolve is a
// violation, not a pass.
//
// What it proves, and no more. In those files, for every operation method
// (an exported method named as an operation of api.StrictServerInterface, or any
// exported method of a type named Handlers):
//
//   - it calls access.Decide, DecideChannel or DecideSession for its own
//     operation, with a constant name;
//   - the first decision's result is tested by a top-level if statement of the
//     method body, matched by object, whose condition is "!x.Allowed()" alone
//     (the decision's error is tested in an if of its own, in the LockCaller closure too) and whose body ends
//     in a return of a problem value or call, not the decision's own err; that gate comes before the method's
//     first write, and no return without an error comes before it;
//   - up to the end of that gate it has no defer, go statement or function
//     literal and references no function declared in a handler package except
//     kit.Principal, kit.LockCaller and kit.Problem;
//   - it reads no Principal.Admin or ScopeID anywhere, and no IdentityView
//     Admin or ScopeID, nor ChannelView.ScopeID, before the gate has passed
//     (except as an argument of a call to an access function);
//   - a kit.LockCaller principal is used by a later gated decision.
//
// In all walked files: no call to or value of an access constructor outside kit,
// no Permissions bit, no access.Facts literal, no reflect or unsafe import, and
// no interface type that a Principal satisfies.
//
// It does not prove that a gate refuses the right requests (the API tests do),
// that a helper function called after the gate is safe, that code outside these
// files is safe (TestModule_* scan the module), that a Principal is not handed
// to an interface type declared in another package (only declarations here are
// checked), or that an operation method declared elsewhere is reached
// (TestHandlers_Guard_ServerMethodOrigins resolves, through go/types, the
// package that declares each method of Server).
//
// The compiler enforces the rest (ADR 0005 Decision 30): the access types have
// unexported fields, so a handler cannot build a Principal, Decision, view or
// Entry by literal, convert to or from one, or write one's fields. The
// fixtures under testdata/sealed hold those probes; each must fail to compile.
//
// Rules (the names fixtures assert):
//
//	principal-field      a call or reference to Principal.Admin or Principal.ScopeID (embedding included); or, in an operation
//	                     method, IdentityView.Admin/ScopeID or ChannelView.ScopeID before the first gate has passed; or on a
//	                     receiver whose type does not resolve
//	principal-interface  an interface type with an Admin or ScopeID method that a Principal satisfies, written in a handler package
//	pre-gate-code        up to the end of the first gate: a defer, go statement or function literal, or a reference to a function declared in a handler package
//	permission-bit       a name of access.Permissions: the type, a constant of it, or a method that returns it (Entry.Permissions)
//	access-constructor   a reference to an access constructor (NewPrincipal, NewIdentityView, ...) outside the trusted builders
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
//	decide-ungated       the first decision is not tested by a top-level if statement of the method body whose condition is
//	                     "!x.Allowed()" (x the decision's variable, by object; alone) and whose body ends
//	                     in a return of a non-nil error, before the method's first write
//	decide-early-return  a return that is not an error return (a nil or missing error) before the first gate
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
	// sealedConstructors build the sealed access types from caller-supplied
	// values. A handler never calls one: it receives the values from kit and the
	// stores. TestModule_ConstructorsOnlyInAllowedPackages names who may.
	sealedConstructors = []string{"NewPrincipal", "NewIdentityView", "NewChannelView", "NewSessionView", "NewSettings", "NewRegTokenView", "NewServerTokenView", "NewEntry"}
	// trustedBuilders are the directories (relative to internal/handlers) that
	// may call the access constructors: kit makes the principal from a locked row.
	trustedBuilders = []string{"kit"}
	// preDecisionKit are the only functions of a handler package an operation
	// method may reference before its first decision: kit's, by object. Anything
	// else declared in a handler package runs code the guard has not tied to the gate.
	preDecisionKit = []string{"Principal", "LockCaller", "Problem"}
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
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	imp := newImporter(t, fset)
	conf := types.Config{Importer: imp, Error: func(err error) { typeErrs = append(typeErrs, err) }}
	pkg, _ := conf.Check(parsed[0].Name.Name, fset, parsed, info)
	var principal types.Type
	if ap, err := imp.Import(accessPath); err == nil {
		if o := ap.Scope().Lookup("Principal"); o != nil {
			principal = o.Type()
		}
	}
	g := &guard{fset: fset, info: info, pkg: pkg, principal: principal, ops: operationNames(t), builder: slices.Contains(trustedBuilders, filepath.ToSlash(dir))}
	for _, f := range parsed {
		g.file(f)
		if !strings.HasPrefix(filepath.ToSlash(dir), "testdata/guard/") {
			g.checkInFlight(f)
		}
	}
	return g.vs, typeErrs, len(parsed)
}

type guard struct {
	fset *token.FileSet
	info *types.Info
	vs   []violation
	fn   *ast.FuncDecl // the function being walked
	ops  map[string]bool
	// pkg is the package being checked: a handler package by definition.
	pkg *types.Package
	// principal is access.Principal, for the interface check.
	principal types.Type
	// builder: the directory may call the access constructors (trustedBuilders).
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
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok && id.Name == "CacheControl" {
				g.add(n, "cache-control", "a handler sets CacheControl; middleware.NoStore owns it (api-74)")
			}
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				if se, ok := l.(*ast.SelectorExpr); ok && se.Sel.Name == "CacheControl" {
					g.add(n, "cache-control", "a handler sets CacheControl; middleware.NoStore owns it (api-74)")
				}
			}
		case *ast.InterfaceType:
			g.iface(n)
		}
		return true
	})
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && g.checked(fd) {
			g.method(fd)
		}
	}
}

// literal checks a composite literal: a handler never builds access.Facts.
// The other access types cannot be built by literal outside internal/access
// (their fields are unexported), and the compiler says so.
func (g *guard) literal(n *ast.CompositeLit) {
	if tv, ok := g.info.Types[n]; ok && isNamed(tv.Type, accessPath, "Facts") {
		g.add(n, "facts-literal", "an access.Facts literal")
		return
	}
	if se, ok := n.Type.(*ast.SelectorExpr); ok && g.isAccessPkg(se.X) && se.Sel.Name == "Facts" {
		g.add(n, "facts-literal", "an access.Facts literal")
	}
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
	if g.isUnimplemented(fd) {
		return false // answers not_implemented and touches nothing
	}
	if isHandlersRecv(fd) {
		return true
	}
	return g.ops[fd.Name.Name] && !slices.Contains(noDecision, fd.Name.Name)
}

// unimplementedFile is the one file, relative to internal/handlers (where the
// guard runs), whose Unimplemented methods answer not_implemented for every
// operation no stream has. The exemption is by exact path and by the resolved
// package-level type: a file or type of the same name anywhere else is checked.
const unimplementedFile = "unimplemented.go"

// isUnimplemented reports a method of the package-level type Unimplemented in
// unimplementedFile.
func (g *guard) isUnimplemented(fd *ast.FuncDecl) bool {
	if filepath.ToSlash(filepath.Clean(g.fset.Position(fd.Pos()).Filename)) != unimplementedFile || len(fd.Recv.List) != 1 {
		return false
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	id, ok := t.(*ast.Ident)
	if !ok {
		return false
	}
	tn, ok := g.info.Uses[id].(*types.TypeName)
	return ok && tn.Pkg() != nil && tn.Parent() == tn.Pkg().Scope() && tn.Name() == "Unimplemented"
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
	obj := g.info.Uses[se.Sel]
	if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == accessPath {
		if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			// A method of an access type, however it was reached: by a variable,
			// a method value or expression, or promoted through an embedded field.
			g.accessMethod(se, fn)
			return
		}
		if slices.Contains(sealedConstructors, fn.Name()) {
			if !g.builder {
				g.add(se, "access-constructor", "access.%s: handlers take these values from kit and the stores", fn.Name())
			}
			return
		}
	}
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
			if _, isFunc := obj.(*types.Func); isFunc && !slices.Contains(allowedAccessFuncs, name) {
				g.add(se, "unclassified-access", "access.%s has no guard rule", name)
			}
		}
		return
	}
	if (name == "Admin" || name == "ScopeID") && obj == nil && g.info.Selections[se] == nil && !g.isPkgIdent(se.X) {
		g.add(se, "principal-field", "%s on a receiver whose type does not resolve", name)
	}
}

// recvName is the name of the access type a method belongs to.
func recvName(fn *types.Func) string {
	t := fn.Type().(*types.Signature).Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := t.(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// accessMethod checks a reference to a method of an access type: a handler
// never reads a principal's administrator flag or scope, and never reads the
// permission bits of an entry. The same reads of a view (IdentityView,
// ChannelView) are data to return in a response: operation methods may make
// them only after the first gate (viewReads).
func (g *guard) accessMethod(se *ast.SelectorExpr, fn *types.Func) {
	name := fn.Name()
	switch name {
	case "Admin", "ScopeID":
		if g.builder || recvName(fn) != "Principal" {
			return // kit reads the locked row to rebuild the principal
		}
		g.add(se, "principal-field", "%s of an access.Principal: the decision reads it, not the handler", name)
	default:
		res := fn.Type().(*types.Signature).Results()
		if res.Len() > 0 && isNamed(res.At(0).Type(), accessPath, "Permissions") {
			g.add(se, "permission-bit", "the method %s returns access.Permissions", name)
		}
	}
}

// iface flags an interface type, written in a handler package, with an Admin
// or ScopeID method that a Principal satisfies: a Principal passed as that interface would be read
// through methods the guard cannot see. Only declarations are checked (an
// interface of another package, as the type of a parameter, is not).
func (g *guard) iface(n *ast.InterfaceType) {
	tv, ok := g.info.Types[n]
	if !ok || g.principal == nil {
		return
	}
	it, ok := tv.Type.Underlying().(*types.Interface)
	if !ok || it.NumMethods() == 0 {
		return
	}
	reads := false
	for m := range it.Methods() {
		reads = reads || m.Name() == "Admin" || m.Name() == "ScopeID"
	}
	if reads && (types.Implements(g.principal, it) || types.Implements(types.NewPointer(g.principal), it)) {
		g.add(n, "principal-interface", "an interface with Admin or ScopeID that a Principal satisfies: a handler never passes a Principal as one")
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
	obj := g.objOf(id)
	if obj == nil {
		g.add(first, "decide-ungated", "the first decision's variable %s does not resolve", id.Name)
		return
	}
	gate := g.topGate(fd, as, obj)
	if gate == nil {
		g.add(first, "decide-ungated", "no top-level if statement of the method body, after the decision, returns a non-nil error on !%s.Allowed() (alone or or-ed with error tests)", id.Name)
		return
	}
	g.beforeDecision(fd, gate.End())
	g.viewReads(fd, gate.End())
	for _, r := range g.successReturns(fd.Body, gate.Pos()) {
		g.add(r, "decide-early-return", "a return without an error comes before the gate (%s)", g.fset.Position(gate.Pos()))
	}
	if len(writes) > 0 && gate.End() > slices.Min(writes) {
		g.add(gate, "decide-ungated", "the decision is tested after the method's first write (%s)", g.fset.Position(slices.Min(writes)))
	}
	g.locks(fd, decisions, assigned)
}

// objOf is the object an assignment's left-hand identifier defines or assigns.
func (g *guard) objOf(id *ast.Ident) types.Object {
	if o := g.info.Defs[id]; o != nil {
		return o
	}
	return g.info.Uses[id]
}

// topGate finds the gate of the first decision: an if statement that is a
// top-level statement of the method body, after the decision, whose condition
// refuses on !obj.Allowed() (alone, or or-ed with error tests) and whose body
// ends in a return of a non-nil error. A gate nested in another statement does
// not count: the statement around it may not run.
func (g *guard) topGate(fd *ast.FuncDecl, as *ast.AssignStmt, obj types.Object) *ast.IfStmt {
	for _, st := range fd.Body.List {
		if is, ok := st.(*ast.IfStmt); ok && is.Pos() >= as.End() && g.isNotAllowed(is.Cond, obj) && g.returnsError(is.Body) && g.refusal(is.Body) {
			return is
		}
	}
	return nil
}

// refusal reports a gate body whose final return gives a problem value or a
// call (kit.Refuse(dec), problem.New(...)): not a bare variable, and above all
// not the err of the decision call, which is nil when the decision merely denied.
func (g *guard) refusal(b *ast.BlockStmt) bool {
	r := b.List[len(b.List)-1].(*ast.ReturnStmt) // returnsError held
	switch e := unparen(r.Results[len(r.Results)-1]).(type) {
	case *ast.CallExpr:
		return true
	case *ast.UnaryExpr:
		_, lit := unparen(e.X).(*ast.CompositeLit)
		return e.Op == token.AND && lit
	}
	return false
}

// beforeDecision flags code, up to the end of the first gate, that the guard
// cannot tie to the gate: a defer or go statement, a function literal, and any
// reference to a function or method declared in a handler package (kit's
// Principal, LockCaller and Problem excepted, by object).
func (g *guard) beforeDecision(fd *ast.FuncDecl, cutoff token.Pos) {
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil || n.Pos() >= cutoff {
			return false
		}
		switch n := n.(type) {
		case *ast.DeferStmt:
			g.add(n, "pre-gate-code", "a defer statement before the first gate has passed")
		case *ast.GoStmt:
			g.add(n, "pre-gate-code", "a go statement before the first gate has passed")
		case *ast.FuncLit:
			g.add(n, "pre-gate-code", "a function literal before the first gate has passed")
			return false
		case *ast.Ident:
			fn, ok := g.info.Uses[n].(*types.Func)
			if !ok || fn.Pkg() == nil {
				return true
			}
			path := fn.Pkg().Path()
			if fn.Pkg() != g.pkg && path != modPath+"/internal/handlers" && !strings.HasPrefix(path, modPath+"/internal/handlers/") {
				return true
			}
			if path == modPath+"/internal/handlers/kit" && fn.Type().(*types.Signature).Recv() == nil && slices.Contains(preDecisionKit, fn.Name()) {
				return true
			}
			g.add(n, "pre-gate-code", "%s.%s, declared in a handler package, is referenced before the first gate has passed", fn.Pkg().Name(), fn.Name())
		}
		return true
	})
}

// viewReads flags, before the end of the first gate, a read of a view's
// administrator flag or scope (IdentityView.Admin, IdentityView.ScopeID,
// ChannelView.ScopeID): the decision must come first, and the method may then
// return the data. A read that is an argument of a call to an access function
// (CanSeeIdentity, say) is the decision's own input and is fine anywhere.
func (g *guard) viewReads(fd *ast.FuncDecl, until token.Pos) {
	exempt := map[*ast.SelectorExpr]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var id *ast.Ident
		switch f := c.Fun.(type) {
		case *ast.SelectorExpr:
			id = f.Sel
		case *ast.Ident:
			id = f
		}
		if fn, ok := g.info.Uses[id].(*types.Func); !ok || fn.Pkg() == nil || fn.Pkg().Path() != accessPath || fn.Type().(*types.Signature).Recv() != nil {
			return true
		}
		for _, a := range c.Args {
			if ac, ok := unparen(a).(*ast.CallExpr); ok {
				if se, ok := ac.Fun.(*ast.SelectorExpr); ok {
					exempt[se] = true
				}
			}
		}
		return true
	})
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		se, ok := n.(*ast.SelectorExpr)
		if !ok || se.Pos() >= until || exempt[se] {
			return true
		}
		fn, ok := g.info.Uses[se.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != accessPath || fn.Type().(*types.Signature).Recv() == nil {
			return true
		}
		switch r, name := recvName(fn), fn.Name(); {
		case r == "IdentityView" && (name == "Admin" || name == "ScopeID"), r == "ChannelView" && name == "ScopeID":
			g.add(se, "principal-field", "%s.%s read before the first gate has passed", r, name)
		}
		return true
	})
}

// isErrorReturn reports a return whose last result is a non-nil error value.
// A naked return, and a return of the nil error, are not.
func (g *guard) isErrorReturn(r *ast.ReturnStmt) bool {
	if len(r.Results) == 0 {
		return false
	}
	tv, ok := g.info.Types[r.Results[len(r.Results)-1]]
	return ok && tv.Type != nil && !tv.IsNil() && types.Implements(tv.Type, errorType())
}

// returnsError reports a block whose last statement is an error return.
func (g *guard) returnsError(b *ast.BlockStmt) bool {
	if len(b.List) == 0 {
		return false
	}
	r, ok := b.List[len(b.List)-1].(*ast.ReturnStmt)
	return ok && g.isErrorReturn(r)
}

// successReturns lists the returns in body, outside function literals, that
// come before pos and are not error returns.
func (g *guard) successReturns(body *ast.BlockStmt, pos token.Pos) []*ast.ReturnStmt {
	var out []*ast.ReturnStmt
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if n.Pos() < pos && !g.isErrorReturn(n) {
				out = append(out, n)
			}
		}
		return true
	})
	return out
}

// gateAfter finds the first if statement after as, at any depth, whose
// condition is !obj.Allowed() alone (by object), and
// whose body ends in a return of a non-nil error. The lock check uses it: the
// revalidating decision sits in a transaction closure.
func (g *guard) gateAfter(fd *ast.FuncDecl, as *ast.AssignStmt, obj types.Object) ast.Node {
	var gate ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		is, ok := n.(*ast.IfStmt)
		if !ok || gate != nil || is.Pos() < as.End() {
			return gate == nil
		}
		if g.isNotAllowed(is.Cond, obj) && g.returnsError(is.Body) {
			gate = is
		}
		return gate == nil
	})
	return gate
}

func unparen(e ast.Expr) ast.Expr {
	for {
		pe, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = pe.X
	}
}

// isNotAllowed reports "!x.Allowed()" where Allowed is access.Decision's
// method and x is the variable obj.
func (g *guard) isNotAllowed(e ast.Expr, obj types.Object) bool {
	u, ok := unparen(e).(*ast.UnaryExpr)
	if !ok || u.Op != token.NOT {
		return false
	}
	c, ok := unparen(u.X).(*ast.CallExpr)
	if !ok || len(c.Args) != 0 {
		return false
	}
	se, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := g.info.Uses[se.Sel].(*types.Func)
	if !ok || fn.Name() != "Allowed" || fn.Pkg() == nil || fn.Pkg().Path() != accessPath {
		return false
	}
	id, ok := unparen(se.X).(*ast.Ident)
	return ok && g.info.Uses[id] == obj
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
		lobj := g.objOf(id)
		for _, d := range decisions {
			if lobj == nil || d.Pos() < c.End() || len(d.Args) == 0 || !g.mentions(d.Args[0], lobj) {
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
			if dobj := g.objOf(did); dobj != nil && g.gateAfter(fd, da, dobj) != nil {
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

// mentions reports whether e uses the variable obj (by object, not by name).
func (g *guard) mentions(e ast.Expr, obj types.Object) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && g.info.Uses[id] == obj {
			found = true
		}
		return !found
	})
	return found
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
	dirs := walkedDirs(t)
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
		"principal_admin":           "principal-field",
		"principal_scope":           "principal-field",
		"principal_embedded":        "principal-field",
		"principal_method_value":    "principal-field",
		"principal_method_expr":     "principal-field",
		"decide_wrong_name":         "decide-name",
		"decide_non_constant":       "decide-name",
		"decide_missing":            "decide-missing",
		"decide_discarded":          "decide-discarded",
		"decide_untested":           "decide-ungated",
		"decide_after_lock":         "decide-ungated",
		"facts_channel":             "facts-constructor",
		"facts_session":             "facts-constructor",
		"facts_literal":             "facts-literal",
		"bare_decide_channel":       "decide-bare-row",
		"bare_decide_session":       "decide-bare-row",
		"effective":                 "forbidden-call",
		"outside_scope":             "forbidden-call",
		"can_see_outside_list":      "can-see-identity",
		"permission_bit":            "permission-bit",
		"permission_field":          "permission-bit",
		"channel_op_on_session":     "decide-row-kind",
		"constructor_principal":     "access-constructor",
		"constructor_value":         "access-constructor",
		"constructor_entry":         "access-constructor",
		"constructor_alias":         "access-constructor",
		"gate_or_true":              "decide-ungated",
		"gate_not_negated":          "decide-ungated",
		"gate_and":                  "decide-ungated",
		"gate_shadowed":             "decide-ungated",
		"gate_nested":               "decide-ungated",
		"gate_returns_nil":          "decide-ungated",
		"early_success":             "decide-early-return",
		"renamed_receiver":          "decide-missing",
		"unimplemented_elsewhere":   "decide-missing",
		"import_reflect":            "forbidden-import",
		"import_unsafe":             "forbidden-import",
		"lock_discarded":            "lock-unrevalidated",
		"lock_other_principal":      "lock-unrevalidated",
		"lock_ungated":              "lock-unrevalidated",
		"pre_gate_defer":            "pre-gate-code",
		"pre_gate_go":               "pre-gate-code",
		"pre_gate_helper":           "pre-gate-code",
		"pre_gate_helper_value":     "pre-gate-code",
		"pre_gate_between_helper":   "pre-gate-code",
		"pre_gate_between_defer":    "pre-gate-code",
		"pre_gate_between_go":       "pre-gate-code",
		"pre_gate_session":          "pre-gate-code",
		"pre_gate_funclit":          "pre-gate-code",
		"pass_load_then_problem":    "",
		"pass_interface_name":       "",
		"gate_combined":             "decide-ungated",
		"lock_gate_combined":        "lock-unrevalidated",
		"gate_returns_err":          "decide-ungated",
		"principal_interface":       "principal-interface",
		"view_admin_before_gate":    "principal-field",
		"pass_view_after_gate":      "",
		"pass_view_arg_before_gate": "",
		"cache_control_assign":      "cache-control",
		"cache_control_literal":     "cache-control",
		"pass":                      "",
		"pass_list_and_open_rows":   "",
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
	classified := slices.Concat(allowedAccessFuncs, factsConstructors, forbiddenFuncs, listOnlyFuncs, sealedConstructors)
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

// walkedDirs are the directories under internal/handlers the guard walks (all
// but testdata and the exempt packages), relative to it, "." included.
func walkedDirs(t *testing.T) []string {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if d.Name() == "testdata" || slices.Contains(exemptPackages, filepath.ToSlash(path)) {
			return filepath.SkipDir
		}
		dirs = append(dirs, filepath.ToSlash(path))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// importPathOf is the import path of a directory under internal/handlers.
func importPathOf(dir string) string {
	if dir == "." {
		return modPath + "/internal/handlers"
	}
	return modPath + "/internal/handlers/" + dir
}

// serverMethodOrigins type-checks the package in dir and returns, for each
// operation method of its type Server (the method set, promotion included),
// the import path of the package that declares the method. A method whose
// package is not one the guard walks would carry no decision the guard has seen.
func serverMethodOrigins(t *testing.T, dir string) (map[string]string, []error) {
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
	var typeErrs []error
	conf := types.Config{Importer: newImporter(t, fset), Error: func(err error) { typeErrs = append(typeErrs, err) }}
	pkg, _ := conf.Check(importPathOf(dir), fset, parsed, nil)
	obj := pkg.Scope().Lookup("Server")
	if obj == nil {
		t.Fatalf("%s declares no Server", dir)
	}
	ops := operationNames(t)
	out := map[string]string{}
	ms := types.NewMethodSet(obj.Type())
	for sel := range ms.Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok || !ops[fn.Name()] {
			continue
		}
		out[fn.Name()] = fn.Pkg().Path()
	}
	return out, typeErrs
}

// Every operation method of Server is declared in a package the guard walks,
// whatever the stream calls its receiver and however the method is promoted.
// The origin is read from go/types, not from the runtime: a method promoted
// through an embedded wrapper resolves to the wrapper at run time and so tells
// nothing about where it was written.
func TestHandlers_Guard_ServerMethodOrigins(t *testing.T) {
	walked := map[string]bool{}
	for _, d := range walkedDirs(t) {
		walked[importPathOf(d)] = true
	}
	got, typeErrs := serverMethodOrigins(t, ".")
	for _, te := range typeErrs {
		t.Errorf("type error: %v", te)
	}
	if len(got) == 0 {
		t.Fatal("Server has no operation methods: the origin check looked at nothing")
	}
	if len(got) != len(operationNames(t)) {
		t.Errorf("Server has %d of the %d operation methods", len(got), len(operationNames(t)))
	}
	for name, pkg := range got {
		if !walked[pkg] {
			t.Errorf("Server.%s is declared in %s, which the guard does not walk", name, pkg)
		}
	}
}

// A Server that embeds a type from a package the guard does not walk is found:
// the negative fixture embeds handlerstest's stub, whose methods are operations.
func TestHandlers_Guard_ServerMethodOrigins_Negative(t *testing.T) {
	walked := map[string]bool{}
	for _, d := range walkedDirs(t) {
		walked[importPathOf(d)] = true
	}
	got, typeErrs := serverMethodOrigins(t, filepath.Join("testdata", "origins", "unwalked"))
	for _, te := range typeErrs {
		t.Errorf("type error: %v", te)
	}
	if got["Whoami"] != modPath+"/internal/handlers/handlerstest" || walked[got["Whoami"]] {
		t.Errorf("Whoami is declared in %q: want the unwalked handlerstest package, found by go/types", got["Whoami"])
	}
	if got["GetLiveness"] == "" || walked[got["GetLiveness"]] {
		t.Errorf("GetLiveness origin %q is not the unwalked package", got["GetLiveness"])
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

// constructorAllow names, by exact import path, the packages whose non-test
// files may call the access constructors, and constructorAllowTests the
// further packages whose _test.go files may. kit rebuilds a principal from a
// locked row; the stores build views and principals from rows; wire builds
// the settings from the configuration. Nothing else makes an access value from
// values it was given, and a handler package never does.
var (
	constructorAllow = []string{
		modPath + "/internal/handlers/kit",
		modPath + "/internal/store/bootstrap",
		modPath + "/internal/store/channels",
		modPath + "/internal/store/delivery",
		modPath + "/internal/store/identities",
		modPath + "/internal/store/idrow",
		modPath + "/internal/store/tokens",
		modPath + "/internal/wire",
	}
	constructorAllowTests = []string{
		modPath + "/cmd/agentmesh-server",
		modPath + "/internal/httpserver",
		modPath + "/internal/oauth",
	}
)

// constructorUses reports, for every .go file under root outside
// internal/access, testdata and tool directories, each use of an access
// constructor in a package that may not make one, and each dot-import of
// internal/access. A package's import path is prefix plus its directory
// relative to root. It also returns the packages that do use one, so the
// caller can drop an allow-list entry nothing needs.
func constructorUses(root, prefix string, allow, allowTests []string) (bad []string, used map[string]bool, err error) {
	used = map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", ".git", ".claude", ".local", "node_modules", "vendor":
				if path != root {
					return filepath.SkipDir
				}
			}
			if filepath.ToSlash(rel) == "internal/access" {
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
		pkg := prefix
		if dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." {
			pkg = prefix + "/" + dir
		}
		isTest := strings.HasSuffix(path, "_test.go")
		ok := slices.Contains(allow, pkg) || (isTest && slices.Contains(allowTests, pkg))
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
				bad = append(bad, filepath.ToSlash(rel)+": dot-import of internal/access")
			}
		}
		if local == "" || local == "." || local == "_" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			se, isSel := n.(*ast.SelectorExpr)
			if !isSel {
				return true
			}
			if id, isID := se.X.(*ast.Ident); isID && id.Name == local && slices.Contains(sealedConstructors, se.Sel.Name) {
				if ok {
					used[pkg] = true
				} else {
					bad = append(bad, filepath.ToSlash(rel)+": access."+se.Sel.Name+" in "+pkg)
				}
			}
			return true
		})
		return nil
	})
	return bad, used, err
}

// Only the allow-listed packages call the access constructors, and each entry of
// the list is needed. The scan covers the whole module, tests and tools included.
func TestModule_ConstructorsOnlyInAllowedPackages(t *testing.T) {
	bad, used, err := constructorUses(filepath.Join("..", ".."), modPath, constructorAllow, constructorAllowTests)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		t.Errorf("%s: not an allow-listed package (constructorAllow in guard_test.go)", b)
	}
	for _, p := range slices.Concat(constructorAllow, constructorAllowTests) {
		if !used[p] {
			t.Errorf("allow-list entry %s calls no access constructor: remove it", p)
		}
	}
	for _, p := range slices.Concat(constructorAllow, constructorAllowTests) {
		dir := strings.TrimPrefix(p, modPath+"/")
		if st, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(dir))); err != nil || !st.IsDir() {
			t.Errorf("allow-list entry %s names no directory of the module: %v", p, err)
		}
	}
	// The scanner finds a call, a function value, a renamed import and a dot-import, in a
	// test file only where the test list allows it, and leaves the allowed package alone.
	const fx = "example.test/m"
	got, used, err := constructorUses(filepath.Join("testdata", "ctorscan"), fx,
		[]string{fx + "/allowed"}, []string{fx + "/testonly"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{
		"alias/a.go: access.NewSettings in " + fx + "/alias",
		"dot/a.go: dot-import of internal/access",
		"testonly/b.go: access.NewEntry in " + fx + "/testonly",
		"use/a.go: access.NewPrincipal in " + fx + "/use",
		"value/a.go: access.NewIdentityView in " + fx + "/value",
	}
	if !slices.Equal(got, want) || !used[fx+"/allowed"] || !used[fx+"/testonly"] {
		t.Errorf("scanner found %v (used %v), want %v", got, used, want)
	}
}

// The probes of the security review that the compiler now refuses: each fixture
// under testdata/sealed builds, converts or writes a sealed access value, and
// must fail to type-check for that reason and no other.
func TestHandlers_Sealed_NoLongerCompile(t *testing.T) {
	want := map[string]string{
		"view_literal_principal": "in struct literal of type access.Principal",
		"view_literal_decision":  "unknown field Allowed in struct literal of type access.Decision",
		"view_literal_channel":   "unknown field ID in struct literal of type access.ChannelView",
		"entry_permissions_key":  "unknown field Permissions in struct literal of type access.Entry",
		"entry_positional":       "implicit assignment to unexported field",
		"principal_convert":      "has no field or method Name, but does have unexported field name",
		"principal_convert_to":   "cannot convert look{} (value of struct type look) to type access.Principal",
	}
	entries, err := os.ReadDir(filepath.Join("testdata", "sealed"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		msg, ok := want[e.Name()]
		if !ok {
			t.Errorf("sealed fixture %s has no expected error", e.Name())
			continue
		}
		_, typeErrs, n := checkDir(t, filepath.Join("testdata", "sealed", e.Name()))
		if n == 0 || len(typeErrs) == 0 {
			t.Errorf("%s: type-checks (%d files): the compiler no longer refuses it", e.Name(), n)
		}
		for _, te := range typeErrs {
			if !strings.Contains(te.Error(), msg) {
				t.Errorf("%s: type error %q is not the expected %q", e.Name(), te, msg)
			}
		}
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join("testdata", "sealed", name)); err != nil {
			t.Errorf("sealed fixture %s is missing", name)
		}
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
