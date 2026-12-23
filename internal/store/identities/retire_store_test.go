//go:build store

package identities_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func retireInTx(ctx context.Context, t *testing.T, db *store.DB, s *identities.Store, targetID int64, host bool) (access.IdentityView, bool, error) {
	t.Helper()
	var (
		out     access.IdentityView
		changed bool
	)
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		found, err := s.LockForRetire(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if !found {
			return ports.ErrNotFound
		}
		target, err := idrow.Lock(ctx, tx, db.Dialect(), targetID)
		if err != nil {
			return err
		}
		out, changed, err = s.Retire(ctx, tx, target, host)
		return err
	})
	return out, changed, err
}

func startPausedRetire(ctx context.Context, t *testing.T, env *storetest.Env, s *identities.Store, targetID int64) (release func(), done <-chan error) {
	t.Helper()
	reached, rel := hook.Pause(t, "identities.retire.after_lock_for_retire")
	ch := make(chan error, 1)
	go func() {
		_, _, err := retireInTx(ctx, t, env.DB, s, targetID, false)
		ch <- err
	}()
	select {
	case <-reached:
	case err := <-ch:
		rel()
		t.Fatalf("retire returned before pause: %v", err)
	case <-time.After(15 * time.Second):
		rel()
		t.Fatal("retire did not reach after_lock_for_retire")
	}
	return rel, ch
}

func assertRetiredClean(t *testing.T, env *storetest.Env, _ *identities.Store, id int64, name string) {
	t.Helper()
	fixture.AssertRetiredClean(t, env.DB, id, name)
}

func TestRule_identity_57_Revocations(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		fakeRetire := &portstest.Retire{}
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: fakeRetire})
		ts := tokens.NewStore(env.DB)

		name := env.Unique("retrev")
		var (
			created     identities.CreatedAgent
			graceRegRaw string
			currRegRaw  string
			srvTokHash  string
			resetSec    secret.String
			nameSec     secret.String
			unboundSec  secret.String
		)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			created, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     name,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			graceRegRaw = created.RegToken.Reveal()

			// Rotate credential with an open grace window so both current and
			// superseded (grace) reg tokens are valid before retirement.
			rot, err := s.RotateCredential(ctx, tx, created.View.ID(), created.RegToken, "client_secret_basic", nil, 10*time.Minute)
			if err != nil {
				return err
			}
			currRegRaw = rot.RegToken.Reveal()

			// Issue a live server access token.
			_, hash, err := credential.New(credential.ServerToken)
			if err != nil {
				return err
			}
			if _, _, err := ts.Insert(ctx, tx, created.View.ID(), hash, time.Hour); err != nil {
				return err
			}
			srvTokHash = hash

			// Issue an id-bound reset token, a name-bound token, and an unbound token.
			if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
				return err
			}
			tid := created.View.ID()
			_, resetSec, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: name,
				IdentityID:   &tid,
				Uses:         1,
				Lifetime:     time.Hour,
				Replaces:     true,
			})
			if err != nil {
				return err
			}

			_, nameSec, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: name,
				Uses:         1,
				Lifetime:     time.Hour,
			})
			if err != nil {
				return err
			}

			_, unboundSec, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				Uses:     2,
				Lifetime: time.Hour,
			})
			return err
		}); err != nil {
			t.Fatalf("seed identity for retirement: %v", err)
		}

		// Sanity: both reg tokens, server token, and credentials are valid pre-retire.
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), created.View.ID()); err != nil {
			t.Fatalf("ValidCredential before retire: %v", err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), graceRegRaw); err != nil || v.IdentityID() != created.View.ID() {
			t.Fatalf("grace reg token before retire: view=%+v err=%v", v, err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), currRegRaw); err != nil || v.IdentityID() != created.View.ID() {
			t.Fatalf("current reg token before retire: view=%+v err=%v", v, err)
		}
		if p, err := ts.Lookup(ctx, srvTokHash); err != nil || p.IdentityID() != created.View.ID() {
			t.Fatalf("server token before retire: principal=%+v err=%v", p, err)
		}

		v, changed, err := retireInTx(ctx, t, env.DB, s, created.View.ID(), false)
		if err != nil {
			t.Fatalf("Retire: %v", err)
		}
		if !changed || !v.Retired() || v.Admin() {
			t.Fatalf("Retire view=%+v changed=%v", v, changed)
		}
		if len(fakeRetire.IDs) != 1 || fakeRetire.IDs[0] != created.View.ID() {
			t.Fatalf("OnRetire called with %v, want [%d]", fakeRetire.IDs, created.View.ID())
		}

		// After retirement: credential, current+grace reg tokens, server token,
		// reset token, and name-bound token are all invalid; unbound stays valid.
		assertRetiredClean(t, env, s, created.View.ID(), name)
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), created.View.ID()); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("ValidCredential after retire = %v, want ErrNotFound", err)
		}
		for label, raw := range map[string]string{"grace": graceRegRaw, "current": currRegRaw} {
			if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), raw); err != nil || rv.IdentityID() != 0 {
				t.Fatalf("%s reg token after retire: view=%+v err=%v", label, rv, err)
			}
		}
		if _, err := ts.Lookup(ctx, srvTokHash); !errors.Is(err, tokens.ErrNotFound) {
			t.Fatalf("server token after retire = %v, want tokens.ErrNotFound", err)
		}
		for label, tok := range map[string]secret.String{"reset": resetSec, "name-bound": nameSec} {
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, rerr := s.Register(ctx, tx, identities.Registration{Name: name, Token: tok}, identities.ModeEnrollment)
				return rerr
			})
			if !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("%s token after retire = %v, want ErrTokenInvalid", label, err)
			}
		}
		// Unbound enrollment token still registers a fresh agent.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, rerr := s.Register(ctx, tx, identities.Registration{
				Name:  env.Unique("surv"),
				Token: unboundSec,
			}, identities.ModeEnrollment)
			return rerr
		}); err != nil {
			t.Fatalf("unbound token after retire failed: %v", err)
		}

		// Retiring a second time succeeds with changed=false and does not re-call OnRetire.
		v2, changed2, err := retireInTx(ctx, t, env.DB, s, created.View.ID(), false)
		if err != nil || changed2 || !v2.Retired() {
			t.Fatalf("second Retire: view=%+v changed=%v err=%v", v2, changed2, err)
		}
		if len(fakeRetire.IDs) != 1 {
			t.Fatalf("OnRetire called %d times after second Retire, want 1", len(fakeRetire.IDs))
		}
	})
}

