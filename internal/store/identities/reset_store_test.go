//go:build store

package identities_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestRule_identity_52_RedeemRacesReset(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s1 := newStore(env.DB, true)
		s2 := newStore(pool2, true)

		createAgentWithReset := func(agentName string) (access.IdentityView, secret.String) {
			t.Helper()
			var created identities.CreatedAgent
			var raw secret.String
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				var err error
				created, err = s1.CreateAgent(ctx, tx, identities.NewAgent{
					Name:     agentName,
					Method:   "client_secret_basic",
					RegToken: true,
				})
				if err != nil {
					return err
				}
				if err := s1.LockForReset(ctx, tx, created.View.ID()); err != nil {
					return err
				}
				v, err := idrow.LockLive(ctx, tx, d, created.View.ID())
				if err != nil {
					return err
				}
				_, raw, err = s1.ResetCredential(ctx, tx, v)
				return err
			}); err != nil {
				t.Fatalf("seed agent %s with reset token: %v", agentName, err)
			}
			return created.View, raw
		}

		assertInvariants := func(label string, agentID int64, oldTok, newTok secret.String, redeemErr, resetErr error) {
			t.Helper()
			if resetErr != nil {
				t.Fatalf("%s: reset err = %v, want nil", label, resetErr)
			}
			if redeemErr != nil && !errors.Is(redeemErr, identities.ErrTokenInvalid) {
				t.Fatalf("%s: unexpected redeem err = %v", label, redeemErr)
			}
			// Never more than one live credential.
			var liveCreds int
			if err := env.DB.SQL().QueryRowContext(ctx,
				"SELECT count(*) FROM credentials WHERE live_identity_id = "+p(1), agentID).Scan(&liveCreds); err != nil {
				t.Fatal(err)
			}
			if liveCreds > 1 {
				t.Fatalf("%s: live credentials = %d, want <= 1", label, liveCreds)
			}
			// Old token must never still be redeemable.
			if _, err := s1.PeekEnrollToken(ctx, env.DB.SQL(), oldTok.Reveal()); !errors.Is(err, identities.ErrTokenInvalid) {
				t.Fatalf("%s: old token still redeemable (err=%v)", label, err)
			}
			// Only one of two outcomes is valid:
			//   (a) Reset ran last (or won before redeem): 0 live credentials, newTok is redeemable.
			//   (b) Redeem ran on oldTok before reset, and reset then ran after: same as (a) — 0 live credentials, newTok redeemable!
			//   (c) Neither can leave BOTH an old token and a new credential, nor >1 unspent reset token.
			var unspentReset int
			if err := env.DB.SQL().QueryRowContext(ctx,
				"SELECT count(*) FROM enroll_tokens WHERE identity_id = "+p(1)+" AND replaces = "+p(2)+" AND uses_left > 0 AND revoked_at IS NULL",
				agentID, d.Bool(true)).Scan(&unspentReset); err != nil {
				t.Fatal(err)
			}
			if unspentReset != 1 {
				t.Fatalf("%s: unspent reset tokens = %d, want 1", label, unspentReset)
			}
			if _, err := s1.PeekEnrollToken(ctx, env.DB.SQL(), newTok.Reveal()); err != nil {
				t.Fatalf("%s: latest reset token not redeemable: %v", label, err)
			}
			if liveCreds != 0 {
				t.Fatalf("%s: live credentials = %d after reset, want 0", label, liveCreds)
			}
		}

		// Order 1: Redemption spends old token and pauses at after_spend; Reset starts concurrently.
		t.Run("redeem_first_paused_at_after_spend", func(t *testing.T) {
			v, oldTok := createAgentWithReset(env.Unique("race-ord1"))
			reached, release := hook.Pause(t, "identities.enroll.after_spend")

			redeemCh := make(chan error, 1)
			go func() {
				redeemCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s1.Register(ctx, tx, identities.Registration{
						Token:  oldTok,
						Name:   v.Name(),
						Method: "client_secret_basic",
					}, "open")
					return err
				})
			}()

			select {
			case <-reached:
			case err := <-redeemCh:
				t.Fatalf("redeem finished before hook: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for after_spend hook")
			}

			var newTok secret.String
			resetCh := make(chan error, 1)
			go func() {
				resetCh <- pool2.InTx(ctx, func(tx *sql.Tx) error {
					if err := s2.LockForReset(ctx, tx, v.ID()); err != nil {
						return err
					}
					lv, err := idrow.LockLive(ctx, tx, d, v.ID())
					if err != nil {
						return err
					}
					_, raw, err := s2.ResetCredential(ctx, tx, lv)
					if err == nil {
						newTok = raw
					}
					return err
				})
			}()

			env.WaitForLockWaiter(t, resetCh)
			release()

			redeemErr, resetErr := <-redeemCh, <-resetCh
			if redeemErr != nil {
				t.Fatalf("order 1 redeem err = %v, want nil (redeem committed before reset)", redeemErr)
			}
			assertInvariants("order1", v.ID(), oldTok, newTok, redeemErr, resetErr)
		})

		// Order 2: Reset acquires locks and pauses at after_lock; Redemption starts concurrently.
		t.Run("reset_first_paused_at_after_lock", func(t *testing.T) {
			v, oldTok := createAgentWithReset(env.Unique("race-ord2"))
			reached, release := hook.Pause(t, "identities.reset.after_lock")

			var newTok secret.String
			resetCh := make(chan error, 1)
			go func() {
				resetCh <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
					if err := s1.LockForReset(ctx, tx, v.ID()); err != nil {
						return err
					}
					lv, err := idrow.LockLive(ctx, tx, d, v.ID())
					if err != nil {
						return err
					}
					_, raw, err := s1.ResetCredential(ctx, tx, lv)
					if err == nil {
						newTok = raw
					}
					return err
				})
			}()

			select {
			case <-reached:
			case err := <-resetCh:
				t.Fatalf("reset finished before hook: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for identities.reset.after_lock hook")
			}

			redeemCh := make(chan error, 1)
			go func() {
				redeemCh <- pool2.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s2.Register(ctx, tx, identities.Registration{
						Token:  oldTok,
						Name:   v.Name(),
						Method: "client_secret_basic",
					}, "open")
					return err
				})
			}()

			env.WaitForLockWaiter(t, redeemCh)
			release()

			resetErr, redeemErr := <-resetCh, <-redeemCh
			if !errors.Is(redeemErr, identities.ErrTokenInvalid) {
				t.Fatalf("order 2 redeem err = %v, want ErrTokenInvalid", redeemErr)
			}
			assertInvariants("order2", v.ID(), oldTok, newTok, redeemErr, resetErr)
		})

		// Order 3: 20 unsynchronized rounds of concurrent redemption and reset across two pools.
		t.Run("unsynchronized_20_rounds", func(t *testing.T) {
			for round := range 20 {
				v, oldTok := createAgentWithReset(env.Unique(fmt.Sprintf("race-u-%02d", round)))
				var (
					wg        sync.WaitGroup
					redeemErr error
					resetErr  error
					newTok    secret.String
				)
				wg.Add(2)
				go func() {
					defer wg.Done()
					redeemErr = env.DB.InTx(ctx, func(tx *sql.Tx) error {
						_, err := s1.Register(ctx, tx, identities.Registration{
							Token:  oldTok,
							Name:   v.Name(),
							Method: "client_secret_basic",
						}, "open")
						return err
					})
				}()
				go func() {
					defer wg.Done()
					resetErr = pool2.InTx(ctx, func(tx *sql.Tx) error {
						if err := s2.LockForReset(ctx, tx, v.ID()); err != nil {
							return err
						}
						lv, err := idrow.LockLive(ctx, tx, d, v.ID())
						if err != nil {
							return err
						}
						_, raw, err := s2.ResetCredential(ctx, tx, lv)
						if err == nil {
							newTok = raw
						}
						return err
					})
				}()
				wg.Wait()
				if env.DB.Class(redeemErr) == dialect.Deadlock || pool2.Class(resetErr) == dialect.Deadlock {
					t.Fatalf("round %d deadlock: redeem=%v reset=%v", round, redeemErr, resetErr)
				}
				assertInvariants(fmt.Sprintf("round-%d", round), v.ID(), oldTok, newTok, redeemErr, resetErr)
			}
		})
	})
}

