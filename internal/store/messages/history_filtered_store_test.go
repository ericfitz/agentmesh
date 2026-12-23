//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// historyTrace records the first statement History sends: the Phase 1
// metadata read.
type historyTrace struct {
	dialect.Queryer
	stmt string
}

func (r *historyTrace) QueryContext(ctx context.Context, s string, args ...any) (*sql.Rows, error) {
	if r.stmt == "" {
		r.stmt = s
	}
	return r.Queryer.QueryContext(ctx, s, args...)
}

// The worst filtered history pages: 1,001 examined with 0 matched, and 1,001
// examined with a full 1 MiB second phase, both report older items.
func TestHistory_FilteredPages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		other, target := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		chEmpty := fixture.NewChannel(t, env, other)
		seedBudgetChannel(t, env, chEmpty, other, target, messages.MaxScan+50)

		// Channel with 16 x 64 KiB matching messages at the tail of a 1,000-row
		// window (preceded by 984 non-matching rows in descending order) so a
		// filtered page examines 1,001 rows AND fetches a full 1 MiB in Phase 2.
		chFull := fixture.NewChannel(t, env, other)
		body64k := strings.Repeat("b", store.MaxTextBytes)
		vTarget := view(t, env, target)
		// Send 18 matching 64 KiB messages first (oldest), then 984 non-matching messages.
		for range 18 {
			_, err := appendOn(ctx, env.DB, messages.NewMessage{ChannelID: chFull, Sender: vTarget, Content: body64k}, nil)
			check(t, err)
		}
		seedBudgetChannel(t, env, chFull, other, target, 984)

		db := env.DB
		ms := messages.NewStore(db)
		page := func(label string, q messages.HistoryQuery, wantItems int, wantMore bool) {
			t.Helper()
			pg, err := ms.History(ctx, db.SQL(), q)
			check(t, err)
			if len(pg.Items) != wantItems || pg.HasOlder == nil || *pg.HasOlder != wantMore {
				t.Fatalf("%s: got items=%d has_older=%v, want %d and %v", label, len(pg.Items), pg.HasOlder, wantItems, wantMore)
			}
		}
		page("1001_examined_0_matched", messages.HistoryQuery{ChannelID: chEmpty, Limit: 50, SenderID: &target.ID}, 0, true)
		page("1001_examined_1MiB_phase2", messages.HistoryQuery{ChannelID: chFull, Limit: 200, SenderID: &target.ID}, 16, true)
	})
}
