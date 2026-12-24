//go:build store

package tokens_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func safe(s *store.DB, err error) string {
	if err == nil {
		return "<nil>"
	}
	return s.Describe("error", err).Error()
}

// classAndCode names err's class, its Go type and, for an Oracle error, its
// ORA- code: never its text, a host or a token.
func classAndCode(s *store.DB, err error) string {
	out := fmt.Sprintf("class %s, type %T", s.Dialect().Classify(err), err)
	var oe *network.OracleError
	if errors.As(err, &oe) {
		out += fmt.Sprintf(", ORA-%05d", oe.ErrCode)
	}
	if u := errors.Unwrap(err); u != nil {
		out += fmt.Sprintf(", cause type %T", u)
	}
	return out
}

func insert(ctx context.Context, db *store.DB, id int64, hash string, life time.Duration) (int64, time.Time, error) {
	var rid int64
	var exp time.Time
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		rid, exp, err = tokens.NewStore(db).Insert(ctx, tx, id, hash, life)
		return err
	})
	return rid, exp, err
}

func del(t *testing.T, db *store.DB, hash string) bool {
	t.Helper()
	var deleted bool
	err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		deleted, err = tokens.NewStore(db).Delete(t.Context(), tx, hash)
		return err
	})
	if err != nil {
		t.Fatal(safe(db, err))
	}
	return deleted
}

func TestRule_identity_22(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		id := storetest.SeedIdentity(t, env, env.Unique("tok22"), access.Agent, false)
		raw, hash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		rid, retExp, err := insert(t.Context(), env.DB, id, hash, time.Hour)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		p := env.DB.Dialect().Placeholder
		var h string
		var iid int64
		var exp, created time.Time
		if err := env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT token_hash, identity_id, expires_at, created_at FROM server_tokens WHERE id = "+p(1), rid).
			Scan(&h, &iid, &exp, &created); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if strings.Contains(h, raw.Reveal()) || strings.Contains(h, raw.Reveal()[len("amtok_"):]) || h != hash {
			t.Error("token_hash is not the token's hash alone")
		}
		if !retExp.Equal(exp) || retExp.Location() != time.UTC {
			t.Errorf("Insert returned expires_at %v, want the stored %v in UTC", retExp, exp)
		}
		if d := exp.Sub(created) - time.Hour; d < -2*time.Millisecond || d > 2*time.Millisecond {
			t.Errorf("expires_at - created_at is %v off the lifetime", d)
		}
		if iid != id {
			t.Errorf("identity_id %d, want %d", iid, id)
		}
		if _, _, err := insert(t.Context(), env.DB, id, hash, time.Hour); env.DB.Class(err) != dialect.UniqueViolation {
			t.Errorf("a second Insert of the hash: class %v, want UniqueViolation (%s)", env.DB.Class(err), safe(env.DB, err))
		}
	})
}

func TestRule_identity_23(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := tokens.NewStore(env.DB)
		name := env.Unique("tok23")
		id := storetest.SeedIdentity(t, env, name, access.Human, true)
		raw := storetest.SeedToken(t, env, id, time.Hour)

		got, err := s.Lookup(t.Context(), credential.Hash(raw))
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		var stored time.Time
		if err := env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT expires_at FROM server_tokens WHERE token_hash = "+env.DB.Dialect().Placeholder(1), credential.Hash(raw)).Scan(&stored); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, scoped := got.ScopeID(); got.IdentityID() != id || got.Name() != name || got.Kind() != access.Human || !got.Admin() || scoped ||
			!got.TokenExpiresAt().Equal(stored) || got.TokenExpiresAt().Location() != time.UTC {
			t.Errorf("Lookup = %+v; want identity %d %q human admin, expiring %v UTC", got, id, name, stored)
		}

		// A non-admin agent's flag and kind come back too.
		aid := storetest.SeedIdentity(t, env, env.Unique("tok23a"), access.Agent, false)
		if a, err := s.Lookup(t.Context(), credential.Hash(storetest.SeedToken(t, env, aid, time.Hour))); err != nil || a.Admin() || a.Kind() != access.Agent {
			t.Errorf("Lookup of an agent's token = %+v, %s", a, safe(env.DB, err))
		}

		_, unknown, _ := credential.New(credential.ServerToken)
		if _, err := s.Lookup(t.Context(), unknown); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("unknown hash: %s, want ErrNotFound", safe(env.DB, err))
		}

		// Expiry by the database clock: the host compares no time.
		short := storetest.SeedToken(t, env, id, time.Second)
		if _, err := s.Lookup(t.Context(), credential.Hash(short)); err != nil {
			t.Fatalf("a fresh 1 s token: %s", classAndCode(env.DB, err))
		}
		time.Sleep(1500 * time.Millisecond)
		if _, err := s.Lookup(t.Context(), credential.Hash(short)); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("token expired 0.5 s ago: %s, want ErrNotFound", safe(env.DB, err))
		}

		// Revocation on one pool is seen at once on another.
		other := env.SecondPool(t)
		s2 := tokens.NewStore(other)
		if _, err := s2.Lookup(t.Context(), credential.Hash(raw)); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if !del(t, env.DB, credential.Hash(raw)) {
			t.Fatal("Delete of a stored token reports nothing deleted")
		}
		if _, err := s2.Lookup(t.Context(), credential.Hash(raw)); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("Lookup on a second pool after Delete: %s, want ErrNotFound", safe(env.DB, err))
		}

		// Retirement.
		live := storetest.SeedToken(t, env, id, time.Hour)
		if _, err := s.Lookup(t.Context(), credential.Hash(live)); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		d := env.DB.Dialect()
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), id) //nolint:gosec // dialect text only; the id is bound
			return err
		}); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, err := s.Lookup(t.Context(), credential.Hash(live)); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("token of a retired identity: %s, want ErrNotFound", safe(env.DB, err))
		}
	})
}

