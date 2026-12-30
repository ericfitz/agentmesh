//go:build store

package channels_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func create(ctx context.Context, db *store.DB, c ports.NewChannel) (int64, error) {
	var id int64
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		if err := channels.LockScopes(ctx, tx, db, nil, c.Name); err != nil {
			return err
		}
		var ids []int64
		if c.CreatorID != nil {
			ids = append(ids, *c.CreatorID)
		}
		for _, e := range c.ACL {
			if e.IdentityID() > 0 {
				ids = append(ids, e.IdentityID())
			}
		}
		if _, err := idrow.LockAll(ctx, tx, db.Dialect(), ids...); err != nil {
			return err
		}
		var err error
		id, err = channels.NewStore(db).CreateChannel(ctx, tx, c)
		return err
	})
	return id, err
}

func add(t *testing.T, env *storetest.Env, c ports.NewChannel) int64 {
	t.Helper()
	id, err := create(t.Context(), env.DB, c)
	check(t, err)
	return id
}

func reject(t *testing.T, env *storetest.Env, c ports.NewChannel, want error) {
	t.Helper()
	if _, err := create(t.Context(), env.DB, c); !errors.Is(err, want) {
		t.Fatalf("create %q: got %v, want %v", c.Name, err, want)
	}
}

func get(t *testing.T, env *storetest.Env, id int64) channels.Channel {
	t.Helper()
	ch, err := channels.NewStore(env.DB).Get(t.Context(), env.DB.SQL(), id)
	check(t, err)
	return ch
}

func acl(t *testing.T, env *storetest.Env, id int64, want ...access.Entry) []access.Entry {
	t.Helper()
	got, err := channels.NewStore(env.DB).ACL(t.Context(), env.DB.SQL(), id)
	check(t, err)
	if !slices.Equal(got, want) {
		t.Fatalf("channel %d ACL = %v, want %v", id, got, want)
	}
	return got
}

func caller(t *testing.T, env *storetest.Env, a fixture.Agent) access.Principal {
	t.Helper()
	p, err := tokens.NewStore(env.DB).Lookup(t.Context(), credential.Hash(a.Token))
	check(t, err)
	return p
}

func ownerExec(t *testing.T, env *storetest.Env, stmt string, args ...any) {
	t.Helper()
	if _, err := env.Owner.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(env.DB.Describe("test setup", err))
	}
}

func hide(t *testing.T, env *storetest.Env, id int64) {
	t.Helper()
	s := channels.NewStore(env.DB)
	ctx := t.Context()
	check(t, env.DB.InTx(ctx, func(tx *sql.Tx) error {
		ch, err := s.LockLive(ctx, tx, id)
		if err != nil {
			return err
		}
		if ch.View.ID() != id {
			return errors.New("locked wrong channel")
		}
		return s.Hide(ctx, tx, id)
	}))
}

// Hold the winner inside its transaction and observe a blocked second pool.
func overlap(t *testing.T, env *storetest.Env, point string, run func(context.Context, *store.DB) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	other := env.SecondPool(t)
	other.SQL().SetMaxOpenConns(1)
	check(t, other.SQL().PingContext(ctx))
	reached, release := hook.Pause(t, point)
	defer release()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- run(ctx, env.DB) }()
	select {
	case <-reached:
	case err := <-first:
		t.Fatalf("first finished before %s: %v", point, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { second <- run(ctx, other) }()
	env.WaitForLockWaiter(t, second)
	release()
	check(t, <-first)
	return <-second
}

func TestRule_channel_10_NameTaken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		c := ports.NewChannel{Name: env.Unique("taken")}
		id := add(t, env, c)
		reject(t, env, c, channels.ErrNameTaken)
		hide(t, env, id)
		if next := add(t, env, c); next == id {
			t.Fatal("reused hidden id")
		}
		// general is reserved for scopes, so the contenders can race on live_name
		// without serializing on the bootstrap row.
		c.Name = "general/" + env.Unique("race")
		err := overlap(t, env, "channels.create.after_insert", func(ctx context.Context, db *store.DB) error {
			_, err := create(ctx, db, c)
			if db != env.DB && errors.Is(err, channels.ErrNameTaken) && !errors.Is(err, store.ErrNotRetried) {
				if _, again := create(ctx, db, ports.NewChannel{Name: c.Name + "-next"}); again != nil {
					return again
				}
			}
			return err
		})
		if !errors.Is(err, channels.ErrNameTaken) || errors.Is(err, store.ErrNotRetried) {
			t.Fatalf("loser: %v", err)
		}
	})
}

