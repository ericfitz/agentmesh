package delivery

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// A limit alone can still walk the global message primary key past a large
// unrelated backlog. Check the seek and order for both ends of the window.
// Runtime cost estimates depend on the fixture and the server statistics.
func TestCatchup_ChannelRanges(t *testing.T) {
	first, tail := catchupReads(dialect.Postgres)
	for _, q := range []string{first, tail} {
		if !strings.Contains(q, "(m.channel_id,m.seq)>(s.channel_id,COALESCE(s.acked_seq,s.start_seq))") ||
			!strings.Contains(q, "m.channel_id<=s.channel_id") {
			t.Errorf("missing a channel bound: %s", q)
		}
	}
	if !strings.Contains(first, "ORDER BY m.channel_id,m.seq LIMIT 1") ||
		!strings.Contains(tail, "ORDER BY m.channel_id DESC,m.seq DESC") {
		t.Errorf("seek order does not match the channel index: %s / %s", first, tail)
	}
	first, tail = catchupReads(dialect.Oracle)
	if !strings.Contains(first, "MIN(m.seq)") || !strings.Contains(tail, "ORDER BY m.channel_id DESC,m.seq DESC") {
		t.Errorf("Oracle requires its min and descending range: %s / %s", first, tail)
	}
}