func TestRule_identity_69_NoNotice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		targetID := createAdminTestAgent(t, env, s, "nonotice")

		commitBefore, _, err := counters.Read(ctx, env.DB.SQL(), env.DB.Dialect())
		if err != nil {
			t.Fatal(err)
		}
		var msgsBefore int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&msgsBefore); err != nil {
			t.Fatal(err)
		}

		if _, changed, err := retireInTx(ctx, t, env.DB, s, targetID, false); err != nil || !changed {
			t.Fatalf("Retire: changed=%v err=%v", changed, err)
		}

		commitAfter, _, err := counters.Read(ctx, env.DB.SQL(), env.DB.Dialect())
		if err != nil {
			t.Fatal(err)
		}
		var msgsAfter int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM messages").Scan(&msgsAfter); err != nil {
			t.Fatal(err)
		}
		if commitAfter != commitBefore || msgsAfter != msgsBefore {
			t.Fatalf("Retire wrote messages: commit %d->%d msgs %d->%d", commitBefore, commitAfter, msgsBefore, msgsAfter)
		}
	})
}

func TestRetire_OneTransaction(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		boom := errors.New("delivery retire failed")
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{Err: boom}})

		var created identities.CreatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			created, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("onetx"),
				Method:   "client_secret_basic",
				RegToken: true,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		_, _, err := retireInTx(ctx, t, env.DB, s, created.View.ID(), false)
		if !errors.Is(err, boom) {
			t.Fatalf("Retire error = %v, want %v", err, boom)
		}

		// Nothing from steps 3 or 4 was committed.
		rec, err := s.RecordByID(ctx, env.DB.SQL(), created.View.ID())
		if err != nil || rec.View.Retired() || rec.RetiredAt != nil {
			t.Fatalf("identity modified after OnRetire failure: rec=%+v err=%v", rec, err)
		}
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), created.View.ID()); err != nil {
			t.Fatalf("credential revoked despite OnRetire failure: %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.IdentityID() != created.View.ID() {
			t.Fatalf("reg token revoked despite OnRetire failure: view=%+v err=%v", rv, err)
		}
	})
}

