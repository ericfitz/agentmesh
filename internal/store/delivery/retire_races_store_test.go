//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Use the full retirement transaction here. The Joint 1 overlap tests
// exercise the delivery seam alone against receive, subscribe and send.
func retireIdentity(who int64) retireAction {
	return func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
		s := identities.NewStore(db, identities.Seams{Retire: sessionStore(db, 100)})
		found, err := s.LockForRetire(ctx, tx, who)
		if err != nil {
			return err
		}
		if !found {
			return ports.ErrNotFound
		}
		target, err := idrow.Lock(ctx, tx, db.Dialect(), who)
		if err != nil {
			return err
		}
		_, changed, err := s.Retire(ctx, tx, target, false)
		if err == nil && !changed {
			return errors.New("expected a new retirement")
		}
		return err
	}
}

func TestRetire_AckAndResume(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		first, second := env.SecondPool(t), env.SecondPool(t)
		for _, op := range []string{"ack", "resume"} {
			for _, retireFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s_retire_first_%t", op, retireFirst), func(t *testing.T) {
					r := newReceiver(t, env, 1)
					seq := r.send(t, 0, nil, "", "waiting")
					batch := r.receive(t, r.params(20, ""))
					checkMessages(t, batch, seq)
					r.checkMark(t, 0, 0)
					r.checkCursor(t, 0, 0, 0)
					who, id := r.caller.IdentityID(), r.session.View.ID()
					read := func() fixture.RetirementSession { return fixture.ReadRetirementSession(t, env.DB, id) }
					before := read()
					if !before.Pending.Valid || before.LastAcked != 0 || batch.Token == "" {
						t.Fatal("missing pending batch")
					}
					var resumed delivery.Opened
					write := func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
						v, err := idrow.LockLive(ctx, tx, db.Dialect(), who)
						if err != nil {
							return err
						}
						s := sessionStore(db, 100)
						if op == "ack" {
							_, err = s.Receive(ctx, tx, r.params(20, batch.Token))
						} else {
							resumed, err = s.Open(ctx, tx, delivery.OpenParams{Identity: v, ResumeToken: r.session.ResumeToken})
						}
						return err
					}
					winner, loser := retireIdentity(who), retireAction(write)
					if !retireFirst {
						winner, loser = loser, winner
					}
					ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
					const point = "delivery.test.retire.before_lock"
					reached, release := hook.Pause(t, point)
					var wg sync.WaitGroup
					defer func() { release(); cancel(); wg.Wait() }()
					done := make(chan error, 1)
					wg.Go(func() {
						done <- runRetireAction(ctx, second, func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
							hook.Reach(ctx, point)
							return loser(ctx, db, tx)
						}, false)
					})
					select {
					case <-reached:
					case err := <-done:
						t.Fatalf("loser returned before barrier: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					if err := runRetireAction(ctx, first, winner, false); err != nil {
						t.Fatal(err)
					}
					committed := read()
					if retireFirst {
						fixture.AssertDeliveryRetired(t, env.DB, who, 1)
						if committed.LastAcked != before.LastAcked || committed.ResumeHash != before.ResumeHash {
							t.Fatal("retirement acknowledged the batch or rotated the token")
						}
					} else if op == "ack" {
						r.checkMark(t, 0, seq)
						r.checkCursor(t, 0, seq, 0)
						if committed.Pending.Valid || committed.LastAcked != before.Pending.Int64 {
							t.Fatal("ack did not advance the batch")
						}
					} else {
						if !resumed.Resumed || resumed.View.ID() != id || resumed.ResumeToken.IsZero() || committed.ResumeHash == before.ResumeHash || committed.ResumeHash != credential.Hash(resumed.ResumeToken.Reveal()) || committed.Pending != before.Pending {
							t.Fatal("resume failed to rotate the existing session and preserve the batch")
						}
					}
					select {
					case err := <-done:
						t.Fatalf("loser escaped barrier: %v", err)
					default:
					}
					release()
					var want error
					if retireFirst {
						want = ports.ErrRetired
					}
					if err := <-done; !errors.Is(err, want) {
						t.Fatalf("second transaction: %v, want %v", err, want)
					}
					fixture.AssertRetiredClean(t, env.DB, who, r.caller.Name())
					fixture.AssertDeliveryRetired(t, env.DB, who, 1)
					after := read()
					if retireFirst && after != committed || after.LastAcked != committed.LastAcked || after.ResumeHash != committed.ResumeHash || after.Lease != committed.Lease {
						t.Fatal("late write to a closed session")
					}
				})
			}
		}
	})
}
