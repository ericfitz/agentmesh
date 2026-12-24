//go:build store

package identities_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func createAdminTestAgent(t *testing.T, env *storetest.Env, s *identities.Store, prefix string) int64 {
	t.Helper()
	ctx := t.Context()
	var id int64
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		v, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique(prefix), Kind: access.Agent})
		if err != nil {
			return err
		}
		id = v.ID()
		return nil
	}); err != nil {
		t.Fatalf("Create(%s): %v", prefix, err)
	}
	return id
}

// clearAllAdmins removes every admin_refs row and clears identities.admin for
// test isolation in the shared per-package schema, using host=true through
// RemoveAdmin for referenced identities and resetting any direct-seeded flag.
func clearAllAdmins(t *testing.T, env *storetest.Env, s *identities.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	d := env.DB.Dialect()
	ids := func() []int64 {
		rows, err := env.DB.SQL().QueryContext(ctx, "SELECT identity_id FROM admin_refs")
		if err != nil {
			t.Fatalf("list admin_refs: %v", env.DB.Describe("list admin_refs", err))
		}
		defer func() { _ = rows.Close() }()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan admin_ref: %v", err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate admin_refs: %v", err)
		}
		return out
	}()

	for _, id := range ids {
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, id, true)
		}); err != nil {
			t.Fatalf("clear admin %d: %v", id, err)
		}
	}
	if _, err := env.DB.SQL().ExecContext(ctx,
		"UPDATE identities SET admin = "+d.Placeholder(1)+" WHERE admin = "+d.Placeholder(2),
		d.Bool(false), d.Bool(true)); err != nil {
		t.Fatalf("clear leftover admin flags: %v", env.DB.Describe("clear admin flags", err))
	}
}

func TestRule_identity_40_IdentityReference(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s := newStore(env.DB, true)

		agentID := createAdminTestAgent(t, env, s, "ref40")
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.AddAdmin(ctx, tx, agentID)
		}); err != nil {
			t.Fatalf("AddAdmin: %v", err)
		}
		t.Cleanup(func() { clearAllAdmins(t, env, s) })

		var storedID int64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT identity_id FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&storedID); err != nil {
			t.Fatalf("read admin_refs: %v", env.DB.Describe("read admin_refs", err))
		}
		if storedID != agentID {
			t.Fatalf("admin_refs.identity_id = %d, want %d", storedID, agentID)
		}
	})
}

func TestRule_identity_41_AddRules(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)
		t.Cleanup(func() { clearAllAdmins(t, env, s) })

		// Missing and non-positive IDs return ports.ErrNotFound.
		for _, id := range []int64{0, -1, 999999999} {
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				return s.AddAdmin(ctx, tx, id)
			})
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("AddAdmin(%d) = %v, want ports.ErrNotFound", id, err)
			}
		}

		// Reserved server identity is refused with ErrBadInput.
		var serverID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE kind = 'server'").Scan(&serverID); err != nil {
			t.Fatalf("find server identity: %v", env.DB.Describe("find server", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.AddAdmin(ctx, tx, serverID)
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("AddAdmin(server) = %v, want ErrBadInput", err)
		}

		// Retired identity returns ports.ErrRetired.
		retID := createAdminTestAgent(t, env, s, "ret41")
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), retID); err != nil { //nolint:gosec // test helper with dialect text and bound id
			t.Fatalf("retire agent: %v", env.DB.Describe("retire", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.AddAdmin(ctx, tx, retID)
		}); !errors.Is(err, ports.ErrRetired) {
			t.Errorf("AddAdmin(retired) = %v, want ports.ErrRetired", err)
		}

		// Adding twice leaves one admin_refs row and admin=true.
		agentID := createAdminTestAgent(t, env, s, "dup41")
		for range 2 {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				return s.AddAdmin(ctx, tx, agentID)
			}); err != nil {
				t.Fatalf("AddAdmin: %v", err)
			}
		}
		var refs int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 1 {
			t.Fatalf("admin_refs count = %d (err %v), want 1", refs, err)
		}
	})
}

