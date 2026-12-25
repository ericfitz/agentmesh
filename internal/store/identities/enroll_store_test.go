//go:build store

package identities_test

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestRule_identity_13_LastUseRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s1 := newStore(env.DB, true)

		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)

		// 1. Synchronized last-use race with hook.Pause after UPDATE and before commit.
		var tok identities.EnrollToken
		var raw secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			tok, raw, err = s1.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				Label:    env.Unique("race"),
				Uses:     1,
				Lifetime: identities.DefaultEnrollLifetime,
			})
			return err
		}); err != nil {
			t.Fatalf("IssueEnrollToken: %v", err)
		}
		var stored string
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT token_hash FROM enroll_tokens WHERE id = "+env.DB.Dialect().Placeholder(1), tok.ID).Scan(&stored); err != nil { //nolint:gosec // dialect placeholder only
			t.Fatalf("read token_hash: %v", env.DB.Describe("read token_hash", err))
		}
		if stored != credential.Hash(raw.Reveal()) {
			t.Error("token_hash is not the token's SHA-256 alone")
		}

		reached, release := hook.Pause(t, "identities.enroll.after_spend")
		errCh1 := make(chan error, 1)
		go func() {
			errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, err := s1.SpendEnrollToken(ctx, tx, raw.Reveal())
				return err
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
				_, err := s2.SpendEnrollToken(ctx, tx, raw.Reveal())
				return err
			})
		}()

		env.WaitForLockWaiter(t, errCh2)
		release()

		e1, e2 := <-errCh1, <-errCh2
		if e1 != nil || !errors.Is(e2, identities.ErrTokenInvalid) {
			t.Fatalf("synchronized last-use race = (p1=%v, p2=%v), want (nil, ErrTokenInvalid)", e1, e2)
		}
		var usesLeft int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT uses_left FROM enroll_tokens WHERE id = "+p(1), tok.ID).Scan(&usesLeft); err != nil || usesLeft != 0 {
			t.Fatalf("uses_left after synchronized race = %d (err %v), want 0", usesLeft, err)
		}

		// 2. 50 unsynchronized rounds: exactly one succeeds each round and uses_left is 0.
		for round := range 50 {
			var rTok identities.EnrollToken
			var rRaw secret.String
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				var err error
				rTok, rRaw, err = s1.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
					Uses:     1,
					Lifetime: identities.DefaultEnrollLifetime,
				})
				return err
			}); err != nil {
				t.Fatalf("round %d IssueEnrollToken: %v", round, err)
			}

			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				errs[0] = env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s1.SpendEnrollToken(ctx, tx, rRaw.Reveal())
					return err
				})
			}()
			go func() {
				defer wg.Done()
				errs[1] = pool2.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s2.SpendEnrollToken(ctx, tx, rRaw.Reveal())
					return err
				})
			}()
			wg.Wait()

			okCount, invCount := 0, 0
			for _, e := range errs {
				switch {
				case e == nil:
					okCount++
				case errors.Is(e, identities.ErrTokenInvalid):
					invCount++
				default:
					t.Fatalf("round %d: unexpected error %v", round, e)
				}
			}
			if okCount != 1 || invCount != 1 {
				t.Fatalf("round %d: errs = %v, want one nil and one ErrTokenInvalid", round, errs)
			}
			if err := env.DB.SQL().QueryRowContext(ctx,
				"SELECT uses_left FROM enroll_tokens WHERE id = "+p(1), rTok.ID).Scan(&usesLeft); err != nil || usesLeft != 0 {
				t.Fatalf("round %d: uses_left = %d (err %v), want 0", round, usesLeft, err)
			}
		}
	})
}

