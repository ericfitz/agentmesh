//go:build store

package identities_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func newStore(db *store.DB, inboxes bool) *identities.Store {
	ch := channels.NewStore(db)
	del := delivery.NewStore(db, ch, delivery.Options{Inboxes: inboxes})
	return identities.NewStore(db, identities.Seams{Inbox: del})
}

func TestRule_channel_05_InboxAtCreation(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		name := env.Unique("ibx")
		var v access.IdentityView
		var inboxID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			v, inboxID, err = s.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if inboxID <= 0 {
			t.Fatalf("inboxID = %d, want > 0", inboxID)
		}

		var chName, chKind string
		var ownerID int64
		var scopeID sql.NullInt64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT name, kind, owner_id, scope_id FROM channels WHERE id = "+p(1), inboxID).
			Scan(&chName, &chKind, &ownerID, &scopeID); err != nil {
			t.Fatalf("read inbox channel: %v", env.DB.Describe("read inbox", err))
		}
		if chName != "dm/"+name || chKind != "inbox" || ownerID != v.ID() || scopeID.Valid {
			t.Fatalf("inbox row = (%q, %q, owner=%d, scope=%v), want (dm/%s, inbox, %d, NULL)",
				chName, chKind, ownerID, scopeID, name, v.ID())
		}
		// channel-07: an inbox has no stored ACL rows.
		var aclIDs, aclGrps int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM acl_identities WHERE channel_id = "+p(1), inboxID).Scan(&aclIDs); err != nil || aclIDs != 0 {
			t.Errorf("inbox acl_identities count = %d (err %v), want 0", aclIDs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM acl_groups WHERE channel_id = "+p(1), inboxID).Scan(&aclGrps); err != nil || aclGrps != 0 {
			t.Errorf("inbox acl_groups count = %d (err %v), want 0", aclGrps, err)
		}

		// Rollback leaves no identity, no channel, and no subscription.
		rbName := env.Unique("ibxrb")
		sentinel := errors.New("force rollback")
		var rbID, rbInbox int64
		err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			rv, ri, err := s.Create(ctx, tx, identities.NewIdentity{Name: rbName, Kind: access.Agent})
			if err != nil {
				return err
			}
			rbID, rbInbox = rv.ID(), ri
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("rollback tx err = %v, want sentinel", err)
		}
		var n int
		for table, q := range map[string]struct {
			sql string
			arg any
		}{
			"identities":    {"SELECT count(*) FROM identities WHERE name = " + p(1), rbName},
			"channels":      {"SELECT count(*) FROM channels WHERE id = " + p(1), rbInbox},
			"subscriptions": {"SELECT count(*) FROM subscriptions WHERE identity_id = " + p(1), rbID},
		} {
			if err := env.DB.SQL().QueryRowContext(ctx, q.sql, q.arg).Scan(&n); err != nil || n != 0 {
				t.Errorf("after rollback %s count = %d (err %v), want 0", table, n, err)
			}
		}
	})
}

func TestRule_delivery_14_SubscribedFromCreation(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		name := env.Unique("sub")
		var v access.IdentityView
		var inboxID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			v, inboxID, err = s.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		var startSeq int64
		var acked sql.NullInt64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT start_seq, acked_seq FROM subscriptions WHERE identity_id = "+p(1)+" AND channel_id = "+p(2),
			v.ID(), inboxID).Scan(&startSeq, &acked); err != nil {
			t.Fatalf("read subscription: %v", env.DB.Describe("read sub", err))
		}
		if startSeq != 0 || acked.Valid {
			t.Fatalf("subscription = (start=%d, acked=%v), want (0, NULL)", startSeq, acked)
		}
	})
}

func TestRule_channel_19_InboxScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		var scopeID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			scopeID, err = s.CreateScope(ctx, tx, env.Unique("sc"))
			return err
		}); err != nil {
			t.Fatalf("CreateScope: %v", err)
		}

		var inboxID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			_, inboxID, err = s.Create(ctx, tx, identities.NewIdentity{
				Name:    env.Unique("scag"),
				Kind:    access.Agent,
				ScopeID: &scopeID,
			})
			return err
		}); err != nil {
			t.Fatalf("Create scoped: %v", err)
		}

		var gotScope sql.NullInt64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT scope_id FROM channels WHERE id = "+p(1), inboxID).Scan(&gotScope); err != nil {
			t.Fatalf("read inbox scope: %v", env.DB.Describe("read inbox", err))
		}
		if !gotScope.Valid || gotScope.Int64 != scopeID {
			t.Fatalf("inbox scope_id = %v, want %d", gotScope, scopeID)
		}
	})
}

func TestIdentities_CreateInboxesDisabled(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s := newStore(env.DB, false)

		var v access.IdentityView
		var inboxID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			v, inboxID, err = s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("noibx"), Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if inboxID != 0 {
			t.Fatalf("inboxID = %d, want 0", inboxID)
		}
		var chCount, subCount int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM channels WHERE owner_id = "+p(1), v.ID()).Scan(&chCount); err != nil || chCount != 0 {
			t.Errorf("channels count = %d (err %v), want 0", chCount, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM subscriptions WHERE identity_id = "+p(1), v.ID()).Scan(&subCount); err != nil || subCount != 0 {
			t.Errorf("subscriptions count = %d (err %v), want 0", subCount, err)
		}
	})
}

