package identities_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// issuePath describes a pinned entry-point path to IssueEnrollToken and the
// lock call that must precede it in the same function/transaction closure.
type issuePath struct {
	entryFunc string // "<relDir>.<FuncName>"
	lockCall  string // "LockForIssue" or "LockForReset"
	targetSel string // "IssueEnrollToken", "applyTokens", or "ResetCredential"
}

// TestIssueEnrollToken_AdminsLockOrder guards the global lock order across the
// entire module (Joint 2, oracle-db-admin Ruling 2):
//   - Every non-test caller of IssueEnrollToken, bootstrap.applyTokens, or
//     identities.Store.ResetCredential is explicitly pinned.
//   - Any new caller added to any of those three functions fails closed.
//   - At every entry point, LockForIssue or LockForReset must appear strictly
//     before the call to the target function (and before any scope or identity
//     lock in that entry point).
func TestIssueEnrollToken_AdminsLockOrder(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	findings := scanIssueEnrollTokenPaths(t, root)
	for _, msg := range checkIssueEnrollTokenPaths(findings) {
		t.Error(msg)
	}
}

type callSite struct {
	owner string
	pos   token.Pos
}

type issueScan struct {
	issueCalls []callSite
	applyCalls []callSite
	resetCalls []callSite
	// firstPos records the earliest token.Pos of each lock helper and target
	// call inside every function declaration (keyed by "<relDir>.<Func>").
	firstPos map[string]map[string]token.Pos
}

func scanIssueEnrollTokenPaths(t *testing.T, root string) issueScan {
	t.Helper()
	s := issueScan{firstPos: map[string]map[string]token.Pos{}}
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
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "internal/api/api.gen.go" {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		scanFileForIssue(f, dir, &s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func scanFileForIssue(f *ast.File, dir string, s *issueScan) {
	record := func(owner, name string, pos token.Pos) {
		m := s.firstPos[owner]
		if m == nil {
			m = map[string]token.Pos{}
			s.firstPos[owner] = m
		}
		if prev, ok := m[name]; !ok || pos < prev {
			m[name] = pos
		}
	}
	for _, decl := range f.Decls {
		owner := dir
		if fn, ok := decl.(*ast.FuncDecl); ok {
			owner += "." + fn.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				switch node.Sel.Name {
				case "IssueEnrollToken":
					s.issueCalls = append(s.issueCalls, callSite{owner: owner, pos: node.Pos()})
					record(owner, "IssueEnrollToken", node.Pos())
				case "applyTokens":
					if dir == "internal/store/bootstrap" {
						s.applyCalls = append(s.applyCalls, callSite{owner: owner, pos: node.Pos()})
						record(owner, "applyTokens", node.Pos())
					}
				case "ResetCredential":
					s.resetCalls = append(s.resetCalls, callSite{owner: owner, pos: node.Pos()})
					record(owner, "ResetCredential", node.Pos())
				case "LockForIssue", "LockForReset", "LockScope", "prelockScopes", "LockCaller", "Lock":
					record(owner, node.Sel.Name, node.Pos())
				}
			case *ast.CallExpr:
				if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "resolveScope" {
					record(owner, "resolveScope", id.Pos())
				}
			}
			return true
		})
	}
}

func checkIssueEnrollTokenPaths(s issueScan) []string {
	var errs []string
	allowedIssue := map[string]bool{
		"internal/handlers/identity.CreateEnrollmentToken": true,
		"cmd/agentmesh-server.adminEnrollCreate":           true,
		"internal/store/bootstrap.applyTokens":             true,
		"internal/store/identities.ResetCredential":        true,
	}
	allowedApply := map[string]bool{
		"internal/store/bootstrap.applyTx": true,
	}
	allowedReset := map[string]bool{
		"internal/handlers/identity.ResetCredential": true,
		"cmd/agentmesh-server.adminIdentityReset":    true,
	}

	checkSites := func(label string, sites []callSite, allowed map[string]bool) {
		seen := map[string]bool{}
		for _, c := range sites {
			if !allowed[c.owner] {
				errs = append(errs, fmt.Sprintf("unreviewed %s reference in %s: must acquire lock_rows(\"admins\") via LockForIssue/LockForReset before scope/identity locks and register here", label, c.owner))
			}
			seen[c.owner] = true
		}
		for want := range allowed {
			if !seen[want] {
				errs = append(errs, fmt.Sprintf("stale %s allowlist entry %s (no longer found)", label, want))
			}
		}
	}
	checkSites("IssueEnrollToken", s.issueCalls, allowedIssue)
	checkSites("bootstrap.applyTokens", s.applyCalls, allowedApply)
	checkSites("Store.ResetCredential", s.resetCalls, allowedReset)

	entries := []struct {
		path   issuePath
		before []string
	}{
		{
			path:   issuePath{"internal/handlers/identity.CreateEnrollmentToken", "LockForIssue", "IssueEnrollToken"},
			before: []string{"LockScope", "LockCaller", "IssueEnrollToken"},
		},
		{
			path:   issuePath{"cmd/agentmesh-server.adminEnrollCreate", "LockForIssue", "IssueEnrollToken"},
			before: []string{"resolveScope", "IssueEnrollToken"},
		},
		{
			path:   issuePath{"internal/store/bootstrap.applyTx", "LockForIssue", "applyTokens"},
			before: []string{"prelockScopes", "applyTokens"},
		},
		{
			path:   issuePath{"internal/handlers/identity.ResetCredential", "LockForReset", "ResetCredential"},
			before: []string{"LockCaller", "ResetCredential"},
		},
		{
			path:   issuePath{"cmd/agentmesh-server.adminIdentityReset", "LockForReset", "ResetCredential"},
			before: []string{"Lock", "ResetCredential"},
		},
	}
	for _, e := range entries {
		m := s.firstPos[e.path.entryFunc]
		lockPos, ok := m[e.path.lockCall]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s: missing %s call before %s", e.path.entryFunc, e.path.lockCall, e.path.targetSel))
			continue
		}
		for _, after := range e.before {
			afterPos, ok := m[after]
			if !ok {
				errs = append(errs, fmt.Sprintf("%s: expected call %s not found", e.path.entryFunc, after))
				continue
			}
			if lockPos >= afterPos {
				errs = append(errs, fmt.Sprintf("%s: %s must precede %s (global lock order: admins -> enroll_tokens -> scopes -> identities)", e.path.entryFunc, e.path.lockCall, after))
			}
		}
	}
	return errs
}