func TestResetCredential_Guards(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, _, err := s.ResetCredential(ctx, tx, access.IdentityView{}); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("zero view: got %v, want ports.ErrNotFound", err)
			}
			srv := access.NewIdentityView(1, "server", access.Server, false, nil, false)
			if _, _, err := s.ResetCredential(ctx, tx, srv); !errors.Is(err, identities.ErrReserved) {
				t.Errorf("server view: got %v, want ErrReserved", err)
			}
			ret := access.NewIdentityView(2, "retired-ag", access.Agent, false, nil, true)
			if _, _, err := s.ResetCredential(ctx, tx, ret); !errors.Is(err, ports.ErrRetired) {
				t.Errorf("retired view: got %v, want ports.ErrRetired", err)
			}
			hum := access.NewIdentityView(3, "human-u", access.Human, false, nil, false)
			if _, _, err := s.ResetCredential(ctx, tx, hum); !errors.Is(err, identities.ErrBadInput) {
				t.Errorf("human view: got %v, want ErrBadInput", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestRule_identity_52_BootstrapBoundKeepsKind(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		jwk := credential.JWK{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", Kid: "k1", X: base64.RawURLEncoding.EncodeToString(pub)}

		// 1. Bootstrap-bound secret agent: reset + switch to private_key_jwt is
		// refused with ErrMethodFixed (leaving the reset token unspent), and
		// re-registering with client_secret_basic succeeds.
		var secBound identities.CreatedAgent
		var secReset secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			secBound, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:   env.Unique("boot-sec"),
				Method: "client_secret_basic",
			})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ('identity', "+p(1)+", "+p(2)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
				secBound.View.Name(), secBound.View.ID()); err != nil {
				return err
			}
			if err := s.LockForReset(ctx, tx, secBound.View.ID()); err != nil {
				return err
			}
			v, err := idrow.LockLive(ctx, tx, d, secBound.View.ID())
			if err != nil {
				return err
			}
			_, secReset, err = s.ResetCredential(ctx, tx, v)
			return err
		}); err != nil {
			t.Fatalf("seed bootstrap-bound secret agent: %v", err)
		}

		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  secReset,
				Name:   secBound.View.Name(),
				Method: "private_key_jwt",
				Keys:   []credential.JWK{jwk},
			}, "open")
			return err
		})
		if !errors.Is(err, identities.ErrMethodFixed) {
			t.Fatalf("bootstrap-bound secret->jwt = %v, want ErrMethodFixed", err)
		}
		// Reset token stays unspent and succeeds with the original method.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  secReset,
				Name:   secBound.View.Name(),
				Method: "client_secret_basic",
			}, "open")
			return err
		}); err != nil {
			t.Fatalf("bootstrap-bound secret->secret after refusal: %v", err)
		}

		// 2. Bootstrap-bound key agent: reset + switch to client_secret_basic is
		// refused with ErrMethodFixed, and re-registering with private_key_jwt succeeds.
		var jwtBound identities.CreatedAgent
		var jwtReset secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			jwtBound, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:   env.Unique("boot-jwt"),
				Method: "private_key_jwt",
				Keys:   []credential.JWK{jwk},
			})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ('identity', "+p(1)+", "+p(2)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
				jwtBound.View.Name(), jwtBound.View.ID()); err != nil {
				return err
			}
			if err := s.LockForReset(ctx, tx, jwtBound.View.ID()); err != nil {
				return err
			}
			v, err := idrow.LockLive(ctx, tx, d, jwtBound.View.ID())
			if err != nil {
				return err
			}
			_, jwtReset, err = s.ResetCredential(ctx, tx, v)
			return err
		}); err != nil {
			t.Fatalf("seed bootstrap-bound jwt agent: %v", err)
		}

		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  jwtReset,
				Name:   jwtBound.View.Name(),
				Method: "client_secret_basic",
			}, "open")
			return err
		})
		if !errors.Is(err, identities.ErrMethodFixed) {
			t.Fatalf("bootstrap-bound jwt->secret = %v, want ErrMethodFixed", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  jwtReset,
				Name:   jwtBound.View.Name(),
				Method: "private_key_jwt",
				Keys:   []credential.JWK{jwk},
			}, "open")
			return err
		}); err != nil {
			t.Fatalf("bootstrap-bound jwt->jwt after refusal: %v", err)
		}

		// 3. Unbound (API-created) agent CAN still switch methods on reset.
		var freeAg identities.CreatedAgent
		var freeReset secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			freeAg, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:   env.Unique("free-ag"),
				Method: "client_secret_basic",
			})
			if err != nil {
				return err
			}
			if err := s.LockForReset(ctx, tx, freeAg.View.ID()); err != nil {
				return err
			}
			v, err := idrow.LockLive(ctx, tx, d, freeAg.View.ID())
			if err != nil {
				return err
			}
			_, freeReset, err = s.ResetCredential(ctx, tx, v)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  freeReset,
				Name:   freeAg.View.Name(),
				Method: "private_key_jwt",
				Keys:   []credential.JWK{jwk},
			}, "open")
			return err
		}); err != nil {
			t.Fatalf("unbound secret->jwt should succeed: %v", err)
		}

		// 4. Deny by default: a bootstrap-bound agent with no prior credential
		// row is refused with ErrMethodFixed.
		var noCredView access.IdentityView
		var noCredReset secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			noCredView, _, err = s.Create(ctx, tx, identities.NewIdentity{
				Name: env.Unique("boot-nocred"),
				Kind: access.Agent,
			})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ('identity', "+p(1)+", "+p(2)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
				noCredView.Name(), noCredView.ID()); err != nil {
				return err
			}
			tid := noCredView.ID()
			_, noCredReset, err = s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
				IdentityName: noCredView.Name(),
				IdentityID:   &tid,
				Uses:         1,
				Lifetime:     identities.ResetTokenLifetime,
				Replaces:     true,
			})
			return err
		}); err != nil {
			t.Fatalf("seed bound agent without credential: %v", err)
		}
		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{
				Token:  noCredReset,
				Name:   noCredView.Name(),
				Method: "client_secret_basic",
			}, "open")
			return err
		})
		if !errors.Is(err, identities.ErrMethodFixed) {
			t.Fatalf("bootstrap-bound agent with no credential row = %v, want ErrMethodFixed", err)
		}
	})
}

