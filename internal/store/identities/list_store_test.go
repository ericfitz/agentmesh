//go:build store

package identities_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func genEd25519JWK(t *testing.T, kid string) credential.JWK {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return credential.JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func walkAllIdentities(t *testing.T, s *identities.Store, env *storetest.Env, f identities.ListFilter) []identities.Listed {
	t.Helper()
	ctx := t.Context()
	var all []identities.Listed
	after := f.After
	for range 200 {
		q := f
		q.After = after
		page, more, err := s.List(ctx, env.DB.SQL(), q)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if more && len(page) == 0 {
			t.Fatal("List returned empty page with more=true")
		}
		all = append(all, page...)
		if !more {
			return all
		}
		last := page[len(page)-1]
		after = &cursor.Position{Name: last.View.Name(), ID: last.View.ID()}
	}
	t.Fatal("List walk did not terminate")
	return nil
}

func TestRule_identity_08_NeverListed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)
		d := env.DB.Dialect()
		p := d.Placeholder

		var serverID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE name = 'server'").Scan(&serverID); err != nil {
			t.Fatalf("read server identity: %v", env.DB.Describe("read server", err))
		}

		// Create an unscoped admin caller.
		var adm access.IdentityView
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			v, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("adm08"), Kind: access.Agent})
			if err != nil {
				return err
			}
			adm = v
			return s.AddAdmin(ctx, tx, v.ID())
		}); err != nil {
			t.Fatalf("create admin: %v", err)
		}
		caller := access.NewPrincipal(adm.ID(), adm.Name(), access.Agent, true, nil, time.Now().Add(time.Hour))

		for _, incRetired := range []bool{false, true} {
			all := walkAllIdentities(t, s, env, identities.ListFilter{
				Caller:         caller,
				Inboxes:        true,
				IncludeRetired: incRetired,
				Limit:          200,
			})
			for _, it := range all {
				if it.View.ID() == serverID || it.View.Name() == "server" || it.View.Kind() == access.Server {
					t.Fatalf("List(includeRetired=%v) returned server identity: %+v", incRetired, it)
				}
			}
		}

		// Describe on server ID returns ports.ErrNotFound.
		if _, err := s.Describe(ctx, env.DB.SQL(), caller, true, serverID); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("Describe(server) err = %v, want ports.ErrNotFound", err)
		}

		// Confirm server row still exists in DB (p used to avoid unused var).
		var kind string
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT kind FROM identities WHERE id = "+p(1), serverID).Scan(&kind); err != nil || kind != "server" {
			t.Fatalf("server row check: kind=%q err=%v", kind, err)
		}
	})
}

func TestRule_glossary_12_IdentityOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, false)
		wantOrder := []string{"a-1", "a.1", "a01", "a_1", "aa1"}

		// Insert in reverse order to ensure ORDER BY name bytes, not id.
		for i := len(wantOrder) - 1; i >= 0; i-- {
			n := wantOrder[i]
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: n, Kind: access.Agent})
				return err
			}); err != nil {
				t.Fatalf("Create(%q): %v", n, err)
			}
		}

		var callerView access.IdentityView
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			callerView, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("ordcaller"), Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("create caller: %v", err)
		}
		caller := access.NewPrincipal(callerView.ID(), callerView.Name(), access.Agent, false, nil, time.Now().Add(time.Hour))

		all := walkAllIdentities(t, s, env, identities.ListFilter{
			Caller: caller,
			Limit:  2, // exercise keyset pagination across byte-ordered names
		})
		var got []string
		for _, it := range all {
			if slices.Contains(wantOrder, it.View.Name()) {
				got = append(got, it.View.Name())
			}
		}
		if !slices.Equal(got, wantOrder) {
			t.Fatalf("identity order = %v, want %v", got, wantOrder)
		}
	})
}

