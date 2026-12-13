//go:build store

package fixture_test

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func TestFixture_NewAgent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		p := env.DB.Dialect().Placeholder
		tokStore := tokens.NewStore(env.DB)

		// Plain agent: token authenticates and inbox matches channels row.
		a := fixture.NewAgent(t, env)
		pr, err := tokStore.Lookup(ctx, tokens.Hash(a.Token))
		if err != nil {
			t.Fatalf("Lookup plain agent token: %v", err)
		}
		if _, scoped := pr.ScopeID(); pr.IdentityID() != a.ID || pr.Name() != a.Name || pr.Kind() != access.Agent || pr.Admin() || scoped {
			t.Fatalf("plain principal = %+v, unexpected fields", pr)
		}
		if a.InboxID <= 0 {
			t.Fatalf("InboxID = %d, want > 0", a.InboxID)
		}
		var chName string
		var ownerID int64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT name, owner_id FROM channels WHERE id = "+p(1), a.InboxID).Scan(&chName, &ownerID); err != nil {
			t.Fatalf("read inbox: %v", env.DB.Describe("read inbox", err))
		}
		if chName != "dm/"+a.Name || ownerID != a.ID {
			t.Fatalf("inbox = (%q, owner=%d), want (dm/%s, %d)", chName, ownerID, a.Name, a.ID)
		}

		// WithAdmin + WithName: Admin true and admin_refs row present.
		admName := env.Unique("fadm")
		adm := fixture.NewAgent(t, env, fixture.WithAdmin(), fixture.WithName(admName))
		prAdm, err := tokStore.Lookup(ctx, tokens.Hash(adm.Token))
		if err != nil {
			t.Fatalf("Lookup admin token: %v", err)
		}
		if !prAdm.Admin() || prAdm.Name() != admName {
			t.Fatalf("admin principal = %+v, want Admin=true Name=%q", prAdm, admName)
		}
		var refs int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), adm.ID).Scan(&refs); err != nil || refs != 1 {
			t.Fatalf("admin_refs count = %d (err %v), want 1", refs, err)
		}

		// WithScope: principal and inbox carry scope id.
		scopeID := fixture.NewScope(t, env, env.Unique("fsc"))
		sc := fixture.NewAgent(t, env, fixture.WithScope(scopeID))
		prSc, err := tokStore.Lookup(ctx, tokens.Hash(sc.Token))
		if err != nil {
			t.Fatalf("Lookup scoped token: %v", err)
		}
		if got, ok := prSc.ScopeID(); !ok || got != scopeID {
			t.Fatalf("scoped principal ScopeID = %v, %v, want %d", got, ok, scopeID)
		}
		var inboxScope int64
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT scope_id FROM channels WHERE id = "+p(1), sc.InboxID).Scan(&inboxScope); err != nil || inboxScope != scopeID {
			t.Fatalf("scoped inbox scope_id = %d (err %v), want %d", inboxScope, err, scopeID)
		}
	})
}
