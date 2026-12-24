//go:build store

package tokens_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestStore_View(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := tokens.NewStore(env.DB)
		ag := fixture.NewAgent(t, env)

		// Malformed hash returns zero view without error.
		if v, err := s.View(ctx, env.DB.SQL(), "not-a-hex-hash"); err != nil || v.Found() {
			t.Fatalf("View(malformed) = (%+v, %v), want not found", v, err)
		}

		// Unknown well-formed hash returns zero view without error.
		_, unknownHash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		if v, err := s.View(ctx, env.DB.SQL(), unknownHash); err != nil || v.Found() {
			t.Fatalf("View(unknown) = (%+v, %v), want not found", v, err)
		}

		// Unexpired token of the server identity returns Found=false.
		var serverID int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT id FROM identities WHERE kind = 'server'").Scan(&serverID); err != nil {
			t.Fatal(err)
		}
		_, serverHash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		// Insert refuses the server identity, so the row is written directly.
		sd := env.DB.Dialect()
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO server_tokens (identity_id, token_hash, created_at, expires_at) VALUES ("+ //nolint:gosec // dialect text and placeholders only; values are bound
				sd.Placeholder(1)+", "+sd.Placeholder(2)+", "+sd.Now()+", "+sd.NowPlusMillis(sd.Placeholder(3))+")",
			serverID, serverHash, int64(3600000)); err != nil {
			t.Fatal(err)
		}
		if v, err := s.View(ctx, env.DB.SQL(), serverHash); err != nil || v.Found() {
			t.Fatalf("View(server identity) = (%+v, %v), want not found", v, err)
		}

		// Live unexpired token returns Found=true and IdentityID.
		_, liveHash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		var tokID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			var ierr error
			tokID, _, ierr = s.Insert(ctx, tx, ag.ID, liveHash, time.Hour)
			return ierr
		}); err != nil {
			t.Fatal(err)
		}
		v, err := s.View(ctx, env.DB.SQL(), liveHash)
		if err != nil || !v.Found() || v.IdentityID() != ag.ID {
			t.Fatalf("View(live) = (%+v, %v), want found identity %d", v, err, ag.ID)
		}

		// Expire the token on the DB clock -> View returns Found=false.
		d := env.DB.Dialect()
		p := d.Placeholder
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE server_tokens SET expires_at = "+d.NowPlusMillis(p(1))+" WHERE id = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
			int64(-5000), tokID); err != nil {
			t.Fatal(err)
		}
		if v, err := s.View(ctx, env.DB.SQL(), liveHash); err != nil || v.Found() {
			t.Fatalf("View(expired) = (%+v, %v), want not found", v, err)
		}

		// Unexpired token of a retired identity returns Found=false.
		retired := fixture.NewAgent(t, env)
		_, retHash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, _, ierr := s.Insert(ctx, tx, retired.ID, retHash, time.Hour)
			return ierr
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.DB.SQL().ExecContext(ctx,
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
			retired.ID); err != nil {
			t.Fatal(err)
		}
		if v, err := s.View(ctx, env.DB.SQL(), retHash); err != nil || v.Found() {
			t.Fatalf("View(retired identity) = (%+v, %v), want not found", v, err)
		}
	})
}