func TestRule_glossary_04_ChannelNames(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, n := range []string{"", "a/b/c/d/e", "a//b", "/a", "a/", "A", "dm", "dm/x", "a/.x", "a b", strings.Repeat("x", 64), strings.Repeat("x", 257)} {
			reject(t, env, ports.NewChannel{Name: n}, channels.ErrBadName)
		}
		add(t, env, ports.NewChannel{Name: strings.Join([]string{strings.Repeat("x", 63), strings.Repeat("y", 63), strings.Repeat("z", 63), env.Unique("end")}, "/")})
	})
}

func TestRule_channel_01_KindFixed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		id := fixture.NewChannel(t, env, a)
		ch := get(t, env, id)
		if ch.View.Kind() != access.ChannelChat || ch.CreatorID == nil || *ch.CreatorID != a.ID || ch.CreatedAt.IsZero() || ch.View.Deleted() {
			t.Fatalf("chat row: %+v", ch)
		}
		owner, ok := get(t, env, a.InboxID).View.Owner()
		if !ok || owner.ID() != a.ID || owner.Name() != a.Name {
			t.Fatal("missing inbox owner")
		}
		acl(t, env, a.InboxID)
	})
}

func TestRule_access_17_DefaultACL(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		acl(t, env, fixture.NewChannel(t, env, a), access.NewEntry(0, "everyone", access.Read|access.Write), access.NewEntry(0, "admins", access.Admin), access.NewEntry(a.ID, "", access.Read|access.Write|access.Admin))
	})
}

func TestRule_access_17_ExplicitAndEmptyACL(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		e := access.NewEntry(a.ID, "", access.Write)
		id := fixture.NewChannel(t, env, a, e)
		acl(t, env, id, e)
		acl(t, env, fixture.NewChannel(t, env, a, []access.Entry{}...))
		check(t, channels.SetACLForTest(t.Context(), env.DB, id, nil))
		acl(t, env, id)
		check(t, channels.SetACLForTest(t.Context(), env.DB, id, []access.Entry{e}))
		acl(t, env, id, e)
		if err := channels.SetACLForTest(t.Context(), env.DB, a.InboxID, []access.Entry{e}); !errors.Is(err, channels.ErrACL) {
			t.Fatalf("inbox ACL: %v", err)
		}
		acl(t, env, a.InboxID)
	})
}

func rights(t *testing.T, env *storetest.Env, a fixture.Agent, id int64, entries []access.Entry, wantVisible, wantRead, wantWrite bool) {
	t.Helper()
	p := caller(t, env, a)
	v := get(t, env, id).View
	for op, want := range map[string]bool{"get_channel": wantVisible, "get_history": wantRead, "send_message": wantWrite} {
		d, err := access.DecideChannel(&p, op, v, entries, false, access.Settings{})
		check(t, err)
		if d.Allowed() != want || (!wantVisible && d.Code() != problem.NotFound) {
			t.Fatalf("%s: %+v, want allowed=%v", op, d, want)
		}
	}
}

func TestRule_access_18_CreatorConfersNothing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		e := access.NewEntry(0, "admins", access.Write)
		id := fixture.NewChannel(t, env, a, e)
		rights(t, env, a, id, acl(t, env, id, e), false, false, false)
	})
}

func TestRule_access_02_HumansStored(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		e := access.NewEntry(0, "humans", access.Read)
		id := fixture.NewChannel(t, env, a, e)
		rights(t, env, a, id, acl(t, env, id, e), false, false, false)
	})
}

func TestRule_access_03_StoredEntriesUnion(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		r, w := access.NewEntry(0, "everyone", access.Read), access.NewEntry(a.ID, "", access.Write)
		id := fixture.NewChannel(t, env, a, w, r)
		rights(t, env, a, id, acl(t, env, id, r, w), true, true, true)
	})
}

func TestRule_access_25_EntryBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		s := channels.NewStore(db)
		ids := identities.NewStore(db, identities.Seams{Inbox: delivery.NewStore(db, s, delivery.Options{})})
		var c ports.NewChannel
		var id int64
		check(t, db.InTx(ctx, func(tx *sql.Tx) error {
			c = ports.NewChannel{Name: "general/" + env.Unique("hundred")}
			// Newly inserted identities are already locked in this transaction.
			for range 100 {
				v, _, err := ids.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("entry"), Kind: access.Agent})
				if err != nil {
					return err
				}
				c.ACL = append(c.ACL, access.NewEntry(v.ID(), "", access.Read))
			}
			var err error
			id, err = s.CreateChannel(ctx, tx, c)
			return err
		}))
		entries, err := s.ACL(ctx, db.SQL(), id)
		check(t, err)
		if len(entries) != 100 {
			t.Fatalf("stored %d entries", len(entries))
		}
		c.Name += "-over"
		c.ACL = append(c.ACL, access.NewEntry(0, "everyone", access.Read))
		reject(t, env, c, channels.ErrACL)
	})
}

