package messages

import (
	"testing"
)

// Equality on channel_id plus ORDER BY seq can walk msg_pk across unrelated
// channels (#134). Check both keys even on fixtures too small to exhibit it.
func TestHistory_ChannelRanges(t *testing.T) {
	for _, tc := range []struct {
		name             string
		forward, bounded bool
		pg, simple       string
	}{
		{"latest", false, false,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 ORDER BY m.seq DESC"},
		{"before", false, true,
			"m.channel_id >= $1 AND (m.channel_id, m.seq) < ($1, $2) ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 AND m.seq < :2 ORDER BY m.seq DESC"},
		{"after", true, true,
			"(m.channel_id, m.seq) > ($1, $2) AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 AND m.seq > :2 ORDER BY m.seq ASC"},
		{"lowest", true, false,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 ORDER BY m.seq"},
	} {
		pg, simple := "", ""
		if tc.bounded {
			pg, simple = "$2", ":2"
		}
		where, order := historyRange(true, "$1", pg, tc.forward)
		if got := where + order; got != tc.pg {
			t.Errorf("Postgres %s: got %s, want %s", tc.name, got, tc.pg)
		}
		where, order = historyRange(false, ":1", simple, tc.forward)
		if got := where + order; got != tc.simple {
			t.Errorf("Simple range %s: got %s, want %s", tc.name, got, tc.simple)
		}
	}
}
