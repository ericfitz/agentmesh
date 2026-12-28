//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// memoryHead inserts a memory's head row.
func memoryHead(t *testing.T, env *storetest.Env, ch int64) int64 {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	id, err := d.InsertReturningID(t.Context(), env.Owner,
		"INSERT INTO memories (channel_id, revision, accessed_at, search_id, pruned, served_count, used_count, grace_served, grace_start) VALUES ("+p(1)+", 1, "+d.Now()+", "+p(2)+", "+p(3)+", 0, 0, 0, "+d.Now()+")", ch, fixture.NewSearchRow(t, env), d.Bool(false)) //nolint:gosec // dialect text only; values are bound
	if err != nil {
		t.Fatal(env.DB.Describe("memory head", err))
	}
	return id
}

// inChannel runs f as a store caller writes: under the sender's and the
// channel's row locks.
func inChannel(ctx context.Context, env *storetest.Env, sender access.IdentityView, ch int64, f func(*sql.Tx, *messages.Store) error) error {
	db := env.DB
	return db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), sender.ID()); err != nil {
			return err
		}
		if _, err := channels.NewStore(db).LockLive(ctx, tx, ch); err != nil {
			return err
		}
		return f(tx, messages.NewStore(db))
	})
}

// writeMemory writes and appends rev.
func writeMemory(ctx context.Context, env *storetest.Env, sender access.IdentityView, rev messages.MemoryRevision) (out messages.MemoryRevision, err error) {
	err = inChannel(ctx, env, sender, rev.ChannelID, func(tx *sql.Tx, s *messages.Store) error {
		if err := s.WriteMemoryRevision(ctx, tx, rev); err != nil {
			return err
		}
		stored, err := messages.StoredMemoryRevision(rev)
		if err != nil {
			return err
		}
		out, err = s.AppendMemory(ctx, tx, sender, nil, stored)
		return err
	})
	return out, err
}

func readMemories(t *testing.T, env *storetest.Env, keys ...messages.RevisionKey) map[messages.RevisionKey]messages.MemoryRevision {
	t.Helper()
	got, err := messages.NewStore(env.DB).MemoryRevisions(t.Context(), env.DB.SQL(), keys)
	check(t, err)
	return got
}

// TestMemoryRevision_RoundTrip: content at the bound in multi-byte text comes
// back unchanged, tags are stored as a lowercase sorted set, and the creator
// stays revision 1's sender.
func TestMemoryRevision_RoundTrip(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, a)
		memory := memoryHead(t, env, ch)
		rev := messages.MemoryRevision{
			MemoryID: memory, ChannelID: ch, Revision: 1, Subject: "s", Content: strings.Repeat("é", 32768),
			Tags:     []string{"B:x", "a", "b:x"},
			Metadata: map[string]string{"k": "v", "dropped": ""}, Context: map[string]string{"k": "other"},
		}
		first, err := writeMemory(t.Context(), env, view(t, env, a), rev)
		check(t, err)

		want := rev
		want.Tags, want.Metadata = []string{"a", "b:x"}, map[string]string{"k": "v"}
		want.Seq, want.UpdatedBy, want.UpdatedAt = first.Seq, a.ID, first.UpdatedAt
		want.CreatedBy, want.CreatedAt = a.ID, first.UpdatedAt
		if first.Seq <= 0 || first.UpdatedAt.IsZero() || !reflect.DeepEqual(first, want) {
			t.Fatalf("appended %+v", first)
		}
		key := messages.RevisionKey{ID: memory, Revision: 1}
		if got := readMemories(t, env, key)[key]; !reflect.DeepEqual(got, want) {
			t.Fatalf("read back %d content bytes and %+v", len(got.Content), got.Tags)
		}
		p := env.DB.Dialect().Placeholder(1)
		// content 65536, subject 1, tags 4, metadata 2; the message adds context 6.
		if n := ownerInt(t, env, "SELECT size_bytes FROM memory_revisions WHERE memory_id = "+p, memory); n != 65543 {
			t.Fatalf("revision size_bytes %d, want 65543", n)
		}
		if n := ownerInt(t, env, "SELECT size_bytes FROM messages WHERE seq = "+p+" AND msg_type = 'memory' AND content IS NULL AND thread_root = seq", first.Seq); n != 65549 {
			t.Fatalf("message size_bytes %d, want 65549", n)
		}

		second := first
		second.Revision, second.Content, second.Tags, second.Metadata, second.Context, second.Subject = 2, "c", nil, nil, nil, ""
		second, err = writeMemory(t.Context(), env, view(t, env, b), second)
		check(t, err)
		key.Revision = 2
		got := readMemories(t, env, key)[key]
		if got.UpdatedBy != b.ID || got.CreatedBy != a.ID || !got.CreatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(got, second) {
			t.Fatalf("revision 2: %+v, want %+v", got, second)
		}
	})
}

