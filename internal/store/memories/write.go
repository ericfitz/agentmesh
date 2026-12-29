package memories

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Every write locks the channel, reads and decides, charges, then writes, with
// the message last. The caller holds the writer's identity row lock and rolls
// its transaction back on any error.

// Actor is who writes.
type Actor struct {
	Sender  access.IdentityView
	Session *access.SessionView
	Context map[string]string
	Charge  func(stored int64) error // called once, before the first row is written
}

// hidePruned says that a pruned memory does not exist for a (memory-41): for
// everyone but a human, a server actor too. memory-43's expiry deletes pruned
// memories as well, so it cannot use Delete with a server actor as it is.
func (a Actor) hidePruned() bool { return a.Sender.Kind() != access.Human }

// New is a memory to create.
type New struct {
	Subject, Content string
	Tags             []string
	Metadata         map[string]string
}

// Patch is an edit: a nil member is not named.
type Patch struct {
	Content, Subject *string
	Tags             []string
	Metadata         map[string]*string // nil or "" removes the key
	Remove           []string           // members sent as null: subject, tags, metadata
	IfRevision       *int64
}

// The refusals of an edit.
var (
	ErrRevision = errors.New("memories: if_revision is not the current revision")
	ErrMetadata = errors.New("memories: more than 32 metadata entries")
)

// Create adds a memory to the channel.
func (s *Store) Create(ctx context.Context, tx *sql.Tx, channel int64, a Actor, n New) (Item, error) {
	if err := s.lock(ctx, tx, channel); err != nil {
		return Item{}, err
	}
	r, err := messages.StoredMemoryRevision(messages.MemoryRevision{
		ChannelID: channel, Revision: 1, Subject: n.Subject, Content: n.Content,
		Tags: n.Tags, Metadata: n.Metadata, Context: a.Context,
	})
	if err != nil {
		return Item{}, err
	}
	return s.write(ctx, tx, a, r, false)
}

// Edit writes the memory's next revision. When p changes no stored field, it
// writes nothing and returns the current one.
func (s *Store) Edit(ctx context.Context, tx *sql.Tx, channel, memory int64, a Actor, p Patch) (Item, error) {
	if err := s.lock(ctx, tx, channel); err != nil {
		return Item{}, err
	}
	head, err := s.head(ctx, tx, channel, memory, a.hidePruned())
	if err != nil {
		return Item{}, err
	}
	if p.IfRevision != nil && *p.IfRevision != head.Revision {
		return Item{}, ErrRevision
	}
	cur, err := s.revision(ctx, tx, memory, head.Revision)
	if err != nil {
		return Item{}, err
	}

	next := cur
	next.Revision++
	next.Context = a.Context
	if p.Content != nil {
		next.Content = *p.Content
	}
	if p.Subject != nil {
		next.Subject = *p.Subject
	}
	if p.Tags != nil {
		next.Tags = p.Tags
	}
	for _, member := range p.Remove {
		switch member {
		case "subject":
			next.Subject = ""
		case "tags":
			next.Tags = nil
		case "metadata":
			next.Metadata = nil
		}
	}
	next.Metadata = messages.MergeMetadata(next.Metadata, p.Metadata)
	if len(next.Metadata) > messages.MaxMetadataEntries {
		return Item{}, ErrMetadata
	}
	if next, err = messages.StoredMemoryRevision(next); err != nil {
		return Item{}, err
	}
	if next.Subject == cur.Subject && next.Content == cur.Content &&
		slices.Equal(next.Tags, cur.Tags) && maps.Equal(next.Metadata, cur.Metadata) {
		head.MemoryRevision = cur
		return head, nil
	}
	return s.write(ctx, tx, a, next, next.Subject != cur.Subject || next.Content != cur.Content)
}