func TestRule_identity_13_Validity(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		checkInvalid := func(label, raw string) {
			t.Helper()
			if _, err := s.PeekEnrollToken(ctx, env.DB.SQL(), raw); !errors.Is(err, identities.ErrTokenInvalid) {
				t.Errorf("PeekEnrollToken(%s) = %v, want ErrTokenInvalid", label, err)
			}
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, err := s.SpendEnrollToken(ctx, tx, raw)
				return err
			})
			if !errors.Is(err, identities.ErrTokenInvalid) {
				t.Errorf("SpendEnrollToken(%s) = %v, want ErrTokenInvalid", label, err)
			}
		}

		// Unknown and malformed tokens.
		unknownRaw, _, err := credential.New(credential.EnrollmentToken)
		if err != nil {
			t.Fatalf("credential.New: %v", err)
		}
		checkInvalid("unknown", unknownRaw.Reveal())
		checkInvalid("empty", "")
		checkInvalid("malformed", "not-an-enroll-token")

		// Spent token.
		var spentRaw secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			_, spentRaw, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				Uses: 1, Lifetime: identities.DefaultEnrollLifetime,
			})
			return err
		}); err != nil {
			t.Fatalf("IssueEnrollToken(spent): %v", err)
		}
		if peeked, err := s.PeekEnrollToken(ctx, env.DB.SQL(), spentRaw.Reveal()); err != nil || peeked.UsesLeft != 1 {
			t.Fatalf("PeekEnrollToken before spend = (%+v, %v), want uses_left=1", peeked, err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.SpendEnrollToken(ctx, tx, spentRaw.Reveal())
			return err
		}); err != nil {
			t.Fatalf("first spend: %v", err)
		}
		checkInvalid("spent", spentRaw.Reveal())

		// Revoked token.
		var revTok identities.EnrollToken
		var revRaw secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			revTok, revRaw, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				Uses: 5, Lifetime: identities.DefaultEnrollLifetime,
			})
			return err
		}); err != nil {
			t.Fatalf("IssueEnrollToken(revoked): %v", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.RevokeEnrollToken(ctx, tx, revTok.ID)
			return err
		}); err != nil {
			t.Fatalf("RevokeEnrollToken: %v", err)
		}
		checkInvalid("revoked", revRaw.Reveal())

		// Expired by the database clock (direct UPDATE to 1 second before DB now).
		var expTok identities.EnrollToken
		var expRaw secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			expTok, expRaw, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				Uses: 5, Lifetime: identities.DefaultEnrollLifetime,
			})
			return err
		}); err != nil {
			t.Fatalf("IssueEnrollToken(expired): %v", err)
		}
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE enroll_tokens SET expires_at = "+d.NowPlusMillis(p(1))+" WHERE id = "+p(2), //nolint:gosec // test helper with dialect text and bound args
			int64(-1000), expTok.ID); err != nil {
			t.Fatalf("backdate expires_at: %v", env.DB.Describe("backdate", err))
		}
		checkInvalid("expired", expRaw.Reveal())

		// Store-level lifetime bounds (ADR 0005 Decision 31, no exemptions):
		// reject < 1s or > 7d, accept 1s and 7d computed on the database clock.
		for _, bad := range []time.Duration{-time.Second, 0, 999 * time.Millisecond, identities.MaxEnrollLifetime + time.Second} {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{Uses: 1, Lifetime: bad})
				return err
			}); !errors.Is(err, identities.ErrBadInput) {
				t.Errorf("IssueEnrollToken(lifetime=%v) = %v, want ErrBadInput", bad, err)
			}
		}
		for _, good := range []time.Duration{identities.MinEnrollLifetime, identities.MaxEnrollLifetime} {
			var tok identities.EnrollToken
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				var err error
				tok, _, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{Uses: 1, Lifetime: good})
				return err
			}); err != nil {
				t.Fatalf("IssueEnrollToken(lifetime=%v): %v", good, err)
			}
			diff := tok.ExpiresAt.Sub(tok.CreatedAt)
			if diff < good-50*time.Millisecond || diff > good+50*time.Millisecond {
				t.Fatalf("lifetime=%v: expires_at - created_at = %v, want ~%v", good, diff, good)
			}
		}

		// Server identity cannot be bound on enroll_tokens (#58).
		var srvID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE kind = 'server'").Scan(&srvID); err != nil {
			t.Fatalf("find server: %v", env.DB.Describe("find server", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityID: &srvID,
				Uses:       1,
				Lifetime:   identities.DefaultEnrollLifetime,
				Replaces:   true,
			})
			return err
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("IssueEnrollToken(server identity_id) = %v, want ErrBadInput", err)
		}
	})
}

func TestRule_access_34_TokenForClosedScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s := newStore(env.DB, true)

		for _, state := range []string{"done", "retired"} {
			var scopeID int64
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				var err error
				scopeID, err = s.CreateScope(ctx, tx, env.Unique("sc"+state))
				return err
			}); err != nil {
				t.Fatalf("CreateScope(%s): %v", state, err)
			}
			if _, err := env.DB.SQL().ExecContext(ctx,
				"UPDATE scopes SET state = "+p(1)+" WHERE id = "+p(2), state, scopeID); err != nil {
				t.Fatalf("set scope %s: %v", state, env.DB.Describe("set scope state", err))
			}
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
					ScopeID:  &scopeID,
					Uses:     1,
					Lifetime: identities.DefaultEnrollLifetime,
				})
				return err
			})
			if !errors.Is(err, identities.ErrScopeNotOpen) {
				t.Errorf("IssueEnrollToken(scope=%s) = %v, want ErrScopeNotOpen", state, err)
			}
		}
	})
}

func TestEnroll_UnknownScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		var before int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM enroll_tokens").Scan(&before); err != nil {
			t.Fatalf("count before: %v", env.DB.Describe("count before", err))
		}

		for _, badScope := range []int64{999999999, 0, -5} {
			sid := badScope
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
					ScopeID:  &sid,
					Uses:     1,
					Lifetime: identities.DefaultEnrollLifetime,
				})
				return err
			})
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("IssueEnrollToken(scope=%d) = %v, want ports.ErrNotFound", badScope, err)
			}
			if env.DB.Class(err) == dialect.Constraint {
				t.Errorf("IssueEnrollToken(scope=%d) returned a Constraint class error", badScope)
			}
		}

		var after int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM enroll_tokens").Scan(&after); err != nil {
			t.Fatalf("count after: %v", env.DB.Describe("count after", err))
		}
		if after != before {
			t.Fatalf("enroll_tokens count changed from %d to %d after unknown-scope failures", before, after)
		}
	})
}

