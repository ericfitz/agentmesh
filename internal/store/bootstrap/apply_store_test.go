//go:build store

package bootstrap_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/bootstrapfile"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/bootstrap"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func newStores(db *store.DB) (*bootstrap.Store, *identities.Store, *channels.Store) {
	ch := channels.NewStore(db)
	del := storedelivery.NewStore(db, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(db, identities.Seams{Inbox: del})
	return bootstrap.NewStore(db, ids, ch), ids, ch
}

func makeSecret(t *testing.T, prefix string) secret.String {
	t.Helper()
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return secret.New(prefix + base64.RawURLEncoding.EncodeToString(b[:]))
}

func makeEd25519JWK(t *testing.T, kid string) credential.JWK {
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

func snapshotRows(t *testing.T, db *store.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.SQL().QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("snapshot %q: %v", query, storetest.DescribeError("snapshot", err))
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if i > 0 {
				out.WriteByte('|')
			}
			switch tv := v.(type) {
			case []byte:
				out.WriteString(string(tv))
			case time.Time:
				out.WriteString(tv.UTC().Format(time.RFC3339Nano))
			default:
				fmt.Fprintf(&out, "%v", tv)
			}
		}
		out.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func countQuery(t *testing.T, db *store.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.SQL().QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, storetest.DescribeError("count", err))
	}
	return n
}

