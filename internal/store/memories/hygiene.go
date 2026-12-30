package memories

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Serves, feedback and pruning (memory-30, -31, -40, -42) change memory heads
// only: no revision, no message and no counter.

// ErrNothingToClear is Restore's refusal of a memory that does not have the
// mark it would clear.
var ErrNothingToClear = errors.New("memories: nothing to restore or clear")

// unflag clears the flag alone.
const unflag = "flagged_at = NULL, flagged_served = NULL"

// serveWait bounds Serve: the answer it follows is already built. On Oracle a
// blocked serve can hold that answer about 2.5 s.
// shortcut: a serve whose row stays locked past the wait is logged and not
// counted (memory-30, memory-32); queue it for maintenance if counts that
// drive pruning prove short.
const serveWait = time.Second

// Verdict is one memory of a feedback call: incorrect, else used.
type Verdict struct {
	Memory    int64
	Incorrect bool
}

// Feedback counts each memory marked used once and flags each marked
// incorrect; a flag already set keeps its time and count. When a memory is gone
// it returns ports.ErrNotFound, and the caller rolls back.
func (s *Store) Feedback(ctx context.Context, tx *sql.Tx, vs []Verdict) error {
	var used, incorrect []int64
	for _, v := range vs {
		if v.Incorrect {
			incorrect = append(incorrect, v.Memory)
		} else {
			used = append(used, v.Memory)
		}
	}
	now := s.db.Dialect().Now()
	// The flags go first, so that a used in the same call is one since the flag.
	for _, u := range []struct {
		set string
		ids []int64
	}{
		{"flagged_at = COALESCE(flagged_at, " + now + "), flagged_served = COALESCE(flagged_served, served_count)", incorrect},
		{"used_count = used_count + 1, used_at = " + now + ", accessed_at = " + now, used},
	} {
		slices.Sort(u.ids)
		ids := slices.Compact(u.ids)
		n, err := s.updateEach(ctx, tx, "memories: feedback", u.set, ids)
		if err != nil {
			return err
		}
		if n != len(ids) {
			return ports.ErrNotFound
		}
	}
	return nil
}

// Places returns the channel of each live memory in ids whose channel p may
// read (according to channels.Condition). With hidePruned a pruned one is left
// out. ids is not empty.
func (s *Store) Places(ctx context.Context, q dialect.Queryer, p access.Principal, settings access.Settings, ids []int64, hidePruned bool) (map[int64]int64, error) {
	out := map[int64]int64{}
	d := s.db.Dialect()
	b := &dialect.Binder{D: d}
	// The values are bound in the order of the text.
	stmt := "SELECT m.id, m.channel_id FROM memories m JOIN " + channels.LiveView(b) + " v ON v.id = m.channel_id WHERE m.id IN " + b.In(ids)
	if hidePruned {
		stmt += " AND m.pruned = " + b.Bind(d.Bool(false))
	}
	stmt += " AND " + channels.Condition(b, p, settings, true)
	rows, err := q.QueryContext(ctx, stmt, b.Args...)
	if err != nil {
		return nil, s.db.Describe("memories: places", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var memory, channel int64
		if err := rows.Scan(&memory, &channel); err != nil {
			return nil, s.db.Describe("memories: places", err)
		}
		out[memory] = channel
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("memories: places", err)
	}
	return out, nil
}

// Serve counts one serve of each memory. It runs when ctx has ended too, and
// gives up after serveWait (on Oracle a blocked one can hold the answer about
// 2.5 s).
func (s *Store) Serve(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveWait)
	defer cancel()
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		_, err := s.updateEach(ctx, tx, "memories: serve", "served_count = served_count + 1, accessed_at = "+s.db.Dialect().Now(), ids)
		return err
	})
}

// updateEach sets set on the heads named and returns how many there were. With
// no id it runs nothing: Feedback may have none of one verdict.
func (s *Store) updateEach(ctx context.Context, tx *sql.Tx, op, set string, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	b := &dialect.Binder{D: s.db.Dialect()}
	return s.update(ctx, tx, op, "UPDATE memories SET "+set+" WHERE id IN "+b.In(ids), b.Args)
}

// update runs stmt and returns the number of rows it changed.
func (s *Store) update(ctx context.Context, tx *sql.Tx, op, stmt string, args []any) (int, error) {
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, s.db.Describe(op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.db.Describe(op, err)
	}
	return int(n), nil
}

