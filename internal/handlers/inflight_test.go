package handlers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// Reject even a reference to a lock in a helper. This keeps lock sites in
// the operation (including its transaction closure), where they can be
// checked against dispatch without approximating a dynamic call graph.
func (g *guard) checkInFlight(f *ast.File) {
	for _, d := range f.Decls {
		fd, _ := d.(*ast.FuncDecl)
		id := ""
		if fd != nil && fd.Recv != nil && g.ops[fd.Name.Name] && !g.isUnimplemented(fd) {
			id = strings.ToLower(fd.Name.Name[:1]) + fd.Name.Name[1:]
		}
		caller, client, acquire, assertion, history := false, false, false, false, false
		var lockEnd token.Pos
		var arm *ast.Ident
		released := false
		ast.Inspect(d, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && g.isLockCaller(call) {
				lockEnd = call.End()
			}
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			fn, ok := g.info.Uses[ident].(*types.Func)
			if !ok || fn.Pkg() == nil {
				return true
			}
			switch fn.Pkg().Path() + "." + fn.Name() {
			case "kit.LockCaller", "kit.SessionBeforeError", modPath + "/internal/handlers/kit.LockCaller", modPath + "/internal/handlers/kit.SessionBeforeError", modPath + "/internal/store/delivery.Touch", modPath + "/internal/store/delivery.ResolveSession":
				caller = true
			case modPath + "/internal/handlers/kit.Session":
				if fd == nil || fd.Name.Name != "runSubscription" || g.pkg.Name() != "delivery" {
					caller = true
				}
			case "kit.Session":
				if fd == nil || fd.Name.Name != "SessionBeforeError" {
					caller = true
				}
			case modPath + "/internal/store/delivery.ArmWatch":
				caller = true
				if id != "watch" || arm != nil {
					g.add(ident, "in-flight", "ArmWatch belongs directly in Watch")
				}
				arm = ident
			case modPath + "/internal/middleware.ReleaseWatch":
				if id != "watch" || !g.watchRelease(fd, arm, ident) {
					g.add(ident, "in-flight", "ReleaseWatch belongs on the request goroutine after a successful arm in Watch")
				}
				released = true
			case modPath + "/internal/store/delivery.Receive":
				// Receive requires the identity lock. It never takes it itself.
				if id != "receive" || !lockEnd.IsValid() || lockEnd > ident.Pos() {
					g.add(ident, "in-flight", "store receive belongs in Receive after kit.LockCaller")
				}
			case "delivery.runSubscription":
				caller = true
			case modPath + "/internal/oauth.Client":
				assertion = true
			case modPath + "/internal/store/identities.Register":
				client = true
			case modPath + "/internal/store/ports.ResolveSession":
				if fd == nil || fd.Name.Name != "Session" || g.pkg.Name() != "kit" {
					caller = true
				}
			case modPath + "/internal/store/identities.AddAdmin", modPath + "/internal/store/identities.RemoveAdmin":
				caller = true
			case modPath + "/internal/store/idrow.LockLive":
				client = true
			case modPath + "/internal/middleware.AcquireClient":
				acquire = true
			case "messages.History", modPath + "/internal/store/messages.History":
				history = true
			case modPath + "/internal/store/idrow.LockAll":
				if fd == nil || fd.Name.Name != "LockCaller" || g.pkg.Name() != "kit" {
					g.add(ident, "in-flight", "use kit.LockCaller")
				}
			}
			return true
		})
		if id == "watch" && !released {
			g.add(d, "in-flight", "watch must return admission before waiting")
		}
		if (caller || client || assertion) != opmeta.LocksIdentity(id) || client != acquire || (caller && client) {
			g.add(d, "in-flight", "%q identity lock and admission disagree; locks belong directly in operations", id)
		} else if (caller || client || assertion || history) != opmeta.InFlightLimited(id) {
			g.add(d, "in-flight", "%q in-flight admission disagrees with identity lock and history sites", id)
		}
	}
}

// Require the three top-level statements in order. A function value, a
// deferred release or a goroutine would escape the request's lifetime.
func (g *guard) watchRelease(fd *ast.FuncDecl, arm, release *ast.Ident) bool {
	if arm == nil {
		return false
	}
	body := fd.Body.List
	for i, st := range body {
		expr, ok := st.(*ast.ExprStmt)
		if !ok || i < 2 {
			continue
		}
		call, ok := expr.X.(*ast.CallExpr)
		if !ok || call.Fun.End() != release.End() {
			continue
		}
		as, ok := body[i-2].(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) != 2 {
			return false
		}
		start, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok || start.Fun.End() != arm.End() {
			return false
		}
		gate, ok := body[i-1].(*ast.IfStmt)
		if !ok || gate.Init != nil || gate.Else != nil || !g.returnsError(gate.Body) {
			return false
		}
		cond, ok := gate.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ || !g.info.Types[cond.Y].IsNil() {
			return false
		}
		lhs, ok := as.Lhs[1].(*ast.Ident)
		checked, named := cond.X.(*ast.Ident)
		return ok && named && g.objOf(lhs) != nil && g.info.Uses[checked] == g.objOf(lhs)
	}
	return false
}