func TestRule_identity_43_RetireLastAdmin(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		clearAllAdmins(t, env, s)
		t.Cleanup(func() { clearAllAdmins(t, env, s) })

		// Server identity is refused with ErrReserved even with host=true.
		var serverID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE kind = 'server'").Scan(&serverID); err != nil {
			t.Fatalf("find server id: %v", err)
		}
		for _, host := range []bool{false, true} {
			if _, _, err := retireInTx(ctx, t, env.DB, s, serverID, host); !errors.Is(err, identities.ErrReserved) {
				t.Fatalf("Retire(server, host=%v) = %v, want ErrReserved", host, err)
			}
		}

		var a1, a2 int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			c1, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("adm1"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			if err := s.AddAdmin(ctx, tx, c1.View.ID()); err != nil {
				return err
			}
			a1 = c1.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// With only one live admin, host=false returns ErrLastAdmin.
		if _, _, err := retireInTx(ctx, t, env.DB, s, a1, false); !errors.Is(err, identities.ErrLastAdmin) {
			t.Fatalf("Retire(last admin, host=false) = %v, want ErrLastAdmin", err)
		}

		// Adding a second admin lets a1 retire with host=false; admin is cleared
		// to false (identity-51, identity-55) while admin_refs stays as history.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			c2, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("adm2"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			if err := s.AddAdmin(ctx, tx, c2.View.ID()); err != nil {
				return err
			}
			a2 = c2.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if v, changed, err := retireInTx(ctx, t, env.DB, s, a1, false); err != nil || !changed || !v.Retired() || v.Admin() {
			t.Fatalf("Retire(a1 with second admin): view=%+v changed=%v err=%v", v, changed, err)
		}
		// Retired former admin has admin=false in DB and never counts toward LiveAdminCount.
		rec1, err := s.RecordByID(ctx, env.DB.SQL(), a1)
		if err != nil || !rec1.View.Retired() || rec1.View.Admin() {
			t.Fatalf("RecordByID(a1) = %+v, err=%v; want retired and admin=false", rec1, err)
		}
		var refCount int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+env.DB.Dialect().Placeholder(1), a1).Scan(&refCount); err != nil || refCount != 1 {
			t.Fatalf("admin_refs count for retired admin = %d (err=%v), want 1", refCount, err)
		}

		// Now a2 is the last live admin: retired a1 does not satisfy the guard.
		if _, _, err := retireInTx(ctx, t, env.DB, s, a2, false); !errors.Is(err, identities.ErrLastAdmin) {
			t.Fatalf("Retire(a2 last admin, host=false) = %v, want ErrLastAdmin", err)
		}
		if v, changed, err := retireInTx(ctx, t, env.DB, s, a2, true); err != nil || !changed || !v.Retired() || v.Admin() {
			t.Fatalf("Retire(a2 last admin, host=true): view=%+v changed=%v err=%v", v, changed, err)
		}
	})
}

func TestRetire_LocksNameBoundTokenBeforeIdentity(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		name := env.Unique("locknb")
		var (
			targetID int64
			tokID    int64
		)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			targetID = c.View.ID()
			if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
				return err
			}
			tok, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: name,
				Uses:         1,
				Lifetime:     time.Hour,
			})
			if err != nil {
				return err
			}
			tokID = tok.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Hold a row lock on the name-bound enrollment token from a second pool
		// (matching Register's lock order: enroll_tokens before identities).
		other := env.SecondPool(t)
		otherTx, err := other.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = otherTx.Rollback() }()
		p := other.Dialect().Placeholder
		if _, err := otherTx.ExecContext(ctx,
			"SELECT id FROM enroll_tokens WHERE id = "+p(1)+" FOR UPDATE", tokID); err != nil { //nolint:gosec // dialect placeholder only; id is bound
			t.Fatalf("lock name-bound enroll token: %v", err)
		}

		reached, release := hook.Pause(t, "identities.retire.after_lock_for_retire")
		defer release()
		done := make(chan error, 1)
		go func() {
			_, _, rerr := retireInTx(ctx, t, env.DB, s, targetID, false)
			done <- rerr
		}()

		// LockForRetire must wait on the name-bound token lock before reaching
		// after_lock_for_retire (and before locking identities).
		env.WaitForLockWaiter(t, done)
		select {
		case <-reached:
			t.Fatal("LockForRetire completed while name-bound enroll token lock was held")
		default:
		}

		if err := otherTx.Rollback(); err != nil {
			t.Fatalf("release name-bound enroll token lock: %v", err)
		}
		select {
		case <-reached:
		case rerr := <-done:
			t.Fatalf("Retire returned before hook after lock release: %v", rerr)
		case <-time.After(15 * time.Second):
			t.Fatal("LockForRetire did not progress after releasing name-bound token lock")
		}
		release()
		if rerr := <-done; rerr != nil {
			t.Fatalf("Retire after lock release: %v", rerr)
		}
	})
}

