//go:build store

package identities_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func makeTestEd25519JWK(t *testing.T, kid string) credential.JWK {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return credential.JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func TestRule_identity_52_RedeemReset(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		agentName := env.Unique("rst")

		var (
			origID         int64
			origCredID     int64
			origRegToken   secret.String
			origServerHash string
			resetRaw       secret.String
			resetTokenID   int64
		)
		tokStore := tokens.NewStore(env.DB)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			created, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:     agentName,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			origID = created.View.ID()
			origRegToken = created.RegToken
			cred, err := s.ValidCredential(t.Context(), tx, origID)
			if err != nil {
				return err
			}
			origCredID = cred.ID

			_, tokHash, err := credential.New(credential.ServerToken)
			if err != nil {
				return err
			}
			if _, _, err := tokStore.Insert(t.Context(), tx, origID, tokHash, time.Hour); err != nil {
				return err
			}
			origServerHash = tokHash

			tok, raw, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: agentName,
				IdentityID:   &origID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			resetTokenID = tok.ID
			resetRaw = raw
			return nil
		}); err != nil {
			t.Fatalf("seed reset token: %v", storetest.DescribeError("seed reset", err))
		}

		// Confirm the pre-reset server token is live before redemption.
		if _, err := tokStore.Lookup(t.Context(), origServerHash); err != nil {
			t.Fatalf("server token lookup before reset: %v", err)
		}

		// Redeem the reset token, switching credential to private_key_jwt.
		var reg identities.Registered
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			var err error
			reg, err = s.Register(t.Context(), tx, identities.Registration{
				Name:   agentName,
				Method: "private_key_jwt",
				Keys:   []credential.JWK{makeTestEd25519JWK(t, "k-new")},
				Token:  resetRaw,
			}, identities.ModeEnrollment)
			return err
		}); err != nil {
			t.Fatalf("redeem reset token: %v", storetest.DescribeError("redeem reset", err))
		}

		if !reg.Replaced {
			t.Fatal("Replaced = false, want true")
		}
		if reg.Agent.View.ID() != origID {
			t.Fatalf("identity id = %d, want %d", reg.Agent.View.ID(), origID)
		}
		if !reg.Agent.Secret.IsZero() {
			t.Fatal("private_key_jwt reset returned non-zero Secret")
		}
		if reg.Agent.RegToken.IsZero() {
			t.Fatal("reset did not return a new registration access token")
		}

		// Old credential, old registration access token, and prior server tokens must all be revoked (identity-52).
		newCred, err := s.ValidCredential(t.Context(), env.DB.SQL(), origID)
		if err != nil {
			t.Fatalf("ValidCredential after reset: %v", err)
		}
		if newCred.ID == origCredID || newCred.Kind != "private_key_jwt" {
			t.Fatalf("newCred = %+v, want new private_key_jwt credential != %d", newCred, origCredID)
		}
		if rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), origRegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("old reg token after reset = (%+v, %v), want invalid", rv, err)
		}
		if rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), reg.Agent.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != origID {
			t.Fatalf("new reg token after reset = (%+v, %v), want valid for %d", rv, err, origID)
		}
		if _, err := tokStore.Lookup(t.Context(), origServerHash); !errors.Is(err, tokens.ErrNotFound) {
			t.Fatalf("old server token lookup after reset = %v, want tokens.ErrNotFound", err)
		}

		// Token is now spent (uses_left == 0).
		tokAfter, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), resetTokenID)
		if err != nil || tokAfter.UsesLeft != 0 {
			t.Fatalf("EnrollTokenByID = (%+v, %v), want uses_left=0", tokAfter, err)
		}

		// A second redemption must fail with ErrTokenInvalid.
		err = env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{
				Name:  agentName,
				Token: resetRaw,
			}, identities.ModeEnrollment)
			return err
		})
		if !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("second redemption err = %v, want ErrTokenInvalid", err)
		}
	})
}