func TestTokens_DeleteUnknown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, hash, _ := credential.New(credential.ServerToken)
		if del(t, env.DB, hash) {
			t.Error("Delete of an unknown hash reports a deletion")
		}
	})
}

// TestTokens_RefusedInput: malformed hashes and out-of-range ids and
// lifetimes are refused before any statement.
func TestTokens_RefusedInput(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := tokens.NewStore(env.DB)
		_, good, _ := credential.New(credential.ServerToken)
		for _, h := range []string{"", strings.ToUpper(good), good[:63], good + "0", strings.Repeat("g", 64)} {
			if _, err := s.Lookup(t.Context(), h); !errors.Is(err, tokens.ErrNotFound) {
				t.Errorf("Lookup(malformed) = %s, want ErrNotFound", safe(env.DB, err))
			}
			if _, _, err := insert(t.Context(), env.DB, 1, h, time.Hour); !errors.Is(err, tokens.ErrBadHash) {
				t.Errorf("Insert(malformed) = %s, want ErrBadHash", safe(env.DB, err))
			}
			err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error { _, err := s.Delete(t.Context(), tx, h); return err })
			if !errors.Is(err, tokens.ErrBadHash) {
				t.Errorf("Delete(malformed) = %s, want ErrBadHash", safe(env.DB, err))
			}
		}
		for _, c := range []struct {
			id   int64
			life time.Duration
		}{{0, time.Hour}, {-1, time.Hour}, {1, 0}, {1, -time.Second}, {1, time.Microsecond}} {
			if _, _, err := insert(t.Context(), env.DB, c.id, good, c.life); !errors.Is(err, tokens.ErrBadInput) {
				t.Errorf("Insert(id %d, lifetime %v) = %s, want ErrBadInput", c.id, c.life, safe(env.DB, err))
			}
		}
	})
}

func setScope(t *testing.T, env *storetest.Env, id, scope int64) {
	t.Helper()
	d := env.DB.Dialect()
	if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE identities SET scope_id = "+d.Placeholder(1)+" WHERE id = "+d.Placeholder(2), scope, id) //nolint:gosec // placeholders only
		return err
	}); err != nil {
		t.Fatal(safe(env.DB, err))
	}
}

// insertScope inserts a scope (identities.scope_id references scopes).
func insertScope(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	d := env.DB.Dialect()
	id, err := d.InsertReturningID(t.Context(), env.DB.SQL(),
		"INSERT INTO scopes (name, state, created_at) VALUES ("+d.Placeholder(1)+", 'open', "+d.Now()+")", env.Unique("tokscope")) //nolint:gosec // dialect text only; the name is bound
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context()) // t.Context() is canceled before cleanups run
		p := d.Placeholder(1)
		for _, q := range []string{
			"DELETE FROM server_tokens WHERE identity_id IN (SELECT id FROM identities WHERE scope_id = " + p + ")",
			"DELETE FROM identities WHERE scope_id = " + p,
			"DELETE FROM scopes WHERE id = " + p,
		} {
			_, _ = env.DB.SQL().ExecContext(ctx, q, id) //nolint:gosec // fixed text and a dialect placeholder; the id is bound
		}
	})
	return id
}

// TestTokens_ScopedAgent: Lookup returns the identity's exact scope.
func TestTokens_ScopedAgent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		id := storetest.SeedIdentity(t, env, env.Unique("tokscope"), access.Agent, false)
		scope := insertScope(t, env)
		setScope(t, env, id, scope)
		p, err := tokens.NewStore(env.DB).Lookup(t.Context(), credential.Hash(storetest.SeedToken(t, env, id, time.Hour)))
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if got, ok := p.ScopeID(); !ok || got != scope {
			t.Errorf("ScopeID = %v, %v, want %d", got, ok, scope)
		}
	})
}