func TestIdentities_CreateAgent_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)
		d := env.DB.Dialect()
		p := d.Placeholder

		// 1. client_secret_basic with generated secret + reg token.
		var c1 identities.CreatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			c1, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("agsec"),
				Method:   "client_secret_basic",
				RegToken: true,
			})
			return err
		}); err != nil {
			t.Fatalf("CreateAgent secret: %v", err)
		}
		if !credential.WellFormed(credential.Secret, c1.Secret.Reveal()) {
			t.Fatalf("generated secret malformed")
		}
		if !credential.WellFormed(credential.RegistrationToken, c1.RegToken.Reveal()) {
			t.Fatalf("generated reg token malformed")
		}
		if c1.InboxID <= 0 || c1.CreatedAt.IsZero() {
			t.Fatalf("unexpected metadata: inbox=%d created_at=%v", c1.InboxID, c1.CreatedAt)
		}
		cred, err := s.ValidCredential(ctx, env.DB.SQL(), c1.View.ID())
		if err != nil || cred.Kind != "client_secret_basic" || cred.SecretHash != credential.Hash(c1.Secret.Reveal()) {
			t.Fatalf("ValidCredential = (%+v, %v)", cred, err)
		}
		rv, err := s.LookupRegToken(ctx, env.DB.SQL(), c1.RegToken.Reveal())
		if err != nil || !rv.Valid() || rv.IdentityID() != c1.View.ID() {
			t.Fatalf("LookupRegToken = (%+v, %v)", rv, err)
		}

		// 2. client_secret_basic with supplied bootstrap secret and RegToken=false.
		supplied := secret.New("amsec_0123456789abcdefghijklmnopqrstuvwxyzABCDEFG")
		var c2 identities.CreatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			c2, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("agboot"),
				Method:   "client_secret_basic",
				Secret:   supplied,
				RegToken: false,
			})
			return err
		}); err != nil {
			t.Fatalf("CreateAgent bootstrap secret: %v", err)
		}
		if c2.RegToken.Reveal() != "" {
			t.Fatalf("expected empty reg token when RegToken=false")
		}
		cred2, err := s.ValidCredential(ctx, env.DB.SQL(), c2.View.ID())
		if err != nil || cred2.SecretHash != credential.Hash(supplied.Reveal()) {
			t.Fatalf("ValidCredential bootstrap = (%+v, %v)", cred2, err)
		}

		// 3. private_key_jwt with RegToken=true.
		jwk := genEd25519JWK(t, "k1")
		var c3 identities.CreatedAgent
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			c3, err = s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:     env.Unique("agjwt"),
				Method:   "private_key_jwt",
				Keys:     []credential.JWK{jwk},
				RegToken: true,
			})
			return err
		}); err != nil {
			t.Fatalf("CreateAgent jwks: %v", err)
		}
		if c3.Secret.Reveal() != "" {
			t.Fatalf("expected zero Secret for private_key_jwt")
		}
		if !credential.WellFormed(credential.RegistrationToken, c3.RegToken.Reveal()) {
			t.Fatalf("expected reg token for private_key_jwt")
		}
		cred3, err := s.ValidCredential(ctx, env.DB.SQL(), c3.View.ID())
		if err != nil {
			t.Fatal(err)
		}
		keys3, err := s.CredentialKeys(ctx, env.DB.SQL(), cred3.ID)
		if err != nil || cred3.Kind != "private_key_jwt" || len(keys3) != 1 || keys3[0].X != jwk.X {
			t.Fatalf("ValidCredential jwks = (%+v, %v)", cred3, err)
		}

		// 4. Reject bad inputs without inserting anything.
		badCases := []struct {
			name string
			in   identities.NewAgent
			want error
		}{
			{"unknown method", identities.NewAgent{Name: env.Unique("bm1"), Method: "none"}, identities.ErrBadInput},
			{"secret with keys", identities.NewAgent{Name: env.Unique("bm2"), Method: "client_secret_basic", Keys: []credential.JWK{jwk}}, identities.ErrBadInput},
			{"jwt with secret", identities.NewAgent{Name: env.Unique("bm3"), Method: "private_key_jwt", Secret: supplied, Keys: []credential.JWK{jwk}}, identities.ErrBadInput},
			{"jwt no keys", identities.NewAgent{Name: env.Unique("bm4"), Method: "private_key_jwt"}, credential.ErrBadKeys},
			{"supplied secret missing prefix", identities.NewAgent{Name: env.Unique("bm5"), Method: "client_secret_basic", Secret: secret.New("not-prefixed-0123456789abcdefghijklmnopqrstuvwxyz")}, identities.ErrBadInput},
			{"supplied secret too short", identities.NewAgent{Name: env.Unique("bm6"), Method: "client_secret_basic", Secret: secret.New("amsec_short")}, identities.ErrBadInput},
			{"supplied secret oversized", identities.NewAgent{Name: env.Unique("bm7"), Method: "client_secret_basic", Secret: secret.New("amsec_" + strings.Repeat("a", 251))}, identities.ErrBadInput},
			{"duplicate name", identities.NewAgent{Name: c1.View.Name(), Method: "client_secret_basic"}, identities.ErrNameTaken},
		}
		for _, tc := range badCases {
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, err := s.CreateAgent(ctx, tx, tc.in)
				return err
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
			}
			if tc.name != "duplicate name" {
				var cnt int64
				if qerr := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), tc.in.Name).Scan(&cnt); qerr != nil {
					t.Fatalf("%s: count check: %v", tc.name, qerr)
				}
				if cnt != 0 {
					t.Errorf("%s: inserted %d rows on error, want 0", tc.name, cnt)
				}
			}
		}

		// 5. Done scope refused with ErrScopeNotOpen.
		var doneScope int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			doneScope, err = s.CreateScope(ctx, tx, env.Unique("donesc"))
			return err
		}); err != nil {
			t.Fatalf("CreateScope: %v", err)
		}
		if _, err := env.DB.SQL().ExecContext(ctx, "UPDATE scopes SET state = 'done' WHERE id = "+p(1), doneScope); err != nil {
			t.Fatalf("mark scope done: %v", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.CreateAgent(ctx, tx, identities.NewAgent{
				Name:    env.Unique("agdone"),
				ScopeID: &doneScope,
				Method:  "client_secret_basic",
			})
			return err
		}); !errors.Is(err, identities.ErrScopeNotOpen) {
			t.Fatalf("done scope err = %v, want ErrScopeNotOpen", err)
		}
	})
}