func TestRule_identity_42_FlagFollowsReference(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)
		t.Cleanup(func() { clearAllAdmins(t, env, s) })

		agentID := createAdminTestAgent(t, env, s, "flag42")
		sentinel := errors.New("force rollback")

		// Rollback of AddAdmin leaves neither admin_refs nor admin flag.
		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.AddAdmin(ctx, tx, agentID); err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("rollback tx err = %v, want sentinel", err)
		}
		var refs, flag int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 0 {
			t.Fatalf("after AddAdmin rollback admin_refs = %d (err %v), want 0", refs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE id = "+p(2), d.Bool(true), agentID).Scan(&flag); err != nil || flag != 0 {
			t.Fatalf("after AddAdmin rollback admin flag = %d (err %v), want 0", flag, err)
		}

		// Commit AddAdmin sets both; RemoveAdmin (host=true) clears both in one tx.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.AddAdmin(ctx, tx, agentID)
		}); err != nil {
			t.Fatalf("AddAdmin: %v", err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 1 {
			t.Fatalf("after AddAdmin admin_refs = %d (err %v), want 1", refs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE id = "+p(2), d.Bool(true), agentID).Scan(&flag); err != nil || flag != 1 {
			t.Fatalf("after AddAdmin admin flag = %d (err %v), want 1", flag, err)
		}

		// Rollback of RemoveAdmin keeps both.
		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.RemoveAdmin(ctx, tx, agentID, true); err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("rollback RemoveAdmin err = %v, want sentinel", err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 1 {
			t.Fatalf("after RemoveAdmin rollback admin_refs = %d (err %v), want 1", refs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE id = "+p(2), d.Bool(true), agentID).Scan(&flag); err != nil || flag != 1 {
			t.Fatalf("after RemoveAdmin rollback admin flag = %d (err %v), want 1", flag, err)
		}

		// Committed RemoveAdmin clears both; second RemoveAdmin (absent ref) is a no-op.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, agentID, true)
		}); err != nil {
			t.Fatalf("RemoveAdmin(host=true): %v", err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 0 {
			t.Fatalf("after RemoveAdmin admin_refs = %d (err %v), want 0", refs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE id = "+p(2), d.Bool(true), agentID).Scan(&flag); err != nil || flag != 0 {
			t.Fatalf("after RemoveAdmin admin flag = %d (err %v), want 0", flag, err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, agentID, false)
		}); err != nil {
			t.Fatalf("RemoveAdmin(absent): %v", err)
		}
	})
}

func TestRule_identity_43_LastAdminGuard(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)
		clearAllAdmins(t, env, s)
		t.Cleanup(func() { clearAllAdmins(t, env, s) })

		adm1 := createAdminTestAgent(t, env, s, "last1")
		adm2 := createAdminTestAgent(t, env, s, "last2")

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.AddAdmin(ctx, tx, adm1); err != nil {
				return err
			}
			return s.AddAdmin(ctx, tx, adm2)
		}); err != nil {
			t.Fatalf("add two admins: %v", err)
		}
		if n, err := s.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 2 {
			t.Fatalf("LiveAdminCount = (%d, %v), want (2, nil)", n, err)
		}

		// Retire adm2 directly: a retired administrator must not count as live.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), adm2); err != nil { //nolint:gosec // test helper with dialect text and bound id
			t.Fatalf("retire adm2: %v", env.DB.Describe("retire adm2", err))
		}
		if n, err := s.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 1 {
			t.Fatalf("LiveAdminCount after retiring adm2 = (%d, %v), want (1, nil)", n, err)
		}

		// Removing a non-admin (absent reference) when only one live admin exists is a no-op, not ErrLastAdmin.
		nonAdm := createAdminTestAgent(t, env, s, "nonadm")
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, nonAdm, false)
		}); err != nil {
			t.Fatalf("RemoveAdmin(absent ref with 1 live admin) = %v, want nil", err)
		}

		// Removing adm1 (the only live admin) with host=false fails with ErrLastAdmin.
		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, adm1, false)
		})
		if !errors.Is(err, identities.ErrLastAdmin) {
			t.Fatalf("RemoveAdmin(last live, host=false) = %v, want ErrLastAdmin", err)
		}
		if n, err := s.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 1 {
			t.Fatalf("LiveAdminCount after refused removal = (%d, %v), want (1, nil)", n, err)
		}

		// Removing adm1 with host=true succeeds (identity-60).
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RemoveAdmin(ctx, tx, adm1, true)
		}); err != nil {
			t.Fatalf("RemoveAdmin(last live, host=true): %v", err)
		}
		if n, err := s.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 0 {
			t.Fatalf("LiveAdminCount after host removal = (%d, %v), want (0, nil)", n, err)
		}
	})
}