func TestRule_identity_62_Idempotent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, ids, _ := newStores(env.DB)
		d := env.DB.Dialect()
		p := d.Placeholder

		scName := env.Unique("sc")
		admName := env.Unique("adm")
		scopedName := env.Unique("ag")
		tokLabel := env.Unique("tok")
		chName := scName + "/ops"

		secAdm := makeSecret(t, "amsec_")
		secScoped := makeSecret(t, "amsec_")
		tokVal := makeSecret(t, "amenr_")

		file1 := bootstrapfile.File{
			Label:  "test.yaml",
			Scopes: []string{scName},
			Identities: []bootstrapfile.Identity{
				{Name: admName, Secret: secAdm},
				{Name: scopedName, Scope: scName, Secret: secScoped},
			},
			Admins: []string{admName},
			Tokens: []bootstrapfile.Token{
				{Label: tokLabel, Value: tokVal, Uses: 1, Lifetime: 5 * time.Minute, Scope: scName},
			},
			Channels: []bootstrapfile.Channel{
				{
					Name: chName,
					ACL: []bootstrapfile.ACLEntry{
						{Principal: scopedName, Permissions: access.Read | access.Write},
					},
				},
			},
		}

		res1, err := bs.Apply(t.Context(), file1)
		if err != nil {
			t.Fatalf("first Apply: %v", storetest.DescribeError("first apply", err))
		}
		if len(res1.Created) != 6 || len(res1.Readded) != 0 || len(res1.Skipped) != 0 || res1.Unchanged != 0 {
			t.Fatalf("first Apply result = %+v, want 6 created", res1)
		}

		// Bootstrap agent must have no registration access token (identity-62, identity-67).
		if n := countQuery(t, env.DB,
			"SELECT count(*) FROM reg_tokens r JOIN identities i ON i.id = r.identity_id WHERE i.name IN ("+p(1)+", "+p(2)+")",
			admName, scopedName); n != 0 {
			t.Fatalf("bootstrap agents created %d reg_tokens, want 0", n)
		}

		// Spend the enrollment token so we can verify a re-run never re-issues a spent token.
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := ids.SpendEnrollToken(t.Context(), tx, tokVal.Reveal())
			return err
		}); err != nil {
			t.Fatalf("SpendEnrollToken: %v", storetest.DescribeError("spend", err))
		}

		snap := func() string {
			var b strings.Builder
			b.WriteString(snapshotRows(t, env.DB, "SELECT id, name, state, created_at FROM scopes WHERE name = "+p(1)+" ORDER BY id", scName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT id, name, kind, admin, scope_id, created_at, retired_at FROM identities WHERE name IN ("+p(1)+", "+p(2)+") ORDER BY id", admName, scopedName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT c.id, c.identity_id, c.kind, c.secret_hash, c.created_at, c.revoked_at FROM credentials c JOIN identities i ON i.id = c.identity_id WHERE i.name IN ("+p(1)+", "+p(2)+") ORDER BY c.id", admName, scopedName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT id, token_hash, label, uses_left, expires_at, created_at, revoked_at FROM enroll_tokens WHERE label = "+p(1)+" ORDER BY id", tokLabel))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT id, name, live_name, kind, scope_id, created_at FROM channels WHERE name = "+p(1)+" ORDER BY id", chName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT a.channel_id, a.identity_id, a.permissions FROM acl_identities a JOIN channels c ON c.id = a.channel_id WHERE c.name = "+p(1)+" ORDER BY a.identity_id", chName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT a.channel_id, a.group_name, a.permissions FROM acl_groups a JOIN channels c ON c.id = a.channel_id WHERE c.name = "+p(1)+" ORDER BY a.group_name", chName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT r.identity_id, r.created_at FROM admin_refs r JOIN identities i ON i.id = r.identity_id WHERE i.name IN ("+p(1)+", "+p(2)+") ORDER BY r.identity_id", admName, scopedName))
			b.WriteString("---\n")
			b.WriteString(snapshotRows(t, env.DB, "SELECT id, entry_kind, entry_name, object_id, created_at FROM bootstrap_bindings WHERE entry_name IN ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+") ORDER BY id", scName, admName, scopedName, tokLabel, chName))
			return b.String()
		}
		before := snap()

		// Second apply with identical file: zero changes.
		res2, err := bs.Apply(t.Context(), file1)
		if err != nil {
			t.Fatalf("second Apply: %v", storetest.DescribeError("second apply", err))
		}
		if len(res2.Created) != 0 || len(res2.Readded) != 0 || len(res2.Skipped) != 0 {
			t.Fatalf("second Apply result = %+v, want nothing created/readded/skipped", res2)
		}
		if got := snap(); got != before {
			t.Fatalf("second Apply mutated DB rows:\nbefore:\n%s\nafter:\n%s", before, got)
		}

		// Third apply with changed secret_file, uses, token_file, and ACL: still byte-identical.
		file3 := file1
		file3.Identities = []bootstrapfile.Identity{
			{Name: admName, Secret: makeSecret(t, "amsec_")},
			{Name: scopedName, Scope: scName, Secret: makeSecret(t, "amsec_")},
		}
		file3.Tokens = []bootstrapfile.Token{
			{Label: tokLabel, Value: makeSecret(t, "amenr_"), Uses: 99, Lifetime: time.Hour, Scope: scName},
		}
		file3.Channels = []bootstrapfile.Channel{
			{
				Name: chName,
				ACL: []bootstrapfile.ACLEntry{
					{Principal: "everyone", Group: true, Permissions: access.Read},
				},
			},
		}
		res3, err := bs.Apply(t.Context(), file3)
		if err != nil {
			t.Fatalf("third Apply: %v", storetest.DescribeError("third apply", err))
		}
		if len(res3.Created) != 0 || len(res3.Readded) != 0 || len(res3.Skipped) != 0 {
			t.Fatalf("third Apply result = %+v, want nothing created/readded/skipped", res3)
		}
		if got := snap(); got != before {
			t.Fatalf("third Apply mutated DB rows:\nbefore:\n%s\nafter:\n%s", before, got)
		}
	})
}