// Outside handlers, flag references as well as calls so taking a method
// value cannot hide a lock behind a helper. Handler references are resolved
// by type in checkInFlight above.
func lockHelpers(f *ast.File, dir string) map[string]int {
	sites := map[string]int{}
	for _, decl := range f.Decls {
		owner := dir
		if fn, ok := decl.(*ast.FuncDecl); ok {
			owner += "." + fn.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			// Include unqualified references from middleware and dot imports.
			if id, ok := n.(*ast.Ident); ok && id.Name == "ReleaseWatch" {
				if fn, ok := decl.(*ast.FuncDecl); !ok || fn.Name != id {
					sites[owner+".ReleaseWatch"]++
				}
			}
			se, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch se.Sel.Name {
			case "renew":
				if dir == "store/delivery" {
					sites[owner+".renew"]++
				}
			case "ArmWatch", "Receive", "LockCaller", "Session", "SessionBeforeError", "Touch", "ResolveSession", "Register", "AddAdmin", "RemoveAdmin", "registerReplace", "History":
				sites[owner+"."+se.Sel.Name]++
			}
			return true
		})
	}
	return sites
}

func TestWatchAdmissionGuard(t *testing.T) {
	vs, errs, _ := checkDir(t, filepath.Join("testdata", "inflight", "watch"))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	var releases, arms int
	for _, v := range vs {
		if v.rule != "in-flight" {
			continue
		}
		if strings.Contains(v.msg, "ReleaseWatch") {
			releases++
		}
		if strings.Contains(v.msg, "ArmWatch") {
			arms++
		}
	}
	// Reject both escaped references, the early release and the goroutine.
	if releases != 3 || arms != 1 {
		t.Fatalf("unexpected watch violations: %v", vs)
	}
}

func TestInFlightGuardEscapes(t *testing.T) {
	for _, fixture := range []string{"kit", "history"} {
		vs, errs, _ := checkDir(t, filepath.Join("testdata", "inflight", fixture))
		if len(errs) != 0 || len(vs) != 1 || vs[0].rule != "in-flight" {
			t.Fatalf("%s wrapper violations %v, errors %v", fixture, vs, errs)
		}
	}
	f, err := parser.ParseFile(token.NewFileSet(), "escape.go", `package middleware
 func escape(s ports.SessionResolver, m *messages.Store, d *delivery.Store){_ = s.ResolveSession; _ = m.History; _ = d.Receive; _ = d.ArmWatch; _ = middleware.ReleaseWatch; _ = ReleaseWatch}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := lockHelpers(f, "middleware")
	if got["middleware.escape.ResolveSession"] != 1 || got["middleware.escape.History"] != 1 || got["middleware.escape.Receive"] != 1 || got["middleware.escape.ArmWatch"] != 1 || got["middleware.escape.ReleaseWatch"] != 2 {
		t.Fatalf("outside-handler sites escaped guard: %v", got)
	}
}

// Inventory the lock primitives outside the handler walk as well. A new
// entry must be traced back to admission or shown to run outside HTTP.
func TestIdentityLockSites(t *testing.T) {
	allowed := map[string]bool{
		"handlers/kit.LockCaller":          true,
		"handlers/identity.IssueToken":     true,
		"handlers/identity.UpdateClient":   true,
		"oauth.NewAuthenticator":           true, // recordJTI
		"store/delivery.ArmWatch":          true, // watch only, before the passive wait.
		"store/delivery.renew":             true, // Touch and ResolveSession
		"store/identities.registerReplace": true,
		"store/identities.AddAdmin":        true,
		"store/identities.RemoveAdmin":     true,
		// Startup, host tools and test fixtures.
		"cmd/agentmesh-server.adminIdentityReset":  true,
		"cmd/agentmesh-server.adminIdentityRetire": true,
		"store/bootstrap.lockReferencedIdentities": true,
		"store/delivery.BackfillInboxesWithLogger": true,
		"store/channels.SetACLForTest":             true,
		"store/fixture.GrowBacklog":                true,
		"store/fixture.NewAgent":                   true,
		"store/fixture.NewChannel":                 true,
		"store/fixture.OpenSession":                true,
	}
	helpers := map[string]int{
		"store/delivery.Touch.renew":                      1,
		"store/delivery.ResolveSession.renew":             1,
		"store/identities.Register.registerReplace":       1,
		"store/bootstrap.applyAdmins.AddAdmin":            1,
		"store/fixture.NewAgent.AddAdmin":                 1,
		"cmd/agentmesh-server.adminAdminsSet.AddAdmin":    1,
		"cmd/agentmesh-server.adminAdminsSet.RemoveAdmin": 1,
		// Data fields, not calls.
		"store/messages.stored.Session": 4,
		"store/messages.Append.Session": 4,
	}
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "vendor" || d.Name() == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		dir = strings.TrimPrefix(strings.TrimPrefix(dir, "../../"), "internal/")
		if dir != "handlers" && !strings.HasPrefix(dir, "handlers/") && (dir != "api" || filepath.Base(path) != "api.gen.go") {
			for site, count := range lockHelpers(f, dir) {
				helpers[site] -= count
			}
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, "`\"") != modPath+"/internal/store/idrow" {
				continue
			}
			alias := "idrow"
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			if alias == "." {
				t.Errorf("dot import hides identity locks in %s", path)
			}
			for _, decl := range f.Decls {
				owner := dir
				if fn, ok := decl.(*ast.FuncDecl); ok {
					owner += "." + fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					se, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					id, ok := se.X.(*ast.Ident)
					if ok && id.Name == alias && strings.HasPrefix(se.Sel.Name, "Lock") {
						if !allowed[owner] {
							t.Errorf("unclassified identity lock in %s at %s", owner, fset.Position(n.Pos()))
						}
						delete(allowed, owner)
					}
					return true
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for site, delta := range helpers {
		if delta != 0 {
			t.Errorf("review lock helper %s (expected minus observed %d)", site, delta)
		}
	}
	for name := range allowed {
		t.Errorf("remove stale lock entry %s", name)
	}
}
