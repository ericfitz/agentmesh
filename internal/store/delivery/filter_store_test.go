//go:build store

package delivery_test

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// The filter only allows naming a channel. Hand-out still requires read.
func TestFilter_ChannelVisibility(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 1)
		s := sessionStore(db, 100)
		settings := access.NewSettings(true, false)
		owner := fixture.NewAgent(t, env)
		visible := fixture.NewChannel(t, env, owner)
		hidden := fixture.NewChannel(t, env, owner, []access.Entry{}...)
		subscribed := r.subs[0].ChannelID
		if err := channels.SetACLForTest(ctx, db, subscribed, nil); err != nil {
			t.Fatal(err)
		}
		scoped := fixture.NewAgent(t, env, fixture.WithScope(fixture.NewScope(t, env, env.Unique("zone"))))
		local := fixture.NewChannel(t, env, scoped)
		principal, err := tokens.NewStore(db).Lookup(ctx, credential.Hash(scoped.Token))
		if err != nil {
			t.Fatal(err)
		}
		check := func(p access.Principal, want error, ids ...int64) {
			t.Helper()
			err := s.CheckFilter(ctx, db.SQL(), p, ids, settings)
			if !errors.Is(err, want) {
				t.Fatalf("filter size %d got %v, want %v", len(ids), err, want)
			}
		}
		check(r.caller, nil)
		check(r.caller, nil, subscribed, visible)
		check(r.caller, ports.ErrNotFound, visible, subscribed, hidden)
		check(principal, nil, local)
		check(principal, ports.ErrNotFound, visible)
		many := []int64{visible, subscribed}
		for len(many) < 100 {
			many = append(many, 9007199254740991-int64(len(many)))
		}
		check(r.caller, ports.ErrNotFound, many...)
	})
}