// TestRetire_ConcurrentIssueAndRevokeNoDeadlock verifies the DBA Ruling 1/2/3
// lock order under contention in BOTH orders:
//  1. retire_first: LockForRetire holds admins -> LockForIssue waits cleanly.
//  2. issue_first: LockForIssue holds admins and inserts a bound token ->
//     LockForRetire waits on admins, then sees and revokes the new token (#9248).
//  3. RevokeEnrollToken by target admin vs Retire in both orders -> zero
//     40P01/ORA-00060 deadlocks and winner clearly distinguished.
func TestRetire_ConcurrentIssueAndRevokeNoDeadlock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		other := env.SecondPool(t)
		sOther := identities.NewStore(other, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})

		t.Run("retire_first_LockForIssue_blocks_on_admins", func(t *testing.T) {
			name := env.Unique("blkiss")
			var targetID int64
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
				if err != nil {
					return err
				}
				targetID = c.View.ID()
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			release, retireErr := startPausedRetire(ctx, t, env, s, targetID)
			defer release()

			issueErr := make(chan error, 1)
			go func() {
				err := other.InTx(ctx, func(tx *sql.Tx) error {
					if lerr := sOther.LockForIssue(ctx, tx, store.LockWait); lerr != nil {
						return lerr
					}
					_, _, ierr := sOther.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
						IdentityName: name,
						Uses:         1,
						Lifetime:     time.Hour,
					})
					return ierr
				})
				issueErr <- err
			}()

			// IssueEnrollToken must block on lock_rows("admins") until Retire commits.
			env.WaitForLockWaiter(t, issueErr)
			release()

			if err := <-retireErr; err != nil {
				t.Fatalf("Retire failed: %v", err)
			}
			if err := <-issueErr; err != nil {
				if env.DB.Class(err) == dialect.Deadlock || other.Class(err) == dialect.Deadlock {
					t.Fatalf("deadlock between LockForRetire and LockForIssue: %v", err)
				}
				t.Fatalf("LockForIssue after Retire commit failed: %v", err)
			}
		})

		t.Run("issue_first_Retire_waits_then_revokes_new_token", func(t *testing.T) {
			name := env.Unique("issfirst")
			var targetID int64
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
				if err != nil {
					return err
				}
				targetID = c.View.ID()
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			issueLocked := make(chan struct{})
			issueRelease := make(chan struct{})
			var releaseOnce sync.Once
			relIssue := func() { releaseOnce.Do(func() { close(issueRelease) }) }
			defer relIssue()

			var issuedSec secret.String
			issueErr := make(chan error, 1)
			go func() {
				err := other.InTx(ctx, func(tx *sql.Tx) error {
					if lerr := sOther.LockForIssue(ctx, tx, store.LockWait); lerr != nil {
						return lerr
					}
					var ierr error
					_, issuedSec, ierr = sOther.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
						IdentityName: name,
						Uses:         1,
						Lifetime:     time.Hour,
					})
					if ierr != nil {
						return ierr
					}
					close(issueLocked)
					<-issueRelease
					return nil
				})
				issueErr <- err
			}()

			select {
			case <-issueLocked:
			case err := <-issueErr:
				t.Fatalf("issue failed before lock handoff: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("issue did not acquire admins lock")
			}

			retireErr := make(chan error, 1)
			go func() {
				_, _, err := retireInTx(ctx, t, env.DB, s, targetID, false)
				retireErr <- err
			}()

			// Retire must block on lock_rows("admins") until issue commits.
			env.WaitForLockWaiter(t, retireErr)
			relIssue()

			if err := <-issueErr; err != nil {
				t.Fatalf("issue_first: IssueEnrollToken failed: %v", err)
			}
			if err := <-retireErr; err != nil {
				if env.DB.Class(err) == dialect.Deadlock {
					t.Fatalf("issue_first: deadlock: %v", err)
				}
				t.Fatalf("issue_first: Retire failed: %v", err)
			}
			// Retire's prelock saw the newly committed bound token and revoked it.
			assertRetiredClean(t, env, s, targetID, name)
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, rerr := s.Register(ctx, tx, identities.Registration{Name: name, Token: issuedSec}, identities.ModeEnrollment)
				return rerr
			})
			if !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("issue_first: newly issued bound token = %v, want ErrTokenInvalid", err)
			}
		})

		t.Run("RevokeEnrollToken_by_target_admin_vs_Retire_never_deadlocks", func(t *testing.T) {
			for _, order := range []string{"retire_first", "revoke_first"} {
				t.Run(order, func(t *testing.T) {
					clearAllAdmins(t, env, s)
					t.Cleanup(func() { clearAllAdmins(t, env, s) })

					name := env.Unique("revrace")
					var targetID, tokID int64
					if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
						// Keep two admins so target can be retired.
						c1, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("otheradm"), Method: "client_secret_basic"})
						if err != nil {
							return err
						}
						if err := s.AddAdmin(ctx, tx, c1.View.ID()); err != nil {
							return err
						}
						c2, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
						if err != nil {
							return err
						}
						if err := s.AddAdmin(ctx, tx, c2.View.ID()); err != nil {
							return err
						}
						targetID = c2.View.ID()
						if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
							return err
						}
						tok, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
							IdentityName: name,
							Uses:         1,
							Lifetime:     time.Hour,
						})
						if err != nil {
							return err
						}
						tokID = tok.ID
						return nil
					}); err != nil {
						t.Fatal(err)
					}

					// Revoke path mimics handler: LockEnrollToken -> idrow.Lock(target) -> RevokeEnrollToken.
					runRevoke := func(beforeIdentityLock func()) (bool, error) {
						var targetRetiredAtLock bool
						err := other.InTx(ctx, func(tx *sql.Tx) error {
							if err := sOther.LockEnrollToken(ctx, tx, tokID); err != nil {
								return err
							}
							if beforeIdentityLock != nil {
								beforeIdentityLock()
							}
							v, err := idrow.Lock(ctx, tx, other.Dialect(), targetID)
							if err != nil {
								return err
							}
							if v.Retired() {
								targetRetiredAtLock = true
								return ports.ErrRetired
							}
							_, err = sOther.RevokeEnrollToken(ctx, tx, tokID)
							return err
						})
						return targetRetiredAtLock, err
					}

					if order == "retire_first" {
						release, retireCh := startPausedRetire(ctx, t, env, s, targetID)
						defer release()

						type revRes struct {
							sawRetired bool
							err        error
						}
						revCh := make(chan revRes, 1)
						revDone := make(chan error, 1)
						go func() {
							saw, err := runRevoke(nil)
							revCh <- revRes{saw, err}
							revDone <- err
						}()
						// Watch revoke (the actual waiter), never the deliberately paused retireCh (#9237).
						env.WaitForLockWaiter(t, revDone)
						release()

						if err := <-retireCh; err != nil {
							t.Fatalf("Retire failed: %v", err)
						}
						r := <-revCh
						if other.Class(r.err) == dialect.Deadlock {
							t.Fatalf("deadlock in retire_first: %v", r.err)
						}
						// Retire won: revoke saw the target retired at identity lock.
						if !r.sawRetired || !errors.Is(r.err, ports.ErrRetired) {
							t.Fatalf("retire_first: revoke sawRetired=%v err=%v, want true/ErrRetired", r.sawRetired, r.err)
						}
					} else {
						// Revoke locks enroll_tokens first, pauses before locking target
						// identity while Retire blocks on enroll_tokens inside LockForRetire.
						revLocked := make(chan struct{})
						revRelease := make(chan struct{})
						var releaseOnce sync.Once
						relRev := func() { releaseOnce.Do(func() { close(revRelease) }) }
						defer relRev()

						type revRes struct {
							sawRetired bool
							err        error
						}
						revCh := make(chan revRes, 1)
						go func() {
							saw, err := runRevoke(func() {
								close(revLocked)
								<-revRelease
							})
							revCh <- revRes{saw, err}
						}()
						select {
						case <-revLocked:
						case r := <-revCh:
							t.Fatalf("revoke_first: revoke exited before locking: sawRetired=%v err=%v", r.sawRetired, r.err)
						case <-time.After(15 * time.Second):
							t.Fatal("revoke_first: revoke did not lock enroll_token")
						}

						retireCh := make(chan error, 1)
						go func() {
							_, _, err := retireInTx(ctx, t, env.DB, s, targetID, false)
							retireCh <- err
						}()
						env.WaitForLockWaiter(t, retireCh)
						relRev()

						r := <-revCh
						if other.Class(r.err) == dialect.Deadlock {
							t.Fatalf("deadlock in revoke_first: %v", r.err)
						}
						if r.err != nil || r.sawRetired {
							t.Fatalf("revoke_first: revoke sawRetired=%v err=%v, want false/nil", r.sawRetired, r.err)
						}
						if err := <-retireCh; err != nil {
							if env.DB.Class(err) == dialect.Deadlock {
								t.Fatalf("deadlock in revoke_first retire: %v", err)
							}
							t.Fatalf("revoke_first: Retire failed: %v", err)
						}
					}

					// In both orders: target is retired and token is revoked.
					rec, err := s.RecordByID(ctx, env.DB.SQL(), targetID)
					if err != nil || !rec.View.Retired() {
						t.Fatalf("target not retired: rec=%+v err=%v", rec, err)
					}
					p := env.DB.Dialect().Placeholder
					var revokedCount int
					if err := env.DB.SQL().QueryRowContext(ctx,
						"SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NOT NULL", tokID).Scan(&revokedCount); err != nil || revokedCount != 1 {
						t.Fatalf("token revoked_at count = %d (err=%v), want 1", revokedCount, err)
					}
				})
			}
		})
	})
}