// A channel that holds the most entries an ACL may hold is read whole, takes a
// change of one of them and refuses one more.
func TestRule_access_25_Full(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		id := fixture.NewChannel(t, env, a, []access.Entry{}...)
		prefix := env.Unique("full")
		p := env.DB.Dialect().Placeholder
		// One statement each: 1000 identities made one by one are minutes on Oracle.
		people := "INSERT INTO identities (name, kind, admin, created_at) SELECT " + p(1) + " || n, 'agent', false, now() FROM generate_series(1, 1000) n"
		if env.Engine == dialect.Oracle {
			people = "INSERT INTO identities (name, kind, admin, created_at) SELECT " + p(1) +
				" || LEVEL, 'agent', 0, SYS_EXTRACT_UTC(SYSTIMESTAMP) FROM dual CONNECT BY LEVEL <= 1000"
		}
		ownerExec(t, env, people, prefix)
		ownerExec(t, env, "INSERT INTO acl_identities (channel_id, identity_id, permissions) SELECT "+p(1)+", id, 1 FROM identities WHERE name LIKE "+p(2), id, prefix+"%")
		got, err := channels.NewStore(env.DB).ACL(t.Context(), env.DB.SQL(), id)
		check(t, err)
		if len(got) != 1000 {
			t.Fatalf("read %d entries", len(got))
		}
		who := caller(t, env, a)
		both := access.NewEntry(got[999].IdentityID(), "", access.Read|access.Write)
		_, after, err := changeACL(t.Context(), env, who, id, both)
		check(t, err)
		if len(after) != 1000 || !slices.Contains(after, both) {
			t.Fatalf("after a change: %d entries", len(after))
		}
		if _, _, err := changeACL(t.Context(), env, who, id, access.NewEntry(a.ID, "", access.Read)); !errors.Is(err, channels.ErrACL) {
			t.Fatalf("entry 1001: %v, want ErrACL", err)
		}
	})
}

func TestChannels_InvalidACL(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		e := access.NewEntry(0, "everyone", access.Read)
		for _, entries := range [][]access.Entry{{{}}, {e, e}, {access.NewEntry(0, "visible_to_owner", access.Write)}, {access.NewEntry(0, "everyone", 0)}, {access.NewEntry(0, "everyone", access.Relay)}, {access.NewEntry(0, "admins", 16)}, {access.NewEntry(2, "admins", access.Write)}} {
			reject(t, env, ports.NewChannel{Name: env.Unique("invalid"), ACL: entries}, channels.ErrACL)
		}
	})
}

func TestRule_access_31_ScopeOwnsNames(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("scope")
		scope := fixture.NewScope(t, env, n)
		other := fixture.NewScope(t, env, env.Unique("other"))
		a := fixture.NewAgent(t, env)
		reject(t, env, ports.NewChannel{Name: n, ScopeID: &scope}, channels.ErrScopeName)
		reject(t, env, ports.NewChannel{Name: n + "/topic", ScopeID: &other}, channels.ErrScopeName)
		reject(t, env, ports.NewChannel{Name: n + "x/topic", ScopeID: &scope}, channels.ErrScopeName)
		ch := get(t, env, add(t, env, ports.NewChannel{Name: n + "/topic", CreatorID: &a.ID}))
		if got, ok := ch.View.ScopeID(); !ok || got != scope {
			t.Fatal("scope was not inferred")
		}
	})
}

func TestRule_access_32_ScopedCreator(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("scoped")
		scope := fixture.NewScope(t, env, n)
		a := fixture.NewAgent(t, env, fixture.WithScope(scope))
		reject(t, env, ports.NewChannel{Name: env.Unique("outside"), CreatorID: &a.ID}, channels.ErrScopeName)
		other := env.Unique("other")
		oid := fixture.NewScope(t, env, other)
		reject(t, env, ports.NewChannel{Name: other + "/x", CreatorID: &a.ID, ScopeID: &oid}, channels.ErrScopeName)
		for _, id := range []int64{add(t, env, ports.NewChannel{Name: n + "/x", CreatorID: &a.ID, ScopeID: &scope}), fixture.NewChannel(t, env, a)} {
			if got, ok := get(t, env, id).View.ScopeID(); !ok || got != scope {
				t.Fatal("wrong scope")
			}
		}
	})
}

func TestRule_access_35_OutsideEveryScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ch := get(t, env, add(t, env, ports.NewChannel{Name: env.Unique("free") + "/topic"}))
		if _, ok := ch.View.ScopeID(); ok {
			t.Fatal("unexpected scope")
		}
	})
}

