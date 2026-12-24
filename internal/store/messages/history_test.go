package messages

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// ORDER BY seq alone can walk other channels on Postgres (#134) or sort
// all rows in a channel on Oracle (#147). Check the exact bounds on both engines.
func TestHistory_ChannelRanges(t *testing.T) {
	for _, tc := range []struct {
		name            string
		thread, bounded bool
		forward         bool
		pg, ora         string
	}{
		{"latest", false, false, false,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 ORDER BY m.channel_id DESC, m.seq DESC"},
		{"before", false, true, false,
			"m.channel_id >= $1 AND (m.channel_id, m.seq) < ($1, $2) ORDER BY m.channel_id DESC, m.seq DESC",
			"m.channel_id = :1 AND m.seq < :2 ORDER BY m.channel_id DESC, m.seq DESC"},
		{"after", false, true, true,
			"(m.channel_id, m.seq) > ($1, $2) AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 AND m.seq > :2 ORDER BY m.channel_id, m.seq"},
		{"lowest", false, false, true,
			"m.channel_id >= $1 AND m.channel_id <= $1 ORDER BY m.channel_id, m.seq",
			"m.channel_id = :1 ORDER BY m.channel_id, m.seq"},
		{"thread latest", true, false, false,
			"(m.channel_id, m.thread_root) >= ($1, $2) AND (m.channel_id, m.thread_root) <= ($1, $2) ORDER BY m.channel_id DESC, m.thread_root DESC, m.seq DESC",
			"m.channel_id = :1 AND m.thread_root = :2 ORDER BY m.channel_id DESC, m.thread_root DESC, m.seq DESC"},
		{"thread before", true, true, false,
			"(m.channel_id, m.thread_root) >= ($1, $2) AND (m.channel_id, m.thread_root, m.seq) < ($1, $2, $3) ORDER BY m.channel_id DESC, m.thread_root DESC, m.seq DESC",
			"m.channel_id = :1 AND m.thread_root = :2 AND m.seq < :3 ORDER BY m.channel_id DESC, m.thread_root DESC, m.seq DESC"},
		{"thread after", true, true, true,
			"(m.channel_id, m.thread_root, m.seq) > ($1, $2, $3) AND (m.channel_id, m.thread_root) <= ($1, $2) ORDER BY m.channel_id, m.thread_root, m.seq",
			"m.channel_id = :1 AND m.thread_root = :2 AND m.seq > :3 ORDER BY m.channel_id, m.thread_root, m.seq"},
	} {
		pgThread, oraThread, pgBound, oraBound := "", "", "", ""
		if tc.thread {
			pgThread, oraThread = "$2", ":2"
			if tc.bounded {
				pgBound, oraBound = "$3", ":3"
			}
		} else if tc.bounded {
			pgBound, oraBound = "$2", ":2"
		}
		where, order := historyBounds(dialect.Postgres, "$1", pgThread, pgBound, tc.forward)
		if got := where + order; got != tc.pg {
			t.Errorf("Postgres %s:\n got %s\nwant %s", tc.name, got, tc.pg)
		}
		where, order = historyBounds(dialect.Oracle, ":1", oraThread, oraBound, tc.forward)
		if got := where + order; got != tc.ora {
			t.Errorf("Oracle %s:\n got %s\nwant %s", tc.name, got, tc.ora)
		}
	}
}

func TestEffectiveSizeBytesAndPageFits(t *testing.T) {
	if got := EffectiveSizeBytes(0); got != MaxMessageSizeBytes {
		t.Fatalf("EffectiveSizeBytes(0) = %d, want %d", got, MaxMessageSizeBytes)
	}
	if got := EffectiveSizeBytes(-5); got != MaxMessageSizeBytes {
		t.Fatalf("EffectiveSizeBytes(-5) = %d, want %d", got, MaxMessageSizeBytes)
	}
	if got := EffectiveSizeBytes(math.MaxInt); got != MaxPageBytes {
		t.Fatalf("EffectiveSizeBytes(MaxInt) = %d, want %d", got, MaxPageBytes)
	}
	if got := EffectiveSizeBytes(65536); got != 65536 {
		t.Fatalf("EffectiveSizeBytes(65536) = %d, want 65536", got)
	}
	// First item always fits regardless of size.
	if !PageFits(0, MaxPageBytes+1, 0) {
		t.Fatal("first message did not fit")
	}
	// Exactly 16 x 65536 bytes fits (1 MiB); 17th does not.
	if !PageFits(15*65536, 65536, 15) {
		t.Fatal("16th 64 KiB message should fit exactly")
	}
	if PageFits(16*65536, 65536, 16) {
		t.Fatal("17th 64 KiB message should not fit")
	}
	// 15 x 65537 bytes fits; 16th does not.
	if !PageFits(14*65537, 65537, 14) {
		t.Fatal("15th 65537-byte message should fit")
	}
	if PageFits(15*65537, 65537, 15) {
		t.Fatal("16th 65537-byte message should not fit")
	}
}

func TestSelectHistoryPage(t *testing.T) {
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mk := func(seq, sender int64, offset time.Duration, size int) scanRow {
		return scanRow{seq: seq, senderID: sender, createdAt: base.Add(offset), sizeBytes: size}
	}
	wantNext := func(t *testing.T, got *int64, want int64) {
		t.Helper()
		if got == nil || *got != want {
			t.Fatalf("nextSeq = %v, want %d", got, want)
		}
	}

	t.Run("empty window", func(t *testing.T) {
		seqs, more, next, err := selectHistoryPage(nil, HistoryQuery{ChannelID: 1, Limit: 50}, 50)
		if err != nil || len(seqs) != 0 || more || next != nil {
			t.Fatalf("got seqs=%v more=%v next=%v err=%v", seqs, more, next, err)
		}
	})

	t.Run("first row 1 MiB then second row", func(t *testing.T) {
		rows := []scanRow{mk(20, 1, 0, MaxPageBytes), mk(19, 1, 0, 1)}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 10}, 10)
		if err != nil || !slices.Equal(seqs, []int64{20}) || !more {
			t.Fatalf("got seqs=%v more=%v err=%v", seqs, more, err)
		}
		wantNext(t, next, 20)
	})

	t.Run("page-size break at window last row", func(t *testing.T) {
		sender := int64(7)
		rows := []scanRow{mk(30, 7, 0, 10), mk(29, 7, 0, 10), mk(28, 7, 0, 10)}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 2, SenderID: &sender}, 3)
		if err != nil || !slices.Equal(seqs, []int64{30, 29}) || !more {
			t.Fatalf("got seqs=%v more=%v err=%v", seqs, more, err)
		}
		wantNext(t, next, 29)
	})

	t.Run("byte break at window last row past non-match", func(t *testing.T) {
		sender := int64(7)
		rows := []scanRow{mk(30, 7, 0, 600<<10), mk(29, 99, 0, 10), mk(28, 7, 0, 600<<10)}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 10, SenderID: &sender}, 3)
		if err != nil || !slices.Equal(seqs, []int64{30}) || !more {
			t.Fatalf("got seqs=%v more=%v err=%v", seqs, more, err)
		}
		// Cursor advances past non-matching row 29 so next page starts directly at 28.
		wantNext(t, next, 29)
	})

	t.Run("lookahead at budget+1 never moves cursor", func(t *testing.T) {
		sender := int64(7)
		// budget=3: rows 0..2 are non-matches, row 3 (index 3 = budget) is a match.
		rows := []scanRow{mk(100, 99, 0, 10), mk(99, 99, 0, 10), mk(98, 99, 0, 10), mk(97, 7, 0, 10)}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 50, SenderID: &sender}, 3)
		if err != nil || len(seqs) != 0 || !more {
			t.Fatalf("got seqs=%v more=%v err=%v", seqs, more, err)
		}
		// Must point at row[2] (98), NOT row[3] (97), so next page sees 97.
		wantNext(t, next, 98)
	})

	t.Run("non-positive size_bytes fails closed", func(t *testing.T) {
		// 11 rows with corrupt size_bytes=0 each count as MaxMessageSizeBytes (~98 KiB),
		// so 10 fit (~982 KiB) and the 11th triggers the 1 MiB break.
		rows := make([]scanRow, 12)
		for i := range rows {
			rows[i] = mk(int64(100-i), 1, 0, 0)
		}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 50}, 50)
		if err != nil || len(seqs) != 10 || !more {
			t.Fatalf("got len=%d more=%v err=%v, want 10 and more=true", len(seqs), more, err)
		}
		wantNext(t, next, 91)
	})

	t.Run("since/until non-monotonic created_at does not stop early", func(t *testing.T) {
		since := base
		until := base.Add(10 * time.Millisecond)
		// Descending seqs where seq 99 has an earlier timestamp than since, but seq 98 is in range.
		rows := []scanRow{
			mk(100, 1, 11*time.Millisecond, 10), // 1 ms after until -> excluded
			mk(99, 1, -1*time.Millisecond, 10),  // 1 ms before since -> excluded, must NOT stop scan
			mk(98, 1, 0, 10),                    // == since -> included
			mk(97, 1, 10*time.Millisecond, 10),  // == until -> included
		}
		seqs, more, next, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 50, Since: &since, Until: &until}, 50)
		if err != nil || !slices.Equal(seqs, []int64{98, 97}) || more || next != nil {
			t.Fatalf("got seqs=%v more=%v next=%v err=%v", seqs, more, next, err)
		}
	})

	t.Run("nil lastExamined invariant guard", func(t *testing.T) {
		rows := []scanRow{mk(10, 1, 0, 10)}
		if _, _, _, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 0}, 1); err == nil {
			t.Fatal("expected error when breaking before examining any row")
		}
		if _, _, _, err := selectHistoryPage(rows, HistoryQuery{ChannelID: 1, Limit: 1}, 0); err == nil {
			t.Fatal("expected error when budget=0 leaves lookahead with no row examined")
		}
	})
}

