//go:build store

package identity

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

type midCancelSeam struct {
	real               *storedelivery.Store
	db                 *store.DB
	blockerID          int64
	boundTokID         int64
	childTimeout       time.Duration // > 0: inner child deadline; 0: use caller ctx directly (outer txCtx variant)
	waitTimeout        time.Duration // lock wait duration for the blocking FOR UPDATE statement
	onRetireOK         atomic.Bool
	writesVerifiedInTx atomic.Bool
	driverErr          error
	inTxErr            error
	waitElapsed        time.Duration
}

func (m *midCancelSeam) OnRetire(ctx context.Context, tx *sql.Tx, identityID int64) error {
	if err := m.real.OnRetire(ctx, tx, identityID); err != nil {
		return err
	}
	m.onRetireOK.Store(true)

	// Witness that Stream A and Stream B writes genuinely occurred inside tx
	// BEFORE triggering any cancellation (#9270/#9271/#9278).
	if err := verifyRetiredWritesInTx(ctx, m.db.Dialect(), tx, identityID, m.boundTokID); err != nil {
		return err
	}
	m.writesVerifiedInTx.Store(true)

	// Now issue a real server-side waiting statement (FOR UPDATE WAIT on an
	// unrelated row held by pool 2) under a shorter deadline so the cancel lands
	// on the database server mid-transaction (#9278/#9303).
	waitCtx := ctx
	var cancel context.CancelFunc
	if m.childTimeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, m.childTimeout)
		defer cancel()
	}
	waitDur := m.waitTimeout
	if waitDur <= 0 {
		waitDur = store.LockWait
	}
	d := m.db.Dialect()
	setup, suffix, reset, err := d.ForUpdate(waitDur)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(waitCtx, setup); err != nil {
			m.driverErr = err
			if m.childTimeout > 0 && waitCtx.Err() != nil {
				m.inTxErr = waitCtx.Err()
				return waitCtx.Err()
			}
			m.inTxErr = err
			return err
		}
	}
	waitStart := time.Now()
	var lockedID int64
	qerr := tx.QueryRowContext(waitCtx,
		"SELECT id FROM identities WHERE id = "+d.Placeholder(1)+suffix, //nolint:gosec // dialect text and placeholder only
		m.blockerID).Scan(&lockedID)
	m.waitElapsed = time.Since(waitStart)
	m.driverErr = qerr
	if qerr == nil && reset != "" {
		_, _ = tx.ExecContext(waitCtx, reset)
	}
	if m.childTimeout > 0 && waitCtx.Err() != nil {
		// Mirror production delivery.Store.OnRetire: return cctx.Err() when set.
		m.inTxErr = waitCtx.Err()
		return waitCtx.Err()
	}
	m.inTxErr = qerr
	return qerr
}

func verifyRetiredWritesInTx(ctx context.Context, d dialect.Dialect, tx *sql.Tx, identityID, boundTokID int64) error {
	p := d.Placeholder
	checks := []struct {
		label string
		query string
		args  []any
		want  int
	}{
		{"retired_at set and admin cleared", "SELECT count(*) FROM identities WHERE id = " + p(1) + " AND retired_at IS NOT NULL AND admin = " + p(2), []any{identityID, d.Bool(false)}, 1},
		{"credentials revoked", "SELECT count(*) FROM credentials WHERE identity_id = " + p(1) + " AND revoked_at IS NULL", []any{identityID}, 0},
		{"reg_tokens revoked", "SELECT count(*) FROM reg_tokens WHERE identity_id = " + p(1) + " AND revoked_at IS NULL", []any{identityID}, 0},
		{"server_tokens removed", "SELECT count(*) FROM server_tokens WHERE identity_id = " + p(1), []any{identityID}, 0},
		{"bound enroll token revoked", "SELECT count(*) FROM enroll_tokens WHERE id = " + p(1) + " AND revoked_at IS NULL", []any{boundTokID}, 0},
		{"sessions closed", "SELECT count(*) FROM sessions WHERE identity_id = " + p(1) + " AND closed_at IS NULL", []any{identityID}, 0},
		{"subscriptions removed", "SELECT count(*) FROM subscriptions WHERE identity_id = " + p(1), []any{identityID}, 0},
		{"inbox hidden", "SELECT count(*) FROM channels WHERE owner_id = " + p(1) + " AND kind = 'inbox' AND live_name IS NOT NULL", []any{identityID}, 0},
	}
	for _, c := range checks {
		var got int
		if err := tx.QueryRowContext(ctx, c.query, c.args...).Scan(&got); err != nil {
			return fmt.Errorf("in-tx verify %s: %w", c.label, err)
		}
		if got != c.want {
			return fmt.Errorf("in-tx verify %s: got %d, want %d", c.label, got, c.want)
		}
	}
	return nil
}