func TestRule_access_34_ChannelInClosedScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("closed")
		scope := fixture.NewScope(t, env, n)
		p := env.DB.Dialect().Placeholder
		for _, state := range []string{"done", "retired"} {
			ownerExec(t, env, "UPDATE scopes SET state = "+p(1)+" WHERE id = "+p(2), state, scope)
			reject(t, env, ports.NewChannel{Name: n + "/new", ScopeID: &scope, ACL: []access.Entry{{}}}, channels.ErrScopeNotOpen)
		}
	})
}

func TestChannels_NewScopeClaimsPrefix(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("bootstrap")
		var scope, id int64
		check(t, overlap(t, env, "channels.create_scope.after_insert", func(ctx context.Context, db *store.DB) error {
			if db != env.DB {
				var err error
				id, err = create(ctx, db, ports.NewChannel{Name: n + "/topic"})
				return err
			}
			return db.InTx(ctx, func(tx *sql.Tx) error {
				if err := channels.LockPrefixes(ctx, tx, db); err != nil {
					return err
				}
				var err error
				scope, err = channels.NewStore(db).CreateScope(ctx, tx, n)
				return err
			})
		}))
		if got, ok := get(t, env, id).View.ScopeID(); !ok || got != scope {
			t.Fatal("did not re-resolve the prefix after the new scope")
		}
	})
}

func TestChannels_ScopeClosesDuringCreate(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("closing")
		scope := fixture.NewScope(t, env, n)
		err := overlap(t, env, "test.scope.closing", func(ctx context.Context, db *store.DB) error {
			if db != env.DB {
				_, err := create(ctx, db, ports.NewChannel{Name: n + "/topic"})
				return err
			}
			return db.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE scopes SET state = 'done' WHERE id = "+db.Dialect().Placeholder(1), scope); err != nil { //nolint:gosec // Only dialect SQL is interpolated.
					return db.Describe("close scope", err)
				}
				hook.Reach(ctx, "test.scope.closing")
				return nil
			})
		})
		if !errors.Is(err, channels.ErrScopeNotOpen) {
			t.Fatalf("create after done: %v", err)
		}
	})
}

func TestRule_access_20_ScopedAgentOutsideScope(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("aclscope")
		scope := fixture.NewScope(t, env, n)
		a := fixture.NewAgent(t, env, fixture.WithScope(scope))
		p := caller(t, env, a)
		e := access.NewEntry(a.ID, "", access.Read)
		for _, name := range []string{env.Unique("outside"), n + "/inside"} {
			id := add(t, env, ports.NewChannel{Name: name, ACL: []access.Entry{e}})
			var grantee int64
			check(t, env.DB.SQL().QueryRowContext(t.Context(), "SELECT identity_id FROM acl_identities WHERE channel_id = "+env.DB.Dialect().Placeholder(1), id).Scan(&grantee))
			if grantee != a.ID {
				t.Fatal("wrong identity stored")
			}
			dec, err := access.DecideChannel(&p, "get_channel", get(t, env, id).View, acl(t, env, id, e), false, access.Settings{})
			check(t, err)
			inside := strings.HasPrefix(name, n+"/")
			if dec.Allowed() != inside || (!inside && dec.Code() != problem.NotFound) {
				t.Fatalf("%s decision: %+v", name, dec)
			}
		}
		ownerExec(t, env, "UPDATE identities SET retired_at = "+env.DB.Dialect().Now()+" WHERE id = "+env.DB.Dialect().Placeholder(1), a.ID)
		for _, id := range []int64{a.ID, 9007199254740991} {
			_, err := create(t.Context(), env.DB, ports.NewChannel{Name: env.Unique("missing"), ACL: []access.Entry{access.NewEntry(id, "", access.Read)}})
			if !errors.Is(err, channels.ErrACLIdentity) || !errors.Is(err, channels.ErrACL) {
				t.Fatalf("unavailable grantee: %v", err)
			}
		}
	})
}

func TestChannels_ScopedLocksIgnoreForeignPrefixes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := fixture.NewScope(t, env, env.Unique("own"))
		n := env.Unique("foreign")
		foreign := fixture.NewScope(t, env, n)
		p := caller(t, env, fixture.NewAgent(t, env, fixture.WithScope(own)))
		other := env.SecondPool(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		// Hold both rows a request could otherwise choose. A scoped caller
		// must acquire only its own row and finish while both are unavailable.
		check(t, env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if err := locks.Acquire(ctx, tx, env.DB.Dialect(), "bootstrap", store.LockWait); err != nil {
				return err
			}
			if err := identities.NewStore(env.DB, identities.Seams{}).LockScope(ctx, tx, foreign); err != nil {
				return err
			}
			return other.InTx(ctx, func(tx2 *sql.Tx) error {
				return channels.LockScopes(ctx, tx2, other, &p, n+"/x", env.Unique("unknown"))
			})
		}))
	})
}