// TestRule_message_13_Memory: a revision is a message of type memory with no
// content, and a delete's final message carries only the revision's key.
func TestRule_message_13_Memory(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, a)
		sender := view(t, env, a)
		rev, err := writeMemory(t.Context(), env, sender, messages.MemoryRevision{
			MemoryID: memoryHead(t, env, ch), ChannelID: ch, Revision: 1, Content: "c",
		})
		check(t, err)
		gone := messages.RevisionKey{ID: memoryHead(t, env, ch), Revision: 2}
		check(t, inChannel(t.Context(), env, sender, ch, func(tx *sql.Tx, s *messages.Store) error {
			return s.AppendMemoryDeletion(t.Context(), tx, sender, nil, ch, gone)
		}))

		bySeqs, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{rev.Seq, rev.Seq + 1}, all)
		check(t, err)
		page := history(t, env, messages.HistoryQuery{ChannelID: ch, After: p64(0)})
		for what, items := range map[string][]messages.Message{"BySeqs": bySeqs, "History": page.Items} {
			if len(items) != 2 {
				t.Fatalf("%s: %d messages, want 2", what, len(items))
			}
			m, d := items[0], items[1]
			if m.Type != "memory" || m.Content != "" || m.Task != nil || m.Deleted != nil || m.Memory == nil || !reflect.DeepEqual(*m.Memory, rev) {
				t.Fatalf("%s: message %+v memory %+v, want %+v", what, m, m.Memory, rev)
			}
			if d.Type != "memory" || d.SizeBytes != 1 || d.Task != nil || d.Memory != nil || d.Deleted == nil || *d.Deleted != gone {
				t.Fatalf("%s: deletion message %+v", what, d)
			}
		}
	})
}

// TestRule_memory_41_HistoryStore: with HidePruned a pruned memory's messages
// are in no page and do not set the lowest retained seq.
func TestRule_memory_41_HistoryStore(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, a)
		sender := view(t, env, a)
		var heads, seqs []int64
		for range 3 {
			head := memoryHead(t, env, ch)
			rev, err := writeMemory(t.Context(), env, sender, messages.MemoryRevision{MemoryID: head, ChannelID: ch, Revision: 1, Content: "c"})
			check(t, err)
			heads, seqs = append(heads, head), append(seqs, rev.Seq)
		}
		d := env.DB.Dialect()
		_, err := env.Owner.ExecContext(t.Context(), "UPDATE memories SET pruned = "+d.Placeholder(1)+" WHERE id IN ("+d.Placeholder(2)+", "+d.Placeholder(3)+")", d.Bool(true), heads[0], heads[2]) //nolint:gosec // dialect placeholders only
		check(t, err)

		for name, q := range map[string]messages.HistoryQuery{
			"newest first": {ChannelID: ch, Limit: 1},
			"oldest first": {ChannelID: ch, Limit: 1, After: p64(0)},
			"filtered":     {ChannelID: ch, Limit: 1, SenderID: &a.ID},
		} {
			q.HidePruned = true
			page := history(t, env, q)
			more := page.HasOlder
			if q.After != nil {
				more = page.HasNewer
			}
			if len(page.Items) != 1 || page.Items[0].Seq != seqs[1] || *more || page.LowestRetained == nil || *page.LowestRetained != seqs[1] {
				t.Errorf("%s: %d items, more %v, lowest %v", name, len(page.Items), *more, page.LowestRetained)
			}
			q.HidePruned, q.Limit = false, 10
			if page := history(t, env, q); len(page.Items) != 3 {
				t.Errorf("%s without HidePruned: %d items", name, len(page.Items))
			}
		}
	})
}

// TestMemoryRevision_Refused: a bad field is ErrBadMessage and writes no row.
func TestMemoryRevision_Refused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, a)
		memory := memoryHead(t, env, ch)
		var eleven []string
		for i := range 11 {
			eleven = append(eleven, fmt.Sprint(i))
		}
		cases := map[string]func(*messages.MemoryRevision){
			"empty content":          func(r *messages.MemoryRevision) { r.Content = "" },
			"65537-byte content":     func(r *messages.MemoryRevision) { r.Content = strings.Repeat("c", 65537) },
			"NUL in the content":     func(r *messages.MemoryRevision) { r.Content = "a\x00" },
			"subject with a newline": func(r *messages.MemoryRevision) { r.Subject = "a\nb" },
			"201-byte subject":       func(r *messages.MemoryRevision) { r.Subject = strings.Repeat("s", 201) },
			"11 tags":                func(r *messages.MemoryRevision) { r.Tags = eleven },
			"empty tag":              func(r *messages.MemoryRevision) { r.Tags = []string{""} },
			"33-byte tag":            func(r *messages.MemoryRevision) { r.Tags = []string{strings.Repeat("t", 33)} },
			"tag with two colons":    func(r *messages.MemoryRevision) { r.Tags = []string{"a:b:c"} },
			"non-ASCII tag":          func(r *messages.MemoryRevision) { r.Tags = []string{"\u212a"} }, // lowercases to k
			"65-byte metadata key":   func(r *messages.MemoryRevision) { r.Metadata = map[string]string{strings.Repeat("k", 65): "v"} },
			"1025-byte context":      func(r *messages.MemoryRevision) { r.Context = map[string]string{"k": strings.Repeat("v", 1025)} },
		}
		sender := view(t, env, a)
		for what, spoil := range cases {
			rev := messages.MemoryRevision{MemoryID: memory, ChannelID: ch, Revision: 1, Content: "c"}
			spoil(&rev)
			if _, err := writeMemory(t.Context(), env, sender, rev); !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("%s: %v, want ErrBadMessage", what, err)
			}
		}
		p := env.DB.Dialect().Placeholder(1)
		for _, table := range []string{"memory_revisions", "memory_revision_maps", "memory_revision_tags", "messages"} {
			if n := ownerInt(t, env, "SELECT COUNT(*) FROM "+table+" WHERE memory_id = "+p, memory); n != 0 { //nolint:gosec // constant table names
				t.Errorf("%s: %d rows, want none", table, n)
			}
		}
		ten := messages.MemoryRevision{MemoryID: memory, ChannelID: ch, Revision: 1, Content: "c", Tags: slices.Concat(eleven[:10], []string{"0"})}
		if _, err := writeMemory(t.Context(), env, sender, ten); err != nil {
			t.Errorf("10 tags and a repeat: %v", err)
		}
	})
}