// TestRetire_SpendResetTokenRace exercises the security #9157/#9233 race that
// could otherwise mint a fresh live credential on a retired identity: an
// identity_id-bound reset token (replaces=true, from ResetCredential) spent via
// Register in credential-replacement mode racing against Retire in BOTH
// deterministic orders via pause hooks, on both engines.
func TestRetire_SpendResetTokenRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Reset: &portstest.Reset{}, Retire: &portstest.Retire{}})
		other := env.SecondPool(t)
		sOther := identities.NewStore(other, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})

		seedResetTarget := func(t *testing.T) (id int64, name string, resetSec secret.String) {
			t.Helper()
			name = env.Unique("rstspend")
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic", RegToken: true})
				if err != nil {
					return err
				}
				id = c.View.ID()
				if err := s.LockForReset(ctx, tx, id); err != nil {
					return err
				}
				v, err := idrow.Lock(ctx, tx, env.DB.Dialect(), id)
				if err != nil {
					return err
				}
				_, resetSec, err = s.ResetCredential(ctx, tx, v)
				return err
			}); err != nil {
				t.Fatalf("seed reset target: %v", err)
			}
			return id, name, resetSec
		}

		t.Run("spend_first", func(t *testing.T) {
			targetID, name, resetSec := seedResetTarget(t)
			reached, relSpend := hook.Pause(t, "identities.enroll.after_spend")
			defer relSpend()

			type regResult struct {
				reg identities.Registered
				err error
			}
			regCh := make(chan regResult, 1)
			go func() {
				var out identities.Registered
				err := other.InTx(ctx, func(tx *sql.Tx) error {
					var rerr error
					out, rerr = sOther.Register(ctx, tx, identities.Registration{Name: name, Token: resetSec}, identities.ModeEnrollment)
					return rerr
				})
				regCh <- regResult{out, err}
			}()
			select {
			case <-reached:
			case r := <-regCh:
				t.Fatalf("spend_first: Register exited before after_spend: %+v %v", r.reg, r.err)
			case <-time.After(15 * time.Second):
				t.Fatal("spend_first: Register did not reach after_spend")
			}

			// Retire must block on the reset token's enroll_tokens row lock until Register commits.
			retireCh := make(chan error, 1)
			go func() {
				_, _, err := retireInTx(ctx, t, env.DB, s, targetID, false)
				retireCh <- err
			}()
			env.WaitForLockWaiter(t, retireCh)
			relSpend()

			r := <-regCh
			if other.Class(r.err) == dialect.Deadlock {
				t.Fatalf("spend_first: deadlock in Register: %v", r.err)
			}
			if r.err != nil || !r.reg.Replaced {
				t.Fatalf("spend_first: Register = (replaced=%v, err=%v), want replaced=true, nil", r.reg.Replaced, r.err)
			}
			if err := <-retireCh; err != nil {
				if env.DB.Class(err) == dialect.Deadlock {
					t.Fatalf("spend_first: deadlock in Retire: %v", err)
				}
				t.Fatalf("spend_first: Retire failed: %v", err)
			}
			// Retire revoked the newly minted credential and reg token too.
			if rv, err := sOther.LookupRegToken(ctx, other.SQL(), r.reg.Agent.RegToken.Reveal()); err != nil || rv.Valid() {
				t.Fatal("replacement registration token must be invalid after retire")
			}
			assertRetiredClean(t, env, s, targetID, name)
		})

		t.Run("retire_first", func(t *testing.T) {
			targetID, name, resetSec := seedResetTarget(t)
			release, retireCh := startPausedRetire(ctx, t, env, s, targetID)
			defer release()

			regErr := make(chan error, 1)
			go func() {
				err := other.InTx(ctx, func(tx *sql.Tx) error {
					_, rerr := sOther.Register(ctx, tx, identities.Registration{Name: name, Token: resetSec}, identities.ModeEnrollment)
					return rerr
				})
				regErr <- err
			}()
			// SpendEnrollToken must wait on the locked reset token until Retire commits.
			env.WaitForLockWaiter(t, regErr)
			release()

			if err := <-retireCh; err != nil {
				t.Fatalf("retire_first: Retire failed: %v", err)
			}
			err := <-regErr
			if other.Class(err) == dialect.Deadlock {
				t.Fatalf("retire_first: deadlock in Register: %v", err)
			}
			if !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("retire_first: Register = %v, want ErrTokenInvalid", err)
			}
			assertRetiredClean(t, env, s, targetID, name)
		})
	})
}