func TestChannels_HiddenDuringLock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		id := add(t, env, ports.NewChannel{Name: env.Unique("hiding")})
		err := overlap(t, env, "test.channel.hiding", func(ctx context.Context, db *store.DB) error {
			s := channels.NewStore(db)
			return db.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := s.LockLive(ctx, tx, id); err != nil {
					return err
				}
				if db == env.DB {
					if err := s.Hide(ctx, tx, id); err != nil {
						return err
					}
					hook.Reach(ctx, "test.channel.hiding")
				}
				return nil
			})
		})
		if !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("lock after hide: %v", err)
		}
	})
}

func TestChannels_PortReads(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, q, s := t.Context(), env.DB.SQL(), channels.NewStore(env.DB)
		first := env.Unique("ops")
		name := first + "/a"
		id := add(t, env, ports.NewChannel{Name: name})
		got, err := s.LiveName(ctx, q, id)
		check(t, err)
		if got != name {
			t.Fatal("wrong name")
		}
		has := func(prefix string, want bool) {
			t.Helper()
			yes, err := s.HasFirstComponent(ctx, q, prefix)
			check(t, err)
			if yes != want {
				t.Fatalf("component %q: %v", prefix, yes)
			}
		}
		has(first, true)
		has("op", false)
		has(first[:len(first)-1], false)
		has("ops%", false)
		has("opsx"+first[4:], false)
		hide(t, env, id)
		has(first, false)
		for _, missing := range []int64{id, 9007199254740991} {
			if _, err := s.LiveName(ctx, q, missing); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("LiveName: %v", err)
			}
			if _, err := s.Get(ctx, q, missing); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("Get: %v", err)
			}
			err := env.DB.InTx(ctx, func(tx *sql.Tx) error { _, err := s.LockLive(ctx, tx, missing); return err })
			if !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("LockLive: %v", err)
			}
			err = env.DB.InTx(ctx, func(tx *sql.Tx) error { return s.Hide(ctx, tx, missing) })
			if !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("Hide: %v", err)
			}
		}
		add(t, env, ports.NewChannel{Name: first})
		has(first, true)
	})
}

func walk(t *testing.T, env *storetest.Env, f channels.ListFilter) []string {
	t.Helper()
	f.Limit = 1
	var names []string
	for {
		items, more, err := channels.NewStore(env.DB).List(t.Context(), env.DB.SQL(), f)
		check(t, err)
		if len(items) == 0 && len(names) == 0 && !more {
			return nil
		}
		if len(items) != 1 {
			t.Fatalf("page size %d after %v, more=%t", len(items), f.After, more)
		}
		v := items[0].View
		if f.After != nil && v.Name() <= f.After.Name {
			t.Fatalf("did not advance past %q", f.After.Name)
		}
		if v.Kind() == access.ChannelInbox {
			o, ok := v.Owner()
			if !ok || o.Name() == "" || items[0].Subscribed != (o.ID() == f.Caller.IdentityID()) {
				t.Fatalf("bad inbox %+v", items[0])
			}
		} else if items[0].Subscribed {
			t.Fatal("unexpected subscription")
		}
		names = append(names, v.Name())
		if !more {
			return names
		}
		f.After = &cursor.Position{Name: v.Name(), ID: v.ID()}
	}
}