func TestRule_identity_63_OneTransaction(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, _, ch := newStores(env.DB)
		p := env.DB.Dialect().Placeholder

		conflictCh := env.Unique("ch")
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if err := channels.LockScopes(t.Context(), tx, env.DB, nil, conflictCh); err != nil {
				return err
			}
			_, err := ch.CreateChannel(t.Context(), tx, ports.NewChannel{Name: conflictCh, DefaultACL: true})
			return err
		}); err != nil {
			t.Fatalf("seed conflicting channel: %v", storetest.DescribeError("seed channel", err))
		}

		scName := env.Unique("sc")
		idName := env.Unique("ag")
		tokLabel := env.Unique("tok")
		okCh := env.Unique("okch")

		_, err := bs.Apply(t.Context(), bootstrapfile.File{
			Scopes:     []string{scName},
			Identities: []bootstrapfile.Identity{{Name: idName, Secret: makeSecret(t, "amsec_")}},
			Admins:     []string{idName},
			Tokens:     []bootstrapfile.Token{{Label: tokLabel, Value: makeSecret(t, "amenr_"), Uses: 5, Lifetime: time.Minute}},
			Channels: []bootstrapfile.Channel{
				{Name: okCh, DefaultACL: true},
				{Name: conflictCh, DefaultACL: true}, // last channel conflicts!
			},
		})
		var ee *bootstrapfile.EntryError
		if !errors.As(err, &ee) || ee.Entry != "channels["+conflictCh+"]" {
			t.Fatalf("Apply err = %v, want *EntryError for channels[%s]", err, conflictCh)
		}

		// Nothing from the file may have committed.
		if n := countQuery(t, env.DB, "SELECT count(*) FROM scopes WHERE name = "+p(1), scName); n != 0 {
			t.Errorf("scope %s leaked (%d rows)", scName, n)
		}
		if n := countQuery(t, env.DB, "SELECT count(*) FROM identities WHERE name = "+p(1), idName); n != 0 {
			t.Errorf("identity %s leaked (%d rows)", idName, n)
		}
		if n := countQuery(t, env.DB, "SELECT count(*) FROM enroll_tokens WHERE label = "+p(1), tokLabel); n != 0 {
			t.Errorf("enroll_token %s leaked (%d rows)", tokLabel, n)
		}
		if n := countQuery(t, env.DB, "SELECT count(*) FROM channels WHERE name = "+p(1), okCh); n != 0 {
			t.Errorf("channel %s leaked (%d rows)", okCh, n)
		}
		if n := countQuery(t, env.DB, "SELECT count(*) FROM bootstrap_bindings WHERE entry_name IN ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+")", scName, idName, tokLabel, okCh); n != 0 {
			t.Errorf("bootstrap_bindings leaked (%d rows)", n)
		}
	})
}

func TestBootstrap_TwoReplicasStartTogether(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		pool2 := env.SecondPool(t)
		bs1, _, _ := newStores(env.DB)
		bs2, _, _ := newStores(pool2)
		p := env.DB.Dialect().Placeholder

		for round := range 20 {
			scName := env.Unique(fmt.Sprintf("r%dsc", round))
			idName := env.Unique(fmt.Sprintf("r%dag", round))
			tokLabel := env.Unique(fmt.Sprintf("r%dtok", round))
			chName := scName + "/ops"

			f := bootstrapfile.File{
				Scopes:     []string{scName},
				Identities: []bootstrapfile.Identity{{Name: idName, Secret: makeSecret(t, "amsec_")}},
				Admins:     []string{idName},
				Tokens:     []bootstrapfile.Token{{Label: tokLabel, Value: makeSecret(t, "amenr_"), Uses: 2, Lifetime: time.Minute, Scope: scName}},
				Channels:   []bootstrapfile.Channel{{Name: chName, DefaultACL: true}},
			}

			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make([]error, 2)
			results := make([]bootstrap.Result, 2)
			for i, bs := range []*bootstrap.Store{bs1, bs2} {
				wg.Add(1)
				go func(idx int, st *bootstrap.Store) {
					defer wg.Done()
					<-start
					results[idx], errs[idx] = st.Apply(t.Context(), f)
				}(i, bs)
			}
			close(start)
			wg.Wait()

			for i, err := range errs {
				if err != nil {
					t.Fatalf("round %d replica %d failed: %v", round, i, storetest.DescribeError("replica apply", err))
				}
			}
			// Exactly one replica creates all 5 entries; the other serializes behind
			// the bootstrap lock and sees all 5 already applied (lock-wait blocking
			// itself is proved directly by TestBootstrap_WaitsPastRequestLockWait).
			creator := func(r bootstrap.Result) bool {
				return len(r.Created) == 5 && r.Unchanged == 0 && len(r.Readded) == 0 && len(r.Skipped) == 0
			}
			waiter := func(r bootstrap.Result) bool {
				return len(r.Created) == 0 && r.Unchanged == 5 && len(r.Readded) == 0 && len(r.Skipped) == 0
			}
			serialized := (creator(results[0]) && waiter(results[1])) || (creator(results[1]) && waiter(results[0]))
			if !serialized {
				t.Fatalf("round %d: expected one creator (5 created) and one waiter (5 unchanged); got %+v and %+v", round, results[0], results[1])
			}
			if n := countQuery(t, env.DB, "SELECT count(*) FROM identities WHERE name = "+p(1), idName); n != 1 {
				t.Fatalf("round %d: identities count = %d, want 1", round, n)
			}
			if n := countQuery(t, env.DB, "SELECT count(*) FROM channels WHERE name = "+p(1), chName); n != 1 {
				t.Fatalf("round %d: channels count = %d, want 1", round, n)
			}
		}
	})
}

