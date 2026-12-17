//go:build store

package identities_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func seedSecretAgentForGrace(t *testing.T, env *storetest.Env, s *identities.Store, prefix string) identities.CreatedAgent {
	t.Helper()
	var created identities.CreatedAgent
	if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		created, err = s.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:     env.Unique(prefix),
			Method:   "client_secret_basic",
			RegToken: true,
		})
		return err
	}); err != nil {
		t.Fatalf("seed secret agent %s: %v", prefix, err)
	}
	return created
}

func rotateInTx(t *testing.T, env *storetest.Env, s *identities.Store, identityID int64, tok secret.String, grace time.Duration) (identities.RotatedAgent, error) {
	t.Helper()
	d := env.DB.Dialect()
	var out identities.RotatedAgent
	err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(t.Context(), tx, d, identityID); err != nil {
			return err
		}
		var rerr error
		out, rerr = s.RotateCredential(t.Context(), tx, identityID, tok, "", nil, grace)
		return rerr
	})
	return out, err
}

func countGraceRows(t *testing.T, env *storetest.Env, identityID int64) int {
	t.Helper()
	p := env.DB.Dialect().Placeholder
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM reg_tokens WHERE identity_id = "+p(1)+" AND grace_until IS NOT NULL",
		identityID).Scan(&n); err != nil {
		t.Fatalf("count grace_until rows: %v", err)
	}
	return n
}

func countLiveCredsAndRegs(t *testing.T, env *storetest.Env, identityID int64) (creds, regs int) {
	t.Helper()
	p := env.DB.Dialect().Placeholder
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM credentials WHERE live_identity_id = "+p(1),
		identityID).Scan(&creds); err != nil {
		t.Fatalf("count live credentials: %v", err)
	}
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM reg_tokens WHERE live_identity_id = "+p(1),
		identityID).Scan(&regs); err != nil {
		t.Fatalf("count live reg_tokens: %v", err)
	}
	return creds, regs
}