func classifyObservedDriverCancel(engine dialect.Engine, err error) (string, bool) {
	if err == nil {
		return "nil", false
	}
	switch engine {
	case dialect.Oracle:
		var oe *network.OracleError
		if errors.As(err, &oe) && oe.ErrCode == 1013 {
			return "ORA-01013", true
		}
		if errors.Is(err, network.ErrConnReset) {
			return "network.ErrConnReset", true
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "context.DeadlineExceeded", true
		}
		if errors.Is(err, context.Canceled) {
			return "context.Canceled", true
		}
		return fmt.Sprintf("unexpected-oracle(%T)", err), false
	case dialect.Postgres:
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "57014" {
			return "pg:57014", true
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "context.DeadlineExceeded", true
		}
		if errors.Is(err, context.Canceled) {
			return "context.Canceled", true
		}
		return fmt.Sprintf("unexpected-pg(%T)", err), false
	default:
		return "unknown-engine", false
	}
}

func safeDriverSummary(db *store.DB, err error) string {
	if err == nil {
		return "nil"
	}
	parts := []string{
		fmt.Sprintf("type=%T", err),
		fmt.Sprintf("class=%s", db.Class(err)),
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		parts = append(parts, fmt.Sprintf("ora=%d", oe.ErrCode))
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		parts = append(parts, fmt.Sprintf("sqlstate=%s", pe.Code))
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		parts = append(parts, "ctx=deadline_exceeded")
	case errors.Is(err, context.Canceled):
		parts = append(parts, "ctx=canceled")
	}
	if errors.Is(err, network.ErrConnReset) {
		parts = append(parts, "net=conn_reset")
	}
	return strings.Join(parts, " ")
}

type cancelTargetSeed struct {
	adminID     int64
	adminName   string
	admTokHash  string
	targetID    int64
	blockerID   int64
	graceRegRaw string
	currRegRaw  string
	srvTokHash  string
	boundTokID  int64
}

func seedMidCancelFixture(t *testing.T, env *storetest.Env, s *identities.Store, delStore *storedelivery.Store, ts *tokens.Store) cancelTargetSeed {
	t.Helper()
	ctx := t.Context()
	var seed cancelTargetSeed
	targetName := env.Unique("midcancel")
	adminName := env.Unique("midadm")
	blockerName := env.Unique("midblk")

	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if err := locks.Acquire(ctx, tx, env.DB.Dialect(), "admins", store.LockWait); err != nil {
			return err
		}
		adm, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: adminName, Method: "client_secret_basic"})
		if err != nil {
			return err
		}
		if err := s.AddAdmin(ctx, tx, adm.View.ID()); err != nil {
			return err
		}
		_, admHash, err := credential.New(credential.ServerToken)
		if err != nil {
			return err
		}
		if _, _, err := ts.Insert(ctx, tx, adm.View.ID(), admHash, time.Hour); err != nil {
			return err
		}
		seed.adminID = adm.View.ID()
		seed.adminName = adm.View.Name()
		seed.admTokHash = admHash

		blk, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: blockerName, Method: "client_secret_basic"})
		if err != nil {
			return err
		}
		seed.blockerID = blk.View.ID()

		created, err := s.CreateAgent(ctx, tx, identities.NewAgent{
			Name:     targetName,
			Method:   "client_secret_basic",
			RegToken: true,
		})
		if err != nil {
			return err
		}
		seed.targetID = created.View.ID()
		seed.graceRegRaw = created.RegToken.Reveal()

		rot, err := s.RotateCredential(ctx, tx, seed.targetID, created.RegToken, "client_secret_basic", nil, 10*time.Minute)
		if err != nil {
			return err
		}
		seed.currRegRaw = rot.RegToken.Reveal()

		_, hash, err := credential.New(credential.ServerToken)
		if err != nil {
			return err
		}
		if _, _, err := ts.Insert(ctx, tx, seed.targetID, hash, time.Hour); err != nil {
			return err
		}
		seed.srvTokHash = hash

		if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
			return err
		}
		tok, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
			IdentityName: targetName,
			Uses:         1,
			Lifetime:     time.Hour,
		})
		if err != nil {
			return err
		}
		seed.boundTokID = tok.ID
		return nil
	}); err != nil {
		t.Fatalf("seed mid-cancel fixture: %s", safeDriverSummary(env.DB, err))
	}

	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		locked, lerr := idrow.LockLive(ctx, tx, env.DB.Dialect(), seed.targetID)
		if lerr != nil {
			return lerr
		}
		_, oerr := delStore.Open(ctx, tx, storedelivery.OpenParams{Identity: locked, Hint: "mid-sess"})
		return oerr
	}); err != nil {
		t.Fatalf("open session for mid-cancel fixture: %s", safeDriverSummary(env.DB, err))
	}
	return seed
}

