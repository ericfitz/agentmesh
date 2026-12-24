//go:build store

package identities_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func genEd25519Key(t *testing.T, kid string) credential.JWK {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return credential.JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func genP256Key(t *testing.T, kid string) credential.JWK {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	ecdhPub, err := priv.PublicKey.ECDH()
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	raw := ecdhPub.Bytes()
	return credential.JWK{
		Kty: "EC",
		Crv: "P-256",
		Alg: "ES256",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(raw[1:33]),
		Y:   base64.RawURLEncoding.EncodeToString(raw[33:65]),
	}
}

func createTestAgent(t *testing.T, env *storetest.Env, s *identities.Store, prefix string) access.IdentityView {
	t.Helper()
	ctx := t.Context()
	var v access.IdentityView
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		v, _, err = s.Create(ctx, tx, identities.NewIdentity{
			Name: env.Unique(prefix),
			Kind: access.Agent,
		})
		return err
	}); err != nil {
		t.Fatalf("Create(%s): %v", prefix, err)
	}
	return v
}

func serverIdentityID(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	var id int64
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE kind = 'server'").Scan(&id); err != nil {
		t.Fatalf("find server identity: %v", env.DB.Describe("find server", err))
	}
	return id
}

func TestRule_identity_20_OneValidCredential(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		agent := createTestAgent(t, env, s, "cred")

		// No credential yet -> ErrNotFound.
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID()); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("ValidCredential before set = %v, want ports.ErrNotFound", err)
		}

		// SetSecret twice: second replaces first.
		raw1, hash1, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatalf("credential.New(1): %v", err)
		}
		raw2, hash2, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatalf("credential.New(2): %v", err)
		}

		for _, h := range []string{hash1, hash2} {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
					return err
				}
				return s.SetSecret(ctx, tx, agent.ID(), h)
			}); err != nil {
				t.Fatalf("SetSecret: %v", err)
			}
		}

		// Exactly one live row, first row revoked, table holds only hashes and never secrets.
		var totalRows, liveRows, revokedRows int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*), count(live_identity_id), count(revoked_at) FROM credentials WHERE identity_id = "+p(1),
			agent.ID()).Scan(&totalRows, &liveRows, &revokedRows); err != nil {
			t.Fatalf("count credentials: %v", env.DB.Describe("count credentials", err))
		}
		if totalRows != 2 || liveRows != 1 || revokedRows != 1 {
			t.Fatalf("credentials counts = (total=%d, live=%d, revoked=%d), want (2, 1, 1)", totalRows, liveRows, revokedRows)
		}

		var storedHashes []string
		rows, err := env.DB.SQL().QueryContext(ctx,
			"SELECT secret_hash FROM credentials WHERE identity_id = "+p(1), agent.ID())
		if err != nil {
			t.Fatalf("query hashes: %v", env.DB.Describe("query hashes", err))
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				t.Fatalf("scan hash: %v", err)
			}
			storedHashes = append(storedHashes, h)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate hashes: %v", env.DB.Describe("iterate hashes", err))
		}
		for _, h := range storedHashes {
			if h == raw1.Reveal() || h == raw2.Reveal() || strings.Contains(h, "amsec_") {
				t.Fatalf("credentials table stored raw secret instead of hash")
			}
		}

		got, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID())
		if err != nil {
			t.Fatalf("ValidCredential after SetSecret: %v", err)
		}
		if got.Kind != "client_secret_basic" || got.SecretHash != hash2 {
			t.Fatalf("ValidCredential = %+v, want kind=client_secret_basic hash=%s", got, hash2)
		}

		// Non-64-hex hashes are refused (#58) before any SQL runs (proven inside a
		// committed transaction so rollback cannot hide a partial write).
		for _, badHash := range []string{"", raw2.Reveal(), strings.ToUpper(hash2), hash2[:63], hash2 + "a", strings.Repeat("g", 64)} {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if serr := s.SetSecret(ctx, tx, agent.ID(), badHash); serr == nil || errors.Is(serr, identities.ErrBadInput) {
					t.Errorf("SetSecret(badHash len=%d) = %v, want a server fault", len(badHash), serr)
				}
				return nil
			}); err != nil {
				t.Fatalf("committed tx for badHash: %v", err)
			}
		}
		var afterBadTotal int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM credentials WHERE identity_id = "+p(1), agent.ID()).Scan(&afterBadTotal); err != nil || afterBadTotal != 2 {
			t.Fatalf("credentials count after badHash = %d (err %v), want 2", afterBadTotal, err)
		}

		// SetKeys with 10 keys at schema maxima (128-byte kids + empty kid) round-trips in ordinal order.
		wantKeys := make([]credential.JWK, 10)
		for i := range 9 {
			kid := fmt.Sprintf("%s-%d", strings.Repeat("k", 126), i)
			if i%2 == 0 {
				wantKeys[i] = genEd25519Key(t, kid)
			} else {
				wantKeys[i] = genP256Key(t, kid)
			}
		}
		wantKeys[9] = genEd25519Key(t, "")

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			return s.SetKeys(ctx, tx, agent.ID(), wantKeys)
		}); err != nil {
			t.Fatalf("SetKeys(10): %v", err)
		}

		gotKeys, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID())
		if err != nil {
			t.Fatalf("ValidCredential after SetKeys: %v", err)
		}
		if gotKeys.Kind != "private_key_jwt" || gotKeys.SecretHash != "" {
			t.Fatalf("ValidCredential = (kind=%q, hash=%q), want private_key_jwt with empty hash", gotKeys.Kind, gotKeys.SecretHash)
		}
		stored, err := s.CredentialKeys(ctx, env.DB.SQL(), gotKeys.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != len(wantKeys) {
			t.Fatalf("loaded %d keys, want %d", len(stored), len(wantKeys))
		}
		for i := range wantKeys {
			if stored[i] != wantKeys[i] {
				t.Fatalf("key[%d] = %+v, want %+v", i, stored[i], wantKeys[i])
			}
		}

		// Server identity is refused (#58), unknown identity is ErrNotFound, retired is ErrRetired.
		srvID := serverIdentityID(t, env)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetSecret(ctx, tx, srvID, hash1)
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("SetSecret(server) = %v, want ErrBadInput", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetKeys(ctx, tx, srvID, wantKeys[:1])
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("SetKeys(server) = %v, want ErrBadInput", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetSecret(ctx, tx, 999999999, hash1)
		}); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("SetSecret(missing) = %v, want ports.ErrNotFound", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetKeys(ctx, tx, agent.ID(), nil)
		}); !errors.Is(err, credential.ErrBadKeys) {
			t.Errorf("SetKeys(nil) = %v, want credential.ErrBadKeys", err)
		}

		// Retire agent directly; SetSecret/SetKeys must return ErrRetired and ValidCredential ErrNotFound.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), agent.ID()); err != nil { //nolint:gosec // test helper with dialect text and bound id
			t.Fatalf("retire agent: %v", env.DB.Describe("retire agent", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetSecret(ctx, tx, agent.ID(), hash1)
		}); !errors.Is(err, ports.ErrRetired) {
			t.Errorf("SetSecret(retired) = %v, want ports.ErrRetired", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetKeys(ctx, tx, agent.ID(), wantKeys[:1])
		}); !errors.Is(err, ports.ErrRetired) {
			t.Errorf("SetKeys(retired) = %v, want ports.ErrRetired", err)
		}
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID()); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("ValidCredential(retired) = %v, want ports.ErrNotFound", err)
		}
	})
}

