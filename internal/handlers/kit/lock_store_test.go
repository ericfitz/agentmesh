//go:build store

package kit_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// LockCaller over the real rows: the locked row's admin flag replaces the
// caller's; a missing id, a retired caller and the server identity fail closed.
func TestLockCaller_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := kit.Deps{DB: env.DB}
		admin := fixture.NewAgent(t, env, fixture.WithAdmin())
		peer := fixture.NewAgent(t, env)
		stale := access.NewPrincipal(admin.ID, admin.Name, access.Agent, false, nil, time.Time{})

		run := func(p access.Principal, others ...int64) (got access.Principal, views map[int64]access.IdentityView, err error) {
			err = env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
				var e error
				got, views, e = kit.LockCaller(t.Context(), d, tx, p, others...)
				return e
			})
			return got, views, err
		}
		got, views, err := run(stale, peer.ID)
		if err != nil || !got.Admin() || views[peer.ID].Name() != peer.Name {
			t.Errorf("live caller: %+v %v %v", got, views, err)
		}
		if got, _, err := run(stale, peer.ID, peer.ID+1_000_000); !errors.Is(err, ports.ErrNotFound) || got != (access.Principal{}) {
			t.Errorf("missing id: %+v %v", got, err)
		}
		// The server identity.
		var serverID int64
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			v, e := idrow.ViewByName(t.Context(), tx, env.DB.Dialect(), "server")
			serverID = v.ID()
			return e
		}); err != nil {
			t.Fatal(err)
		}
		if got, _, err := run(access.NewPrincipal(serverID, "", access.Agent, false, nil, time.Time{})); got != (access.Principal{}) || err == nil {
			t.Errorf("server identity: %+v %v", got, err)
		} else if pe, ok := errors.AsType[*problem.Error](err); !ok || pe.Code != problem.Unauthenticated {
			t.Errorf("server identity: err = %v", err)
		}
		// A retired caller.
		dl := env.DB.Dialect()
		if _, err := env.Owner.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+dl.Now()+" WHERE id = "+dl.Placeholder(1), peer.ID); err != nil { //nolint:gosec // dialect text only; the id is bound
			t.Fatal(env.DB.Describe("retire the peer", err))
		}
		if got, _, err := run(access.NewPrincipal(peer.ID, "", access.Agent, false, nil, time.Time{})); got != (access.Principal{}) || err == nil {
			t.Errorf("retired caller: %+v %v", got, err)
		} else if pe, ok := errors.AsType[*problem.Error](err); !ok || pe.Code != problem.Unauthenticated {
			t.Errorf("retired caller: err = %v, want unauthenticated", err)
		}
	})
}

// TestLockChannel_Store: kit.LockChannel returns the caller's live subscription
// state read inside the transaction (#264).
func TestLockChannel_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		chStore := channels.NewStore(env.DB)
		delStore := delivery.NewStore(env.DB, chStore, delivery.Options{
			SessionRetention:            24 * time.Hour,
			SessionLease:                time.Minute,
			CatchupMaxAge:               24 * time.Hour,
			CatchupMaxMessages:          100,
			MaxSubscriptionsPerIdentity: 10,
			MaxSessionsPerIdentity:      10,
		})
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a, access.NewEntry(a.ID, "", access.Read|access.Write))

		lockSub := func() bool {
			t.Helper()
			var sub bool
			err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
				locked, _, s, err := kit.LockChannel(t.Context(), tx, chStore, a.ID, ch)
				if err != nil {
					return err
				}
				if locked.View.ID() != ch {
					t.Errorf("locked.View.ID() = %d, want %d", locked.View.ID(), ch)
				}
				sub = s
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return sub
		}

		if lockSub() {
			t.Fatal("LockChannel reported subscribed before Subscribe")
		}
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			lock, err := delStore.LockSubscription(t.Context(), tx, a.ID, ch)
			if err != nil {
				return err
			}
			_, _, err = lock.Subscribe(t.Context(), false)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !lockSub() {
			t.Fatal("LockChannel reported unsubscribed after Subscribe")
		}
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			lock, err := delStore.LockSubscription(t.Context(), tx, a.ID, ch)
			if err != nil {
				return err
			}
			_, err = lock.Unsubscribe(t.Context())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if lockSub() {
			t.Fatal("LockChannel reported subscribed after Unsubscribe")
		}
	})
}
