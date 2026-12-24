//go:build store

package identities_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// A purge leaves a row that expired only just now, and takes an older one.
func TestJTI_PurgeKeepsJustExpired(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})
		p := env.DB.Dialect().Placeholder

		var id int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			a, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("pm"), Method: "client_secret_basic"})
			id = a.View.ID()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		dbNow, err := env.DB.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// "just" stays inside the margin for the next few seconds.
		for jti, exp := range map[string]time.Time{"just": dbNow, "old": dbNow.Add(-time.Minute)} {
			if _, err := env.DB.SQL().ExecContext(ctx,
				"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
				id, jti, exp); err != nil {
				t.Fatal(env.DB.Describe("seed jti", err))
			}
		}

		for {
			n, err := s.PurgeJTIs(ctx)
			if err != nil {
				t.Fatalf("PurgeJTIs: %v", err)
			}
			if n == 0 {
				break
			}
		}
		if just, old := countJTIs(t, env, id, "just"), countJTIs(t, env, id, "old"); just != 1 || old != 0 {
			t.Fatalf("after purge just=%d old=%d, want 1 and 0", just, old)
		}
	})
}