func TestRule_access_13_ListVisibility(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := env.Unique("zzlist")
		sid := fixture.NewScope(t, env, n)
		plain := fixture.NewAgent(t, env)
		admin := fixture.NewAgent(t, env, fixture.WithAdmin())
		scoped := fixture.NewAgent(t, env, fixture.WithScope(sid))
		owner := fixture.NewAgent(t, env)
		names := []string{n + "/a", n + "/b", n + "/c", n + "/d", n + "/e", n + "/f", n + "/g"}
		for i, entries := range [][]access.Entry{
			{access.NewEntry(0, "everyone", access.Write)}, nil, {access.NewEntry(plain.ID, "", access.Read)},
			{access.NewEntry(0, "humans", access.Read)}, {access.NewEntry(scoped.ID, "", access.Admin)},
			{access.NewEntry(0, "admins", access.Write)}, {access.NewEntry(0, "everyone", access.Read)},
		} {
			id := add(t, env, ports.NewChannel{Name: names[i], ACL: entries})
			if i == 6 {
				hide(t, env, id)
			}
		}
		for _, tc := range []struct {
			a    fixture.Agent
			want []string
		}{
			{plain, []string{names[0], names[2]}}, {admin, names[:6]}, {scoped, []string{names[0], names[4]}}, {owner, names[:1]},
		} {
			f := channels.ListFilter{Caller: caller(t, env, tc.a), ScopeID: &sid}
			if got := walk(t, env, f); !slices.Equal(got, tc.want) {
				t.Fatalf("%s: got %v, want %v", tc.a.Name, got, tc.want)
			}
		}
		sub := true
		f := channels.ListFilter{Caller: caller(t, env, owner), Settings: access.NewSettings(true, false), Subscribed: &sub}
		if got := walk(t, env, f); !slices.Equal(got, []string{"dm/" + owner.Name}) {
			t.Fatalf("subscriptions: %v", got)
		}
		sub = false
		f.ScopeID = &sid
		// Unscoped callers see the scoped agent's inbox, but only its
		// owner has the automatic subscription.
		if got := walk(t, env, f); !slices.Equal(got, []string{"dm/" + scoped.Name, names[0]}) {
			t.Fatalf("non-subscriptions: %v", got)
		}
		kind := access.ChannelChat
		f.Kind = &kind
		if got := walk(t, env, f); !slices.Equal(got, names[:1]) {
			t.Fatalf("non-subscribed chat: %v", got)
		}
		f.After = &cursor.Position{ID: 1}
		f.Limit = 1
		if _, _, err := channels.NewStore(env.DB).List(t.Context(), env.DB.SQL(), f); !errors.Is(err, cursor.ErrInvalid) {
			t.Fatalf("empty name cursor: %v", err)
		}
		if _, _, err := channels.NewStore(env.DB).List(t.Context(), env.DB.SQL(), channels.ListFilter{Limit: 1}); !errors.Is(err, access.ErrBadPrincipal) {
			t.Fatalf("zero principal: %v", err)
		}
	})
}

func TestRule_access_22_InboxNotListed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scope := fixture.NewScope(t, env, env.Unique("inboxes"))
		a := fixture.NewAgent(t, env, fixture.WithScope(scope))
		peer := fixture.NewAgent(t, env, fixture.WithScope(scope))
		admin := fixture.NewAgent(t, env, fixture.WithAdmin())
		kind := access.ChannelInbox
		f := channels.ListFilter{Caller: caller(t, env, a), Settings: access.NewSettings(true, false), Kind: &kind}
		want := []string{"dm/" + a.Name, "dm/" + peer.Name}
		slices.Sort(want)
		if got := walk(t, env, f); !slices.Equal(got, want) {
			t.Fatalf("scoped inboxes: %v, want %v", got, want)
		}
		f.Caller = caller(t, env, admin)
		f.ScopeID = &scope
		if got := walk(t, env, f); !slices.Equal(got, want) {
			t.Fatalf("admin inboxes: %v", got)
		}
		f.Settings = access.Settings{}
		if got := walk(t, env, f); len(got) != 0 {
			t.Fatalf("disabled inboxes: %v", got)
		}
	})
}

func TestRule_glossary_12_ChannelOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		n := env.Unique("byteorder")
		sid := fixture.NewScope(t, env, n)
		want := []string{n + "/a-b", n + "/a.b", n + "/a/b", n + "/a_b", n + "/ab"}
		for i := len(want) - 1; i >= 0; i-- {
			add(t, env, ports.NewChannel{Name: want[i], DefaultACL: true})
		}
		f := channels.ListFilter{Caller: caller(t, env, a), ScopeID: &sid}
		if got := walk(t, env, f); !slices.Equal(got, want) {
			t.Fatalf("order: %v", got)
		}
	})
}

func resetGeneral(t *testing.T, env *storetest.Env) {
	t.Helper()
	ownerExec(t, env, "DELETE FROM message_metadata WHERE seq IN (SELECT seq FROM messages WHERE channel_id IN (SELECT id FROM channels WHERE name = 'general'))")
	ownerExec(t, env, "DELETE FROM messages WHERE channel_id IN (SELECT id FROM channels WHERE name = 'general')")
	ownerExec(t, env, "DELETE FROM subscriptions WHERE channel_id IN (SELECT id FROM channels WHERE name = 'general')")
	ownerExec(t, env, "DELETE FROM acl_identities WHERE channel_id IN (SELECT id FROM channels WHERE name = 'general')")
	ownerExec(t, env, "DELETE FROM acl_groups WHERE channel_id IN (SELECT id FROM channels WHERE name = 'general')")
	ownerExec(t, env, "DELETE FROM channels WHERE name = 'general'")
	ownerExec(t, env, "DELETE FROM markers WHERE name = 'general'")
}