func setGraceOffsetMillis(t *testing.T, env *storetest.Env, rawTok secret.String, offsetMS int64) {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	res, err := env.DB.SQL().ExecContext(t.Context(),
		"UPDATE reg_tokens SET grace_until = "+d.NowPlusMillis(p(1))+" WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
		offsetMS, credential.Hash(rawTok.Reveal()))
	if err != nil {
		t.Fatalf("set grace_until offset %dms: %v", offsetMS, err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		t.Fatalf("set grace_until rows=%d err=%v, want 1", n, err)
	}
}

func TestRule_identity_72_Window(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		const window = 10 * time.Minute
		created := seedSecretAgentForGrace(t, env, s, "grace-win")

		// Out-of-range windows (negative or above MaxRegTokenGrace) are rejected with ErrBadInput.
		if _, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, -time.Second); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("negative grace = %v, want ErrBadInput", err)
		}
		if _, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, identities.MaxRegTokenGrace+time.Minute); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("over-max grace = %v, want ErrBadInput", err)
		}

		// Rotate with a 10m window: both presented token and new token look up valid.
		rot, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("RotateCredential(window): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != created.View.ID() {
			t.Fatalf("presented token lookup = (valid=%v id=%d err=%v), want valid for %d", rv.Valid(), rv.IdentityID(), err, created.View.ID())
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != created.View.ID() {
			t.Fatalf("new token lookup = (valid=%v id=%d err=%v), want valid for %d", rv.Valid(), rv.IdentityID(), err, created.View.ID())
		}

		// Assert the window row keeps the revoked shape (revoked_at set,
		// live_identity_id NULL) and grace_until is within (DB clock, DB clock + window + 1s]
		// strictly in SQL.
		var inBounds int64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT CASE WHEN live_identity_id IS NULL AND revoked_at IS NOT NULL"+
				" AND grace_until > "+d.Now()+
				" AND grace_until <= "+d.NowPlusMillis(p(1))+
				" THEN 1 ELSE 0 END FROM reg_tokens WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
			(window + time.Second).Milliseconds(), credential.Hash(created.RegToken.Reveal())).Scan(&inBounds); err != nil {
			t.Fatalf("check grace_until bounds: %v", err)
		}
		if inBounds != 1 {
			t.Fatalf("grace_until in bounds = %d, want 1", inBounds)
		}

		// Moving grace_until into the past with NowPlusMillis makes the presented token invalid.
		setGraceOffsetMillis(t, env, created.RegToken, -1000)
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("past grace_until lookup = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}

		// Setting grace_until to NULL also leaves it invalid.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE reg_tokens SET grace_until = NULL WHERE token_hash = "+p(1),
			credential.Hash(created.RegToken.Reveal())); err != nil {
			t.Fatalf("clear grace_until: %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("null grace_until lookup = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}

		// Window argument 0 leaves the presented token invalid immediately.
		zeroAgent := seedSecretAgentForGrace(t, env, s, "grace-zero")
		rotZero, err := rotateInTx(t, env, s, zeroAgent.View.ID(), zeroAgent.RegToken, 0)
		if err != nil {
			t.Fatalf("RotateCredential(0): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), zeroAgent.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("window=0 presented token lookup = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rotZero.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("window=0 new token lookup = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
		if n := countGraceRows(t, env, zeroAgent.View.ID()); n != 0 {
			t.Fatalf("window=0 grace rows = %d, want 0", n)
		}
	})
}

func TestRule_identity_72_RepeatRestarts(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		const window = 10 * time.Minute
		created := seedSecretAgentForGrace(t, env, s, "grace-rep")
		rot1, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("first rotate: %v", err)
		}
		cred1, err := s.ValidCredential(ctx, env.DB.SQL(), created.View.ID())
		if err != nil {
			t.Fatalf("cred after first rotate: %v", err)
		}

		// Pull grace_until closer to now so the restart unambiguously extends it.
		setGraceOffsetMillis(t, env, created.RegToken, int64((time.Minute).Milliseconds()))
		var beforeGrace time.Time
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT grace_until FROM reg_tokens WHERE token_hash = "+p(1),
			credential.Hash(created.RegToken.Reveal())).Scan(&beforeGrace); err != nil {
			t.Fatalf("read before grace_until: %v", err)
		}

		// Repeat with the same presented token succeeds under lock and restarts the full window.
		rot2, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("repeat rotate: %v", err)
		}
		if rot2.TokenSource != identities.RegTokenGrace {
			t.Fatalf("repeat TokenSource = %q, want %q", rot2.TokenSource, identities.RegTokenGrace)
		}

		// First rotation's credential is revoked and its reg token is invalid.
		var cred1Revoked sql.NullTime
		var cred1Live sql.NullInt64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT revoked_at, live_identity_id FROM credentials WHERE id = "+p(1),
			cred1.ID).Scan(&cred1Revoked, &cred1Live); err != nil {
			t.Fatalf("query cred1: %v", err)
		}
		if !cred1Revoked.Valid || cred1Live.Valid {
			t.Fatalf("cred1 after repeat: revoked=%v live=%v, want true and false", cred1Revoked.Valid, cred1Live.Valid)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot1.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("rot1 token after repeat = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot2.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("rot2 token after repeat = (valid=%v err=%v), want valid", rv.Valid(), err)
		}

		// Presented token's grace_until did not move backwards and is back near the full window.
		var afterGrace time.Time
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT grace_until FROM reg_tokens WHERE token_hash = "+p(1),
			credential.Hash(created.RegToken.Reveal())).Scan(&afterGrace); err != nil {
			t.Fatalf("read after grace_until: %v", err)
		}
		if afterGrace.Before(beforeGrace) {
			t.Fatalf("restarted grace_until %v is earlier than prior %v", afterGrace, beforeGrace)
		}
		var extended int64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT CASE WHEN grace_until > "+d.NowPlusMillis(p(1))+
				" THEN 1 ELSE 0 END FROM reg_tokens WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
			(5 * time.Minute).Milliseconds(), credential.Hash(created.RegToken.Reveal())).Scan(&extended); err != nil {
			t.Fatalf("check extended grace_until: %v", err)
		}
		if extended != 1 {
			t.Fatalf("restarted grace_until was not extended past +5m")
		}

		creds, regs := countLiveCredsAndRegs(t, env, created.View.ID())
		graceRows := countGraceRows(t, env, created.View.ID())
		if creds != 1 || regs != 1 || graceRows != 1 {
			t.Fatalf("counts after repeat = (creds=%d regs=%d grace=%d), want (1, 1, 1)", creds, regs, graceRows)
		}
	})
}

