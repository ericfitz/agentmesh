//go:build store

package identities_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func genStoreEdJWK(t *testing.T, kid string) credential.JWK {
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

func TestRotateCredential_SecretAndKeys(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		s := newStore(env.DB, true)
		tokStore := tokens.NewStore(env.DB)

		// 1. Secret client rotation replaces secret, reg token, and deletes server tokens.
		// Also seed a bystander agent with a live server token to prove DeleteByIdentity scoping.
		var created, bystander identities.CreatedAgent
		var tokHash, bystanderTokHash string
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			created, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("rot-sec-1"),
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			_, tokHash, err = credential.New(credential.ServerToken)
			if err != nil {
				return err
			}
			if _, _, err = tokStore.Insert(ctx, tx, created.View.ID(), tokHash, time.Hour); err != nil {
				return err
			}
			bystander, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("rot-bystander"),
				Method:   "client_secret_basic",
				RegToken: true,
			})
			if err != nil {
				return err
			}
			_, bystanderTokHash, err = credential.New(credential.ServerToken)
			if err != nil {
				return err
			}
			_, _, err = tokStore.Insert(ctx, tx, bystander.View.ID(), bystanderTokHash, time.Hour)
			return err
		}); err != nil {
			t.Fatalf("seed secret agent: %v", err)
		}
		oldCred, err := s.ValidCredential(ctx, env.DB.SQL(), created.View.ID())
		if err != nil {
			t.Fatalf("read initial credential: %v", err)
		}

		// Method change to private_key_jwt is refused with ErrMethodFixed and changes nothing.
		k1 := genStoreEdJWK(t, "k1")
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, created.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, created.View.ID(), created.RegToken, "private_key_jwt", []credential.JWK{k1}, 0)
			return err
		}); !errors.Is(err, identities.ErrMethodFixed) {
			t.Fatalf("method change = %v, want ErrMethodFixed", err)
		}

		// Secret client rotation with explicit keys is refused with ErrBadInput.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, created.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, created.View.ID(), created.RegToken, "", []credential.JWK{k1}, 0)
			return err
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("secret client with keys = %v, want ErrBadInput", err)
		}

		// Valid secret rotation with omitted method ("" defaults to current kind) and grace=0
		// (A.8 setting-0 behavior: old reg token is invalid immediately; identity-72 default-window
		// behavior is proven in grace_store_test.go).
		var rot1 identities.RotatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, created.View.ID()); err != nil {
				return err
			}
			var err error
			rot1, err = s.RotateCredential(ctx, tx, created.View.ID(), created.RegToken, "", nil, 0)
			return err
		}); err != nil {
			t.Fatalf("RotateCredential(secret): %v", err)
		}
		if rot1.TokenSource != identities.RegTokenCurrent {
			t.Fatalf("rot1.TokenSource = %q, want %q", rot1.TokenSource, identities.RegTokenCurrent)
		}
		if rot1.Secret.IsZero() || rot1.Secret.Reveal() == created.Secret.Reveal() {
			t.Fatal("expected distinct new secret")
		}
		if rot1.RegToken.IsZero() || rot1.RegToken.Reveal() == created.RegToken.Reveal() {
			t.Fatal("expected distinct new reg token")
		}

		// Old server token deleted, bystander's server token preserved, old credential revoked,
		// old reg token invalid, new reg token valid.
		if tv, err := tokStore.View(ctx, env.DB.SQL(), tokHash); err != nil || tv.Found() {
			t.Fatalf("old server token after rotate: (%+v, %v), want not found", tv, err)
		}
		if tv, err := tokStore.View(ctx, env.DB.SQL(), bystanderTokHash); err != nil || !tv.Found() || tv.IdentityID() != bystander.View.ID() {
			t.Fatalf("bystander server token after rotate: (%+v, %v), want found for %d", tv, err, bystander.View.ID())
		}
		var revokedAt sql.NullTime
		var liveIdentityID sql.NullInt64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT revoked_at, live_identity_id FROM credentials WHERE id = "+d.Placeholder(1),
			oldCred.ID).Scan(&revokedAt, &liveIdentityID); err != nil {
			t.Fatalf("query old credential row: %v", err)
		}
		if !revokedAt.Valid || liveIdentityID.Valid {
			t.Fatalf("old credential row after rotate: revoked_at.Valid=%v live_identity_id.Valid=%v, want true and false",
				revokedAt.Valid, liveIdentityID.Valid)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), created.RegToken.Reveal()); err != nil || rv.Valid() {
			t.Fatalf("old reg token after rotate: (%+v, %v), want invalid", rv, err)
		}
		if rv, err := s.LookupRegToken(ctx, env.DB.SQL(), rot1.RegToken.Reveal()); err != nil || !rv.Valid() || rv.IdentityID() != created.View.ID() {
			t.Fatalf("new reg token after rotate: (%+v, %v), want valid for %d", rv, err, created.View.ID())
		}

		// Reusing old reg token fails under lock with ErrTokenInvalid.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, created.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, created.View.ID(), created.RegToken, "", nil, 0)
			return err
		}); !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("stale reg token = %v, want ErrTokenInvalid", err)
		}

		// 2. Key client rotation replaces JWKS and reg token.
		k2 := genStoreEdJWK(t, "k2")
		var createdJWT identities.CreatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			createdJWT, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("rot-jwt-1"),
				Method:   "private_key_jwt",
				Keys:     []credential.JWK{k1},
				RegToken: true,
			})
			return err
		}); err != nil {
			t.Fatalf("seed jwt agent: %v", err)
		}

		// Missing keys for key client -> ErrBadKeys.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, createdJWT.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, createdJWT.View.ID(), createdJWT.RegToken, "private_key_jwt", nil, 0)
			return err
		}); !errors.Is(err, credential.ErrBadKeys) {
			t.Fatalf("jwt without keys = %v, want ErrBadKeys", err)
		}

		// Method change to client_secret_basic -> ErrMethodFixed.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, createdJWT.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, createdJWT.View.ID(), createdJWT.RegToken, "client_secret_basic", nil, 0)
			return err
		}); !errors.Is(err, identities.ErrMethodFixed) {
			t.Fatalf("jwt to secret = %v, want ErrMethodFixed", err)
		}

		// Valid key rotation.
		var rotJWT identities.RotatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, createdJWT.View.ID()); err != nil {
				return err
			}
			var err error
			rotJWT, err = s.RotateCredential(ctx, tx, createdJWT.View.ID(), createdJWT.RegToken, "private_key_jwt", []credential.JWK{k2}, 0)
			return err
		}); err != nil {
			t.Fatalf("RotateCredential(jwt): %v", err)
		}
		if rotJWT.TokenSource != identities.RegTokenCurrent {
			t.Fatalf("rotJWT.TokenSource = %q, want %q", rotJWT.TokenSource, identities.RegTokenCurrent)
		}
		if !rotJWT.Secret.IsZero() || rotJWT.RegToken.IsZero() {
			t.Fatalf("unexpected jwt rotation result: secretEmpty=%v regEmpty=%v", rotJWT.Secret.IsZero(), rotJWT.RegToken.IsZero())
		}
		cred, err := s.ValidCredential(ctx, env.DB.SQL(), createdJWT.View.ID())
		if err != nil {
			t.Fatal(err)
		}
		keys, err := s.CredentialKeys(ctx, env.DB.SQL(), cred.ID)
		if err != nil || len(keys) != 1 || keys[0].Kid != "k2" {
			t.Fatalf("ValidCredential after jwt rotate = (%+v, %v), want kid k2", cred, err)
		}
		// Another identity's reg token is refused.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, createdJWT.View.ID()); err != nil {
				return err
			}
			_, err := s.RotateCredential(ctx, tx, createdJWT.View.ID(), rot1.RegToken, "private_key_jwt", []credential.JWK{k1}, 0)
			return err
		}); !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("other identity reg token = %v, want ErrTokenInvalid", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.RotateCredential(ctx, tx, createdJWT.View.ID(), secret.String{}, "", nil, 0)
			return err
		}); !errors.Is(err, identities.ErrTokenInvalid) {
			t.Fatalf("zero reg token = %v, want ErrTokenInvalid", err)
		}
	})
}