func TestRule_channel_15_FirstStartRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		resetGeneral(t, env)
		check(t, overlap(t, env, "channels.general.after_marker", func(ctx context.Context, db *store.DB) error {
			created, err := channels.NewStore(db).EnsureGeneral(ctx)
			if err != nil {
				return err
			}
			if created != (db == env.DB) {
				return errors.New("wrong general winner")
			}
			return nil
		}))
		var id, count int64
		check(t, env.DB.SQL().QueryRowContext(t.Context(), "SELECT MIN(id), COUNT(*) FROM channels WHERE name = 'general'").Scan(&id, &count))
		ch := get(t, env, id)
		if _, scoped := ch.View.ScopeID(); count != 1 || scoped || ch.CreatorID != nil || ch.View.Kind() != access.ChannelChat {
			t.Fatalf("general: count %d, %+v", count, ch)
		}
		acl(t, env, id, access.NewEntry(0, "everyone", access.Read|access.Write), access.NewEntry(0, "admins", access.Admin))
	})
}

func TestRule_channel_15_NotRecreated(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		resetGeneral(t, env)
		s := channels.NewStore(env.DB)
		created, err := s.EnsureGeneral(t.Context())
		check(t, err)
		if !created {
			t.Fatal("first start did not create general")
		}
		var id int64
		check(t, env.DB.SQL().QueryRowContext(t.Context(), "SELECT id FROM channels WHERE live_name = 'general'").Scan(&id))
		hide(t, env, id)
		created, err = s.EnsureGeneral(t.Context())
		check(t, err)
		if created {
			t.Fatal("recreated general")
		}
		var count int
		check(t, env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE live_name = 'general'").Scan(&count))
		if count != 0 {
			t.Fatal("general exists after hiding")
		}
	})
}

func TestChannels_GeneralRollback(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		resetGeneral(t, env)
		id := add(t, env, ports.NewChannel{Name: "general"})
		s := channels.NewStore(env.DB)
		if created, err := s.EnsureGeneral(t.Context()); created || !errors.Is(err, channels.ErrNameTaken) {
			t.Fatalf("general conflict: %t, %v", created, err)
		}
		hide(t, env, id)
		created, err := s.EnsureGeneral(t.Context())
		check(t, err)
		if !created {
			t.Fatal("marker survived rollback")
		}
	})
}

func selectedIDs(t *testing.T, env *storetest.Env, stmt string, args []any) map[int64]bool {
	t.Helper()
	rows, err := env.DB.SQL().QueryContext(t.Context(), stmt, args...)
	if err != nil {
		t.Fatal(env.DB.Describe("test condition", err))
	}
	defer func() { _ = rows.Close() }()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		check(t, rows.Scan(&id))
		ids[id] = true
	}
	check(t, rows.Err())
	return ids
}

// TestRule_search_20_Condition: the SQL condition selects exactly the channels
// that access.MayRead allows, and without read those that access-13 shows.
func TestRule_search_20_Condition(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		scopeA, scopeB := fixture.NewScope(t, env, env.Unique("cond")), fixture.NewScope(t, env, env.Unique("cond"))
		agents := []fixture.Agent{ // each pair: named in the ACLs, then not
			fixture.NewAgent(t, env), fixture.NewAgent(t, env),
			fixture.NewAgent(t, env, fixture.WithScope(scopeA)), fixture.NewAgent(t, env, fixture.WithScope(scopeA)),
			fixture.NewAgent(t, env), fixture.NewAgent(t, env), // as humans
			fixture.NewAgent(t, env, fixture.WithAdmin()), fixture.NewAgent(t, env, fixture.WithAdmin()),
		}
		creators := []fixture.Agent{agents[1], agents[3], fixture.NewAgent(t, env, fixture.WithScope(scopeB))}
		var callers []access.Principal
		var ids []int64
		for i, a := range agents {
			p := caller(t, env, a)
			if i == 4 || i == 5 { // no operation creates a human yet
				p = access.NewPrincipal(a.ID, a.Name, access.Human, false, nil, time.Now().Add(time.Hour))
			}
			callers = append(callers, p)
			ids = append(ids, a.InboxID)
		}
		ids = append(ids, creators[2].InboxID)
		acls := [][]access.Entry{{}}
		for _, perm := range []access.Permissions{access.Read, access.Write, access.Admin, access.Read | access.Admin, access.Write | access.Admin} {
			for _, group := range []string{"everyone", "humans", "admins"} {
				acls = append(acls, []access.Entry{access.NewEntry(0, group, perm)})
			}
			acls = append(acls, []access.Entry{
				access.NewEntry(agents[0].ID, "", perm), access.NewEntry(agents[2].ID, "", perm),
				access.NewEntry(agents[4].ID, "", perm), access.NewEntry(agents[6].ID, "", perm)})
		}
		newKind := []func(*testing.T, *storetest.Env, fixture.Agent, ...access.Entry) int64{fixture.NewChannel, fixture.NewTaskList, fixture.NewMemoryChannel}
		for _, creator := range creators {
			for i, acl := range acls {
				ids = append(ids, newKind[i%len(newKind)](t, env, creator, acl...))
			}
		}

		type loaded struct {
			view access.ChannelView
			acl  []access.Entry
		}
		chs := channels.NewStore(db)
		var all []loaded
		for _, id := range ids {
			ch, err := chs.Get(ctx, db.SQL(), id)
			check(t, err)
			acl, err := chs.ACL(ctx, db.SQL(), id)
			check(t, err)
			all = append(all, loaded{ch.View, acl})
		}
		for _, enabled := range []bool{false, true} {
			settings := access.NewSettings(enabled, false)
			for i, p := range callers {
				for _, read := range []bool{false, true} {
					b := &dialect.Binder{D: db.Dialect()}
					// The values are bound in the order of the text.
					stmt := "SELECT v.id FROM " + channels.LiveView(b) + " v WHERE v.id IN ("
					for j, id := range ids {
						if j > 0 {
							stmt += ", "
						}
						stmt += b.Bind(id)
					}
					stmt += ") AND " + channels.Condition(b, p, settings, read)
					selected := selectedIDs(t, env, stmt, b.Args)
					allowed := 0
					for j, id := range ids {
						ch, acl := all[j].view, all[j].acl
						var may bool
						if read {
							may = access.MayRead(p, ch, acl, settings)
						} else {
							d, err := access.DecideChannel(&p, "get_channel", ch, acl, false, settings)
							check(t, err)
							may = d.Allowed()
						}
						if may {
							allowed++
						}
						if may != selected[id] {
							t.Errorf("caller %d, inboxes %v, read %v, %s with %d entries: access %v, condition %v", i, enabled, read, ch.Name(), len(acl), may, selected[id])
						}
					}
					// An administrator sees every channel here (access-13).
					if allowed == 0 || (read && allowed == len(ids)) {
						t.Errorf("caller %d, read %v: %d of %d allowed, the fixture decides nothing", i, read, allowed, len(ids))
					}
				}
			}
		}
	})
}

