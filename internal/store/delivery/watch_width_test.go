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

// Receive has a special width for 100 subscriptions plus the inbox.
// Watch groups count sessions and use only 10, 100 and 1,000.
func TestWatchStatementWidths(t *testing.T) {
	for _, d := range []dialect.Dialect{pg.Dialect{}, ora.Dialect{}} {
		for _, tc := range []struct{ size, expected int }{
			{1, 10}, {10, 10}, {11, 100}, {100, 100}, {101, 1000}, {102, 1000}, {1000, 1000},
		} {
			ids := make([]int64, tc.size)
			queries := make([]WatchQuery, tc.size)
			for i := range ids {
				ids[i] = int64(i) + 1
				queries[i] = WatchQuery{SessionID: ids[i], After: &ids[i]}
			}
			q := receiveQuery{dialect.Binder{D: d}}
			q.watchIDs(ids)
			if got := len(q.Args); got != tc.expected || q.Args[got-1] != ids[tc.size-1] {
				t.Errorf("%s %d sessions: %d binds, want %d with final id repeated", d.Engine(), tc.size, got, tc.expected)
			}
			q.Args = nil
			q.watchFloor(queries)
			if got := len(q.Args); got != 2*tc.expected || q.Args[got-1] != ids[tc.size-1] || q.Args[got-2] != ids[tc.size-1] {
				t.Errorf("%s %d floors: %d binds, want %d repeating the last pair", d.Engine(), tc.size, got, 2*tc.expected)
			}
			if tc.size == 101 {
				q.Args = nil
				q.ids(ids)
				if len(q.Args) != 101 {
					t.Errorf("%s receive now binds %d ids, want 101", d.Engine(), len(q.Args))
				}
			}
		}
	}
}

// The sizes of the session and channel lists vary independently. Bound
// the number of prepared statement texts even with mixed-width lists.
func TestWatchEventWidths(t *testing.T) {
	for _, d := range []dialect.Dialect{pg.Dialect{}, ora.Dialect{}} {
		texts := map[string]bool{}
		for _, width := range []int{10, 100, 1000} {
			ids := make([]int64, width)
			queries := make([]WatchQuery, width)
			for i := range ids {
				ids[i] = int64(i) + 1
				queries[i] = WatchQuery{SessionID: ids[i], After: &ids[i]}
			}
			for _, channels := range []int{10, 100, 1000} {
				changed := make([]int64, channels)
				for i := range changed {
					changed[i] = int64(i) + 10
				}
				var full string
				for _, n := range []int{channels, channels/10 + 1} {
					q := receiveQuery{dialect.Binder{D: d}}
					sql := q.watchStatement(queries, ids, changed[:n], true)
					if full != "" && sql != full {
						t.Fatalf("%s: probe text changed within width %d", d.Engine(), channels)
					}
					full = sql
					want := 3*width + channels + 3 // (id,after), id, changed, clock, two bools
					if len(q.Args) != want || q.Args[want-3] != changed[n-1] {
						t.Fatalf("%s: %d sessions, %d channels, %d binds, want %d with final channel repeated", d.Engine(), width, n, len(q.Args), want)
					}
					if strings.Contains(sql, "/*+ MATERIALIZE */") != (d.Engine() == dialect.Oracle) {
						t.Fatalf("%s: wrong session materialization", d.Engine())
					}
					texts[sql] = true
				}
			}
		}
		if len(texts) != 9 {
			t.Errorf("%s: got %d event statements, want 9", d.Engine(), len(texts))
		}
	}
}
