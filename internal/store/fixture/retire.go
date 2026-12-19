//go:build store || apitest

package fixture

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// AssertRetiredClean verifies from db (pass a fresh pool or peer store) that
// identity id is retired with admin cleared, has no valid credential, no
// unrevoked registration tokens, zero server_tokens rows, and no unspent
// unrevoked bound enrollment tokens.
func AssertRetiredClean(t *testing.T, db *store.DB, id int64, name string) {
	t.Helper()
	ctx := t.Context()
	p := db.Dialect().Placeholder
	s := identities.NewStore(db, identities.Seams{})
	rec, err := s.RecordByID(ctx, db.SQL(), id)
	if err != nil || !rec.View.Retired() || rec.View.Admin() || rec.RetiredAt == nil {
		t.Fatalf("identity not cleanly retired: rec=%+v err=%v", rec, err)
	}
	if _, err := s.ValidCredential(ctx, db.SQL(), id); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("live credential survived retire: %v", err)
	}
	var liveCred int
	if err := db.SQL().QueryRowContext(ctx,
		"SELECT count(*) FROM credentials WHERE identity_id = "+p(1)+" AND (revoked_at IS NULL OR live_identity_id IS NOT NULL)",
		id).Scan(&liveCred); err != nil || liveCred != 0 {
		t.Fatalf("live credentials after retire = %d (err=%v), want 0", liveCred, err)
	}
	var liveReg int
	if err := db.SQL().QueryRowContext(ctx,
		"SELECT count(*) FROM reg_tokens WHERE identity_id = "+p(1)+" AND (revoked_at IS NULL OR live_identity_id IS NOT NULL OR grace_until IS NOT NULL)",
		id).Scan(&liveReg); err != nil || liveReg != 0 {
		t.Fatalf("live reg tokens after retire = %d (err=%v), want 0", liveReg, err)
	}
	var srvTokens int
	if err := db.SQL().QueryRowContext(ctx,
		"SELECT count(*) FROM server_tokens WHERE identity_id = "+p(1),
		id).Scan(&srvTokens); err != nil || srvTokens != 0 {
		t.Fatalf("server_tokens rows after retire = %d (err=%v), want 0", srvTokens, err)
	}
	var unspent int
	if err := db.SQL().QueryRowContext(ctx,
		"SELECT count(*) FROM enroll_tokens WHERE (identity_id = "+p(1)+" OR identity_name = "+p(2)+") AND uses_left > 0 AND revoked_at IS NULL",
		id, name).Scan(&unspent); err != nil || unspent != 0 {
		t.Fatalf("unspent bound enroll tokens after retire = %d (err=%v), want 0", unspent, err)
	}
}