func TestHistory_Phase1LimitSplit(t *testing.T) {
	sender := int64(7)
	filtered := HistoryQuery{ChannelID: 1, Limit: 20, SenderID: &sender}
	unfiltered := HistoryQuery{ChannelID: 1, Limit: 20}

	oraFiltered, oraQ, oraBudget := historyPhase1Query(ora.Dialect{}, filtered)
	if oraBudget != MaxScan {
		t.Fatalf("oracle filtered budget = %d, want %d", oraBudget, MaxScan)
	}
	if !strings.Contains(oraFiltered, "FETCH FIRST 1001 ROWS ONLY") {
		t.Fatalf("oracle filtered SQL missing literal 1001 stopkey: %s", oraFiltered)
	}
	if len(oraQ.Args) != 1 {
		t.Fatalf("oracle filtered args = %d, want 1 (channel only)", len(oraQ.Args))
	}

	pgFiltered, pgQ, pgBudget := historyPhase1Query(pg.Dialect{}, filtered)
	if pgBudget != MaxScan {
		t.Fatalf("postgres filtered budget = %d, want %d", pgBudget, MaxScan)
	}
	if strings.Contains(pgFiltered, "LIMIT 1001") {
		t.Fatalf("postgres filtered SQL must not emit literal LIMIT 1001: %s", pgFiltered)
	}
	if !strings.Contains(pgFiltered, "LIMIT $2") || len(pgQ.Args) != 2 || pgQ.Args[1] != MaxScan+1 {
		t.Fatalf("postgres filtered SQL/args = %q / %v, want bound LIMIT $2 = %d", pgFiltered, pgQ.Args, MaxScan+1)
	}

	oraUnf, _, _ := historyPhase1Query(ora.Dialect{}, unfiltered)
	if strings.Contains(oraUnf, "1001") || !strings.Contains(oraUnf, "FETCH FIRST :2 ROWS ONLY") {
		t.Fatalf("oracle unfiltered SQL = %q, want bound FETCH FIRST :2 ROWS ONLY", oraUnf)
	}
	pgUnf, _, _ := historyPhase1Query(pg.Dialect{}, unfiltered)
	if strings.Contains(pgUnf, "1001") || !strings.Contains(pgUnf, "LIMIT $2") {
		t.Fatalf("postgres unfiltered SQL = %q, want bound LIMIT $2", pgUnf)
	}
}

func TestHistory_RejectsBothCursors(t *testing.T) {
	before, after := int64(10), int64(5)
	_, err := (&Store{}).History(context.Background(), nil, HistoryQuery{
		ChannelID: 1,
		Limit:     10,
		Before:    &before,
		After:     &after,
	})
	if !errors.Is(err, ErrBadQuery) {
		t.Fatalf("History(before+after) err = %v, want ErrBadQuery", err)
	}
}

func TestPadded(t *testing.T) {
	for n, want := range map[int]int{1: 8, 8: 8, 9: 16, 16: 16, 17: 32, 200: 256, 500: 512} {
		in := make([]int64, n)
		for i := range in {
			in[i] = int64(i + 1)
		}
		got := padded(in)
		if len(got) != want {
			t.Errorf("padded(%d) has %d values, want %d", n, len(got), want)
		}
		for i, v := range got {
			if i < n && v != in[i] || i >= n && v != in[n-1] {
				t.Fatalf("padded(%d)[%d] = %d", n, i, v)
			}
		}
	}
}