func TestRule_identity_72_CurrentTokenEndsWindow(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)
		const window = 10 * time.Minute

		created := seedSecretAgentForGrace(t, env, s, "grace-cur")
		rot1, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("first rotate: %v", err)
		}
		// Update with the new current token ends the first token's window and opens one on rot1.RegToken.
		rot2, err := rotateInTx(t, env, s, created.View.ID(), rot1.RegToken, window)
		if err != nil {
			t.Fatalf("second rotate with current token: %v", err)
		}
		if rot2.TokenSource != identities.RegTokenCurrent {
			t.Fatalf("second rotate TokenSource = %q, want %q", rot2.TokenSource, identities.RegTokenCurrent)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("first token after current-token update = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot1.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("second token in window = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot2.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("third (current) token = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
		if n := countGraceRows(t, env, created.View.ID()); n != 1 {
			t.Fatalf("grace rows = %d, want 1", n)
		}
	})
}

func TestRule_identity_72_WhichToken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := newStore(env.DB, true)
		const window = 10 * time.Minute
		created := seedSecretAgentForGrace(t, env, s, "grace-which")

		rot1, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("rotate with current token: %v", err)
		}
		if rot1.TokenSource != identities.RegTokenCurrent {
			t.Fatalf("first rotate TokenSource = %q, want %q", rot1.TokenSource, identities.RegTokenCurrent)
		}

		rot2, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, window)
		if err != nil {
			t.Fatalf("repeat rotate with window token: %v", err)
		}
		if rot2.TokenSource != identities.RegTokenGrace {
			t.Fatalf("repeat rotate TokenSource = %q, want %q", rot2.TokenSource, identities.RegTokenGrace)
		}
	})
}

func TestEndRegTokenGrace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		s := newStore(env.DB, true)
		const window = 10 * time.Minute

		ag1 := seedSecretAgentForGrace(t, env, s, "grace-end-1")
		ag2 := seedSecretAgentForGrace(t, env, s, "grace-end-2")
		if _, err := rotateInTx(t, env, s, ag1.View.ID(), ag1.RegToken, window); err != nil {
			t.Fatalf("rotate ag1: %v", err)
		}
		if _, err := rotateInTx(t, env, s, ag2.View.ID(), ag2.RegToken, window); err != nil {
			t.Fatalf("rotate ag2: %v", err)
		}

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.EndRegTokenGrace(ctx, tx, 0)
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("EndRegTokenGrace(0) = %v, want ErrBadInput", err)
		}

		// End ag1's window; ag2's window stays untouched.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, ag1.View.ID()); err != nil {
				return err
			}
			return s.EndRegTokenGrace(ctx, tx, ag1.View.ID())
		}); err != nil {
			t.Fatalf("EndRegTokenGrace(ag1): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag1.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("ag1 window token after end = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
		if n := countGraceRows(t, env, ag1.View.ID()); n != 0 {
			t.Fatalf("ag1 grace rows = %d, want 0", n)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag2.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("ag2 window token after ag1 end = (valid=%v err=%v), want valid", rv.Valid(), err)
		}

		// Second call is idempotent and changes nothing.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, ag1.View.ID()); err != nil {
				return err
			}
			return s.EndRegTokenGrace(ctx, tx, ag1.View.ID())
		}); err != nil {
			t.Fatalf("second EndRegTokenGrace(ag1): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag2.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("ag2 window token after second ag1 end = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
	})
}