func countTokens(t *testing.T, env *storetest.Env, id int64) int {
	t.Helper()
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM server_tokens WHERE identity_id = "+env.DB.Dialect().Placeholder(1), id).Scan(&n); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	return n
}

// TestRule_identity_08: the server identity gets no token, and a token row
// for it (a mistaken issuance) does not authenticate; a retired identity
// gets no token either.
func TestRule_identity_08(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		srv := storetest.SeedIdentity(t, env, env.Unique("toksrv"), access.Server, true)
		_, hash, _ := credential.New(credential.ServerToken)
		if _, _, err := insert(t.Context(), env.DB, srv, hash, time.Hour); !errors.Is(err, tokens.ErrNotIssuable) {
			t.Errorf("Insert for the server identity = %s, want ErrNotIssuable", safe(env.DB, err))
		}
		if n := countTokens(t, env, srv); n != 0 {
			t.Errorf("%d token rows for the server identity, want 0", n)
		}

		d := env.DB.Dialect()
		p := d.Placeholder
		_, h2, _ := credential.New(credential.ServerToken)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "INSERT INTO server_tokens (token_hash, identity_id, expires_at, created_at) VALUES ("+ //nolint:gosec // dialect text only
				p(1)+", "+p(2)+", "+d.NowPlusMillis(p(3))+", "+d.Now()+")", h2, srv, int64(3600000))
			return err
		}); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, err := tokens.NewStore(env.DB).Lookup(t.Context(), h2); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("Lookup of a server-identity token = %s, want ErrNotFound", safe(env.DB, err))
		}

		ret := storetest.SeedIdentity(t, env, env.Unique("tokret"), access.Agent, false)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), ret) //nolint:gosec // dialect text only
			return err
		}); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		_, h3, _ := credential.New(credential.ServerToken)
		if _, _, err := insert(t.Context(), env.DB, ret, h3, time.Hour); !errors.Is(err, tokens.ErrNotIssuable) {
			t.Errorf("Insert for a retired identity = %s, want ErrNotIssuable", safe(env.DB, err))
		}
		_, h4, _ := credential.New(credential.ServerToken)
		if _, _, err := insert(t.Context(), env.DB, 9007199254740990, h4, time.Hour); !errors.Is(err, tokens.ErrNotIssuable) {
			t.Errorf("Insert for an unknown identity = %s, want ErrNotIssuable", safe(env.DB, err))
		}
		if n := countTokens(t, env, ret); n != 0 {
			t.Errorf("%d token rows for the retired identity, want 0", n)
		}
	})
}

func TestRule_identity_24_LifetimeBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		id := storetest.SeedIdentity(t, env, env.Unique("tok24"), access.Agent, false)
		_, h1, _ := credential.New(credential.ServerToken)
		if _, _, err := insert(t.Context(), env.DB, id, h1, tokens.MaxLifetime); err != nil {
			t.Fatalf("Insert at MaxLifetime: %s", safe(env.DB, err))
		}
		_, h2, _ := credential.New(credential.ServerToken)
		if _, _, err := insert(t.Context(), env.DB, id, h2, tokens.MaxLifetime+time.Millisecond); !errors.Is(err, tokens.ErrBadInput) {
			t.Fatalf("Insert above MaxLifetime = %s, want ErrBadInput", safe(env.DB, err))
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens WHERE token_hash = "+env.DB.Dialect().Placeholder(1), h2).Scan(&n); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if n != 0 {
			t.Errorf("the refused Insert stored %d rows", n)
		}
	})
}

func TestTokens_DeleteByIdentity(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := storetest.SeedIdentity(t, env, env.Unique("dba"), access.Agent, false)
		b := storetest.SeedIdentity(t, env, env.Unique("dbb"), access.Agent, false)
		for _, id := range []int64{a, a, b} {
			_, h, _ := credential.New(credential.ServerToken)
			if _, _, err := insert(t.Context(), env.DB, id, h, time.Hour); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		del := func(id int64) int64 {
			var n int64
			err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
				var err error
				n, err = tokens.NewStore(env.DB).DeleteByIdentity(t.Context(), tx, id)
				return err
			})
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			return n
		}
		count := func(id int64) int {
			var n int
			if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens WHERE identity_id = "+env.DB.Dialect().Placeholder(1), id).Scan(&n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			return n
		}
		if n := del(a); n != 2 {
			t.Fatalf("first call deleted %d, want 2", n)
		}
		if count(a) != 0 || count(b) != 1 {
			t.Fatalf("rows left: a %d, b %d; want 0 and 1", count(a), count(b))
		}
		if n := del(a); n != 0 {
			t.Fatalf("second call deleted %d, want 0", n)
		}
	})
}