func TestRule_identity_43_ConcurrentRemovals(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s1 := newStore(env.DB, true)
		clearAllAdmins(t, env, s1)
		t.Cleanup(func() { clearAllAdmins(t, env, s1) })

		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)

		adm1 := createAdminTestAgent(t, env, s1, "crm1")
		adm2 := createAdminTestAgent(t, env, s1, "crm2")

		grantBoth := func() {
			t.Helper()
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s1.AddAdmin(ctx, tx, adm1); err != nil {
					return err
				}
				return s1.AddAdmin(ctx, tx, adm2)
			}); err != nil {
				t.Fatalf("grantBoth: %v", err)
			}
		}

		// 1. Synchronized overlap: pool 1 holds after taking the admins lock row while pool 2 waits.
		grantBoth()
		reached, release := hook.Pause(t, "identities.admins.after_lock")

		errCh1 := make(chan error, 1)
		go func() {
			errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				return s1.RemoveAdmin(ctx, tx, adm1, false)
			})
		}()

		select {
		case <-reached:
		case err := <-errCh1:
			t.Fatalf("pool 1 exited before hook: %v", err)
		}

		errCh2 := make(chan error, 1)
		go func() {
			errCh2 <- pool2.InTx(ctx, func(tx *sql.Tx) error {
				return s2.RemoveAdmin(ctx, tx, adm2, false)
			})
		}()

		env.WaitForLockWaiter(t, errCh2)
		release()

		e1, e2 := <-errCh1, <-errCh2
		if e1 != nil || !errors.Is(e2, identities.ErrLastAdmin) {
			t.Fatalf("synchronized concurrent removals = (p1=%v, p2=%v), want (nil, ErrLastAdmin)", e1, e2)
		}
		if n, err := s1.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 1 {
			t.Fatalf("LiveAdminCount after synchronized round = (%d, %v), want (1, nil)", n, err)
		}

		// 2. 50 unsynchronized rounds: exactly one removal succeeds each round and one live admin remains.
		for round := range 50 {
			grantBoth()
			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				errs[0] = env.DB.InTx(ctx, func(tx *sql.Tx) error {
					return s1.RemoveAdmin(ctx, tx, adm1, false)
				})
			}()
			go func() {
				defer wg.Done()
				errs[1] = pool2.InTx(ctx, func(tx *sql.Tx) error {
					return s2.RemoveAdmin(ctx, tx, adm2, false)
				})
			}()
			wg.Wait()

			okCount, lastCount := 0, 0
			for _, e := range errs {
				switch {
				case e == nil:
					okCount++
				case errors.Is(e, identities.ErrLastAdmin):
					lastCount++
				default:
					t.Fatalf("round %d: unexpected error %v", round, e)
				}
			}
			if okCount != 1 || lastCount != 1 {
				t.Fatalf("round %d: errs = %v, want one nil and one ErrLastAdmin", round, errs)
			}
			if n, err := s1.LiveAdminCount(ctx, env.DB.SQL()); err != nil || n != 1 {
				t.Fatalf("round %d: LiveAdminCount = (%d, %v), want (1, nil)", round, n, err)
			}
		}
	})
}

