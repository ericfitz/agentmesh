//go:build store

package identities_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

type pausingRetirer struct {
	point string
}

func (p pausingRetirer) OnRetire(ctx context.Context, _ *sql.Tx, _ int64) error {
	hook.Reach(ctx, p.point)
	return nil
}

// startRetireHeldInTx launches Retire and pauses inside OnRetire while holding
// admins, bound enroll_tokens, and the target identities row lock.
func startRetireHeldInTx(t *testing.T, env *storetest.Env, targetID int64) (release func(), done <-chan error) {
	t.Helper()
	const pt = "identities.race.retire.in_on_retire"
	s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: pausingRetirer{point: pt}})
	reached, rel := hook.Pause(t, pt)
	ch := make(chan error, 1)
	go func() {
		_, _, err := retireInTx(t.Context(), t, env, s, targetID, false)
		ch <- err
	}()
	select {
	case <-reached:
	case err := <-ch:
		rel()
		t.Fatalf("retire returned before OnRetire pause: %v", err)
	case <-time.After(15 * time.Second):
		rel()
		t.Fatal("retire did not reach OnRetire pause")
	}
	return rel, ch
}

func seedResetTarget(t *testing.T, env *storetest.Env, s *identities.Store, prefix string) (identities.CreatedAgent, secret.String) {
	t.Helper()
	ctx := t.Context()
	target := seedSecretAgentForGrace(t, env, s, prefix)
	var rawTok secret.String
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.LockForReset(ctx, tx, target.View.ID()); err != nil {
			return err
		}
		locked, err := idrow.Lock(ctx, tx, env.DB.Dialect(), target.View.ID())
		if err != nil {
			return err
		}
		_, rawTok, err = s.ResetCredential(ctx, tx, locked)
		return err
	}); err != nil {
		t.Fatalf("seedResetTarget(%s): %v", prefix, err)
	}
	return target, rawTok
}