func TestRule_identity_52_ResetTokenName(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		agentName := env.Unique("rname")

		var (
			origID       int64
			origCredID   int64
			origRegToken secret.String
			resetRaw     secret.String
			resetTokenID int64
		)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			created, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:     agentName,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			origID = created.View.ID()
			origRegToken = created.RegToken
			cred, err := s.ValidCredential(t.Context(), tx, origID)
			if err != nil {
				return err
			}
			origCredID = cred.ID

			tok, raw, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: agentName,
				IdentityID:   &origID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			resetTokenID = tok.ID
			resetRaw = raw
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Presenting another client_name must return ErrTokenName.
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{
				Name:  env.Unique("other"),
				Token: resetRaw,
			}, identities.ModeEnrollment)
			return err
		})
		if !errors.Is(err, identities.ErrTokenName) {
			t.Fatalf("wrong name err = %v, want ErrTokenName", err)
		}

		// Token keeps its use; existing credential and registration access token are unchanged.
		tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), resetTokenID)
		if err != nil || tok.UsesLeft != 1 {
			t.Fatalf("token after ErrTokenName = (%+v, %v), want uses_left=1", tok, err)
		}
		cred, err := s.ValidCredential(t.Context(), env.DB.SQL(), origID)
		if err != nil || cred.ID != origCredID {
			t.Fatalf("credential changed: got %+v, want id %d", cred, origCredID)
		}
		rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), origRegToken.Reveal())
		if err != nil || !rv.Valid() || rv.IdentityID() != origID {
			t.Fatalf("reg token changed: got (%+v, %v)", rv, err)
		}
	})
}

func TestRegister_Atomic(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		boom := errors.New("inbox boom")
		s := identities.NewStore(env.DB, identities.Seams{
			Inbox: &portstest.Inbox{Err: boom},
		})

		var (
			tokID  int64
			tokRaw secret.String
		)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			tok, raw, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				Uses:     1,
				Lifetime: 5 * time.Minute,
			})
			if err != nil {
				return err
			}
			tokID = tok.ID
			tokRaw = raw
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		agentName := env.Unique("atom")
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{
				Name:  agentName,
				Token: tokRaw,
			}, identities.ModeEnrollment)
			return err
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Register err = %v, want %v", err, boom)
		}

		// Nothing written and the token keeps its use.
		p := env.DB.Dialect().Placeholder
		var n int64
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities WHERE name = "+p(1), agentName).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("identity %s leaked after failed inbox provision (%d rows)", agentName, n)
		}
		tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), tokID)
		if err != nil || tok.UsesLeft != 1 {
			t.Fatalf("token after rollback = (%+v, %v), want uses_left=1", tok, err)
		}

		// Unrecognized mode is rejected by default.
		err = env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{Name: agentName}, "unknown")
			return err
		})
		if err == nil || errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("unknown mode err = %v, want a server fault", err)
		}
	})
}

func TestRegister_ReplaceRollbackRestoresTokenAndCred(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		agentName := env.Unique("rrlb")

		var (
			origID       int64
			origCredID   int64
			origRegToken secret.String
			resetTokID   int64
			resetRaw     secret.String
		)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			created, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:     agentName,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			origID = created.View.ID()
			origRegToken = created.RegToken
			cred, err := s.ValidCredential(t.Context(), tx, origID)
			if err != nil {
				return err
			}
			origCredID = cred.ID
			tok, raw, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: agentName,
				IdentityID:   &origID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			resetTokID = tok.ID
			resetRaw = raw
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Force a rollback after SpendEnrollToken, RevokeCredentials, SetSecret and
		// IssueRegToken have all executed inside tx.
		abortErr := errors.New("abort after replace")
		var abortedReg identities.Registered
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			var rerr error
			abortedReg, rerr = s.Register(t.Context(), tx, identities.Registration{
				Name:   agentName,
				Method: "client_secret_basic",
				Token:  resetRaw,
			}, identities.ModeEnrollment)
			if rerr != nil {
				return rerr
			}
			return abortErr
		})
		if !errors.Is(err, abortErr) {
			t.Fatalf("InTx err = %v, want %v", err, abortErr)
		}
		if !abortedReg.Replaced {
			t.Fatal("aborted replace reported Replaced = false")
		}

		// Token keeps its use; original credential and original reg token are intact;
		// the rolled-back reg token is not valid.
		tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), resetTokID)
		if err != nil || tok.UsesLeft != 1 {
			t.Fatalf("token after replace rollback = (%+v, %v), want uses_left=1", tok, err)
		}
		cred, err := s.ValidCredential(t.Context(), env.DB.SQL(), origID)
		if err != nil || cred.ID != origCredID {
			t.Fatalf("ValidCredential after replace rollback = (%+v, %v), want id %d", cred, err, origCredID)
		}
		rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), origRegToken.Reveal())
		if err != nil || !rv.Valid() || rv.IdentityID() != origID {
			t.Fatalf("original reg token after rollback = (%+v, %v), want valid for %d", rv, err, origID)
		}
		if rolled, err := s.LookupRegToken(t.Context(), env.DB.SQL(), abortedReg.Agent.RegToken.Reveal()); err != nil || rolled.Valid() {
			t.Fatalf("rolled-back reg token valid = (%+v, %v), want invalid", rolled, err)
		}

		// A subsequent redemption with the restored token succeeds.
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			reg, rerr := s.Register(t.Context(), tx, identities.Registration{
				Name:   agentName,
				Method: "client_secret_basic",
				Token:  resetRaw,
			}, identities.ModeEnrollment)
			if rerr != nil {
				return rerr
			}
			if !reg.Replaced {
				t.Fatal("retry replace reported Replaced = false")
			}
			return nil
		}); err != nil {
			t.Fatalf("retry replace after rollback: %v", storetest.DescribeError("retry replace", err))
		}
	})
}