func TestRule_identity_67_OneValidRegToken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		agent := createTestAgent(t, env, s, "regt")

		var tok1, tok2 secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			var err error
			tok1, err = s.IssueRegToken(ctx, tx, agent.ID())
			return err
		}); err != nil {
			t.Fatalf("IssueRegToken(1): %v", err)
		}

		v1 := tok1.Reveal()
		if !strings.HasPrefix(v1, "amreg_") || len(v1) < len("amreg_")+43 || !credential.WellFormed(credential.RegistrationToken, v1) {
			t.Fatalf("reg token form invalid (len=%d)", len(v1))
		}

		view1, err := s.LookupRegToken(ctx, env.DB.SQL(), v1)
		if err != nil {
			t.Fatalf("LookupRegToken(1): %v", err)
		}
		if !view1.Valid() || view1.IdentityID() != agent.ID() {
			t.Fatalf("LookupRegToken(1) = (valid=%v, id=%d), want (true, %d)", view1.Valid(), view1.IdentityID(), agent.ID())
		}

		// Only the hash is stored in reg_tokens.
		var storedHash string
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT token_hash FROM reg_tokens WHERE live_identity_id = "+p(1), agent.ID()).Scan(&storedHash); err != nil {
			t.Fatalf("read reg_tokens hash: %v", env.DB.Describe("read reg hash", err))
		}
		if storedHash != credential.Hash(v1) || storedHash == v1 || strings.Contains(storedHash, "amreg_") {
			t.Fatalf("reg_tokens did not store SHA-256 hash only")
		}

		// Issuing a second token revokes the first.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			var err error
			tok2, err = s.IssueRegToken(ctx, tx, agent.ID())
			return err
		}); err != nil {
			t.Fatalf("IssueRegToken(2): %v", err)
		}

		oldView, err := s.LookupRegToken(ctx, env.DB.SQL(), v1)
		if err != nil {
			t.Fatalf("LookupRegToken(old): %v", err)
		}
		if oldView != (access.RegTokenView{}) {
			t.Fatalf("LookupRegToken(old) = %+v, want zero view", oldView)
		}

		newView, err := s.LookupRegToken(ctx, env.DB.SQL(), tok2.Reveal())
		if err != nil {
			t.Fatalf("LookupRegToken(new): %v", err)
		}
		if !newView.Valid() || newView.IdentityID() != agent.ID() {
			t.Fatalf("LookupRegToken(new) = (valid=%v, id=%d), want (true, %d)", newView.Valid(), newView.IdentityID(), agent.ID())
		}

		// Unknown and malformed tokens return the zero view without error.
		unknownRaw, _, err := credential.New(credential.RegistrationToken)
		if err != nil {
			t.Fatalf("credential.New: %v", err)
		}
		for _, raw := range []string{"", "not-a-token", unknownRaw.Reveal()} {
			zv, err := s.LookupRegToken(ctx, env.DB.SQL(), raw)
			if err != nil || zv != (access.RegTokenView{}) {
				t.Errorf("LookupRegToken(unknown/bad) = (%+v, %v), want zero view and nil err", zv, err)
			}
		}

		// Server identity refused (#58), unknown ErrNotFound.
		srvID := serverIdentityID(t, env)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.IssueRegToken(ctx, tx, srvID)
			return err
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("IssueRegToken(server) = %v, want ErrBadInput", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.IssueRegToken(ctx, tx, 999999999)
			return err
		}); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("IssueRegToken(missing) = %v, want ports.ErrNotFound", err)
		}

		// Retiring the identity makes its live reg token look up as the zero view.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), agent.ID()); err != nil { //nolint:gosec // test helper with dialect text and bound id
			t.Fatalf("retire agent: %v", env.DB.Describe("retire agent", err))
		}
		retView, err := s.LookupRegToken(ctx, env.DB.SQL(), tok2.Reveal())
		if err != nil || retView != (access.RegTokenView{}) {
			t.Fatalf("LookupRegToken(retired) = (%+v, %v), want zero view and nil err", retView, err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.IssueRegToken(ctx, tx, agent.ID())
			return err
		}); !errors.Is(err, ports.ErrRetired) {
			t.Errorf("IssueRegToken(retired) = %v, want ports.ErrRetired", err)
		}
	})
}