func TestRetire_RacesTokenIssue(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})
		ts := tokens.NewStore(env.DB)

		issueTokenInTx := func(targetID int64) (string, error) {
			_, tokHash, err := credential.New(credential.ServerToken)
			if err != nil {
				return "", err
			}
			err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), targetID); err != nil {
					return err
				}
				if _, err := s.ValidCredential(ctx, tx, targetID); err != nil {
					return err
				}
				_, _, err := ts.Insert(ctx, tx, targetID, tokHash, time.Hour)
				return err
			})
			return tokHash, err
		}

		t.Run("retire_first", func(t *testing.T) {
			target := seedSecretAgentForGrace(t, env, s, "rtok1")
			relRetire, retireDone := startRetireHeldInTx(t, env, target.View.ID())
			defer relRetire()

			var tokHash string
			issueErrCh := make(chan error, 1)
			go func() {
				h, err := issueTokenInTx(target.View.ID())
				tokHash = h
				issueErrCh <- err
			}()
			env.WaitForLockWaiter(t, issueErrCh)

			relRetire()
			if err := <-retireDone; err != nil {
				t.Fatalf("retire failed: %v", err)
			}
			if err := <-issueErrCh; !errors.Is(err, ports.ErrRetired) {
				t.Fatalf("token issue after retire = %v, want ErrRetired", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
			if _, err := ts.Lookup(ctx, tokHash); !errors.Is(err, credential.ErrNotFound) {
				t.Fatalf("token lookup after retire = %v, want credential.ErrNotFound", err)
			}
		})

		t.Run("issue_first", func(t *testing.T) {
			target := seedSecretAgentForGrace(t, env, s, "rtok2")
			relRetire, retireDone := startPausedRetire(ctx, t, env, s, target.View.ID())
			defer relRetire()

			tokHash, err := issueTokenInTx(target.View.ID())
			if err != nil {
				t.Fatalf("issueTokenInTx before retire = %v", err)
			}
			if p, err := ts.Lookup(ctx, tokHash); err != nil || p.IdentityID() != target.View.ID() {
				t.Fatalf("pre-retire Lookup = (%+v, %v), want live principal", p, err)
			}

			relRetire()
			if err := <-retireDone; err != nil {
				t.Fatalf("retire after issue = %v", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
			if _, err := ts.Lookup(ctx, tokHash); !errors.Is(err, credential.ErrNotFound) {
				t.Fatalf("token survived retire: %v", err)
			}
		})
	})
}

func TestRetire_RacesRegisterWithBoundToken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Reset: &portstest.Reset{}, Retire: &portstest.Retire{}})

		t.Run("replacement_retire_first", func(t *testing.T) {
			target, rawTok := seedResetTarget(t, env, s, "rreg1")
			relRetire, retireDone := startRetireHeldInTx(t, env, target.View.ID())
			defer relRetire()

			regErrCh := make(chan error, 1)
			go func() {
				regErrCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s.Register(ctx, tx, identities.Registration{
						Name:   target.View.Name(),
						Method: "client_secret_basic",
						Token:  rawTok,
					}, identities.ModeEnrollment)
					return err
				})
			}()
			env.WaitForLockWaiter(t, regErrCh)

			relRetire()
			if err := <-retireDone; err != nil {
				t.Fatalf("retire failed: %v", err)
			}
			if err := <-regErrCh; !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("Register after retire = %v, want ErrTokenInvalid", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
		})

		t.Run("replacement_register_first", func(t *testing.T) {
			target, rawTok := seedResetTarget(t, env, s, "rreg2")
			reached, release := hook.Pause(t, "identities.enroll.after_spend")
			defer release()

			var gotReg identities.Registered
			regErrCh := make(chan error, 1)
			go func() {
				regErrCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					var err error
					gotReg, err = s.Register(ctx, tx, identities.Registration{
						Name:   target.View.Name(),
						Method: "client_secret_basic",
						Token:  rawTok,
					}, identities.ModeEnrollment)
					return err
				})
			}()
			select {
			case <-reached:
			case err := <-regErrCh:
				t.Fatalf("Register exited before after_spend: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("Register did not reach after_spend")
			}

			retireDone := make(chan error, 1)
			go func() {
				_, _, err := retireInTx(ctx, t, env, s, target.View.ID(), false)
				retireDone <- err
			}()
			env.WaitForLockWaiter(t, retireDone)

			release()
			if err := <-regErrCh; err != nil || !gotReg.Replaced {
				t.Fatalf("Register = (replaced=%v, err=%v), want replaced=true", gotReg.Replaced, err)
			}
			if err := <-retireDone; err != nil {
				t.Fatalf("retire after Register failed: %v", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
			if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), gotReg.Agent.RegToken.Reveal()); err != nil || rv.Valid() {
				t.Fatalf("fresh reg token from replacement survived retire: view=%+v err=%v", rv, err)
			}
		})

		t.Run("name_bound_retire_first", func(t *testing.T) {
			target := seedSecretAgentForGrace(t, env, s, "rreg3")
			var rawTok secret.String
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s.LockForIssue(ctx, tx, store.LockWait); err != nil {
					return err
				}
				var err error
				_, rawTok, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
					IdentityName: target.View.Name(),
					Uses:         1,
					Lifetime:     time.Hour,
				})
				return err
			}); err != nil {
				t.Fatalf("seed name-bound token: %v", err)
			}

			relRetire, retireDone := startRetireHeldInTx(t, env, target.View.ID())
			defer relRetire()

			regErrCh := make(chan error, 1)
			go func() {
				regErrCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s.Register(ctx, tx, identities.Registration{
						Name:   target.View.Name(),
						Method: "client_secret_basic",
						Token:  rawTok,
					}, identities.ModeEnrollment)
					return err
				})
			}()
			env.WaitForLockWaiter(t, regErrCh)

			relRetire()
			if err := <-retireDone; err != nil {
				t.Fatalf("retire failed: %v", err)
			}
			if err := <-regErrCh; !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("name-bound Register after retire = %v, want ErrTokenInvalid", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
		})
	})
}

