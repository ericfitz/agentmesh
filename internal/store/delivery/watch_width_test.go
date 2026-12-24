package delivery

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

func TestWatchLimitSQL(t *testing.T) {
	for _, d := range []dialect.Dialect{pg.Dialect{}, ora.Dialect{}} {
		q := receiveQuery{dialect.Binder{D: d}}
		for _, tc := range []struct {
			detect bool
			limit  string
		}{{true, "1"}, {false, "100"}} {
			sql := q.watchCount(tc.detect)
			if !strings.HasSuffix(sql, " FETCH FIRST "+tc.limit+" ROWS ONLY") || len(q.Args) != 0 {
				t.Fatalf("%s expected a fixed %s-row limit on the watch read", d.Engine(), tc.limit)
			}
		}
	}
}