// changeACL runs ChangeACL under the locks its caller holds.
func changeACL(ctx context.Context, env *storetest.Env, p access.Principal, id int64, changes ...access.Entry) (before, after []access.Entry, err error) {
	s := channels.NewStore(env.DB)
	err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
		ids := []int64{p.IdentityID()}
		for _, e := range changes {
			ids = append(ids, e.IdentityID())
		}
		rows, err := idrow.LockAll(ctx, tx, env.DB.Dialect(), ids...)
		if err != nil {
			return err
		}
		if _, err := s.LockLive(ctx, tx, id); err != nil {
			return err
		}
		before, after, err = s.ChangeACL(ctx, tx, p, id, changes, rows)
		return err
	})
	return before, after, err
}

// TestChangeACL_Refused: a principal named twice and a grant to a retired
// identity are refused; removing a retired identity's entry is not.
func TestChangeACL_Refused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, gone := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		id := fixture.NewChannel(t, env, a, access.NewEntry(gone.ID, "", access.Read|access.Write))
		ownerExec(t, env, "UPDATE identities SET retired_at = "+env.DB.Dialect().Now()+" WHERE id = "+env.DB.Dialect().Placeholder(1), gone.ID)
		p := caller(t, env, a)
		one := access.NewEntry(a.ID, "", access.Read)
		for _, tc := range []struct {
			changes []access.Entry
			want    error
		}{
			{[]access.Entry{one, one}, channels.ErrACLDuplicate},
			{[]access.Entry{access.NewEntry(gone.ID, "", access.Read)}, channels.ErrACLRetired},
		} {
			_, _, err := changeACL(t.Context(), env, p, id, tc.changes...)
			if !errors.Is(err, tc.want) || !errors.Is(err, channels.ErrACL) {
				t.Errorf("%v: %v, want %v (wrapping ErrACL)", tc.changes, err, tc.want)
			}
		}
		if _, after, err := changeACL(t.Context(), env, p, id, access.NewEntry(gone.ID, "", 0)); err != nil || len(after) != 0 {
			t.Fatalf("removal: %v, %v", after, err)
		}
	})
}

// TestChangeACL_Overlap: of two changes to one channel the second sees the
// first, so neither is lost.
func TestChangeACL_Overlap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		id := fixture.NewChannel(t, env, a, []access.Entry{}...)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, x := range []fixture.Agent{a, b} {
			wg.Go(func() {
				p := caller(t, env, x)
				_, _, errs[i] = changeACL(t.Context(), env, p, id, access.NewEntry(x.ID, "", access.Read))
			})
		}
		wg.Wait()
		check(t, errors.Join(errs...))
		got, err := channels.NewStore(env.DB).ACL(t.Context(), env.DB.SQL(), id)
		check(t, err)
		if len(got) != 2 {
			t.Fatalf("ACL %v, want both entries", got)
		}
	})
}