func assertNoPartialRevocation(t *testing.T, db *store.DB, seed cancelTargetSeed) {
	t.Helper()
	ctx := t.Context()
	// Build fresh readers on the independent pool (db = second pool) so every
	// check observes committed state from a separate database session (#9304/#9306).
	rs := identities.NewStore(db, identities.Seams{})
	rts := tokens.NewStore(db)

	rec, err := rs.RecordByID(ctx, db.SQL(), seed.targetID)
	if err != nil || rec.View.Retired() || rec.RetiredAt != nil {
		t.Fatalf("identity partially retired: retired=%v retired_at_set=%v (%s)", rec.View.Retired(), rec.RetiredAt != nil, safeDriverSummary(db, err))
	}
	if _, err := rs.ValidCredential(ctx, db.SQL(), seed.targetID); err != nil {
		t.Fatalf("credential partially revoked (%s)", safeDriverSummary(db, err))
	}
	for label, raw := range map[string]string{"grace": seed.graceRegRaw, "current": seed.currRegRaw} {
		if rv, err := rs.LookupRegToken(ctx, db.SQL(), raw); err != nil || rv.IdentityID() != seed.targetID {
			t.Fatalf("%s reg token partially revoked: id=%d (%s)", label, rv.IdentityID(), safeDriverSummary(db, err))
		}
	}
	if p, err := rts.Lookup(ctx, seed.srvTokHash); err != nil || p.IdentityID() != seed.targetID {
		t.Fatalf("server token partially revoked: id=%d (%s)", p.IdentityID(), safeDriverSummary(db, err))
	}
	p := db.Dialect().Placeholder
	var unrevokedTok, openSess, subs, liveInbox int
	if err := db.SQL().QueryRowContext(ctx, "SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NULL", seed.boundTokID).Scan(&unrevokedTok); err != nil {
		t.Fatalf("enroll_tokens check (%s)", safeDriverSummary(db, err))
	}
	if err := db.SQL().QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE identity_id = "+p(1)+" AND closed_at IS NULL", seed.targetID).Scan(&openSess); err != nil {
		t.Fatalf("sessions check (%s)", safeDriverSummary(db, err))
	}
	if err := db.SQL().QueryRowContext(ctx, "SELECT count(*) FROM subscriptions WHERE identity_id = "+p(1), seed.targetID).Scan(&subs); err != nil {
		t.Fatalf("subscriptions check (%s)", safeDriverSummary(db, err))
	}
	if err := db.SQL().QueryRowContext(ctx, "SELECT count(*) FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox' AND live_name IS NOT NULL", seed.targetID).Scan(&liveInbox); err != nil {
		t.Fatalf("channels check (%s)", safeDriverSummary(db, err))
	}
	if unrevokedTok != 1 || openSess != 1 || subs < 1 || liveInbox != 1 {
		t.Fatalf("partial revocation after mid-OnRetire cancel: tok=%d openSess=%d subs=%d inbox=%d", unrevokedTok, openSess, subs, liveInbox)
	}
}

func assertAdminsReleasedWait5(t *testing.T, pool *store.DB) {
	t.Helper()
	if err := pool.InTx(t.Context(), func(tx *sql.Tx) error {
		return locks.Acquire(t.Context(), tx, pool.Dialect(), "admins", store.LockWait)
	}); err != nil {
		t.Fatalf("admins lock not released within WAIT 5 (%s)", safeDriverSummary(pool, err))
	}
}