func TestCredentials_ConcurrentSet(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s1 := newStore(env.DB, true)

		agent := createTestAgent(t, env, s1, "conc")

		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s2 := newStore(pool2, true)

		_, hash1, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatalf("credential.New(1): %v", err)
		}
		_, hash2, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatalf("credential.New(2): %v", err)
		}

		const pausePoint = "test.credentials.after_lock"
		reached, release := hook.Pause(t, pausePoint)

		errCh1 := make(chan error, 1)
		go func() {
			errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
					return err
				}
				hook.Reach(ctx, pausePoint)
				return s1.SetSecret(ctx, tx, agent.ID(), hash1)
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
				if _, err := idrow.LockLive(ctx, tx, pool2.Dialect(), agent.ID()); err != nil {
					return err
				}
				return s2.SetSecret(ctx, tx, agent.ID(), hash2)
			})
		}()

		env.WaitForLockWaiter(t, errCh2)
		release()

		if err := <-errCh1; err != nil {
			t.Fatalf("pool 1 SetSecret: %v", err)
		}
		if err := <-errCh2; err != nil {
			t.Fatalf("pool 2 SetSecret: %v", err)
		}

		var totalRows, liveRows int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*), count(live_identity_id) FROM credentials WHERE identity_id = "+p(1),
			agent.ID()).Scan(&totalRows, &liveRows); err != nil {
			t.Fatalf("count credentials: %v", env.DB.Describe("count credentials", err))
		}
		if totalRows != 2 || liveRows != 1 {
			t.Fatalf("credentials = (total=%d, live=%d), want (2, 1)", totalRows, liveRows)
		}
		got, err := s1.ValidCredential(ctx, env.DB.SQL(), agent.ID())
		if err != nil {
			t.Fatalf("ValidCredential: %v", err)
		}
		if got.SecretHash != hash2 {
			t.Fatalf("final SecretHash = %s, want pool 2's %s", got.SecretHash, hash2)
		}
	})
}