// TestRetire_SpendNameBoundTokenSmoke verifies the #9157 outcome invariant for
// name-bound tokens (registerNew commits then Retire revokes everything, plus
// a 4-round concurrent outcome smoke test — not a deadlock regression, because
// Register fails on the unique name constraint first; see TestRetire_SpendResetTokenRace
// for the deterministic credential-replacement deadlock/race proof).
func TestRetire_SpendNameBoundTokenSmoke(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		other := env.SecondPool(t)
		sOther := identities.NewStore(other, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})

		t.Run("registerNew_commits_then_Retire_revokes_everything", func(t *testing.T) {
			name := env.Unique("spenda")
			var tokSec secret.String
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
					return err
				}
				var err error
				_, tokSec, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
					IdentityName: name,
					Uses:         1,
					Lifetime:     time.Hour,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}

			var created identities.Registered
			if err := other.InTx(ctx, func(tx *sql.Tx) error {
				var err error
				created, err = sOther.Register(ctx, tx, identities.Registration{Name: name, Token: tokSec}, identities.ModeEnrollment)
				return err
			}); err != nil {
				t.Fatalf("Register(name-bound): %v", err)
			}
			if _, changed, err := retireInTx(ctx, t, env.DB, s, created.Agent.View.ID(), false); err != nil || !changed {
				t.Fatalf("Retire after registerNew: changed=%v err=%v", changed, err)
			}
			assertRetiredClean(t, env, s, created.Agent.View.ID(), name)
		})

		t.Run("concurrent_outcome_smoke", func(t *testing.T) {
			for round := range 4 {
				name := env.Unique("spendb")
				var targetID int64
				var tokSec secret.String
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
					if err != nil {
						return err
					}
					targetID = c.View.ID()
					if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
						return err
					}
					_, tokSec, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
						IdentityName: name,
						Uses:         1,
						Lifetime:     time.Hour,
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}

				var wg sync.WaitGroup
				start := make(chan struct{})
				var retireErr, regErr error
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, _, retireErr = retireInTx(ctx, t, env.DB, s, targetID, false)
				}()
				go func() {
					defer wg.Done()
					<-start
					regErr = other.InTx(ctx, func(tx *sql.Tx) error {
						_, err := sOther.Register(ctx, tx, identities.Registration{Name: name, Token: tokSec}, identities.ModeEnrollment)
						return err
					})
				}()
				close(start)
				wg.Wait()

				if env.DB.Class(retireErr) == dialect.Deadlock || other.Class(regErr) == dialect.Deadlock {
					t.Fatalf("round %d: deadlock detected (retire=%v reg=%v)", round, retireErr, regErr)
				}
				if retireErr != nil {
					t.Fatalf("round %d: Retire failed: %v", round, retireErr)
				}
				if !errors.Is(regErr, identities.ErrTokenInvalid) && !errors.Is(regErr, identities.ErrNameTaken) {
					t.Fatalf("round %d: Register = %v, want ErrTokenInvalid or ErrNameTaken", round, regErr)
				}
				assertRetiredClean(t, env, s, targetID, name)
			}
		})
	})
}