func TestRule_identity_72_SettingZeroStillEnds(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		s := newStore(env.DB, true)
		const window = 10 * time.Minute

		// 1. Repeat with window=0 honors an existing window, succeeds, and leaves no window.
		ag1 := seedSecretAgentForGrace(t, env, s, "grace-z-rot")
		if _, err := rotateInTx(t, env, s, ag1.View.ID(), ag1.RegToken, window); err != nil {
			t.Fatalf("open window ag1: %v", err)
		}
		rot, err := rotateInTx(t, env, s, ag1.View.ID(), ag1.RegToken, 0)
		if err != nil {
			t.Fatalf("repeat with grace=0: %v", err)
		}
		if rot.TokenSource != identities.RegTokenGrace {
			t.Fatalf("repeat with grace=0 TokenSource = %q, want %q", rot.TokenSource, identities.RegTokenGrace)
		}
		if n := countGraceRows(t, env, ag1.View.ID()); n != 0 {
			t.Fatalf("grace rows after grace=0 repeat = %d, want 0", n)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag1.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("presented token after grace=0 repeat = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}

		// 2. EndRegTokenGrace takes no window argument and ends an open window.
		ag2 := seedSecretAgentForGrace(t, env, s, "grace-z-end")
		if _, err := rotateInTx(t, env, s, ag2.View.ID(), ag2.RegToken, window); err != nil {
			t.Fatalf("open window ag2: %v", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, ag2.View.ID()); err != nil {
				return err
			}
			return s.EndRegTokenGrace(ctx, tx, ag2.View.ID())
		}); err != nil {
			t.Fatalf("EndRegTokenGrace(ag2): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag2.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("ag2 token after EndRegTokenGrace = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}

		// 3. RevokeCredentials takes no window argument and ends an open window.
		ag3 := seedSecretAgentForGrace(t, env, s, "grace-z-rev")
		rot3, err := rotateInTx(t, env, s, ag3.View.ID(), ag3.RegToken, window)
		if err != nil {
			t.Fatalf("open window ag3: %v", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, ag3.View.ID()); err != nil {
				return err
			}
			return s.RevokeCredentials(ctx, tx, ag3.View.ID())
		}); err != nil {
			t.Fatalf("RevokeCredentials(ag3): %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag3.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("ag3 window token after RevokeCredentials = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot3.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("ag3 current token after RevokeCredentials = (valid=%v err=%v), want invalid", rv.Valid(), err)
		}
	})
}

// runLockedRace runs holderFn on env.DB under idrow.LockLive, pauses at
// pausePoint until waiterFn on pool2 is observed waiting on the identity row
// lock via WaitForLockWaiter, then releases holderFn and returns both errors.
func runLockedRace(
	t *testing.T,
	env *storetest.Env,
	pool2 *store.DB,
	identityID int64,
	pausePoint string,
	holderFn func(tx *sql.Tx) error,
	waiterFn func(tx *sql.Tx) error,
) (holderErr, waiterErr error) {
	t.Helper()
	ctx := t.Context()
	d1, d2 := env.DB.Dialect(), pool2.Dialect()
	reached, release := hook.Pause(t, pausePoint)

	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d1, identityID); err != nil {
				return err
			}
			hook.Reach(ctx, pausePoint)
			return holderFn(tx)
		})
	}()
	select {
	case <-reached:
	case err := <-errCh1:
		t.Fatalf("holder exited before hook %s: %v", pausePoint, err)
	}

	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- pool2.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d2, identityID); err != nil {
				return err
			}
			return waiterFn(tx)
		})
	}()
	env.WaitForLockWaiter(t, errCh2)
	release()
	return <-errCh1, <-errCh2
}