func TestRule_identity_68_NeverAdopts(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, ids, ch := newStores(env.DB)
		d := env.DB.Dialect()
		p := d.Placeholder

		// 1. Live identity created via CreateAgent cannot be adopted.
		liveAg := env.Unique("live")
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{Name: liveAg, Method: "client_secret_basic"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, err := bs.Apply(t.Context(), bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: liveAg, Secret: makeSecret(t, "amsec_")}},
		})
		var ee *bootstrapfile.EntryError
		if !errors.As(err, &ee) || ee.Entry != "identities["+liveAg+"]" {
			t.Fatalf("live existing identity err = %v, want *EntryError", err)
		}

		// 2. Retired identity created via CreateAgent cannot be adopted either.
		retAg := env.Unique("ret")
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			c, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{Name: retAg, Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), c.View.ID()) //nolint:gosec // test SQL with dialect placeholder; id is bound
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, err = bs.Apply(t.Context(), bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: retAg, Secret: makeSecret(t, "amsec_")}},
		})
		if !errors.As(err, &ee) || ee.Entry != "identities["+retAg+"]" {
			t.Fatalf("retired existing identity err = %v, want *EntryError", err)
		}

		// 3. Existing channel created via CreateChannel cannot be adopted.
		extCh := env.Unique("extch")
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if err := channels.LockScopes(t.Context(), tx, env.DB, nil, extCh); err != nil {
				return err
			}
			_, err := ch.CreateChannel(t.Context(), tx, ports.NewChannel{Name: extCh, DefaultACL: true})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		_, err = bs.Apply(t.Context(), bootstrapfile.File{
			Channels: []bootstrapfile.Channel{{Name: extCh, DefaultACL: true}},
		})
		if !errors.As(err, &ee) || ee.Entry != "channels["+extCh+"]" {
			t.Fatalf("existing channel err = %v, want *EntryError", err)
		}

		// 4. Bound identity with different scope or credential kind is a conflict.
		scA := env.Unique("sca")
		scB := env.Unique("scb")
		boundAg := env.Unique("bag")
		boundCh := env.Unique("bch")
		if _, err := bs.Apply(t.Context(), bootstrapfile.File{
			Scopes:     []string{scA, scB},
			Identities: []bootstrapfile.Identity{{Name: boundAg, Scope: scA, Secret: makeSecret(t, "amsec_")}},
			Channels:   []bootstrapfile.Channel{{Name: boundCh, DefaultACL: true}},
		}); err != nil {
			t.Fatalf("seed bound objects: %v", err)
		}

		// Different scope -> conflict.
		_, err = bs.Apply(t.Context(), bootstrapfile.File{
			Scopes:     []string{scA, scB},
			Identities: []bootstrapfile.Identity{{Name: boundAg, Scope: scB, Secret: makeSecret(t, "amsec_")}},
		})
		if !errors.As(err, &ee) || ee.Entry != "identities["+boundAg+"]" {
			t.Fatalf("bound identity scope change err = %v, want *EntryError", err)
		}

		// Different credential kind (secret -> jwks) -> conflict.
		_, err = bs.Apply(t.Context(), bootstrapfile.File{
			Scopes:     []string{scA},
			Identities: []bootstrapfile.Identity{{Name: boundAg, Scope: scA, Keys: []credential.JWK{makeEd25519JWK(t, "k1")}}},
		})
		if !errors.As(err, &ee) || ee.Entry != "identities["+boundAg+"]" {
			t.Fatalf("bound identity cred kind change err = %v, want *EntryError", err)
		}

		// 5. Admins reference to an identity the file did not create -> conflict.
		_, err = bs.Apply(t.Context(), bootstrapfile.File{Admins: []string{liveAg}})
		if !errors.As(err, &ee) || ee.Entry != "admins["+liveAg+"]" {
			t.Fatalf("admins ref to external identity err = %v, want *EntryError", err)
		}

		// 5b. Declared identity colliding with an existing identity plus an admins
		// reference to it reaches the DB path, fails with EntryError, and does not
		// grant administrator privileges to the existing identity.
		_, err = bs.Apply(t.Context(), bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: liveAg, Secret: makeSecret(t, "amsec_")}},
			Admins:     []string{liveAg},
		})
		if !errors.As(err, &ee) || ee.Entry != "identities["+liveAg+"]" {
			t.Fatalf("declared colliding identity + admin ref err = %v, want *EntryError for identities[%s]", err, liveAg)
		}
		var extAdmin int
		if err := env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE name = "+p(2),
			d.Bool(true), liveAg).Scan(&extAdmin); err != nil {
			t.Fatal(err)
		}
		if extAdmin != 0 {
			t.Fatalf("existing identity %s unexpectedly became admin after rejected apply", liveAg)
		}

		// 6. Hide bound channel + remove its binding -> next apply recreates it with a new binding.
		var oldChID int64
		if err := env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT object_id FROM bootstrap_bindings WHERE entry_kind = 'channel' AND entry_name = "+p(1), boundCh).Scan(&oldChID); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(t.Context(), "UPDATE channels SET live_name = NULL, deleted_at = "+d.Now()+" WHERE id = "+p(1), oldChID); err != nil { //nolint:gosec // test SQL with dialect placeholder; id is bound
				return err
			}
			_, err := tx.ExecContext(t.Context(), "DELETE FROM bootstrap_bindings WHERE entry_kind = 'channel' AND object_id = "+p(1), oldChID) //nolint:gosec // test SQL with dialect placeholder; id is bound
			return err
		}); err != nil {
			t.Fatal(err)
		}
		res, err := bs.Apply(t.Context(), bootstrapfile.File{
			Channels: []bootstrapfile.Channel{{Name: boundCh, DefaultACL: true}},
		})
		if err != nil {
			t.Fatalf("recreate deleted channel: %v", storetest.DescribeError("recreate channel", err))
		}
		if len(res.Created) != 1 || res.Created[0] != "channel "+boundCh {
			t.Fatalf("recreate result = %+v, want channel %s created", res, boundCh)
		}
		var newChID int64
		if err := env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT object_id FROM bootstrap_bindings WHERE entry_kind = 'channel' AND entry_name = "+p(1), boundCh).Scan(&newChID); err != nil {
			t.Fatal(err)
		}
		if newChID == oldChID {
			t.Fatalf("new channel binding id = %d, want different id from deleted %d", newChID, oldChID)
		}
	})
}

