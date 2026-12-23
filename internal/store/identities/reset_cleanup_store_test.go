//go:build store

package identities_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// A failing or missing session-cleanup seam fails the whole reset: the
// credentials and server tokens stay valid and no reset token exists.
func TestRule_identity_52_ResetCleanupFailureRollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		d := db.Dialect()
		p := d.Placeholder(1)
		boom := errors.New("cleanup failed")
		base := newStore(db, true)
		var agent identities.CreatedAgent
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			agent, err = base.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("rb"), Method: "client_secret_basic", RegToken: true})
			if err != nil {
				return err
			}
			_, hash, err := credential.New(credential.ServerToken)
			if err != nil {
				return err
			}
			_, _, err = tokens.NewStore(db).Insert(ctx, tx, agent.View.ID(), hash, time.Hour)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		id := agent.View.ID()
		count := func(q string, extra ...any) int {
			t.Helper()
			var n int
			if err := db.SQL().QueryRowContext(ctx, q, append([]any{id}, extra...)...).Scan(&n); err != nil {
				t.Fatal(db.Describe("test: count", err))
			}
			return n
		}
		for name, seam := range map[string]*portstest.Reset{"error": {Err: boom}, "nil": nil} {
			seams := identities.Seams{}
			if seam != nil {
				seams.Reset = seam
			}
			s := identities.NewStore(db, seams)
			err := db.InTx(ctx, func(tx *sql.Tx) error {
				v, err := idrow.LockLive(ctx, tx, d, id)
				if err != nil {
					return err
				}
				_, _, err = s.ResetCredential(ctx, tx, v)
				return err
			})
			if err == nil || (name == "error" && !errors.Is(err, boom)) {
				t.Fatalf("%s seam: ResetCredential returned %v", name, err)
			}
			if count("SELECT COUNT(*) FROM credentials WHERE live_identity_id="+p) != 1 ||
				count("SELECT COUNT(*) FROM reg_tokens WHERE live_identity_id="+p) != 1 ||
				count("SELECT COUNT(*) FROM server_tokens WHERE identity_id="+p) != 1 ||
				count("SELECT COUNT(*) FROM enroll_tokens WHERE identity_id="+p+" AND replaces="+d.Placeholder(2), d.Bool(true)) != 0 {
				t.Fatalf("%s seam: reset left changes behind", name)
			}
		}
	})
}