func TestGraceStore_TwoUpdatesOneToken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s1 := newStore(env.DB, true)
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)

		for _, tc := range []struct {
			name   string
			prefix string
			pause  string
			window time.Duration
		}{
			{"with window", "grace-race-on", "test.grace.two_updates.on", 10 * time.Minute},
			{"window off", "grace-race-off", "test.grace.two_updates.off", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ag := seedSecretAgentForGrace(t, env, s1, tc.prefix)
				var r1, r2 identities.RotatedAgent
				err1, err2 := runLockedRace(t, env, pool2, ag.View.ID(), tc.pause,
					func(tx *sql.Tx) error {
						var err error
						r1, err = s1.RotateCredential(ctx, tx, ag.View.ID(), ag.RegToken, "", nil, tc.window)
						return err
					},
					func(tx *sql.Tx) error {
						var err error
						r2, err = s2.RotateCredential(ctx, tx, ag.View.ID(), ag.RegToken, "", nil, tc.window)
						return err
					},
				)
				if err1 != nil {
					t.Fatalf("holder rotate: %v", err1)
				}
				if tc.window == 0 {
					if !errors.Is(err2, identities.ErrTokenInvalid) {
						t.Fatalf("waiter rotate with grace=0 = %v, want ErrTokenInvalid", err2)
					}
					if rv, err := s1.LookupRegToken(ctx, env.DB.SQL(), r1.RegToken.Reveal()); err != nil || !rv.Valid() {
						t.Fatalf("holder new token = (valid=%v err=%v), want valid", rv.Valid(), err)
					}
					return
				}
				if err2 != nil {
					t.Fatalf("waiter rotate: %v", err2)
				}
				if r1.TokenSource != identities.RegTokenCurrent || r2.TokenSource != identities.RegTokenGrace {
					t.Fatalf("TokenSources = (holder=%q waiter=%q), want (current, grace)", r1.TokenSource, r2.TokenSource)
				}
				creds, regs := countLiveCredsAndRegs(t, env, ag.View.ID())
				graceRows := countGraceRows(t, env, ag.View.ID())
				if creds != 1 || regs != 1 || graceRows != 1 {
					t.Fatalf("counts = (creds=%d regs=%d grace=%d), want (1, 1, 1)", creds, regs, graceRows)
				}
				if rv, err := s1.LookupRegToken(ctx, env.DB.SQL(), r1.RegToken.Reveal()); err != nil || rv.Valid() {
					t.Fatalf("holder new token = (valid=%v err=%v), want invalid", rv.Valid(), err)
				}
				if rv, err := s1.LookupRegToken(ctx, env.DB.SQL(), r2.RegToken.Reveal()); err != nil || !rv.Valid() {
					t.Fatalf("waiter new token = (valid=%v err=%v), want valid", rv.Valid(), err)
				}
			})
		}
	})
}