func TestIdentities_ListAndDescribe_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)
		d := env.DB.Dialect()
		p := d.Placeholder

		var scopeA, scopeB int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			if scopeA, err = s.CreateScope(ctx, tx, env.Unique("sca")); err != nil {
				return err
			}
			scopeB, err = s.CreateScope(ctx, tx, env.Unique("scb"))
			return err
		}); err != nil {
			t.Fatalf("create scopes: %v", err)
		}

		var admV, unscopedV, scopedAV, scopedBV, retiredV, graceV, closedV access.IdentityView
		var scopedAInbox int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			if admV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("ladm"), Kind: access.Agent}); err != nil {
				return err
			}
			if err = s.AddAdmin(ctx, tx, admV.ID()); err != nil {
				return err
			}
			if unscopedV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lunsc"), Kind: access.Agent}); err != nil {
				return err
			}
			if scopedAV, scopedAInbox, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lsca"), Kind: access.Agent, ScopeID: &scopeA}); err != nil {
				return err
			}
			if scopedBV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lscb"), Kind: access.Agent, ScopeID: &scopeB}); err != nil {
				return err
			}
			if retiredV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lret"), Kind: access.Agent, ScopeID: &scopeA}); err != nil {
				return err
			}
			if graceV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lgrc"), Kind: access.Agent}); err != nil {
				return err
			}
			if closedV, _, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("lcls"), Kind: access.Agent}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("seed identities: %v", err)
		}

		// Insert a human row directly to exercise the SQL kind filter (list.go) on both engines.
		var humanID int64
		humanName := env.Unique("lhum")
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			humanID, err = d.InsertReturningID(ctx, tx,
				"INSERT INTO identities (name, kind, admin, scope_id, created_at) VALUES ("+p(1)+", 'human', "+p(2)+", NULL, "+d.Now()+")",
				humanName, d.Bool(false))
			return err
		}); err != nil {
			t.Fatalf("insert human row: %v", env.DB.Describe("insert human row", err))
		}

		// Mark retiredV retired and its inbox deleted (simulating identity-59).
		if _, err := env.DB.SQL().ExecContext(ctx, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), retiredV.ID()); err != nil {
			t.Fatalf("retire row: %v", err)
		}

		// Insert a live session for scopedAV (lease_expires_at = now + 30s) and an
		// expired session past grace for unscopedV (lease_expires_at = now - 60s).
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO sessions (identity_id, display_name, resume_hash, opened_at, lease_expires_at, next_batch_no, last_acked_batch, watch_generation)"+
				" VALUES ("+p(1)+", 'live', "+p(2)+", "+d.Now()+", "+d.NowPlusMillis(p(3))+", 1, 0, 0)",
			scopedAV.ID(), credential.Hash(env.Unique("r1")), int64(30000)); err != nil {
			t.Fatalf("insert live session: %v", env.DB.Describe("insert live session", err))
		}
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO sessions (identity_id, display_name, resume_hash, opened_at, lease_expires_at, next_batch_no, last_acked_batch, watch_generation)"+
				" VALUES ("+p(1)+", 'expired', "+p(2)+", "+d.Now()+", "+d.NowPlusMillis(p(3))+", 1, 0, 0)",
			unscopedV.ID(), credential.Hash(env.Unique("r2")), int64(-60000)); err != nil {
			t.Fatalf("insert expired session: %v", env.DB.Describe("insert expired session", err))
		}
		// Session lapsed 2s ago (within 5s SessionGrace) must count as live.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO sessions (identity_id, display_name, resume_hash, opened_at, lease_expires_at, next_batch_no, last_acked_batch, watch_generation)"+
				" VALUES ("+p(1)+", 'grace', "+p(2)+", "+d.Now()+", "+d.NowPlusMillis(p(3))+", 1, 0, 0)",
			graceV.ID(), credential.Hash(env.Unique("r3")), int64(-2000)); err != nil {
			t.Fatalf("insert grace session: %v", env.DB.Describe("insert grace session", err))
		}
		// Closed session with a future lease must not count as live.
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO sessions (identity_id, display_name, resume_hash, opened_at, lease_expires_at, closed_at, next_batch_no, last_acked_batch, watch_generation)"+
				" VALUES ("+p(1)+", 'closed', "+p(2)+", "+d.Now()+", "+d.NowPlusMillis(p(3))+", "+d.Now()+", 1, 0, 0)",
			closedV.ID(), credential.Hash(env.Unique("r4")), int64(30000)); err != nil {
			t.Fatalf("insert closed session: %v", env.DB.Describe("insert closed session", err))
		}

		// Scoped caller in scopeA sees admin and scopeA agents, never unscoped non-admin or scopeB.
		scopedCaller := access.NewPrincipal(scopedAV.ID(), scopedAV.Name(), access.Agent, false, &scopeA, time.Now().Add(time.Hour))
		items := walkAllIdentities(t, s, env, identities.ListFilter{
			Caller:         scopedCaller,
			Inboxes:        true,
			IncludeRetired: false,
			Limit:          1,
		})
		seen := map[int64]identities.Listed{}
		for _, it := range items {
			seen[it.View.ID()] = it
		}
		if _, ok := seen[admV.ID()]; !ok {
			t.Error("scoped caller did not see admin")
		}
		if it, ok := seen[scopedAV.ID()]; !ok || !it.Live || it.InboxID != scopedAInbox {
			t.Errorf("scoped caller self entry = (%+v, ok=%v), want live=true inbox=%d", it, ok, scopedAInbox)
		}
		if _, ok := seen[unscopedV.ID()]; ok {
			t.Error("scoped caller saw unscoped non-admin")
		}
		if _, ok := seen[scopedBV.ID()]; ok {
			t.Error("scoped caller saw other scope's agent")
		}
		if _, ok := seen[retiredV.ID()]; ok {
			t.Error("default list included retired identity")
		}

		// With IncludeRetired=true, retiredV appears with RetiredAt set and InboxID=0.
		withRet := walkAllIdentities(t, s, env, identities.ListFilter{
			Caller:         scopedCaller,
			Inboxes:        true,
			IncludeRetired: true,
			Limit:          50,
		})
		var foundRet *identities.Listed
		for i := range withRet {
			if withRet[i].View.ID() == retiredV.ID() {
				foundRet = &withRet[i]
				break
			}
		}
		if foundRet == nil || foundRet.RetiredAt == nil || foundRet.InboxID != 0 || foundRet.Live {
			t.Fatalf("retired entry = %+v, want retired_at!=nil inbox=0 live=false", foundRet)
		}

		// With Inboxes=false, InboxID is 0.
		descNoInbox, err := s.Describe(ctx, env.DB.SQL(), scopedCaller, false, scopedAV.ID())
		if err != nil || descNoInbox.InboxID != 0 || !descNoInbox.Live {
			t.Fatalf("Describe(inboxes=false) = (%+v, %v), want inbox=0 live=true", descNoInbox, err)
		}
		// Expired session past grace shows live=false; within grace (2s ago) shows live=true;
		// closed session with future lease shows live=false.
		adminCaller := access.NewPrincipal(admV.ID(), admV.Name(), access.Agent, true, nil, time.Now().Add(time.Hour))
		descExpired, err := s.Describe(ctx, env.DB.SQL(), adminCaller, true, unscopedV.ID())
		if err != nil || descExpired.Live {
			t.Fatalf("Describe(expired session) = (%+v, %v), want live=false", descExpired, err)
		}
		descGrace, err := s.Describe(ctx, env.DB.SQL(), adminCaller, true, graceV.ID())
		if err != nil || !descGrace.Live {
			t.Fatalf("Describe(within-grace session) = (%+v, %v), want live=true", descGrace, err)
		}
		descClosed, err := s.Describe(ctx, env.DB.SQL(), adminCaller, true, closedV.ID())
		if err != nil || descClosed.Live {
			t.Fatalf("Describe(closed future-lease session) = (%+v, %v), want live=false", descClosed, err)
		}
		// Scoped caller cannot Describe another scope's agent.
		if _, err := s.Describe(ctx, env.DB.SQL(), scopedCaller, true, scopedBV.ID()); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("Describe(other scope) err = %v, want ports.ErrNotFound", err)
		}

		// Unscoped admin kind filter: nil includes human, agent excludes human, human returns only human.
		allAdmin := walkAllIdentities(t, s, env, identities.ListFilter{Caller: adminCaller, Limit: 50})
		sawHumanAll := false
		for _, it := range allAdmin {
			if it.View.ID() == humanID {
				sawHumanAll = true
			}
		}
		if !sawHumanAll {
			t.Errorf("admin unfiltered list missed human row %d", humanID)
		}

		agentKind := access.Agent
		onlyAgents := walkAllIdentities(t, s, env, identities.ListFilter{Caller: adminCaller, Kind: &agentKind, Limit: 50})
		sawAdmInAgents := false
		for _, it := range onlyAgents {
			if it.View.ID() == humanID || it.View.Kind() != access.Agent {
				t.Errorf("kind=agent list returned non-agent %+v", it.View)
			}
			if it.View.ID() == admV.ID() {
				sawAdmInAgents = true
			}
		}
		if !sawAdmInAgents {
			t.Error("kind=agent list missed admin agent")
		}

		humanKind := access.Human
		onlyHumans := walkAllIdentities(t, s, env, identities.ListFilter{Caller: adminCaller, Kind: &humanKind, Limit: 50})
		sawHumanOnly := false
		for _, it := range onlyHumans {
			if it.View.Kind() != access.Human {
				t.Errorf("kind=human list returned non-human %+v", it.View)
			}
			if it.View.ID() == humanID {
				sawHumanOnly = true
			}
		}
		if !sawHumanOnly {
			t.Errorf("kind=human list missed human row %d", humanID)
		}

		// Invalid inputs rejected with ErrBadInput.
		badKind := access.Server
		if _, _, err := s.List(ctx, env.DB.SQL(), identities.ListFilter{Caller: access.Principal{}, Limit: 10}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("zero caller: err = %v, want ErrBadInput", err)
		}
		if _, _, err := s.List(ctx, env.DB.SQL(), identities.ListFilter{Caller: adminCaller, Limit: 0}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("limit 0: err = %v, want ErrBadInput", err)
		}
		if _, _, err := s.List(ctx, env.DB.SQL(), identities.ListFilter{Caller: adminCaller, Limit: 201}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("limit 201: err = %v, want ErrBadInput", err)
		}
		if _, _, err := s.List(ctx, env.DB.SQL(), identities.ListFilter{Caller: adminCaller, Kind: &badKind, Limit: 10}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("kind=server: err = %v, want ErrBadInput", err)
		}
		if _, _, err := s.List(ctx, env.DB.SQL(), identities.ListFilter{Caller: adminCaller, After: &cursor.Position{ID: 1, Name: ""}, Limit: 10}); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("empty After.Name: err = %v, want ErrBadInput", err)
		}
		if _, err := s.Describe(ctx, env.DB.SQL(), access.Principal{}, true, admV.ID()); !errors.Is(err, identities.ErrBadInput) {
			t.Errorf("Describe zero caller: err = %v, want ErrBadInput", err)
		}
	})
}