func TestRule_identity_68_AdminReferenceReAdded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, ids, _ := newStores(env.DB)
		admName := env.Unique("adm")
		f := bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: admName, Secret: makeSecret(t, "amsec_")}},
			Admins:     []string{admName},
		}

		res1, err := bs.Apply(t.Context(), f)
		if err != nil {
			t.Fatalf("first Apply: %v", err)
		}
		if len(res1.Readded) != 0 {
			t.Fatalf("first Apply Readded = %v, want empty", res1.Readded)
		}

		// With reference in place, second apply reports nothing readded.
		res2, err := bs.Apply(t.Context(), f)
		if err != nil {
			t.Fatalf("second Apply: %v", err)
		}
		if len(res2.Readded) != 0 || len(res2.Created) != 0 {
			t.Fatalf("second Apply = %+v, want unchanged", res2)
		}

		// Remove admin via host RemoveAdmin, then re-apply: must re-add and report in Readded.
		var id int64
		p := env.DB.Dialect().Placeholder
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT id FROM identities WHERE name = "+p(1), admName).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			return ids.RemoveAdmin(t.Context(), tx, id, true)
		}); err != nil {
			t.Fatalf("RemoveAdmin: %v", err)
		}

		res3, err := bs.Apply(t.Context(), f)
		if err != nil {
			t.Fatalf("third Apply (after RemoveAdmin): %v", err)
		}
		if len(res3.Readded) != 1 || res3.Readded[0] != admName {
			t.Fatalf("third Apply Readded = %v, want [%s]", res3.Readded, admName)
		}

		// Fourth apply after re-add: changes nothing.
		res4, err := bs.Apply(t.Context(), f)
		if err != nil {
			t.Fatalf("fourth Apply: %v", err)
		}
		if len(res4.Readded) != 0 || len(res4.Created) != 0 {
			t.Fatalf("fourth Apply = %+v, want unchanged", res4)
		}
	})
}

