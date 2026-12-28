// Package memories reads and writes the memories of memory channels. It decides
// no access: the caller does, before it calls.
package memories

import (
	"context"
	"database/sql"
	"errors"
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
	// shortcut: a pruning statement takes 100 memories; not a setting until a
	// pass is too slow.
	batch int
}

// NewStore returns the memory store over db.
func NewStore(db *store.DB) *Store {
	return &Store{db: db, channels: channels.NewStore(db), messages: messages.NewStore(db), batch: 100}
}

// Item is one revision of a memory. The fields after it are the head's.
type Item struct {
	messages.MemoryRevision
	AccessedAt        time.Time
	Incorrect, Pruned bool
	Served, Used      int64
}

// Get returns the current revision of a memory of the channel. With
// hidePruned, set for an agent, a pruned memory is ports.ErrNotFound
// (memory-41); so it is in every read here that takes it.
func (s *Store) Get(ctx context.Context, q dialect.Queryer, channel, memory int64, hidePruned bool) (Item, error) {
	it, err := s.head(ctx, q, channel, memory, hidePruned)
	if err != nil {
		return Item{}, err
	}
	hook.Reach(ctx, "memories.get.after_head")
	if it.MemoryRevision, err = s.revision(ctx, q, memory, it.Revision); err != nil {
		return Item{}, err
	}
	return it, nil
}

// Revision returns one stored revision for a replay. ok is false when the
// revision or its memory is gone.
func (s *Store) Revision(ctx context.Context, q dialect.Queryer, channel, memory, revision int64, hidePruned bool) (it Item, ok bool, err error) {
	it, err = s.head(ctx, q, channel, memory, hidePruned)
	if err == nil {
		it.MemoryRevision, err = s.revision(ctx, q, memory, revision)
	}
	if errors.Is(err, ports.ErrNotFound) {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, err
	}
	return it, true, nil
}

// History returns the memory's revisions below `before` (0: from the newest),
// newest first. next is the last returned revision when older ones remain,
// else 0.
func (s *Store) History(ctx context.Context, q dialect.Queryer, channel, memory, before int64, limit int, hidePruned bool) (items []Item, next int64, err error) {
	head, err := s.head(ctx, q, channel, memory, hidePruned)
	if err != nil {
		return nil, 0, err
	}
	hook.Reach(ctx, "memories.history.after_head")
	// The page is chosen from the sizes, before any content is read.
	rest, err := s.messages.RevisionSizes(ctx, q, "memory", memory, before, limit)
	if errors.Is(err, cursor.ErrInvalid) {
		// A delete since the head read takes before's message too.
		if _, err := s.head(ctx, q, channel, memory, hidePruned); err != nil {
			return nil, 0, err
		}
	}
	if err != nil {
		return nil, 0, err
	}

	keys, more := messages.Cut(rest, limit)
	found, err := s.messages.MemoryRevisions(ctx, q, keys)
	if err != nil {
		return nil, 0, err
	}
	for _, k := range keys {
		if r, ok := found[k]; ok {
			it := head
			it.MemoryRevision = r
			items = append(items, it)
		}
	}
	// Deleted since its head was read, before or after its sizes were: a delete
	// takes every revision at once, so a page is never partly gone.
	if len(items) == 0 {
		if _, err := s.head(ctx, q, channel, memory, hidePruned); err != nil {
			return nil, 0, err
		}
	}
	if more && len(items) > 0 {
		next = items[len(items)-1].Revision
	}
	return items, next, nil
}

// head reads the head of a memory of the channel: an Item with the current
// revision's number and the head's fields. A memory of another channel is as
// unknown as one that does not exist, and so is a pruned one with hidePruned.
func (s *Store) head(ctx context.Context, q dialect.Queryer, channel, memory int64, hidePruned bool) (it Item, err error) {
	var flagged sql.NullTime
	p := s.db.Dialect().Placeholder
	//nolint:gosec // dialect text only; values are bound
	err = q.QueryRowContext(ctx, "SELECT revision, accessed_at, flagged_at, pruned, served_count, used_count FROM memories WHERE id = "+p(1)+" AND channel_id = "+p(2), memory, channel).
		Scan(&it.Revision, &it.AccessedAt, &flagged, &it.Pruned, &it.Served, &it.Used)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ports.ErrNotFound
	}
	if err != nil {
		return Item{}, s.db.Describe("memories: head", err)
	}
	if hidePruned && it.Pruned {
		return Item{}, ports.ErrNotFound
	}
	it.AccessedAt, it.Incorrect = it.AccessedAt.UTC(), flagged.Valid
	return it, nil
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
