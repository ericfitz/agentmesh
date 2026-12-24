//go:build store

package delivery_test

import (
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Set the fixture lease as the aggregate reaches the driver,
// after the transaction has read its clock but before it touches any session.
func TestSession_RetentionBoundary(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		for _, offset := range []time.Duration{0, time.Millisecond} {
			a := fixture.NewAgent(t, env)
			old := openFor(t, env.DB, sessionStore(env.DB, 100), a.ID, delivery.OpenParams{})
			seedPending(t, env.DB, old.View.ID())
			traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
				d := db.Dialect()
				v, err := idrow.LockLive(ctx, tx, d, a.ID)
				if err != nil {
					return err
				}
				var cutoff time.Time
				seen := 0
				trace.observe = func(q string, args []driver.NamedValue) {
					if !strings.Contains(q, "lease_expires_at<=") && !strings.Contains(q, "lease_expires_at>") {
						return
					}
					idx := len(args) - 1
					if strings.HasPrefix(q, "SELECT COUNT(") {
						idx = 0
					} else if strings.HasPrefix(q, "SELECT id FROM sessions ") {
						idx = 1
					}
					arg := any(args[idx].Value)
					// Oracle's argument check has turned the time into go-ora's own type.
					if v, ok := arg.(interface{ Value() (any, error) }); ok {
						arg, _ = v.Value()
					}
					bound, ok := arg.(time.Time)
					if !ok {
						t.Error("expected a bound cutoff")
						return
					}
					if seen == 0 {
						cutoff = bound
						//nolint:gosec // Only dialect placeholders are composed.
						set := "UPDATE sessions SET lease_expires_at=" + d.TimeParam(d.Placeholder(1)) + " WHERE id=" + d.Placeholder(2)
						if _, err := env.Owner.ExecContext(ctx, set, cutoff.Add(offset), old.View.ID()); err != nil {
							t.Error(db.Describe("set boundary", err))
							return
						}
					}
					seen++
					if !bound.Equal(cutoff) {
						t.Error("session cutoff moved during open")
					}
				}
				got, err := sessionStore(db, 100).Open(ctx, tx, delivery.OpenParams{Identity: v, ResumeToken: old.ResumeToken})
				if err != nil {
					return err
				}
				want := 4 // count, id selection, parent update and display name
				if offset > 0 {
					want = 2
				} // count and rotation only
				if got.Resumed != (offset > 0) || seen != want {
					t.Fatalf("offset %v resumed=%v cutoff uses=%d", offset, got.Resumed, seen)
				}
				return tx.Commit()
			})
			checkPending(t, env.DB, old.View.ID(), int(offset/time.Millisecond))
		}
	})
}

func TestSession_OracleClock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			return
		}
		ctx, d := t.Context(), env.DB.Dialect()
		var now time.Time
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT "+d.Now()+" FROM dual").Scan(&now); err != nil {
			t.Fatal(env.DB.Describe("read clock", err))
		}
		var ok int
		//nolint:gosec // Only dialect-generated bind expression.
		q := "SELECT CASE WHEN " + d.TimeParam(d.Placeholder(1)) + " BETWEEN SYS_EXTRACT_UTC(SYSTIMESTAMP)-INTERVAL '5' SECOND AND SYS_EXTRACT_UTC(SYSTIMESTAMP)+INTERVAL '1' SECOND THEN 1 ELSE 0 END FROM dual"
		if err := env.DB.SQL().QueryRowContext(ctx, q, now.UTC().Truncate(time.Millisecond)).Scan(&ok); err != nil || ok != 1 {
			t.Fatal("bound UTC clock does not agree with Oracle")
		}
	})
}
