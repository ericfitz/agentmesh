package delivery

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

const (
	maxBatchBytes = 1 << 20
	maxBatchGaps  = 1000
	maxPages      = 5 // first grouped read plus at most four refill rounds
)

type candidate struct {
	seq  int64
	size int
	own  bool
}

// end starts at the session cursor and moves only as the merge consumes
// rows. Prefetching a higher seq is never permission to acknowledge it.
type deliveryStream struct {
	subscription, channel int64
	end, from, to         int64
	page                  []candidate
	full, started         bool
}

// Only pass-overs can exhaust a full page before the batch is complete.
// If this stream alone could fill the batch, it needs no more reads.
// Each eligible row consumed also reduces the remaining count by one.
func (v *deliveryStream) hasEnough(remaining int) bool {
	for _, m := range v.page {
		if !m.own {
			remaining--
			if remaining == 0 {
				return true
			}
		}
	}
	return false
}

// The smallest unread seq among the subscriptions is always at the root.
type mergeQueue []*deliveryStream

func (q mergeQueue) Len() int           { return len(q) }
func (q mergeQueue) Less(i, j int) bool { return q[i].page[0].seq < q[j].page[0].seq }
func (q mergeQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *mergeQueue) Push(x any)        { *q = append(*q, x.(*deliveryStream)) }
func (q *mergeQueue) Pop() any {
	old := *q
	n := len(old) - 1
	v := old[n]
	old[n] = nil
	*q = old[:n]
	return v
}

type selection struct {
	seqs    []int64
	touched []*deliveryStream
}

func (s *Store) selectBatch(ctx context.Context, tx dialect.Queryer, p ReceiveParams) (selection, error) {
	high, _, err := counters.Read(ctx, tx, s.db.Dialect())
	if err != nil {
		return selection{}, err
	}
	streams, err := s.readable(ctx, tx, p, high, false)
	if err != nil {
		return selection{}, err
	}
	if err := s.readPages(ctx, tx, p, high, streams); err != nil {
		return selection{}, err
	}
	round := 1
	var q mergeQueue
	for _, v := range streams {
		if len(v.page) != 0 {
			q = append(q, v)
		}
	}
	heap.Init(&q)
	var out selection
	bytes, gaps := 0, 0
	for len(q) > 0 {
		v := q[0]
		m := v.page[0]
		include := p.IncludeOwn || !m.own
		if include && len(out.seqs) != 0 && m.size > maxBatchBytes-bytes {
			break
		}
		if !v.started {
			if v.from != 0 {
				if gaps == maxBatchGaps {
					break
				}
				gaps++
			}
			v.started = true
			out.touched = append(out.touched, v)
		}
		v.end = m.seq
		v.page = v.page[1:]
		if include {
			out.seqs = append(out.seqs, m.seq)
			bytes += m.size
			if len(out.seqs) == p.Count || bytes >= maxBatchBytes {
				break
			}
		}
		// A missing head might precede every other unread row. Refill
		// together before comparing again. Appending behind another
		// stream's head leaves its heap position valid.
		if len(v.page) == 0 && v.full {
			if round == maxPages {
				break
			}
			remaining := p.Count - len(out.seqs)
			streams = slices.DeleteFunc(streams, func(s *deliveryStream) bool {
				return !s.full || s.hasEnough(remaining)
			})
			if err := s.readPages(ctx, tx, p, high, streams); err != nil {
				return selection{}, err
			}
			round++
		}
		if len(v.page) == 0 {
			heap.Pop(&q)
		} else {
			heap.Fix(&q, 0)
		}
	}
	return out, nil
}