// TestLockForReset_TimeoutPreservesClass is the regression test for LockForReset
// returning dialect.LockTimeout (not TxAborted) when a bound reset token row is
// held past LockWait on either engine.
func TestLockForReset_TimeoutPreservesClass(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		lockWait := 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			lockWait = time.Second
		}
		defer store.SetLockWaitForTest(lockWait)()
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s := newStore(env.DB, true)

		var targetID, tokID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			ag, err := s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:   env.Unique("lock-timeout"),
				Method: "client_secret_basic",
			})
			if err != nil {
				return err
			}
			targetID = ag.View.ID()
			if err := s.LockForReset(ctx, tx, targetID); err != nil {
				return err
			}
			v, err := idrow.LockLive(ctx, tx, d, targetID)
			if err != nil {
				return err
			}
			tok, _, err := s.ResetCredential(ctx, tx, v)
			if err != nil {
				return err
			}
			tokID = tok.ID
			return nil
		}); err != nil {
			t.Fatalf("seed reset token: %v", err)
		}

		// Hold the bound reset-token row lock on pool2 across LockWait.
		holdTx, err := pool2.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin holder tx: %v", err)
		}
		defer func() { _ = holdTx.Rollback() }()
		var lockedID int64
		if err := holdTx.QueryRowContext(ctx,
			"SELECT id FROM enroll_tokens WHERE id = "+p(1)+" FOR UPDATE", //nolint:gosec // dialect placeholder only; id is bound
			tokID).Scan(&lockedID); err != nil {
			t.Fatalf("hold enroll_tokens lock: %v", pool2.Describe("hold lock", err))
		}

		// LockForReset must fail with dialect.LockTimeout on both engines
		// (not 25P02 TxAborted on Postgres).
		tx, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin waiter tx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		lockErr := s.LockForReset(ctx, tx, targetID)
		if lockErr == nil {
			t.Fatal("LockForReset unexpectedly succeeded while row lock was held")
		}
		if got := env.DB.Class(lockErr); got != dialect.LockTimeout {
			t.Fatalf("LockForReset error class = %s (err=%v), want LockTimeout", got, lockErr)
		}
	})
}