func TestRegister_ReplaceRetiredAndNonAgentTargets(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		agentName := env.Unique("rret")

		var (
			retiredID   int64
			retiredTok  secret.String
			retiredTID  int64
			serverID    int64
			serverTok   secret.String
			serverTokID int64
		)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			created, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:     agentName,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			retiredID = created.View.ID()
			t1, raw1, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: agentName,
				IdentityID:   &retiredID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			retiredTID = t1.ID
			retiredTok = raw1

			p := env.DB.Dialect().Placeholder
			if _, err := tx.ExecContext(t.Context(),
				"UPDATE identities SET retired_at = "+env.DB.Dialect().Now()+" WHERE id = "+p(1), retiredID); err != nil { //nolint:gosec // dialect SQL fragments only; id is bound
				return err
			}

			if err := tx.QueryRowContext(t.Context(),
				"SELECT id FROM identities WHERE name = "+p(1), "server").Scan(&serverID); err != nil { //nolint:gosec // dialect placeholder only
				return err
			}
			// IssueEnrollToken enforces agent-only targets; retarget the token row to
			// the server identity via SQL to test registerReplace's defense-in-depth check.
			liveAgent, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:   env.Unique("rnon"),
				Method: "client_secret_basic",
			})
			if err != nil {
				return err
			}
			liveID := liveAgent.View.ID()
			t2, raw2, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: liveAgent.View.Name(),
				IdentityID:   &liveID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(),
				"UPDATE enroll_tokens SET identity_id = "+p(1)+", identity_name = "+p(2)+" WHERE id = "+p(3), serverID, "server", t2.ID); err != nil { //nolint:gosec // dialect placeholders only; values are bound
				return err
			}
			serverTokID = t2.ID
			serverTok = raw2
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Retired target -> ErrTokenInvalid, token not spent.
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{
				Name:  agentName,
				Token: retiredTok,
			}, identities.ModeEnrollment)
			return err
		})
		if !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("retired target err = %v, want ErrTokenInvalid", err)
		}
		if tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), retiredTID); err != nil || tok.UsesLeft != 1 {
			t.Fatalf("retired target token = (%+v, %v), want uses_left=1", tok, err)
		}

		// Non-agent target (server) -> ErrTokenInvalid, token not spent.
		err = env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := s.Register(t.Context(), tx, identities.Registration{
				Name:  "server",
				Token: serverTok,
			}, identities.ModeEnrollment)
			return err
		})
		if !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("non-agent target err = %v, want ErrTokenInvalid", err)
		}
		if tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), serverTokID); err != nil || tok.UsesLeft != 1 {
			t.Fatalf("non-agent target token = (%+v, %v), want uses_left=1", tok, err)
		}
	})
}