func TestCredentials_RevokeCredentials(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		s := newStore(env.DB, true)
		tokStore := tokens.NewStore(env.DB)

		agent := createTestAgent(t, env, s, "revk")

		_, secHash, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatalf("credential.New(secret): %v", err)
		}
		_, srvTokHash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatalf("credential.New(server token): %v", err)
		}

		var regTok secret.String
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			if err := s.SetSecret(ctx, tx, agent.ID(), secHash); err != nil {
				return err
			}
			var err error
			regTok, err = s.IssueRegToken(ctx, tx, agent.ID())
			if err != nil {
				return err
			}
			_, _, err = tokStore.Insert(ctx, tx, agent.ID(), srvTokHash, time.Hour)
			return err
		}); err != nil {
			t.Fatalf("setup credentials: %v", err)
		}

		// Rotate once with an open grace window so the agent holds both a
		// current reg token and a superseded reg token in its window (identity-72).
		var rot identities.RotatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			var rerr error
			rot, rerr = s.RotateCredential(ctx, tx, agent.ID(), regTok, "", nil, 10*time.Minute)
			if rerr != nil {
				return rerr
			}
			_, _, rerr = tokStore.Insert(ctx, tx, agent.ID(), srvTokHash, time.Hour)
			return rerr
		}); err != nil {
			t.Fatalf("rotate for grace window setup: %v", err)
		}

		// Confirm credential, current reg token, window reg token, and server token are active.
		if _, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID()); err != nil {
			t.Fatalf("ValidCredential before revoke: %v", err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), rot.RegToken.Reveal()); err != nil || !v.Valid() {
			t.Fatalf("LookupRegToken(current) before revoke = (valid=%v err=%v), want valid", v.Valid(), err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), regTok.Reveal()); err != nil || !v.Valid() {
			t.Fatalf("LookupRegToken(window) before revoke = (valid=%v err=%v), want valid", v.Valid(), err)
		}
		if _, err := tokStore.Lookup(ctx, srvTokHash); err != nil {
			t.Fatalf("tokens.Lookup before revoke: %v", err)
		}

		// Revoke all credentials and tokens (including open grace windows).
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			return s.RevokeCredentials(ctx, tx, agent.ID())
		}); err != nil {
			t.Fatalf("RevokeCredentials: %v", err)
		}

		if _, err := s.ValidCredential(ctx, env.DB.SQL(), agent.ID()); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("ValidCredential after revoke = %v, want ports.ErrNotFound", err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), rot.RegToken.Reveal()); err != nil || v != (access.RegTokenView{}) {
			t.Errorf("LookupRegToken(current) after revoke = (valid=%v err=%v), want zero view", v.Valid(), err)
		}
		if v, err := s.LookupRegToken(ctx, env.DB.SQL(), regTok.Reveal()); err != nil || v != (access.RegTokenView{}) {
			t.Errorf("LookupRegToken(window) after revoke = (valid=%v err=%v), want zero view", v.Valid(), err)
		}
		if _, err := tokStore.Lookup(ctx, srvTokHash); !errors.Is(err, tokens.ErrNotFound) {
			t.Errorf("tokens.Lookup after revoke = %v, want tokens.ErrNotFound", err)
		}

		// Second RevokeCredentials is idempotent.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, agent.ID()); err != nil {
				return err
			}
			return s.RevokeCredentials(ctx, tx, agent.ID())
		}); err != nil {
			t.Fatalf("second RevokeCredentials: %v", err)
		}
	})
}