// TestRetire_LateAppearingTargetRefused is the regression test for #9234/#9242:
// when LockForRetire sees no row for targetID (found=false) and skips bound
// token prelocking, committing an agent with that allocated ID before Retire
// proceeds must NEVER be adopted or retired. Identity, credentials, and
// preexisting bound tokens remain untouched.
func TestRetire_LateAppearingTargetRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		other := env.SecondPool(t)
		sOther := identities.NewStore(other, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})

		name := env.Unique("lateid")
		var tokID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
				return err
			}
			tok, _, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: name,
				Uses:         1,
				Lifetime:     time.Hour,
			})
			if err != nil {
				return err
			}
			tokID = tok.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Pool 2 inserts the agent in an uncommitted tx and holds it open so
		// its allocated ID is known while still invisible under READ COMMITTED.
		createTx, err := other.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = createTx.Rollback() }()
		created, err := sOther.CreateAgent(ctx, createTx, identities.NewAgent{
			Name:     name,
			Method:   "client_secret_basic",
			RegToken: true,
		})
		if err != nil {
			t.Fatalf("uncommitted CreateAgent: %v", err)
		}
		allocatedID := created.View.ID()

		// Retire starts on allocatedID, sees no row in LockForRetire (found=false),
		// and pauses at after_lock_for_retire.
		release, retireCh := startPausedRetire(ctx, t, env, s, allocatedID)
		defer release()

		// Commit the agent while Retire is paused, then release Retire.
		if err := createTx.Commit(); err != nil {
			t.Fatalf("commit late agent: %v", err)
		}
		release()

		if err := <-retireCh; !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("Retire on late-appearing target = %v, want ports.ErrNotFound", err)
		}
		// Identity, credentials, reg token, and bound enroll token are all untouched.
		rec, err := s.RecordByID(ctx, env.DB.SQL(), allocatedID)
		if err != nil || rec.View.Retired() {
			t.Fatalf("late agent mutated: rec=%+v err=%v", rec, err)
		}
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), allocatedID); err != nil {
			t.Fatalf("late agent credential revoked: %v", err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.IdentityID() != allocatedID {
			t.Fatalf("late agent reg token revoked: view=%+v err=%v", rv, err)
		}
		p := env.DB.Dialect().Placeholder
		var unrevoked int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NULL", tokID).Scan(&unrevoked); err != nil || unrevoked != 1 {
			t.Fatalf("preexisting bound token revoked on refused retire: count=%d err=%v", unrevoked, err)
		}
	})
}