func TestRegister_ReplaceConcurrentRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		agentName := env.Unique("rrace")

		var (
			origID       int64
			origCredID   int64
			origRegToken secret.String
			resetTokID   int64
			resetRaw     secret.String
		)
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			created, err := s.CreateAgent(t.Context(), tx, identities.NewAgent{
				Name:     agentName,
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			origID = created.View.ID()
			origRegToken = created.RegToken
			cred, err := s.ValidCredential(t.Context(), tx, origID)
			if err != nil {
				return err
			}
			origCredID = cred.ID
			tok, raw, err := s.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				IdentityName: agentName,
				IdentityID:   &origID,
				Uses:         1,
				Lifetime:     5 * time.Minute,
				Replaces:     true,
			})
			if err != nil {
				return err
			}
			resetTokID = tok.ID
			resetRaw = raw
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Force both transactions past PeekEnrollToken before either calls LockEnrollToken.
		reached, release := hook.Pause(t, "identity.register.before_spend")

		type outcome struct {
			reg identities.Registered
			err error
		}
		outA := make(chan outcome, 1)
		outB := make(chan outcome, 1)

		run := func(ch chan<- outcome) {
			var reg identities.Registered
			err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
				var rerr error
				reg, rerr = s.Register(t.Context(), tx, identities.Registration{
					Name:   agentName,
					Method: "client_secret_basic",
					Token:  resetRaw,
				}, identities.ModeEnrollment)
				return rerr
			})
			ch <- outcome{reg: reg, err: err}
		}

		var wg sync.WaitGroup
		wg.Go(func() { run(outA) })

		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for goroutine A at identity.register.before_spend")
		}

		// Run goroutine B to completion while A is paused after PeekEnrollToken.
		wg.Go(func() { run(outB) })
		var resB outcome
		select {
		case resB = <-outB:
		case <-time.After(15 * time.Second):
			release()
			t.Fatal("timed out waiting for goroutine B to finish replace")
		}
		release()
		var resA outcome
		select {
		case resA = <-outA:
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for goroutine A to finish replace")
		}
		wg.Wait()

		if resB.err != nil || !resB.reg.Replaced {
			t.Fatalf("goroutine B outcome = (%+v, %v), want Replaced=true, err=nil", resB.reg, resB.err)
		}
		if !errors.Is(resA.err, identities.ErrTokenInvalid) {
			t.Fatalf("goroutine A err = %v, want ErrTokenInvalid", resA.err)
		}

		// Exactly one use spent; original credential and reg token are revoked;
		// only the winner's reg token and new credential remain valid.
		if tok, err := s.EnrollTokenByID(t.Context(), env.DB.SQL(), resetTokID); err != nil || tok.UsesLeft != 0 {
			t.Fatalf("token after race = (%+v, %v), want uses_left=0", tok, err)
		}
		cred, err := s.ValidCredential(t.Context(), env.DB.SQL(), origID)
		if err != nil || cred.ID == origCredID {
			t.Fatalf("ValidCredential after race = (%+v, %v), want new credential != %d", cred, err, origCredID)
		}
		if rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), origRegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("original reg token still valid after race: (%+v, %v)", rv, err)
		}
		if rv, err := s.LookupRegToken(t.Context(), env.DB.SQL(), resB.reg.Agent.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != origID {
			t.Fatalf("winner reg token = (%+v, %v), want valid for %d", rv, err, origID)
		}
	})
}

// A new-agent registration waits a bounded time for its enrollment token row:
// with the row held elsewhere it fails as a lock timeout, not by hanging.
func TestRegister_HeldTokenRowTimesOut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		lockWait := 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			lockWait = time.Second
		}
		defer store.SetLockWaitForTest(lockWait)()
		// A generous bound so a hang fails the test instead of blocking it.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		s := newStore(env.DB, true)

		var (
			id  int64
			raw secret.String
		)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			tok, r, err := s.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{Uses: 1, Lifetime: identities.DefaultEnrollLifetime})
			id, raw = tok.ID, r
			return err
		}); err != nil {
			t.Fatalf("IssueEnrollToken: %v", err)
		}

		holder, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(env.DB.Describe("begin", err))
		}
		defer func() { _ = holder.Rollback() }()
		var held int64
		if err := holder.QueryRowContext(ctx,
			"SELECT id FROM enroll_tokens WHERE id = "+env.DB.Dialect().Placeholder(1)+" FOR UPDATE", id).Scan(&held); err != nil {
			t.Fatal(env.DB.Describe("hold token row", err))
		}

		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.Register(ctx, tx, identities.Registration{Name: env.Unique("held"), Token: raw}, identities.ModeEnrollment)
			return err
		})
		if err == nil || env.DB.Class(err) != dialect.LockTimeout {
			t.Fatalf("Register over a held token row = %v, want a lock timeout", err)
		}
	})
}