func TestBootstrap_AdminReferenceOfRetiredIdentity(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, _, _ := newStores(env.DB)
		d := env.DB.Dialect()
		p := d.Placeholder

		admName := env.Unique("retadm")
		f := bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: admName, Secret: makeSecret(t, "amsec_")}},
			Admins:     []string{admName},
		}
		if _, err := bs.Apply(t.Context(), f); err != nil {
			t.Fatalf("first Apply: %v", err)
		}

		// Retire the bound identity directly (clearing admin flag as retirement does).
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				"UPDATE identities SET retired_at = "+d.Now()+", admin = "+p(1)+" WHERE name = "+p(2), //nolint:gosec // test SQL with dialect placeholders; values are bound
				d.Bool(false), admName)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		res, err := bs.Apply(t.Context(), f)
		if err != nil {
			t.Fatalf("Apply with retired admin: %v", err)
		}
		if len(res.Skipped) != 1 || res.Skipped[0] != admName || len(res.Readded) != 0 {
			t.Fatalf("Apply result = %+v, want Skipped=[%s] Readded=[]", res, admName)
		}
	})
}

func TestRule_access_33_ScopesFromFile(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, ids, ch := newStores(env.DB)

		// 1. Declared scope is created in open state.
		scName := env.Unique("open")
		if _, err := bs.Apply(t.Context(), bootstrapfile.File{Scopes: []string{scName}}); err != nil {
			t.Fatalf("Apply valid scope: %v", err)
		}
		_, state, err := ids.ScopeByName(t.Context(), env.DB.SQL(), scName)
		if err != nil || state != "open" {
			t.Fatalf("ScopeByName(%s) = state %q, err %v; want open", scName, state, err)
		}

		// 2. Scope matching an existing channel's first component is refused.
		var ee *bootstrapfile.EntryError
		prefix := env.Unique("pfx")
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if err := channels.LockScopes(t.Context(), tx, env.DB, nil, prefix+"/alerts"); err != nil {
				return err
			}
			_, err := ch.CreateChannel(t.Context(), tx, ports.NewChannel{Name: prefix + "/alerts", DefaultACL: true})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := bs.Apply(t.Context(), bootstrapfile.File{Scopes: []string{prefix}}); !errors.As(err, &ee) || ee.Entry != "scopes["+prefix+"]" {
			t.Fatalf("prefix conflict err = %v, want *EntryError for scopes[%s]", err, prefix)
		}
	})
}