// TestRetire_PostRetirementNameBoundTokenFailsClosed pins #9156: even if an
// admin issues a fresh name-bound enrollment token for a retired identity's
// name after retirement, Register fails closed with ErrNameTaken and leaves
// identity and credential counts unchanged.
func TestRetire_PostRetirementNameBoundTokenFailsClosed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		name := env.Unique("postret")
		var targetID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			c, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: name, Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			targetID = c.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, changed, err := retireInTx(ctx, t, env.DB, s, targetID, false); err != nil || !changed {
			t.Fatalf("Retire: changed=%v err=%v", changed, err)
		}

		// Issue a brand new name-bound token for the retired name after retirement.
		var postTok secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
				return err
			}
			var err error
			_, postTok, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: name,
				Uses:         1,
				Lifetime:     time.Hour,
			})
			return err
		}); err != nil {
			t.Fatalf("issue post-retirement name-bound token: %v", err)
		}

		p := env.DB.Dialect().Placeholder
		var idsBefore, credsBefore int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), name).Scan(&idsBefore); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM credentials WHERE identity_id = "+p(1), targetID).Scan(&credsBefore); err != nil {
			t.Fatal(err)
		}

		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, rerr := s.Register(ctx, tx, identities.Registration{Name: name, Token: postTok}, identities.ModeEnrollment)
			return rerr
		})
		if !errors.Is(err, identities.ErrNameTaken) {
			t.Fatalf("Register with post-retirement name-bound token = %v, want ErrNameTaken", err)
		}

		var idsAfter, credsAfter int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), name).Scan(&idsAfter); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM credentials WHERE identity_id = "+p(1), targetID).Scan(&credsAfter); err != nil {
			t.Fatal(err)
		}
		if idsAfter != idsBefore || credsAfter != credsBefore {
			t.Fatalf("post-retirement Register mutated counts: identities %d->%d creds %d->%d", idsBefore, idsAfter, credsBefore, credsAfter)
		}
	})
}

// TestRetire_CancelReleasesAdminsLock verifies that canceling a retirement
// transaction while it holds lock_rows("admins") releases "admins" within
// store.LockWait (using WAIT 5, never NOWAIT, per DBA Note 6 / ADR 0005).
func TestRetire_CancelReleasesAdminsLock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		targetID := createAdminTestAgent(t, env, s, "canceladm")

		txCtx, txCancel := context.WithCancel(ctx)
		defer txCancel()
		release, done := startPausedRetire(txCtx, t, env, s, targetID)
		defer release()
		txCancel()
		release()
		if err := <-done; err == nil {
			t.Fatal("canceled retire unexpectedly succeeded")
		}

		// Probe "admins" lock on a second pool using WAIT 5 (store.LockWait),
		// never NOWAIT (Oracle rolls back disconnected sessions asynchronously).
		other := env.SecondPool(t)
		if err := other.InTx(ctx, func(tx *sql.Tx) error {
			return locks.Acquire(ctx, tx, other.Dialect(), "admins", store.LockWait)
		}); err != nil {
			t.Fatalf("admins lock not released within LockWait after canceled retire: %v", err)
		}
	})
}