func TestRule_access_04_ScopedAdminRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		var scopedID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			scopeID, err := s.CreateScope(ctx, tx, env.Unique("sc4"))
			if err != nil {
				return err
			}
			v, _, err := s.Create(ctx, tx, identities.NewIdentity{
				Name:    env.Unique("scag"),
				Kind:    access.Agent,
				ScopeID: &scopeID,
			})
			if err != nil {
				return err
			}
			scopedID = v.ID()
			return nil
		}); err != nil {
			t.Fatalf("setup scoped agent: %v", err)
		}

		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.AddAdmin(ctx, tx, scopedID)
		})
		if !errors.Is(err, identities.ErrScoped) {
			t.Fatalf("AddAdmin(scoped) = %v, want ErrScoped", err)
		}

		// The database refuses the state too, for a write outside the store.
		d := env.DB.Dialect()
		_, err = env.Owner.ExecContext(ctx, "UPDATE identities SET admin = "+d.Placeholder(1)+" WHERE id = "+d.Placeholder(2), d.Bool(true), scopedID) //nolint:gosec // dialect placeholders only; values are bound
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "identities_admin_scope_ck") {
			t.Fatalf("a direct write of a scoped administrator = %v, want identities_admin_scope_ck to refuse it", err)
		}
	})
}

// writeIdentitiesAdminRe matches any UPDATE, INSERT, or MERGE writing identities.admin.
var writeIdentitiesAdminRe = regexp.MustCompile(`(?is)(\bupdate\s+identities\b.*\bset\b.*\badmin\s*=|\binsert\s+into\s+identities\b[^;]*\([^)]*\badmin\b|\bmerge\s+into\s+identities\b.*\badmin\b)`)

func findIdentitiesAdminWrites(t *testing.T, fset *token.FileSet, f *ast.File) []string {
	t.Helper()
	var hits []string
	var flatten func(ast.Expr) string
	flatten = func(e ast.Expr) string {
		switch n := e.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if s, err := strconv.Unquote(n.Value); err == nil {
					return s
				}
			}
		case *ast.BinaryExpr:
			if n.Op == token.ADD {
				return flatten(n.X) + " " + flatten(n.Y)
			}
		case *ast.ParenExpr:
			return flatten(n.X)
		}
		return ""
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.ADD {
				if s := flatten(node); writeIdentitiesAdminRe.MatchString(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
				return false
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if s, err := strconv.Unquote(node.Value); err == nil && writeIdentitiesAdminRe.MatchString(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
			}
		}
		return true
	})
	return hits
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found walking up from working directory")
		}
		dir = parent
	}
}

func TestRule_identity_06_OnlyThroughList(t *testing.T) {
	root := findModuleRoot(t)
	allowed := map[string]bool{
		"internal/store/identities/admins.go": true,
		"internal/store/identities/store.go":  true, // Create inserts admin = false
		"internal/store/identities/retire.go": true, // Joint 2 retirement clears admin
		"internal/store/storetest/seed.go":    true, // test-tagged seed helper
	}

	fset := token.NewFileSet()
	checked := 0
	foundAdmins := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", ".local", "vendor", "testdata", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		checked++
		hits := findIdentitiesAdminWrites(t, fset, f)
		if len(hits) > 0 {
			if !allowed[rel] {
				t.Errorf("disallowed SQL write to identities.admin in %s: %v", rel, hits)
			}
			if rel == "internal/store/identities/admins.go" {
				foundAdmins = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
	if checked == 0 {
		t.Fatal("AST check inspected 0 production Go files")
	}
	if !foundAdmins {
		t.Fatal("AST check did not detect expected identities.admin update in admins.go")
	}

	// Self-test against synthetic UPDATE, INSERT, and MERGE violations.
	for name, src := range map[string]string{
		"update": `package p; func f(p func(int) string) string { return "UPDATE identities SET admin = " + p(1) + " WHERE id = " + p(2) }`,
		"insert": `package p; func f(p func(int) string) string { return "INSERT INTO identities (name, kind, admin) VALUES (" + p(1) + ", 'agent', true)" }`,
		"merge":  `package p; func f(p func(int) string) string { return "MERGE INTO identities USING dual ON (id = 1) WHEN MATCHED THEN UPDATE SET admin = 1" }`,
	} {
		synthFset := token.NewFileSet()
		synthFile, err := parser.ParseFile(synthFset, name+".go", src, 0)
		if err != nil {
			t.Fatalf("parse synthetic %s: %v", name, err)
		}
		if hits := findIdentitiesAdminWrites(t, synthFset, synthFile); len(hits) == 0 {
			t.Fatalf("AST checker failed to detect synthetic %s write to identities.admin", name)
		}
	}
}