func TestBootstrap_LockOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		pool2 := env.SecondPool(t)
		bs1, _, _ := newStores(env.DB)
		_, ids2, _ := newStores(pool2)
		p := env.DB.Dialect().Placeholder

		adm1 := env.Unique("lo1")
		adm2 := env.Unique("lo2")
		f := bootstrapfile.File{
			Identities: []bootstrapfile.Identity{
				{Name: adm1, Secret: makeSecret(t, "amsec_")},
				{Name: adm2, Secret: makeSecret(t, "amsec_")},
			},
			Admins: []string{adm2, adm1}, // reverse order to exercise ascending lock sort
		}
		if _, err := bs1.Apply(t.Context(), f); err != nil {
			t.Fatalf("initial Apply: %v", err)
		}
		var id1, id2 int64
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT id FROM identities WHERE name = "+p(1), adm1).Scan(&id1); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT id FROM identities WHERE name = "+p(1), adm2).Scan(&id2); err != nil {
			t.Fatal(err)
		}

		// Both goroutines run raw transactions without InTx retries so any
		// deadlock on either side surfaces immediately instead of being retried away.
		runRawTx := func(db *store.DB, label string, fn func(*sql.Tx) error) error {
			tx, err := db.SQL().BeginTx(t.Context(), nil)
			if err != nil {
				return fmt.Errorf("%s begin: %w", label, err)
			}
			if err := fn(tx); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("%s: %w", label, err)
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("%s commit: %w", label, err)
			}
			return nil
		}
		for round := range 50 {
			var wg sync.WaitGroup
			start := make(chan struct{})
			errCh := make(chan error, 2)

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := runRawTx(env.DB, "apply", func(tx *sql.Tx) error {
					_, err := bootstrap.ApplyTxForTest(t.Context(), bs1, tx, f)
					return err
				}); err != nil {
					errCh <- err
				}
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				target := id1
				if round%2 == 1 {
					target = id2
				}
				if err := runRawTx(pool2, "admin toggle", func(tx *sql.Tx) error {
					if err := ids2.RemoveAdmin(t.Context(), tx, target, true); err != nil {
						return err
					}
					return ids2.AddAdmin(t.Context(), tx, target)
				}); err != nil {
					errCh <- err
				}
			}()

			close(start)
			wg.Wait()
			close(errCh)

			for err := range errCh {
				if env.DB.Class(err) == dialect.Deadlock || pool2.Class(err) == dialect.Deadlock {
					t.Fatalf("round %d: deadlock detected: %v", round, err)
				}
				// Any unexpected error also fails the test.
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("round %d: unexpected error: %v", round, storetest.DescribeError("lock order", err))
				}
			}
		}
	})
}

func TestBootstrap_DuplicateTokenValue(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bs, _, _ := newStores(env.DB)
		label1 := env.Unique("tok1")
		label2 := env.Unique("tok2")
		tokVal := makeSecret(t, "amenr_")

		if _, err := bs.Apply(t.Context(), bootstrapfile.File{
			Tokens: []bootstrapfile.Token{{Label: label1, Value: tokVal, Uses: 2, Lifetime: time.Minute}},
		}); err != nil {
			t.Fatalf("first Apply: %v", storetest.DescribeError("first apply", err))
		}

		// Renaming the label while reusing the same token value must fail startup.
		_, err := bs.Apply(t.Context(), bootstrapfile.File{
			Tokens: []bootstrapfile.Token{{Label: label2, Value: tokVal, Uses: 2, Lifetime: time.Minute}},
		})
		var ee *bootstrapfile.EntryError
		if !errors.As(err, &ee) || ee.Entry != "enrollment_tokens["+label2+"]" || ee.Reason != "token value is already in use" {
			t.Fatalf("renamed token label err = %v, want EntryError(enrollment_tokens[%s], token value is already in use)", err, label2)
		}
	})
}