func cloneIssueScan(s issueScan) issueScan {
	cp := issueScan{
		issueCalls: append([]callSite(nil), s.issueCalls...),
		applyCalls: append([]callSite(nil), s.applyCalls...),
		resetCalls: append([]callSite(nil), s.resetCalls...),
		firstPos:   make(map[string]map[string]token.Pos, len(s.firstPos)),
	}
	for k, v := range s.firstPos {
		m := make(map[string]token.Pos, len(v))
		for k2, v2 := range v {
			m[k2] = v2
		}
		cp.firstPos[k] = m
	}
	return cp
}

// TestIssueEnrollToken_GuardFailsClosed verifies the AST guard rejects an
// unreviewed caller and an out-of-order lock call.
func TestIssueEnrollToken_GuardFailsClosed(t *testing.T) {
	base := scanIssueEnrollTokenPaths(t, filepath.Join("..", "..", ".."))
	if errs := checkIssueEnrollTokenPaths(base); len(errs) != 0 {
		t.Fatalf("clean repo had unexpected violations: %v", errs)
	}

	t.Run("unreviewed caller of IssueEnrollToken rejected", func(t *testing.T) {
		fset := token.NewFileSet()
		src := `package sneaky
func bypass(s any) { s.IssueEnrollToken() }
`
		f, err := parser.ParseFile(fset, "bypass.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		mut := cloneIssueScan(base)
		scanFileForIssue(f, "internal/sneaky", &mut)
		errs := checkIssueEnrollTokenPaths(mut)
		if len(errs) == 0 || !strings.Contains(errs[0], "internal/sneaky.bypass") {
			t.Fatalf("expected unreviewed caller rejection, got %v", errs)
		}
	})

	t.Run("LockForIssue after LockScope rejected", func(t *testing.T) {
		mut := cloneIssueScan(base)
		// Invert LockForIssue and LockScope in CreateEnrollmentToken.
		m := mut.firstPos["internal/handlers/identity.CreateEnrollmentToken"]
		m["LockForIssue"] = m["LockScope"] + 1
		errs := checkIssueEnrollTokenPaths(mut)
		if len(errs) == 0 || !strings.Contains(errs[0], "LockForIssue must precede LockScope") {
			t.Fatalf("expected lock order rejection, got %v", errs)
		}
	})
}
