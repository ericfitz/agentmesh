//go:build store

package delivery_test

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Interleave 5,000 rows of a second channel so a walk by global seq does
// extra work. Both engines must put the cursor at the same sparse boundary.
func TestCatchup_SparseTail(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		a := fixture.NewAgent(t, env)
		w, noise := newWindowFor(t, env, a, 1), newWindowFor(t, env, a, 1)
		first := w.seq[0]
		const n = 5000
		fixture.GrowBacklog(t, env, a.ID, []delivery.Subscription{w.sub, noise.sub}, first, 2, 2*n)
		if ok, err := unsubscribe(ctx, db, a.ID, noise.sub.ChannelID); err != nil || !ok {
			t.Fatalf("unsubscribe extra channel: removed=%t err=%v", ok, err)
		}
		for _, count := range []int{10, 100} {
			// The sequence immediately before the retained tail is in the other channel.
			w.open(t, "recent", count, 0, first+2*int64(n-count)-1, first)
		}
	})
}