func (s *Store) newBatch(ctx context.Context, tx dialect.Execer, p ReceiveParams) (Batch, bool, error) {
	next, err := s.selectBatch(ctx, tx, p)
	if err != nil || len(next.touched) == 0 {
		return Batch{}, false, err
	}
	if len(next.seqs) != 0 {
		q := receiveQuery{d: s.db.Dialect()}
		stmt := "INSERT INTO batch_items (session_id,seq,channel_id) SELECT " + q.bind(p.SessionID) + ",seq,channel_id FROM messages WHERE seq IN " + q.ids(next.seqs)
		if _, err := tx.ExecContext(ctx, stmt, q.args...); err != nil {
			return Batch{}, false, s.db.Describe("delivery: save batch items", err)
		}
	}
	// Group end positions to avoid one round trip per passed channel.
	for group := range slices.Chunk(next.touched, 100) {
		if err := s.recordEnds(ctx, tx, p.SessionID, group); err != nil {
			return Batch{}, false, err
		}
	}
	b, err := s.handOut(ctx, tx, next.seqs, next.touched)
	return b, true, err
}

func (s *Store) recordEnds(ctx context.Context, tx dialect.Execer, session int64, group []*deliveryStream) error {
	q := receiveQuery{d: s.db.Dialect()}
	var ends strings.Builder
	// Repeat the final (subscription, end) pair as well as the id.
	// This keeps the whole statement to three shapes, even on Oracle.
	ids := make([]int64, bindWidth(len(group)))
	for i := range ids {
		v := group[min(i, len(group)-1)]
		ids[i] = v.subscription
		ends.WriteString(" WHEN " + q.bind(v.subscription) + " THEN " + q.bind(v.end))
	}
	// A gap's upper bound is the original cursor, before this batch.
	//nolint:gosec // CASE contains only numbered placeholders and fixed SQL.
	stmt := "INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq,gap_from_seq,gap_to_seq,gap_reason)" +
		" SELECT c.session_id,c.subscription_id,sub.channel_id,CASE c.subscription_id" + ends.String() + " ELSE c.seq END,c.gap_from_seq," +
		" CASE WHEN c.gap_from_seq IS NOT NULL THEN c.seq END,CASE WHEN c.gap_from_seq IS NOT NULL THEN 'catch_up' END" +
		" FROM cursors c JOIN subscriptions sub ON sub.id=c.subscription_id WHERE c.session_id=" + q.bind(session) +
		" AND c.subscription_id IN " + q.ids(ids)
	res, err := tx.ExecContext(ctx, stmt, q.args...)
	if err != nil {
		return s.db.Describe("delivery: save batch channels", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return s.db.Describe("delivery: count batch channels", err)
	}
	if n != int64(len(group)) {
		return errors.New("delivery: cursor disappeared while preparing batch")
	}
	return nil
}

func (s *Store) pendingBatch(ctx context.Context, tx dialect.Execer, p ReceiveParams) (Batch, error) {
	streams, err := s.readable(ctx, tx, p, 0, true)
	if err != nil {
		return Batch{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT seq FROM batch_items WHERE session_id="+s.db.Dialect().Placeholder(1)+" ORDER BY seq", p.SessionID)
	if err != nil {
		return Batch{}, s.db.Describe("delivery: select pending items", err)
	}
	defer func() { _ = rows.Close() }()
	var seqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return Batch{}, s.db.Describe("delivery: scan pending item", err)
		}
		seqs = append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		return Batch{}, s.db.Describe("delivery: read pending items", err)
	}
	return s.handOut(ctx, tx, seqs, streams)
}

func (s *Store) handOut(ctx context.Context, tx dialect.Queryer, seqs []int64, streams []*deliveryStream) (Batch, error) {
	allowed := make(map[int64]bool, len(streams))
	var gaps []Gap
	for _, v := range streams {
		allowed[v.channel] = true
		if v.from != 0 {
			gaps = append(gaps, Gap{ChannelID: v.channel, FromSeq: v.from, ToSeq: v.to, Reason: "catch_up"})
		}
	}
	slices.SortFunc(gaps, func(a, b Gap) int { return cmp.Compare(a.ChannelID, b.ChannelID) })
	items, err := messages.NewStore(s.db).BySeqs(ctx, tx, seqs, func(id int64) bool { return allowed[id] })
	if err != nil {
		return Batch{}, err
	}
	return Batch{Messages: items, Gaps: gaps}, nil
}
