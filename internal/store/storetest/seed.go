package storetest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// SeedIdentity inserts an identity named name through the runtime store and
// returns its id. Use env.Unique for name: identities are not cleaned up
// within a run.
func SeedIdentity(t *testing.T, env *Env, name string, kind access.Kind, admin bool) int64 {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	ctx := context.WithoutCancel(t.Context())
	var id int64
	err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = d.InsertReturningID(ctx, tx,
			"INSERT INTO identities (name, kind, admin, created_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+d.Now()+")",
			name, string(kind), d.Bool(admin))
		return err
	})
	if err != nil {
		t.Fatal(env.DB.Describe("storetest: seed identity", err))
	}
	return id
}

// SeedToken stores a new token of lifetime for identityID and returns it raw.
func SeedToken(t *testing.T, env *Env, identityID int64, lifetime time.Duration) string {
	t.Helper()
	raw, hash, err := credential.New(credential.ServerToken)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithoutCancel(t.Context())
	s := tokens.NewStore(env.DB)
	err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
		_, _, err := s.Insert(ctx, tx, identityID, hash, lifetime)
		return err
	})
	if err != nil {
		t.Fatal(env.DB.Describe("storetest: seed token", err))
	}
	return raw.Reveal()
}