// Delete removes the memory with every revision and message of it, and writes
// one final message, whose key it returns (memory-05).
func (s *Store) Delete(ctx context.Context, tx *sql.Tx, channel, memory int64, a Actor) (messages.RevisionKey, error) {
	var none messages.RevisionKey
	if err := s.lock(ctx, tx, channel); err != nil {
		return none, err
	}
	head, err := s.head(ctx, tx, channel, memory, a.hidePruned())
	if err != nil {
		return none, err
	}
	session := a.Session
	if err := messages.CheckSender(a.Sender, session); err != nil {
		return none, err
	}
	// The final message stores 1 byte.
	if err := a.Charge(1); err != nil {
		return none, err
	}
	p := s.db.Dialect().Placeholder
	// The rows that name a row go before it, but for the search row, which the
	// head names: that foreign key is checked at the commit.
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_items WHERE id IN (SELECT search_id FROM memories WHERE id = "+p(1)+")", memory); err != nil { //nolint:gosec // dialect placeholder only
		return none, s.db.Describe("memories: delete", err)
	}
	for _, stmt := range []string{
		"DELETE FROM memory_revision_tags WHERE memory_id = ",
		"DELETE FROM memory_revision_maps WHERE memory_id = ",
		"DELETE FROM memory_revisions WHERE memory_id = ",
		"DELETE FROM messages WHERE memory_id = ",
		"DELETE FROM memories WHERE id = ",
	} {
		if _, err := tx.ExecContext(ctx, stmt+p(1), memory); err != nil {
			return none, s.db.Describe("memories: delete", err)
		}
	}
	key := messages.RevisionKey{ID: memory, Revision: head.Revision + 1}
	if err := s.messages.AppendMemoryDeletion(ctx, tx, a.Sender, session, channel, key); err != nil {
		return none, err
	}
	return key, nil
}

// lock locks the channel, which must be a live one of kind memory.
func (s *Store) lock(ctx context.Context, tx *sql.Tx, channel int64) error {
	ch, err := s.channels.LockLive(ctx, tx, channel)
	if err != nil {
		return err
	}
	if ch.View.Kind() != access.ChannelMemory {
		return ports.ErrNotFound
	}
	hook.Reach(ctx, "memories.write.locked")
	return nil
}

// write charges for r, a stored revision, inserts or moves its head, and writes
// it with its message. A new memory gets its search row; reword says that an
// edit changed the text, so its words are written again.
func (s *Store) write(ctx context.Context, tx *sql.Tx, a Actor, r messages.MemoryRevision, reword bool) (Item, error) {
	session := a.Session
	if err := messages.CheckSender(a.Sender, session); err != nil {
		return Item{}, err
	}
	_, size := messages.MemorySizes(r)
	if err := a.Charge(size); err != nil {
		return Item{}, err
	}
	d := s.db.Dialect()
	b := &dialect.Binder{D: d}
	// The values are bound in the order of the text.
	if r.MemoryID == 0 {
		search, err := s.messages.InsertWords(ctx, tx, r.Subject, r.Content)
		if err != nil {
			return Item{}, err
		}
		stmt := "INSERT INTO memories (revision, channel_id, accessed_at, search_id, pruned, served_count, used_count, grace_served, grace_start)" +
			" VALUES (" + b.Bind(r.Revision) + ", "
		stmt += b.Bind(r.ChannelID) + ", " + d.Now() + ", "
		stmt += b.Bind(search) + ", "
		stmt += b.Bind(d.Bool(false)) + ", 0, 0, 0, " + d.Now() + ")"
		if r.MemoryID, err = d.InsertReturningID(ctx, tx, stmt, b.Args...); err != nil {
			return Item{}, err // already described
		}
	} else {
		//nolint:gosec // only dialect text and placeholders are interpolated
		stmt := "UPDATE memories SET revision = " + b.Bind(r.Revision) + ", accessed_at = " + d.Now() + ", " + s.cleared()
		stmt += " WHERE id = " + b.Bind(r.MemoryID)
		if _, err := tx.ExecContext(ctx, stmt, b.Args...); err != nil {
			return Item{}, s.db.Describe("memories: head update", err)
		}
	}
	if reword {
		if err := s.messages.UpdateWords(ctx, tx, "memories", r.MemoryID, r.Subject, r.Content); err != nil {
			return Item{}, err
		}
	}
	// Read before the message: nothing follows that insert.
	head, err := s.head(ctx, tx, r.ChannelID, r.MemoryID, false)
	if err != nil {
		return Item{}, err
	}
	if err := s.messages.WriteMemoryRevision(ctx, tx, r); err != nil {
		return Item{}, err
	}
	if r, err = s.messages.AppendMemory(ctx, tx, a.Sender, session, r); err != nil {
		return Item{}, err
	}
	head.MemoryRevision = r
	return head, nil
}