// cleared sets what an edit and a restore share: no flag, and a grace period
// that starts now (memory-04, memory-42).
func (s *Store) cleared() string {
	return unflag + ", grace_served = served_count, grace_start = " + s.db.Dialect().Now()
}

// Restore with pruned restores the memory: it clears the pruned mark and the
// flag, restarts the grace period and sets accessed_at. Without pruned it
// clears the flag alone (memory-42). It returns the memory, or
// ErrNothingToClear when the pruned mark (without pruned, the flag) is not set.
func (s *Store) Restore(ctx context.Context, tx *sql.Tx, channel, memory int64, pruned bool) (Item, error) {
	if err := s.lock(ctx, tx, channel); err != nil {
		return Item{}, err
	}
	if _, err := s.head(ctx, tx, channel, memory, false); err != nil {
		return Item{}, err
	}
	d := s.db.Dialect()
	b := &dialect.Binder{D: d}
	// The values are bound in the order of the text. The condition is in the
	// update, so feedback and pruning, which take no channel lock, cannot
	// change the answer.
	set, cond := unflag, "flagged_at IS NOT NULL"
	if pruned {
		set = s.cleared() + ", accessed_at = " + d.Now() + ", pruned = " + b.Bind(d.Bool(false))
		cond = "pruned = " + b.Bind(d.Bool(true))
	}
	stmt := "UPDATE memories SET " + set + " WHERE " + cond + " AND id = " + b.Bind(memory)
	n, err := s.update(ctx, tx, "memories: restore", stmt, b.Args)
	if err != nil {
		return Item{}, err
	}
	if n == 0 {
		return Item{}, ErrNothingToClear
	}
	return s.Get(ctx, tx, channel, memory, false)
}

// Limits are the settings of the two pruning rules (memory-40). Either of a
// rule's two at 0 disables the rule.
type Limits struct{ NoiseServes, NoiseDays, IncorrectServes, IncorrectDays int }

// Prune marks every memory that a rule holds for as pruned, at most s.batch in
// one transaction. It deletes nothing (memory-44).
func (s *Store) Prune(ctx context.Context, l Limits) error {
	d := s.db.Dialect()
	// past is the condition that column is at least days ago.
	past := func(b *dialect.Binder, column string, days int) string {
		return column + " <= " + d.NowPlusMillis(b.Bind(-(time.Duration(days) * 24 * time.Hour).Milliseconds()))
	}
	// unused is the condition that there was no used feedback since column.
	unused := func(column string) string { return "(used_at IS NULL OR used_at < " + column + ")" }
	if l.NoiseServes > 0 && l.NoiseDays > 0 {
		err := s.prune(ctx, func(b *dialect.Binder) string {
			rule := "served_count - grace_served >= " + b.Bind(l.NoiseServes)
			rule += " AND " + past(b, "grace_start", l.NoiseDays)
			return rule + " AND " + unused("grace_start")
		})
		if err != nil {
			return err
		}
	}
	if l.IncorrectServes > 0 && l.IncorrectDays > 0 {
		// An unflagged memory has a NULL flagged_at, which past never accepts.
		return s.prune(ctx, func(b *dialect.Binder) string {
			rule := past(b, "flagged_at", l.IncorrectDays)
			rule += " AND served_count - flagged_served > " + b.Bind(l.IncorrectServes)
			return rule + " AND " + unused("flagged_at")
		})
	}
	return nil
}

// prune repeats one rule's update until it changes less than a batch. The rule
// is stated twice: a row that changed while the update waited for it is judged
// on its new values.
func (s *Store) prune(ctx context.Context, rule func(*dialect.Binder) string) error {
	d := s.db.Dialect()
	for {
		b := &dialect.Binder{D: d}
		due := func() string {
			live := "pruned = " + b.Bind(d.Bool(false))
			return live + " AND " + rule(b)
		}
		// The values are bound in the order of the text.
		stmt := "UPDATE memories SET pruned = " + b.Bind(d.Bool(true))
		stmt += " WHERE id IN (SELECT id FROM memories WHERE " + due()
		stmt += d.Limit(b.Bind(s.batch)) + ") AND "
		stmt += due()
		var n int
		err := s.db.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			n, err = s.update(ctx, tx, "memories: prune", stmt, b.Args)
			return err
		})
		if err != nil || n < s.batch {
			return err
		}
	}
}