func TestRule_glossary_11_ReservedNames(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s := newStore(env.DB, true)

		for _, reserved := range []string{"everyone", "admins", "humans", "visible_to_owner", "server", "general", "dm"} {
			t.Run(reserved, func(t *testing.T) {
				// Commit the transaction after swallowing the expected error so
				// the count check proves nothing was written before validation.
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					if _, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: reserved, Kind: access.Agent}); !errors.Is(err, identities.ErrBadInput) {
						t.Errorf("Create(%q) = %v, want ErrBadInput", reserved, err)
					}
					if _, err := s.CreateScope(ctx, tx, reserved); !errors.Is(err, identities.ErrBadInput) {
						t.Errorf("CreateScope(%q) = %v, want ErrBadInput", reserved, err)
					}
					return nil
				}); err != nil {
					t.Fatalf("commit after refused reserved-name writes: %v", err)
				}
				var n int
				if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM scopes WHERE name = "+p(1), reserved).Scan(&n); err != nil || n != 0 {
					t.Errorf("scope %q count = %d (err %v), want 0", reserved, n, err)
				}
				wantIDs := 0
				if reserved == "server" {
					wantIDs = 1 // seeded server identity
				}
				if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), reserved).Scan(&n); err != nil || n != wantIDs {
					t.Errorf("identity %q count = %d (err %v), want %d", reserved, n, err, wantIDs)
				}
			})
		}
	})
}

func TestRule_glossary_03_Names(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := newStore(env.DB, true)

		bad := []struct {
			label string
			name  string
		}{
			{"empty", ""},
			{"64 bytes", strings.Repeat("a", 64)},
			{"uppercase", "Agent1"},
			{"slash", "foo/bar"},
			{"starts with dash", "-abc"},
			{"starts with dot", ".abc"},
			{"starts with underscore", "_abc"},
			{"space", "a b"},
			{"non-ascii", "café"},
			{"nul", "a\x00b"},
		}
		for _, tc := range bad {
			t.Run("bad_"+tc.label, func(t *testing.T) {
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: tc.name, Kind: access.Agent})
					return err
				}); !errors.Is(err, identities.ErrBadInput) {
					t.Errorf("Create(%q) = %v, want ErrBadInput", tc.name, err)
				}
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := s.CreateScope(ctx, tx, tc.name)
					return err
				}); !errors.Is(err, identities.ErrBadInput) {
					t.Errorf("CreateScope(%q) = %v, want ErrBadInput", tc.name, err)
				}
			})
		}

		// Non-agent kinds refused on Create.
		for _, kind := range []access.Kind{access.Human, access.Server, "", "robot"} {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("badk"), Kind: kind})
				return err
			}); !errors.Is(err, identities.ErrBadInput) {
				t.Errorf("Create(kind=%q) = %v, want ErrBadInput", kind, err)
			}
		}

		// 63 bytes of the allowed alphabet succeed for both Create and CreateScope.
		u1 := env.Unique("n63")
		name63 := u1 + strings.Repeat("a._-9", 20)
		name63 = name63[:63]
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: name63, Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("Create(63-byte name): %v", err)
		}

		u2 := env.Unique("s63")
		scope63 := u2 + strings.Repeat("z0._-", 20)
		scope63 = scope63[:63]
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := s.CreateScope(ctx, tx, scope63)
			return err
		}); err != nil {
			t.Fatalf("CreateScope(63-byte name): %v", err)
		}
	})
}

func TestIdentities_CreateNameRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		s1 := newStore(env.DB, true)
		s2 := newStore(pool2, true)
		name := env.Unique("race")

		reached, release := hook.Pause(t, "identities.create.after_insert")
		err1Ch := make(chan error, 1)
		go func() {
			err1Ch <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s1.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
				return err
			})
		}()

		select {
		case <-reached:
		case err := <-err1Ch:
			t.Fatalf("first Create exited before hook: %v", err)
		}
		err2Ch := make(chan error, 1)
		go func() {
			err2Ch <- pool2.InTx(ctx, func(tx *sql.Tx) error {
				_, _, err := s2.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent})
				return err
			})
		}()

		env.WaitForLockWaiter(t, err2Ch)
		release()
		err1 := <-err1Ch
		err2 := <-err2Ch
		if err1 != nil {
			t.Fatalf("first Create failed: %v", err1)
		}
		if !errors.Is(err2, identities.ErrNameTaken) {
			t.Fatalf("second Create = %v, want ErrNameTaken", err2)
		}

		// A third Create on the loser's pool then succeeds with another name.
		if err := pool2.InTx(ctx, func(tx *sql.Tx) error {
			_, _, err := s2.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("after"), Kind: access.Agent})
			return err
		}); err != nil {
			t.Fatalf("third Create on loser pool: %v", err)
		}
	})
}

