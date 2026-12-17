package messages

import (
	"testing"
)

// ORDER BY seq alone can walk other channels on Postgres (#134) or sort
// all rows in a channel on Oracle. Check the exact bounds on both engines.
func TestHistory_ChannelRanges(t *testing.T) {
	for _, tc := range []struct {
		name             string
		forward, bounded bool
		pg, ora, sender  string
	}{
		{"latest", false, false,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = $1 ORDER BY m.seq DESC"},
		{"before", false, true,
			"m.channel_id >= $1 AND (m.channel_id, m.seq) < ($1, $2) ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 AND m.seq < :2 ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = $1 AND m.seq < $2 ORDER BY m.seq DESC"},
		{"after", true, true,
			"(m.channel_id, m.seq) > ($1, $2) AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 AND m.seq > :2 ORDER BY m.channel_id, m.seq",
			"m.channel_id = $1 AND m.seq > $2 ORDER BY m.seq ASC"},
		{"lowest", true, false,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 ORDER BY m.channel_id, m.seq",
			""},
	} {
		pg, ora := "", ""
		if tc.bounded {
			pg, ora = "$2", ":2"
		}
		where, order := pgChannel.bounds("$1", pg, tc.forward)
		if got := where + order; got != tc.pg {
			t.Errorf("Postgres %s: got %s, want %s", tc.name, got, tc.pg)
		}
		if tc.sender != "" {
			where, order = fixedSender.bounds("$1", pg, tc.forward)
			if got := where + order; got != tc.sender {
				t.Errorf("Fixed sender %s: got %s, want %s", tc.name, got, tc.sender)
			}
		}
		where, order = oraChannel.bounds(":1", ora, tc.forward)
		if got := where + order; got != tc.ora {
			t.Errorf("Oracle %s: got %s, want %s", tc.name, got, tc.ora)
		}
	}
}