// TestRetire_RealMidOnRetireCancellation is the real per-engine cancellation
// test specified by Lead #9241/#9272/#9273, Security #9271, Codex #9270, and
// oracle-db-admin #9278. It runs in package identity so retireError and
// Handlers.RetireIdentity (including the cancel_cause="deadline_exceeded" audit
// line) are exercised directly against real PostgreSQL and Oracle cancellations.
func TestRetire_RealMidOnRetireCancellation(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		chStore := channels.NewStore(env.DB)
		delStore := storedelivery.NewStore(env.DB, chStore, storedelivery.Options{
			Inboxes:                true,
			SessionLease:           time.Minute,
			SessionRetention:       24 * time.Hour,
			CatchupMaxAge:          24 * time.Hour,
			CatchupMaxMessages:     100,
			MaxSessionsPerIdentity: 10,
		})
		ts := tokens.NewStore(env.DB)
		idemStore := idempotency.NewStore(env.DB, 24*time.Hour)
		other := env.SecondPool(t)

		holdBlocker := func(t *testing.T, blockerID int64) func() {
			t.Helper()
			btx, err := other.SQL().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := btx.ExecContext(t.Context(),
				"SELECT id FROM identities WHERE id = "+other.Dialect().Placeholder(1)+" FOR UPDATE", //nolint:gosec // dialect placeholder only
				blockerID); err != nil {
				_ = btx.Rollback()
				t.Fatalf("hold unrelated blocker row: %s", safeDriverSummary(other, err))
			}
			return func() { _ = btx.Rollback() }
		}

		t.Run("inner_deadline_both_contexts_live", func(t *testing.T) {
			seam := &midCancelSeam{real: delStore, db: env.DB, childTimeout: 250 * time.Millisecond, waitTimeout: store.LockWait}
			s := identities.NewStore(env.DB, identities.Seams{Inbox: delStore, Retire: seam})
			seed := seedMidCancelFixture(t, env, s, delStore, ts)
			seam.blockerID = seed.blockerID
			seam.boundTokID = seed.boundTokID

			releaseBlocker := holdBlocker(t, seed.blockerID)
			defer releaseBlocker()

			var logBuf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			deps := kit.Deps{DB: env.DB, Log: log, Idem: idemStore}
			h := New(deps, Stores{Identities: s, Tokens: ts})

			principal, err := ts.Lookup(t.Context(), seed.admTokHash)
			if err != nil {
				t.Fatalf("lookup admin principal (%s)", safeDriverSummary(env.DB, err))
			}
			reqCtx := access.WithPrincipal(t.Context(), principal)

			_, err = h.RetireIdentity(reqCtx, api.RetireIdentityRequestObject{IdentityId: seed.targetID})
			releaseBlocker()

			if !seam.onRetireOK.Load() || !seam.writesVerifiedInTx.Load() {
				t.Fatalf("cancellation fired before writes were witnessed: onRetireOK=%v writesVerifiedInTx=%v (%s)",
					seam.onRetireOK.Load(), seam.writesVerifiedInTx.Load(), safeDriverSummary(env.DB, err))
			}
			if err == nil {
				t.Fatal("expected error from mid-OnRetire cancellation")
			}
			if errors.Is(err, store.ErrCommitUnknown) {
				t.Fatalf("mid-OnRetire cancellation must not report ErrCommitUnknown (%s)", safeDriverSummary(env.DB, err))
			}
			if !errors.Is(seam.inTxErr, context.DeadlineExceeded) {
				t.Fatalf("inner deadline error (%s), want context.DeadlineExceeded", safeDriverSummary(env.DB, seam.inTxErr))
			}
			cause, ok := classifyObservedDriverCancel(env.Engine, seam.driverErr)
			t.Logf("inner_deadline_both_contexts_live: engine=%s driver_cause=%s db_class=%s wait_elapsed=%s",
				env.Engine, cause, env.DB.Class(seam.driverErr), seam.waitElapsed.Round(time.Millisecond))
			if !ok {
				t.Fatalf("unexpected driver cancel cause %s (%s)", cause, safeDriverSummary(env.DB, seam.driverErr))
			}

			// Verify Handlers.RetireIdentity mapped to retryable 503 unavailable via retireError,
			// and verify retireError directly with both contexts live.
			pe := problem.From(err)
			if pe.Code != problem.Unavailable || problem.Status(pe.Code) != http.StatusServiceUnavailable || !pe.Retryable {
				t.Fatalf("RetireIdentity problem = %+v, want retryable 503 unavailable", pe)
			}
			direct := problem.From(retireError(reqCtx, t.Context(), deps, seam.inTxErr))
			if direct.Code != problem.Unavailable || !direct.Retryable {
				t.Fatalf("retireError(live, live, inTxErr) = %+v, want retryable 503 unavailable", direct)
			}

			// Verify audit line records outcome="unavailable" and cancel_cause="deadline_exceeded" (#9273 item 2).
			foundAudit := false
			for line := range strings.Lines(logBuf.String()) {
				if strings.TrimSpace(line) == "" {
					continue
				}
				var rec map[string]any
				if uerr := json.Unmarshal([]byte(line), &rec); uerr != nil {
					t.Fatalf("unmarshal audit log: %v", uerr)
				}
				if rec["audit"] == true && rec["operation"] == "retire_identity" {
					foundAudit = true
					if rec["outcome"] != "unavailable" || rec["cancel_cause"] != "deadline_exceeded" {
						t.Fatalf("audit line = %v, want outcome=unavailable cancel_cause=deadline_exceeded", rec)
					}
				}
			}
			if !foundAudit {
				t.Fatalf("missing retire_identity audit line in log: %s", logBuf.String())
			}

			// Zero partial revocation observed from independent pool 2 + admins released via WAIT 5.
			assertNoPartialRevocation(t, other, seed)
			assertAdminsReleasedWait5(t, other)
		})

		t.Run("outer_txctx_expires_mid_wait", func(t *testing.T) {
			// Covers retireError's outer-txCtx override path (#9278 item 4, #9303):
			// outer txCtx expires mid-wait with ample headroom over the in-tx writes
			// (500ms on Postgres; 5s on Oracle over ~50-60 ADB exchanges), while the
			// seam's FOR UPDATE waits longer so the cancel always lands mid-wait.
			txTimeout, waitTimeout := 500*time.Millisecond, 5*time.Second
			if env.Engine == dialect.Oracle {
				txTimeout, waitTimeout = 5*time.Second, 15*time.Second
			}
			seam := &midCancelSeam{real: delStore, db: env.DB, childTimeout: 0, waitTimeout: waitTimeout}
			s := identities.NewStore(env.DB, identities.Seams{Inbox: delStore, Retire: seam})
			seed := seedMidCancelFixture(t, env, s, delStore, ts)
			seam.blockerID = seed.blockerID
			seam.boundTokID = seed.boundTokID

			releaseBlocker := holdBlocker(t, seed.blockerID)
			defer releaseBlocker()

			reqCtx := t.Context()
			txCtx, txCancel := context.WithTimeout(reqCtx, txTimeout)
			defer txCancel()

			txErr := env.DB.InTx(txCtx, func(tx *sql.Tx) error {
				found, lerr := s.LockForRetire(txCtx, tx, seed.targetID)
				if lerr != nil {
					return lerr
				}
				if !found {
					return errors.New("seeded target not found")
				}
				target, lerr := idrow.Lock(txCtx, tx, env.DB.Dialect(), seed.targetID)
				if lerr != nil {
					return lerr
				}
				_, _, rerr := s.Retire(txCtx, tx, target, false)
				return rerr
			})
			releaseBlocker()

			if !seam.onRetireOK.Load() || !seam.writesVerifiedInTx.Load() {
				t.Fatalf("outer txCtx expired before writes were witnessed: onRetireOK=%v writesVerifiedInTx=%v (%s)",
					seam.onRetireOK.Load(), seam.writesVerifiedInTx.Load(), safeDriverSummary(env.DB, txErr))
			}
			if !errors.Is(txCtx.Err(), context.DeadlineExceeded) || reqCtx.Err() != nil {
				t.Fatalf("expected outer txCtx DeadlineExceeded with live reqCtx: txCtx=%v reqCtx=%v", txCtx.Err(), reqCtx.Err())
			}
			if txErr == nil || errors.Is(txErr, store.ErrCommitUnknown) {
				t.Fatalf("unexpected outer txErr (%s)", safeDriverSummary(env.DB, txErr))
			}
			cause, ok := classifyObservedDriverCancel(env.Engine, seam.driverErr)
			t.Logf("outer_txctx_expires_mid_wait: engine=%s driver_cause=%s db_class=%s wait_elapsed=%s",
				env.Engine, cause, env.DB.Class(txErr), seam.waitElapsed.Round(time.Millisecond))
			if !ok {
				t.Fatalf("unexpected outer driver cancel cause %s (%s)", cause, safeDriverSummary(env.DB, seam.driverErr))
			}

			// Map real txErr through retireError with expired txCtx and live reqCtx.
			deps := kit.Deps{DB: env.DB}
			mapped := retireError(reqCtx, txCtx, deps, txErr)
			if errors.Is(mapped, store.ErrCommitUnknown) {
				t.Fatalf("retireError marked outer cancel as commit_unknown (%s)", safeDriverSummary(env.DB, mapped))
			}
			pe := problem.From(mapped)
			if pe.Code != problem.Unavailable || problem.Status(pe.Code) != http.StatusServiceUnavailable || !pe.Retryable {
				t.Fatalf("retireError(live, expired, txErr) = %+v, want retryable 503 unavailable", pe)
			}

			// Zero partial revocation observed from independent pool 2 + admins released via WAIT 5.
			assertNoPartialRevocation(t, other, seed)
			assertAdminsReleasedWait5(t, other)
		})
	})
}