func TestIdentities_CreateUnknownScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		s := newStore(env.DB, true)
		missing := int64(999999999)
		name := env.Unique("nosco")

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: name, Kind: access.Agent, ScopeID: &missing}); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("Create(unknown scope) = %v, want ports.ErrNotFound", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("commit after unknown-scope refusal: %v", err)
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), name).Scan(&n); err != nil || n != 0 {
			t.Errorf("identities count = %d (err %v), want 0", n, err)
		}

		if _, _, err := s.ScopeByName(ctx, env.DB.SQL(), env.Unique("unk")); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("ScopeByName(unknown) = %v, want ports.ErrNotFound", err)
		}
	})
}

func TestIdentities_CreateInDoneScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		for _, state := range []string{"done", "retired"} {
			t.Run(state, func(t *testing.T) {
				scName := env.Unique("st")
				var scopeID int64
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					var err error
					scopeID, err = s.CreateScope(ctx, tx, scName)
					return err
				}); err != nil {
					t.Fatalf("CreateScope: %v", err)
				}
				if gotID, gotState, err := s.ScopeByName(ctx, env.DB.SQL(), scName); err != nil || gotID != scopeID || gotState != "open" {
					t.Fatalf("ScopeByName(open) = (%d, %q, %v), want (%d, open, nil)", gotID, gotState, err, scopeID)
				}

				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE scopes SET state = "+p(1)+" WHERE id = "+p(2), state, scopeID) //nolint:gosec // dialect placeholders only; values are bound
					return err
				}); err != nil {
					t.Fatalf("set scope %s: %v", state, env.DB.Describe("update scope", err))
				}

				doneName := env.Unique("indone")
				if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
					if _, _, err := s.Create(ctx, tx, identities.NewIdentity{
						Name:    doneName,
						Kind:    access.Agent,
						ScopeID: &scopeID,
					}); !errors.Is(err, identities.ErrScopeNotOpen) {
						t.Fatalf("Create in %s scope = %v, want ErrScopeNotOpen", state, err)
					}
					return nil
				}); err != nil {
					t.Fatalf("commit after %s scope refusal: %v", state, err)
				}
				var n int
				if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM identities WHERE name = "+p(1), doneName).Scan(&n); err != nil || n != 0 {
					t.Errorf("identities count after %s scope refusal = %d (err %v), want 0", state, n, err)
				}
			})
		}
	})
}

func TestIdentities_GrantAdmin(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		p := d.Placeholder
		s := newStore(env.DB, true)

		var agentID, scopedID, scopeID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			scopeID, err = s.CreateScope(ctx, tx, env.Unique("ga"))
			if err != nil {
				return err
			}
			v1, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("adm"), Kind: access.Agent})
			if err != nil {
				return err
			}
			v2, _, err := s.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("scadm"), Kind: access.Agent, ScopeID: &scopeID})
			if err != nil {
				return err
			}
			agentID, scopedID = v1.ID(), v2.ID()
			return nil
		}); err != nil {
			t.Fatalf("setup: %v", err)
		}

		// GrantAdmin succeeds and is idempotent on a second run.
		for range 2 {
			if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
					return err
				}
				return s.GrantAdmin(ctx, tx, agentID)
			}); err != nil {
				t.Fatalf("GrantAdmin: %v", err)
			}
		}
		var refs, admFlag int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), agentID).Scan(&refs); err != nil || refs != 1 {
			t.Fatalf("admin_refs count = %d (err %v), want 1", refs, err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END FROM identities WHERE id = "+p(2), d.Bool(true), agentID).Scan(&admFlag); err != nil || admFlag != 1 {
			t.Fatalf("admin flag = %d (err %v), want 1", admFlag, err)
		}

		// Scoped agent cannot become admin (access-04).
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
				return err
			}
			return s.GrantAdmin(ctx, tx, scopedID)
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("GrantAdmin(scoped) = %v, want ErrBadInput", err)
		}

		// Reserved server identity cannot become admin (identity-08).
		var serverID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE kind = 'server'").Scan(&serverID); err != nil {
			t.Fatalf("find server identity: %v", env.DB.Describe("find server", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
				return err
			}
			return s.GrantAdmin(ctx, tx, serverID)
		}); !errors.Is(err, identities.ErrBadInput) {
			t.Fatalf("GrantAdmin(server) = %v, want ErrBadInput", err)
		}

		// Retired identity answers ports.ErrRetired; missing answers ports.ErrNotFound.
		retID := storetest.SeedIdentity(t, env, env.Unique("retadm"), access.Agent, false)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), retID) //nolint:gosec // dialect text only; id is bound
			return err
		}); err != nil {
			t.Fatalf("retire seed: %v", env.DB.Describe("retire", err))
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
				return err
			}
			return s.GrantAdmin(ctx, tx, retID)
		}); !errors.Is(err, ports.ErrRetired) {
			t.Fatalf("GrantAdmin(retired) = %v, want ports.ErrRetired", err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
				return err
			}
			return s.GrantAdmin(ctx, tx, 999999999)
		}); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("GrantAdmin(missing) = %v, want ports.ErrNotFound", err)
		}
	})
}