// TestBootstrap_WaitsPastRequestLockWait is the regression test for the 7af00f5
// startup lock-wait fix: holding the "bootstrap" lock row for longer than
// store.LockWait (5s) in another transaction must cause Apply to wait and then
// succeed cleanly on both Postgres and Oracle (never timing out at 5s).
func TestBootstrap_WaitsPastRequestLockWait(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		pool2 := env.SecondPool(t)
		bs, _, _ := newStores(env.DB)

		holdTx, err := pool2.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holdTx.Rollback() }()
		if err := locks.Acquire(ctx, holdTx, pool2.Dialect(), "bootstrap", store.LockWait); err != nil {
			t.Fatalf("hold bootstrap lock: %v", err)
		}

		agentName := env.Unique("wait6s")
		f := bootstrapfile.File{
			Identities: []bootstrapfile.Identity{{Name: agentName, Secret: makeSecret(t, "amsec_")}},
		}

		applyErr := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := bs.Apply(ctx, f)
			applyErr <- err
		}()

		env.WaitForLockWaiter(t, applyErr)
		// Hold past store.LockWait (5s) to prove locks.BootstrapWait (>5s) is in effect.
		holdDur := store.LockWait + time.Second
		if rem := holdDur - time.Since(start); rem > 0 {
			time.Sleep(rem)
		}
		if err := holdTx.Commit(); err != nil {
			t.Fatalf("release bootstrap lock: %v", err)
		}

		if err := <-applyErr; err != nil {
			t.Fatalf("Apply failed after waiting %v for bootstrap lock: %v", time.Since(start), err)
		}
		if elapsed := time.Since(start); elapsed < store.LockWait {
			t.Fatalf("Apply returned in %v, expected wait >= %v", elapsed, store.LockWait)
		}
	})
}

// TestBootstrap_TokenOnlyLocksAdminsBeforeScopes verifies that a bootstrap file
// with enrollment tokens and no admins section still acquires lock_rows("admins")
// before prelockScopes/applyTokens (Joint 2, oracle-db-admin Ruling 1).
func TestBootstrap_TokenOnlyLocksAdminsBeforeScopes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		pool2 := env.SecondPool(t)
		bs, _, _ := newStores(env.DB)

		holdTx, err := pool2.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holdTx.Rollback() }()
		if err := locks.Acquire(ctx, holdTx, pool2.Dialect(), "admins", store.LockWait); err != nil {
			t.Fatalf("hold admins lock: %v", err)
		}

		scName := env.Unique("toksc")
		tokLabel := env.Unique("tokonly")
		f := bootstrapfile.File{
			Label:  "tokens-only.yaml",
			Scopes: []string{scName},
			Tokens: []bootstrapfile.Token{{
				Label:    tokLabel,
				Scope:    scName,
				Uses:     1,
				Lifetime: time.Hour,
				Value:    makeSecret(t, "amenr_"),
			}},
		}

		applyErr := make(chan error, 1)
		go func() {
			_, err := bs.Apply(ctx, f)
			applyErr <- err
		}()

		// Apply must block on lock_rows("admins") before proceeding to prelockScopes/applyTokens.
		env.WaitForLockWaiter(t, applyErr)
		if err := holdTx.Rollback(); err != nil {
			t.Fatalf("release admins lock: %v", err)
		}
		if err := <-applyErr; err != nil {
			t.Fatalf("token-only Apply failed after releasing admins lock: %v", err)
		}
		p := env.DB.Dialect().Placeholder
		if got := countQuery(t, env.DB, "SELECT count(*) FROM enroll_tokens WHERE label = "+p(1), tokLabel); got != 1 {
			t.Fatalf("enroll_tokens count for %q = %d, want 1", tokLabel, got)
		}
	})
}