func TestRule_identity_02_NameNeverReused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		name := env.Unique("reuse")
		var id int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			v, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
			if err != nil {
				return err
			}
			id = v.ID()
			return nil
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), id); err != nil { //nolint:gosec // test helper with dialect text and bound id
			t.Fatalf("retire identity: %v", env.DB.Describe("retire", err))
		}

		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
			return err
		})
		if !errors.Is(err, identities.ErrNameTaken) {
			t.Fatalf("Create with retired name = %v, want ErrNameTaken", err)
		}
	})
}

// updateIdentitiesKindRe matches kind = ... in the SET list of an UPDATE
// identities: the first group runs from SET to the first WHERE, so a WHERE kind =
// predicate does not count. A subquery with a WHERE in the SET list would hide
// an assignment after it.
var updateIdentitiesKindRe = regexp.MustCompile(`(?is)\bupdate\s+identities\b.*?\bset\b(.*?)(?:\bwhere\b|$)`)

var assignsKindRe = regexp.MustCompile(`(?i)\bkind\s*=`)

func updatesIdentitiesKind(sql string) bool {
	for _, m := range updateIdentitiesKindRe.FindAllStringSubmatch(sql, -1) {
		if assignsKindRe.MatchString(m[1]) {
			return true
		}
	}
	return false
}

func findIdentitiesKindUpdates(t *testing.T, fset *token.FileSet, f *ast.File) []string {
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
				if s := flatten(node); updatesIdentitiesKind(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
				return false
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if s, err := strconv.Unquote(node.Value); err == nil && updatesIdentitiesKind(s) {
					hits = append(hits, fmt.Sprintf("%s: %q", fset.Position(node.Pos()), s))
				}
			}
		}
		return true
	})
	return hits
}

func TestRule_identity_01_KindFixed(t *testing.T) {
	// 1. AST check: no non-test file in internal/store/identities updates identities.kind.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		checked++
		if hits := findIdentitiesKindUpdates(t, fset, f); len(hits) > 0 {
			t.Fatalf("identities.kind updated in %s: %v", path, hits)
		}
	}
	if checked == 0 {
		t.Fatal("AST check inspected 0 production files")
	}
	// Self-test the AST checker against a synthetic violation so it cannot pass vacuously.
	synthFset := token.NewFileSet()
	synthFile, err := parser.ParseFile(synthFset, "synthetic.go",
		`package p; func f(p func(int) string) string { return "UPDATE identities SET kind = " + p(1) + " WHERE id = " + p(2) }`, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	if hits := findIdentitiesKindUpdates(t, synthFset, synthFile); len(hits) == 0 {
		t.Fatal("AST checker failed to detect synthetic UPDATE identities SET kind")
	}

	// 2. Store checks on both engines.
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		for _, badKind := range []access.Kind{access.Human, access.Server, access.Kind("bot"), access.Kind("")} {
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.Create(ctx, tx, identities.NewIdentity{
					Name: env.Unique("kind"),
					Kind: badKind,
				})
				return err
			})
			if !errors.Is(err, identities.ErrBadInput) {
				t.Errorf("Create(kind=%q) = %v, want ErrBadInput", badKind, err)
			}
		}

		agent := createTestAgent(t, env, s, "kfix")
		_, uerr := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET kind = 'bot' WHERE id = "+p(1), agent.ID())
		if uerr == nil {
			t.Fatal("direct UPDATE identities.kind to 'bot' succeeded; want Constraint violation")
		}
		if cls := env.DB.Class(uerr); cls != dialect.Constraint {
			t.Fatalf("direct UPDATE identities.kind class = %v (err %v), want dialect.Constraint", cls, uerr)
		}
	})
}

