package delivery

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/counters"
)

// seedCursors reads a single statement snapshot across all subscriptions.
// The identity lock keeps membership and acked marks stable. In particular,
// no scan of a large backlog should hold the shared commit-order lock.
func (s *Store) seedCursors(ctx context.Context, tx *sql.Tx, id int64, params OpenParams) error {
	d := s.db.Dialect()
	p := d.Placeholder
	const insert = "INSERT INTO cursors (session_id,subscription_id,seq,gap_from_seq) "
	const first = "(SELECT MIN(m.seq) FROM messages m WHERE m.channel_id=s.channel_id AND m.seq>COALESCE(s.acked_seq,s.start_seq))"
	if params.Backlog == "none" {
		// All channels share the same boundary. Only a channel with an actual
		// skipped message gets a gap, even if a different channel advanced it.
		stmt := insert + "SELECT " + p(1) + ",s.id,c.value," + first + //nolint:gosec // Static queries and dialect expressions only. All values are bound.
			" FROM subscriptions s CROSS JOIN counters c WHERE c.name=" + p(2) + " AND s.identity_id=" + p(3)
		_, err := tx.ExecContext(ctx, stmt, id, counters.CommitOrder, params.Identity.ID())
		if err != nil {
			return s.db.Describe("delivery: skip backlog", err)
		}
		return nil
	}
	n := s.catchupMaxMessages
	if n < 1 || n > 10000 || params.CatchupMessages < 0 || params.CatchupMessages > 10000 {
		return errors.New("delivery: invalid catch-up limit")
	}
	if params.CatchupMessages > 0 {
		n = min(n, params.CatchupMessages)
	}

	// Read at most the last N messages above the mark for each subscription.
	// When the age filter removes even the newest one, advance to that seq.
	// With no skipped message leave the mark itself (seqs need not be dense).
	args := []any{id}
	keep := "recent.seq"
	switch params.Backlog {
	case "", "recent":
		if s.catchupMaxAge < time.Hour || s.catchupMaxAge > 8760*time.Hour {
			return errors.New("delivery: invalid catch-up age")
		}
		args = append(args, -s.catchupMaxAge.Milliseconds())
		keep = "CASE WHEN recent.created_at>" + d.NowPlusMillis(p(len(args))) + " THEN recent.seq END"
	case "all":
	default:
		return errors.New("delivery: invalid backlog")
	}
	args = append(args, n, params.Identity.ID())
	//nolint:gosec // Both projections use fixed SQL and dialect expressions. All values are bound.
	stmt := insert + "SELECT " + p(1) + `,sub_id,
   CASE WHEN oldest_kept IS NULL THEN COALESCE(newest,mark)
        WHEN first_new < oldest_kept THEN oldest_kept-1 ELSE mark END,
   CASE WHEN oldest_kept IS NULL OR first_new < oldest_kept THEN first_new END
 FROM (
  SELECT s.id AS sub_id,COALESCE(s.acked_seq,s.start_seq) AS mark,
   ` + first + ` AS first_new,tail.oldest_kept,tail.newest
  FROM subscriptions s
  CROSS JOIN LATERAL (
   SELECT MIN(` + keep + `) AS oldest_kept,MAX(recent.seq) AS newest
   FROM (
    SELECT m.seq,m.created_at FROM messages m
    WHERE m.channel_id=s.channel_id AND m.seq>COALESCE(s.acked_seq,s.start_seq)
    ORDER BY m.seq DESC` + d.Limit(p(len(args)-1)) + `
   ) recent
  ) tail
  WHERE s.identity_id=` + p(len(args)) + ") positions"
	if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
		return s.db.Describe("delivery: seed session cursors", err)
	}
	return nil
}