func TestRetire_RacesUpdateClient(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Retire: &portstest.Retire{}})

		seedWithGrace := func(t *testing.T, label string) (id int64, name string, graceReg, currReg secret.String) {
			t.Helper()
			created := seedSecretAgentForGrace(t, env, s, label)
			rot, err := rotateInTx(t, env, s, created.View.ID(), created.RegToken, 10*time.Minute)
			if err != nil {
				t.Fatalf("rotateInTx(%s): %v", label, err)
			}
			for kind, raw := range map[string]string{"grace": created.RegToken.Reveal(), "current": rot.RegToken.Reveal()} {
				if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), raw); err != nil || !rv.Valid() || rv.IdentityID() != created.View.ID() {
					t.Fatalf("pre-race %s reg token invalid: view=%+v err=%v", kind, rv, err)
				}
			}
			return created.View.ID(), created.View.Name(), created.RegToken, rot.RegToken
		}

		for _, tokKind := range []string{"current", "grace"} {
			t.Run(tokKind+"/retire_first", func(t *testing.T) {
				id, name, graceReg, currReg := seedWithGrace(t, "rupd1")
				presented := currReg
				if tokKind == "grace" {
					presented = graceReg
				}
				relRetire, retireDone := startRetireHeldInTx(t, env, id)
				defer relRetire()

				updErrCh := make(chan error, 1)
				go func() {
					_, err := rotateInTx(t, env, s, id, presented, 10*time.Minute)
					updErrCh <- err
				}()
				env.WaitForLockWaiter(t, updErrCh)

				relRetire()
				if err := <-retireDone; err != nil {
					t.Fatalf("retire failed: %v", err)
				}
				if err := <-updErrCh; !errors.Is(err, ports.ErrRetired) {
					t.Fatalf("update (%s) after retire = %v, want ErrRetired", tokKind, err)
				}
				assertRetiredClean(t, env, s, id, name)
				for _, raw := range []string{graceReg.Reveal(), currReg.Reveal()} {
					if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), raw); err != nil || rv.Valid() {
						t.Fatalf("reg token survived retire (%s): view=%+v err=%v", tokKind, rv, err)
					}
				}
			})

			t.Run(tokKind+"/update_first", func(t *testing.T) {
				id, name, graceReg, currReg := seedWithGrace(t, "rupd2")
				presented := currReg
				if tokKind == "grace" {
					presented = graceReg
				}
				relRetire, retireDone := startPausedRetire(ctx, t, env, s, id)
				defer relRetire()

				rot, err := rotateInTx(t, env, s, id, presented, 10*time.Minute)
				if err != nil {
					t.Fatalf("rotateInTx (%s) before retire: %v", tokKind, err)
				}
				if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != id {
					t.Fatalf("new reg token invalid before retire: view=%+v err=%v", rv, err)
				}

				relRetire()
				if err := <-retireDone; err != nil {
					t.Fatalf("retire after update (%s): %v", tokKind, err)
				}
				assertRetiredClean(t, env, s, id, name)
				for _, raw := range []string{graceReg.Reveal(), currReg.Reveal(), rot.RegToken.Reveal()} {
					if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), raw); err != nil || rv.Valid() {
						t.Fatalf("reg token survived retire after update (%s): view=%+v err=%v", tokKind, rv, err)
					}
				}
			})
		}
	})
}

func TestRetire_RacesReset(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}, Reset: &portstest.Reset{}, Retire: &portstest.Retire{}})

		t.Run("retire_first", func(t *testing.T) {
			target := seedSecretAgentForGrace(t, env, s, "rrst1")
			relRetire, retireDone := startRetireHeldInTx(t, env, target.View.ID())
			defer relRetire()

			resetErrCh := make(chan error, 1)
			go func() {
				resetErrCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					if err := s.LockForReset(ctx, tx, target.View.ID()); err != nil {
						return err
					}
					locked, err := idrow.Lock(ctx, tx, env.DB.Dialect(), target.View.ID())
					if err != nil {
						return err
					}
					_, _, err = s.ResetCredential(ctx, tx, locked)
					return err
				})
			}()
			env.WaitForLockWaiter(t, resetErrCh)

			relRetire()
			if err := <-retireDone; err != nil {
				t.Fatalf("retire failed: %v", err)
			}
			if err := <-resetErrCh; !errors.Is(err, ports.ErrRetired) {
				t.Fatalf("ResetCredential after retire = %v, want ErrRetired", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
		})

		t.Run("reset_first", func(t *testing.T) {
			target := seedSecretAgentForGrace(t, env, s, "rrst2")
			reached, release := hook.Pause(t, "identities.reset.after_lock")
			defer release()

			var raw secret.String
			resetErrCh := make(chan error, 1)
			go func() {
				resetErrCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					if err := s.LockForReset(ctx, tx, target.View.ID()); err != nil {
						return err
					}
					locked, err := idrow.Lock(ctx, tx, env.DB.Dialect(), target.View.ID())
					if err != nil {
						return err
					}
					var rerr error
					_, raw, rerr = s.ResetCredential(ctx, tx, locked)
					return rerr
				})
			}()
			select {
			case <-reached:
			case err := <-resetErrCh:
				t.Fatalf("reset exited before after_lock: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("reset did not reach after_lock")
			}

			retireDone := make(chan error, 1)
			go func() {
				_, _, err := retireInTx(ctx, t, env, s, target.View.ID(), false)
				retireDone <- err
			}()
			env.WaitForLockWaiter(t, retireDone)

			release()
			if err := <-resetErrCh; err != nil {
				t.Fatalf("ResetCredential failed: %v", err)
			}
			if err := <-retireDone; err != nil {
				t.Fatalf("retire after reset failed: %v", err)
			}
			assertRetiredClean(t, env, s, target.View.ID(), target.View.Name())
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, err := s.SpendEnrollToken(ctx, tx, raw.Reveal())
				return err
			}); !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("fresh reset token survived retire: %v", err)
			}
		})
	})
}