func TestEnroll_LockScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s1 := newStore(env.DB, true)

		// Missing and non-positive IDs return nil (no leak before caller revalidation).
		for _, id := range []int64{-1, 0, 999999999} {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				return s1.LockScope(ctx, tx, id)
			}); err != nil {
				t.Errorf("LockScope(%d) = %v, want nil", id, err)
			}
		}

		// Real scope row lock serializes two pools.
		var scopeID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			scopeID, err = s1.CreateScope(ctx, tx, env.Unique("lsc"))
			return err
		}); err != nil {
			t.Fatalf("CreateScope: %v", err)
		}

		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)

		const pausePoint = "test.lock_scope.held"
		reached, release := hook.Pause(t, pausePoint)
		errCh1 := make(chan error, 1)
		go func() {
			errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s1.LockScope(ctx, tx, scopeID); err != nil {
					return err
				}
				hook.Reach(ctx, pausePoint)
				return nil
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
				return s2.LockScope(ctx, tx, scopeID)
			})
		}()
		env.WaitForLockWaiter(t, errCh2)
		release()

		if err := <-errCh1; err != nil {
			t.Fatalf("pool 1 LockScope: %v", err)
		}
		if err := <-errCh2; err != nil {
			t.Fatalf("pool 2 LockScope: %v", err)
		}
	})
}

func TestEnroll_RevokeBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		agentName := env.Unique("bnd")
		var agentID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			v, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: agentName, Kind: access.Agent})
			if err != nil {
				return err
			}
			agentID = v.ID()
			return nil
		}); err != nil {
			t.Fatalf("Create agent: %v", err)
		}

		var (
			tokResetByID   identities.EnrollToken
			tokResetByName identities.EnrollToken
			tokOrdByName   identities.EnrollToken
			tokSpentByName identities.EnrollToken
			tokUnrelated   identities.EnrollToken
			spentRaw       secret.String
		)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			tokResetByID, _, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityID: &agentID, Uses: 1, Lifetime: identities.DefaultEnrollLifetime, Replaces: true,
			})
			if err != nil {
				return err
			}
			tokResetByName, _, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: agentName, Uses: 1, Lifetime: identities.DefaultEnrollLifetime, Replaces: true,
			})
			if err != nil {
				return err
			}
			tokOrdByName, _, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: agentName, Uses: 2, Lifetime: identities.DefaultEnrollLifetime, Replaces: false,
			})
			if err != nil {
				return err
			}
			tokSpentByName, spentRaw, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: agentName, Uses: 1, Lifetime: identities.DefaultEnrollLifetime, Replaces: true,
			})
			if err != nil {
				return err
			}
			if _, err := s.SpendEnrollToken(ctx, tx, spentRaw.Reveal()); err != nil {
				return err
			}
			tokUnrelated, _, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: env.Unique("other"), Uses: 1, Lifetime: identities.DefaultEnrollLifetime, Replaces: true,
			})
			return err
		}); err != nil {
			t.Fatalf("setup tokens: %v", err)
		}

		// 1. replacesOnly=true: revokes only unspent reset tokens bound to agent.
		var n int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			n, err = s.RevokeBoundTokens(ctx, tx, agentID, agentName, true)
			return err
		}); err != nil {
			t.Fatalf("RevokeBoundTokens(replacesOnly=true): %v", err)
		}
		if n != 2 {
			t.Fatalf("RevokeBoundTokens(replacesOnly=true) = %d, want 2", n)
		}

		checkRevoked := func(id int64, wantRevoked bool, label string) {
			t.Helper()
			got, err := s.EnrollTokenByID(ctx, env.DB.SQL(), id)
			if err != nil {
				t.Fatalf("EnrollTokenByID(%s): %v", label, err)
			}
			if (got.RevokedAt != nil) != wantRevoked {
				t.Errorf("%s revoked = %v, want %v", label, got.RevokedAt != nil, wantRevoked)
			}
		}
		checkRevoked(tokResetByID.ID, true, "resetByID")
		checkRevoked(tokResetByName.ID, true, "resetByName")
		checkRevoked(tokOrdByName.ID, false, "ordByName after replacesOnly")
		checkRevoked(tokSpentByName.ID, false, "spentByName after replacesOnly")
		checkRevoked(tokUnrelated.ID, false, "unrelated after replacesOnly")

		// 2. replacesOnly=false: revokes remaining unspent ordinary bound token; spent & unrelated stay untouched.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			n, err = s.RevokeBoundTokens(ctx, tx, agentID, agentName, false)
			return err
		}); err != nil {
			t.Fatalf("RevokeBoundTokens(replacesOnly=false): %v", err)
		}
		if n != 1 {
			t.Fatalf("RevokeBoundTokens(replacesOnly=false) = %d, want 1", n)
		}
		checkRevoked(tokOrdByName.ID, true, "ordByName after full revoke")
		checkRevoked(tokSpentByName.ID, false, "spentByName untouched")
		checkRevoked(tokUnrelated.ID, false, "unrelated untouched")
	})
}