func TestGraceStore_EndRacesRepeat(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s1 := newStore(env.DB, true)
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)
		const window = 10 * time.Minute
		errCredStale := errors.New("test: credential rotated")

		t.Run("token request commits first", func(t *testing.T) {
			ag := seedSecretAgentForGrace(t, env, s1, "grace-end-first")
			if _, err := rotateInTx(t, env, s1, ag.View.ID(), ag.RegToken, window); err != nil {
				t.Fatalf("initial rotate: %v", err)
			}
			cred1, err := s1.ValidCredential(ctx, env.DB.SQL(), ag.View.ID())
			if err != nil {
				t.Fatalf("read cred1: %v", err)
			}

			err1, err2 := runLockedRace(t, env, pool2, ag.View.ID(), "test.grace.end_races_repeat.end_first",
				func(tx *sql.Tx) error {
					c, err := s1.ValidCredential(ctx, tx, ag.View.ID())
					if err != nil {
						return err
					}
					if c.ID != cred1.ID {
						return errCredStale
					}
					return s1.EndRegTokenGrace(ctx, tx, ag.View.ID())
				},
				func(tx *sql.Tx) error {
					_, err := s2.RotateCredential(ctx, tx, ag.View.ID(), ag.RegToken, "", nil, window)
					return err
				},
			)
			if err1 != nil {
				t.Fatalf("token-req EndRegTokenGrace: %v", err1)
			}
			if !errors.Is(err2, identities.ErrTokenInvalid) {
				t.Fatalf("repeat after EndRegTokenGrace = %v, want ErrTokenInvalid", err2)
			}
			gotCred, err := s1.ValidCredential(ctx, env.DB.SQL(), ag.View.ID())
			if err != nil || gotCred.ID != cred1.ID {
				t.Fatalf("credential after lost repeat = (id=%d err=%v), want id=%d", gotCred.ID, err, cred1.ID)
			}
		})

		t.Run("repeat commits first", func(t *testing.T) {
			ag := seedSecretAgentForGrace(t, env, s1, "grace-rep-first")
			if _, err := rotateInTx(t, env, s1, ag.View.ID(), ag.RegToken, window); err != nil {
				t.Fatalf("initial rotate: %v", err)
			}
			cred1, err := s1.ValidCredential(ctx, env.DB.SQL(), ag.View.ID())
			if err != nil {
				t.Fatalf("read cred1: %v", err)
			}

			endCalled := false
			err1, err2 := runLockedRace(t, env, pool2, ag.View.ID(), "test.grace.end_races_repeat.rep_first",
				func(tx *sql.Tx) error {
					_, err := s1.RotateCredential(ctx, tx, ag.View.ID(), ag.RegToken, "", nil, window)
					return err
				},
				func(tx *sql.Tx) error {
					c, err := s2.ValidCredential(ctx, tx, ag.View.ID())
					if err != nil {
						return err
					}
					if c.ID != cred1.ID {
						return errCredStale
					}
					endCalled = true
					return s2.EndRegTokenGrace(ctx, tx, ag.View.ID())
				},
			)
			if err1 != nil {
				t.Fatalf("repeat rotate: %v", err1)
			}
			if !errors.Is(err2, errCredStale) {
				t.Fatalf("token-req after repeat = %v, want errCredStale", err2)
			}
			if endCalled {
				t.Fatal("EndRegTokenGrace ran despite stale credential")
			}
			if rv, err := s1.LookupRegToken(ctx, env.DB.SQL(), ag.RegToken.Reveal()); err != nil || !rv.Valid() {
				t.Fatalf("repeat window token after refused token-req = (valid=%v err=%v), want valid", rv.Valid(), err)
			}
			if n := countGraceRows(t, env, ag.View.ID()); n != 1 {
				t.Fatalf("grace rows after refused token-req = %d, want 1", n)
			}
		})
	})
}

func TestRotateCredential_WindowEndedBeforeLock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		s := newStore(env.DB, true)
		const window = 10 * time.Minute

		ag := seedSecretAgentForGrace(t, env, s, "grace-prelock")
		if _, err := rotateInTx(t, env, s, ag.View.ID(), ag.RegToken, window); err != nil {
			t.Fatalf("initial rotate: %v", err)
		}
		// Simulate handler's pre-lock lookup seeing a valid token in its window.
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("pre-lock lookup = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
		// Another transaction ends the window before the repeat acquires the lock.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, ag.View.ID()); err != nil {
				return err
			}
			return s.EndRegTokenGrace(ctx, tx, ag.View.ID())
		}); err != nil {
			t.Fatalf("EndRegTokenGrace: %v", err)
		}
		if _, err := rotateInTx(t, env, s, ag.View.ID(), ag.RegToken, window); !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("RotateCredential after window ended = %v, want ErrTokenInvalid", err)
		}
	})
}

func TestRule_identity_72_RetiredAgent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)
		const window = 10 * time.Minute

		ag := seedSecretAgentForGrace(t, env, s, "grace-ret")
		if _, err := rotateInTx(t, env, s, ag.View.ID(), ag.RegToken, window); err != nil {
			t.Fatalf("initial rotate: %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag.RegToken.Reveal()); err != nil || !rv.Valid() {
			t.Fatalf("lookup before retire = (valid=%v err=%v), want valid", rv.Valid(), err)
		}
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
			ag.View.ID()); err != nil {
			t.Fatalf("retire agent: %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), ag.RegToken.Reveal()); err != nil || rv != (access.RegTokenView{}) {
			t.Fatalf("retired agent window token = (valid=%v id=%d err=%v), want zero view", rv.Valid(), rv.IdentityID(), err)
		}
	})
}