func TestLookupClient(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		// Unknown client -> ports.ErrNotFound.
		if _, _, _, err := s.LookupClient(ctx, env.DB.SQL(), env.Unique("nosuch")); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("unknown LookupClient err = %v, want ports.ErrNotFound", err)
		}

		// Empty name -> ports.ErrNotFound.
		if _, _, _, err := s.LookupClient(ctx, env.DB.SQL(), "a\x00b"); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("LookupClient(NUL) = %v, want ports.ErrNotFound", err)
		}
		if _, _, _, err := s.LookupClient(ctx, env.DB.SQL(), ""); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("empty LookupClient err = %v, want ports.ErrNotFound", err)
		}

		// Live secret agent -> returns view + secret credential.
		secAgent := createTestAgent(t, env, s, "lcsec")
		_, secHash, err := credential.New(credential.Secret)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetSecret(ctx, tx, secAgent.ID(), secHash)
		}); err != nil {
			t.Fatal(err)
		}
		v, cred, hasCred, err := s.LookupClient(ctx, env.DB.SQL(), secAgent.Name())
		if err != nil || !hasCred || v.ID() != secAgent.ID() || v.Retired() || cred.Kind != "client_secret_basic" || cred.SecretHash != secHash {
			t.Fatalf("secret LookupClient = (%+v, %+v, %v, %v)", v, cred, hasCred, err)
		}

		// Revoked credential -> returns view with hasCred == false.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.RevokeCredentials(ctx, tx, secAgent.ID())
		}); err != nil {
			t.Fatal(err)
		}
		v, _, hasCred, err = s.LookupClient(ctx, env.DB.SQL(), secAgent.Name())
		if err != nil || hasCred || v.ID() != secAgent.ID() {
			t.Fatalf("revoked LookupClient = (%+v, hasCred=%v, err=%v), want hasCred=false", v, hasCred, err)
		}

		// Retired agent -> returns view with Retired() == true.
		p := env.DB.Dialect().Placeholder
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+env.DB.Dialect().Now()+" WHERE id = "+p(1), secAgent.ID()); err != nil { //nolint:gosec // dialect SQL fragments only; id is bound
			t.Fatal(err)
		}
		v, _, _, err = s.LookupClient(ctx, env.DB.SQL(), secAgent.Name())
		if err != nil || !v.Retired() {
			t.Fatalf("retired LookupClient = (%+v, %v), want Retired=true", v, err)
		}

		// private_key_jwt agent -> returns view + kind private_key_jwt, empty SecretHash.
		jwtAgent := createTestAgent(t, env, s, "lcjwt")
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			return s.SetKeys(ctx, tx, jwtAgent.ID(), []credential.JWK{genEd25519Key(t, "k1")})
		}); err != nil {
			t.Fatal(err)
		}
		v, cred, hasCred, err = s.LookupClient(ctx, env.DB.SQL(), jwtAgent.Name())
		if err != nil || !hasCred || v.ID() != jwtAgent.ID() || cred.Kind != "private_key_jwt" || cred.SecretHash != "" {
			t.Fatalf("jwt LookupClient = (%+v, %+v, %v, %v)", v, cred, hasCred, err)
		}

		// Reserved server identity -> Kind == Server, hasCred == false.
		v, _, hasCred, err = s.LookupClient(ctx, env.DB.SQL(), "server")
		if err != nil || hasCred || v.Kind() != access.Server {
			t.Fatalf("server LookupClient = (%+v, hasCred=%v, err=%v)", v, hasCred, err)
		}
	})
}