// TestResetCredential_ConcurrentResets verifies two concurrent resets serialize
// through LockForReset, supersede the first token, and leave only the second
// token redeemable.
func TestResetCredential_ConcurrentResets(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s1 := newStore(env.DB, true)
		s2 := newStore(pool2, true)

		var target access.IdentityView
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			ag, err := s1.CreateAgent(ctx, tx, identities.NewAgent{
				Name:   env.Unique("conc-reset"),
				Method: "client_secret_basic",
			})
			if err != nil {
				return err
			}
			target = ag.View
			return nil
		}); err != nil {
			t.Fatalf("seed agent: %v", err)
		}

		reached, release := hook.Pause(t, "identities.reset.after_lock")
		var tok1, tok2 secret.String
		err1Ch := make(chan error, 1)
		go func() {
			err1Ch <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s1.LockForReset(ctx, tx, target.ID()); err != nil {
					return err
				}
				v, err := idrow.LockLive(ctx, tx, d, target.ID())
				if err != nil {
					return err
				}
				_, raw, err := s1.ResetCredential(ctx, tx, v)
				if err == nil {
					tok1 = raw
				}
				return err
			})
		}()

		select {
		case <-reached:
		case err := <-err1Ch:
			t.Fatalf("first reset finished before hook: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for identities.reset.after_lock")
		}

		err2Ch := make(chan error, 1)
		go func() {
			err2Ch <- pool2.InTx(ctx, func(tx *sql.Tx) error {
				if err := s2.LockForReset(ctx, tx, target.ID()); err != nil {
					return err
				}
				v, err := idrow.LockLive(ctx, tx, d, target.ID())
				if err != nil {
					return err
				}
				_, raw, err := s2.ResetCredential(ctx, tx, v)
				if err == nil {
					tok2 = raw
				}
				return err
			})
		}()

		env.WaitForLockWaiter(t, err2Ch)
		release()

		err1, err2 := <-err1Ch, <-err2Ch
		if err1 != nil || err2 != nil {
			t.Fatalf("concurrent resets: err1=%v err2=%v", err1, err2)
		}
		if tok1.Reveal() == "" || tok2.Reveal() == "" || tok1.Reveal() == tok2.Reveal() {
			t.Fatal("expected two distinct non-empty reset tokens")
		}

		// First reset token was superseded and must fail redemption.
		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s1.Register(ctx, tx, identities.Registration{
				Token:  tok1,
				Name:   target.Name(),
				Method: "client_secret_basic",
			}, "open")
			return err
		})
		if !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("redeem first reset token = %v, want ErrTokenInvalid", err)
		}

		// Second reset token must redeem cleanly.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s1.Register(ctx, tx, identities.Registration{
				Token:  tok2,
				Name:   target.Name(),
				Method: "client_secret_basic",
			}, "open")
			return err
		}); err != nil {
			t.Fatalf("redeem second reset token: %v", err)
		}
	})
}
