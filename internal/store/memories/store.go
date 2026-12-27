// Package memories reads and writes the memories of memory channels. It decides
// no access: the caller does, before it calls.
package memories

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Store reads and writes memories: a head row, immutable revisions and one
// message for each.
type Store struct {
	db       *store.DB
	channels *channels.Store
	messages *messages.Store
}

// NewStore returns the memory store over db.
func NewStore(db *store.DB) *Store {
	return &Store{db: db, channels: channels.NewStore(db), messages: messages.NewStore(db)}
}

// Item is one revision of a memory.
type Item struct {
	messages.MemoryRevision
	AccessedAt time.Time // the head's
}

// Get returns the current revision of a memory of the channel.
func (s *Store) Get(ctx context.Context, q dialect.Queryer, channel, memory int64) (Item, error) {
	revision, accessed, err := s.head(ctx, q, channel, memory)
	if err != nil {
		return Item{}, err
	}
	hook.Reach(ctx, "memories.get.after_head")
	r, err := s.revision(ctx, q, memory, revision)
	if err != nil {
		return Item{}, err
	}
	return Item{r, accessed}, nil
}

// Revision returns one stored revision for a replay. ok is false when the
// revision or its memory is gone.
func (s *Store) Revision(ctx context.Context, q dialect.Queryer, channel, memory, revision int64) (it Item, ok bool, err error) {
	_, accessed, err := s.head(ctx, q, channel, memory)
	var r messages.MemoryRevision
	if err == nil {
		r, err = s.revision(ctx, q, memory, revision)
	}
	if errors.Is(err, ports.ErrNotFound) {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, err
	}
	return Item{r, accessed}, true, nil
}

// History returns the memory's revisions below `before` (0: from the newest),
// newest first. next is the last returned revision when older ones remain,
// else 0.
func (s *Store) History(ctx context.Context, q dialect.Queryer, channel, memory, before int64, limit int) (items []Item, next int64, err error) {
	_, accessed, err := s.head(ctx, q, channel, memory)
	if err != nil {
		return nil, 0, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	below := before
	if before == 0 {
		below = math.MaxInt64
	} else {
		var n int
		err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages WHERE memory_id = "+p(1)+" AND memory_revision = "+p(2), memory, before).Scan(&n) //nolint:gosec // dialect text only; values are bound
		if err != nil {
			return nil, 0, s.db.Describe("memories: history cursor", err)
		}
		if n == 0 {
			return nil, 0, cursor.ErrInvalid
		}
	}
	// The page is chosen from the sizes, before any content is read.
	rows, err := q.QueryContext(ctx, "SELECT memory_id, memory_revision, size_bytes FROM messages"+ //nolint:gosec // dialect text only; values are bound
		" WHERE memory_id = "+p(1)+" AND memory_revision < "+p(2)+" ORDER BY memory_revision DESC"+d.Limit(p(3)), memory, below, limit+1)
	if err != nil {
		return nil, 0, s.db.Describe("memories: page sizes", err)
	}
	defer func() { _ = rows.Close() }()
	var rest []messages.Sized
	for rows.Next() {
		var r messages.Sized
		if err := rows.Scan(&r.Key.ID, &r.Key.Revision, &r.Size); err != nil {
			return nil, 0, s.db.Describe("memories: page sizes scan", err)
		}
		rest = append(rest, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, s.db.Describe("memories: page sizes", err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, s.db.Describe("memories: page sizes", err)
	}

	keys, more := messages.Cut(rest, limit)
	found, err := s.messages.MemoryRevisions(ctx, q, keys)
	if err != nil {
		return nil, 0, err
	}
	for _, k := range keys {
		if r, ok := found[k]; ok {
			items = append(items, Item{r, accessed})
		}
	}
	if len(items) < len(keys) { // deleted since its size was read
		if _, _, err := s.head(ctx, q, channel, memory); err != nil {
			return nil, 0, err
		}
	}
	if more && len(items) > 0 {
		next = items[len(items)-1].Revision
	}
	return items, next, nil
}

// head reads the head of a memory of the channel. A memory of another channel
// is as unknown as one that does not exist.
func (s *Store) head(ctx context.Context, q dialect.Queryer, channel, memory int64) (revision int64, accessed time.Time, err error) {
	p := s.db.Dialect().Placeholder
	//nolint:gosec // dialect text only; values are bound
	err = q.QueryRowContext(ctx, "SELECT revision, accessed_at FROM memories WHERE id = "+p(1)+" AND channel_id = "+p(2), memory, channel).Scan(&revision, &accessed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, accessed, ports.ErrNotFound
	}
	if err != nil {
		return 0, accessed, s.db.Describe("memories: head", err)
	}
	return revision, accessed.UTC(), nil
}

// revision reads one revision. A missing one was deleted since its number was
// seen: ports.ErrNotFound.
func (s *Store) revision(ctx context.Context, q dialect.Queryer, memory, revision int64) (messages.MemoryRevision, error) {
	key := messages.RevisionKey{ID: memory, Revision: revision}
	found, err := s.messages.MemoryRevisions(ctx, q, []messages.RevisionKey{key})
	if err != nil {
		return messages.MemoryRevision{}, err
	}
	r, ok := found[key]
	if !ok {
		return messages.MemoryRevision{}, ports.ErrNotFound
	}
	return r, nil
}
