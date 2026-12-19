package dialect_test

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

func TestSessionChildHints(t *testing.T) {
	cases := [...]struct{ table, hint string }{
		dialect.SessionCursors:       {"cursors", "/*+ INDEX_RS_ASC(cursors curs_pk) */ "},
		dialect.SessionBatchItems:    {"batch_items", "/*+ INDEX_RS_ASC(batch_items bitm_pk) */ "},
		dialect.SessionBatchChannels: {"batch_channels", "/*+ INDEX_RS_ASC(batch_channels bchn_pk) */ "},
	}
	if len(cases) != int(dialect.SessionChildCount) {
		t.Fatal("cover every session child")
	}
	for _, d := range []dialect.Dialect{ora.Dialect{}, pg.Dialect{}} {
		t.Run(string(d.Engine()), func(t *testing.T) {
			for child := range dialect.SessionChildCount {
				tc := cases[child]
				want := tc.hint
				if d.Engine() == dialect.Postgres {
					want = ""
				}
				if got := d.SessionChildHint(child); got != want || child.Table() != tc.table {
					t.Errorf("child %d: table %q hint %q, want %q %q", child, child.Table(), got, tc.table, want)
				}
			}
		})
	}
	for name, fn := range map[string]func(dialect.SessionChild) string{
		"table":         dialect.SessionChild.Table,
		"oracle hint":   ora.Dialect{}.SessionChildHint,
		"postgres hint": pg.Dialect{}.SessionChildHint,
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("accepted an unknown session child")
				}
			}()
			_ = fn(dialect.SessionChildCount)
		})
	}
}
