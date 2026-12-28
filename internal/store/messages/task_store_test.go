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
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// head inserts a head row: a task, or a comment on parent.
func head(t *testing.T, env *storetest.Env, ch int64, parent *int64) int64 {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	rank, status, above := sql.NullString{String: "a", Valid: true}, sql.NullString{String: "pending", Valid: true}, sql.NullInt64{}
	if parent != nil {
		rank, status, above = sql.NullString{}, sql.NullString{}, sql.NullInt64{Int64: *parent, Valid: true}
	}
	id, err := d.InsertReturningID(t.Context(), env.Owner,
		"INSERT INTO tasks (channel_id, revision, is_comment, parent_id, rank_key, status, deferred, search_id) VALUES ("+p(1)+", 1, "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+p(6)+", "+p(7)+")", //nolint:gosec // dialect text only; values are bound
		ch, d.Bool(parent != nil), above, rank, status, d.Bool(false), fixture.NewSearchRow(t, env))
	if err != nil {
		t.Fatal(env.DB.Describe("head", err))
	}
	return id
}

// writeTask writes and appends rev.
func writeTask(ctx context.Context, env *storetest.Env, sender access.IdentityView, session *access.SessionView, rev messages.TaskRevision) (messages.TaskRevision, error) {
	out, err := writeTasks(ctx, env, sender, session, rev)
	if err != nil {
		return messages.TaskRevision{}, err
	}
	return out[0], nil
}

// writeTasks writes and appends revs as a store caller does: under the
// sender's and the lists' row locks, the lists in ascending id.
func writeTasks(ctx context.Context, env *storetest.Env, sender access.IdentityView, session *access.SessionView, revs ...messages.TaskRevision) ([]messages.TaskRevision, error) {
	var out []messages.TaskRevision
	db := env.DB
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), sender.ID()); err != nil {
			return err
		}
		var lists []int64
		for _, r := range revs {
			lists = append(lists, r.ChannelID)
		}
		slices.Sort(lists)
		for _, ch := range slices.Compact(lists) {
			if _, err := channels.NewStore(db).LockLive(ctx, tx, ch); err != nil {
				return err
			}
		}
		s := messages.NewStore(db)
		for _, r := range revs {
			if err := s.WriteTaskRevision(ctx, tx, r); err != nil {
				return err
			}
		}
		var err error
		out, err = s.AppendTasks(ctx, tx, sender, session, revs)
		return err
	})
	return out, err
}

func readTasks(t *testing.T, env *storetest.Env, keys ...messages.RevisionKey) map[messages.RevisionKey]messages.TaskRevision {
	t.Helper()
	got, err := messages.NewStore(env.DB).TaskRevisions(t.Context(), env.DB.SQL(), keys)
	check(t, err)
	return got
}

// TestRule_message_13_TaskRows: a revision is stored as a message of type task
// with no content, and every read returns the revision as written.
func TestRule_message_13_TaskRows(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		sender := view(t, env, a)
		// Access views are built by stores only.
		sid, ok := delivery.ParseSessionID(fixture.OpenSession(t, env, a))
		if !ok {
			t.Fatal("bad session id")
		}
		ownerExec(t, env, "UPDATE sessions SET display_name = 'desk' WHERE id = "+env.DB.Dialect().Placeholder(1), sid) //nolint:gosec // dialect placeholder only
		session, err := delivery.NewStore(env.DB, channels.NewStore(env.DB), delivery.Options{SessionLease: time.Minute, SessionRetention: 24 * time.Hour}).
			ResolveSession(t.Context(), a.ID, delivery.FormatSessionID(sid))
		check(t, err)
		task := head(t, env, ch, nil)
		comment := head(t, env, ch, &task)
		priority, leased := 3, time.Date(2030, 1, 1, 0, 0, 0, 123e6, time.UTC)
		reclaimed := leased.Add(-time.Hour)

		full := messages.TaskRevision{
			TaskID: task, ChannelID: ch, Revision: 1, Subject: "s", Description: "d é",
			Status: "in_progress", Rank: "a", OwnerID: &a.ID, Priority: &priority, LeasedUntil: &leased,
			ReclaimedFrom: &a.ID, ReclaimedAt: &reclaimed,
			Metadata: map[string]string{"k": "v", "dropped": ""}, Context: map[string]string{"k": "other"},
		}
		got, err := writeTask(t.Context(), env, sender, &session, full)
		check(t, err)
		bare, err := writeTask(t.Context(), env, sender, nil, messages.TaskRevision{
			TaskID: comment, ChannelID: ch, Revision: 1, Comment: true, Subject: "c", ParentID: &task,
		})
		check(t, err)

		full.Metadata = map[string]string{"k": "v"}
		full.Seq, full.UpdatedBy, full.UpdatedAt = got.Seq, a.ID, got.UpdatedAt
		full.SessionID, full.DisplayName = got.SessionID, "desk"
		if got.Seq <= 0 || got.UpdatedAt.IsZero() || got.SessionID == nil || *got.SessionID != sid || bare.Seq != got.Seq+1 {
			t.Fatalf("appended %+v then seq %d", got, bare.Seq)
		}

		p := env.DB.Dialect().Placeholder(1)
		row := " FROM messages WHERE seq = " + p + " AND msg_type = 'task' AND content IS NULL AND subject IS NULL AND thread_root = seq"
		// subject 1, description 4, metadata 2, context 6.
		if n := ownerInt(t, env, "SELECT size_bytes"+row, got.Seq); n != 13 {
			t.Fatalf("message size_bytes %d, want 13", n)
		}
		if n := ownerInt(t, env, "SELECT size_bytes FROM task_revisions WHERE task_id = "+p, task); n != 7 {
			t.Fatalf("revision size_bytes %d, want 7", n)
		}

		keys := []messages.RevisionKey{{ID: task, Revision: 1}, {ID: comment, Revision: 1}, {ID: task, Revision: 2}}
		want := map[messages.RevisionKey]messages.TaskRevision{keys[0]: full, keys[1]: bare}
		if read := readTasks(t, env, keys...); !reflect.DeepEqual(read, want) {
			t.Fatalf("TaskRevisions = %+v, want %+v", read, want)
		}

		bySeqs, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{got.Seq, bare.Seq}, all)
		check(t, err)
		page := history(t, env, messages.HistoryQuery{ChannelID: ch, After: p64(0)})
		for what, items := range map[string][]messages.Message{"BySeqs": bySeqs, "History": page.Items} {
			if len(items) != 2 {
				t.Fatalf("%s: %d messages, want 2", what, len(items))
			}
			for i, w := range []messages.TaskRevision{full, bare} {
				m := items[i]
				if m.Type != "task" || m.Content != "" || m.Metadata != nil || m.SenderID != a.ID || !m.CreatedAt.Equal(w.UpdatedAt) ||
					m.Task == nil || !reflect.DeepEqual(*m.Task, w) {
					t.Fatalf("%s: message %+v task %+v, want %+v", what, m, m.Task, w)
				}
			}
		}
	})
}

// TestTaskRevision_ByteBounds: the bounds are bytes, and multi-byte text at
// the bound round-trips.
func TestTaskRevision_ByteBounds(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		task := head(t, env, ch, nil)
		rev := messages.TaskRevision{
			TaskID: task, ChannelID: ch, Revision: 1, Status: "pending", Rank: "a",
			Subject: strings.Repeat("é", 100), Description: strings.Repeat("é", 32768),
		}
		_, err := writeTask(t.Context(), env, view(t, env, a), nil, rev)
		check(t, err)
		got := readTasks(t, env, messages.RevisionKey{ID: task, Revision: 1})[messages.RevisionKey{ID: task, Revision: 1}]
		if got.Subject != rev.Subject || got.Description != rev.Description {
			t.Fatalf("read back %d subject and %d description bytes, or other text", len(got.Subject), len(got.Description))
		}
		rev.Revision, rev.Subject = 2, strings.Repeat("é", 101)
		if _, err := writeTask(t.Context(), env, view(t, env, a), nil, rev); !errors.Is(err, messages.ErrBadMessage) {
			t.Fatalf("202-byte subject: %v, want ErrBadMessage", err)
		}
	})
}

// TestTaskRevision_Refused: a bad field is ErrBadMessage and writes no row.
func TestTaskRevision_Refused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		task := head(t, env, ch, nil)
		many := map[string]string{}
		for i := range 33 {
			many[fmt.Sprint(i)] = "v"
		}
		cases := map[string]func(*messages.TaskRevision){
			"empty subject":           func(r *messages.TaskRevision) { r.Subject = "" },
			"subject with a newline":  func(r *messages.TaskRevision) { r.Subject = "a\nb" },
			"201-byte subject":        func(r *messages.TaskRevision) { r.Subject = strings.Repeat("s", 201) },
			"65537-byte description":  func(r *messages.TaskRevision) { r.Description = strings.Repeat("d", 65537) },
			"invalid UTF-8":           func(r *messages.TaskRevision) { r.Description = "\xff" },
			"NUL in the description":  func(r *messages.TaskRevision) { r.Description = "a\x00" },
			"65-byte metadata key":    func(r *messages.TaskRevision) { r.Metadata = map[string]string{strings.Repeat("k", 65): "v"} },
			"1025-byte metadata":      func(r *messages.TaskRevision) { r.Metadata = map[string]string{"k": strings.Repeat("v", 1025)} },
			"33 metadata entries":     func(r *messages.TaskRevision) { r.Metadata = many },
			"65-byte context key":     func(r *messages.TaskRevision) { r.Context = map[string]string{strings.Repeat("k", 65): "v"} },
			"1025-byte context value": func(r *messages.TaskRevision) { r.Context = map[string]string{"k": strings.Repeat("v", 1025)} },
			"33 context entries":      func(r *messages.TaskRevision) { r.Context = many },
		}
		sender := view(t, env, a)
		for what, spoil := range cases {
			rev := messages.TaskRevision{TaskID: task, ChannelID: ch, Revision: 1, Status: "pending", Rank: "a", Subject: "s"}
			spoil(&rev)
			if _, err := writeTask(t.Context(), env, sender, nil, rev); !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("%s: %v, want ErrBadMessage", what, err)
			}
		}
		p := env.DB.Dialect().Placeholder(1)
		for _, table := range []string{"task_revisions", "task_revision_maps", "messages"} {
			if n := ownerInt(t, env, "SELECT COUNT(*) FROM "+table+" WHERE task_id = "+p, task); n != 0 { //nolint:gosec // constant table names
				t.Errorf("%s: %d rows, want none", table, n)
			}
		}
	})
}

// TestRule_message_13_References: a task message carries the revision's
// references in stored order, also one whose target names no task, and they are
// not part of its size.
func TestRule_message_13_References(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		task, other := head(t, env, ch, nil), head(t, env, ch, nil)
		got, err := writeTask(t.Context(), env, view(t, env, a), nil, messages.TaskRevision{
			TaskID: task, ChannelID: ch, Revision: 1, Status: "pending", Rank: "a", Subject: "s",
			References: []messages.TaskRef{
				{Type: "supersedes", Target: 1 << 40}, // no such task
				{Type: "blocked_by", Target: other},
				{Type: "relates_to", Target: other},
			},
		})
		check(t, err)
		want := got
		want.References = []messages.TaskRef{{Type: "supersedes", Target: 1 << 40}, {Type: "blocked_by", Target: other}, {Type: "relates_to", Target: other}}

		p := env.DB.Dialect().Placeholder(1)
		if n := ownerInt(t, env, "SELECT size_bytes FROM messages WHERE seq = "+p, got.Seq); n != 1 {
			t.Fatalf("message size_bytes %d, want 1", n)
		}
		if n := ownerInt(t, env, "SELECT size_bytes FROM task_revisions WHERE task_id = "+p, task); n != 1 {
			t.Fatalf("revision size_bytes %d, want 1", n)
		}

		key := messages.RevisionKey{ID: task, Revision: 1}
		if read := readTasks(t, env, key)[key]; !reflect.DeepEqual(read, want) {
			t.Fatalf("TaskRevisions = %+v, want %+v", read, want)
		}
		bySeqs, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{got.Seq}, all)
		check(t, err)
		page := history(t, env, messages.HistoryQuery{ChannelID: ch, After: p64(0)})
		for what, items := range map[string][]messages.Message{"BySeqs": bySeqs, "History": page.Items} {
			if len(items) != 1 || items[0].Task == nil || !reflect.DeepEqual(*items[0].Task, want) {
				t.Fatalf("%s: %+v, want one task %+v", what, items, want)
			}
		}
	})
}

// TestTaskRevision_ReferencesRefused: a bad reference list is ErrBadMessage
// and writes no row.
func TestTaskRevision_ReferencesRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		task := head(t, env, ch, nil)
		sender := view(t, env, a)
		for what, refs := range map[string][]messages.TaskRef{
			"33 references": slices.Repeat([]messages.TaskRef{{Type: "relates_to", Target: 1}}, 33),
			"unknown type":  {{Type: "bogus", Target: 1}},
			"target 0":      {{Type: "relates_to", Target: 0}},
		} {
			rev := messages.TaskRevision{TaskID: task, ChannelID: ch, Revision: 1, Status: "pending", Rank: "a", Subject: "s", References: refs}
			if _, err := writeTask(t.Context(), env, sender, nil, rev); !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("%s: %v, want ErrBadMessage", what, err)
			}
		}
		p := env.DB.Dialect().Placeholder(1)
		for _, table := range []string{"task_revisions", "task_revision_refs", "messages"} {
			if n := ownerInt(t, env, "SELECT COUNT(*) FROM "+table+" WHERE task_id = "+p, task); n != 0 { //nolint:gosec // constant table names
				t.Errorf("%s: %d rows, want none", table, n)
			}
		}
	})
}

// TestAppendTasks_Range: revisions of two lists appended in one call take
// consecutive seqs in order and one time; an empty call takes no seq.
func TestAppendTasks_Range(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		first, second := fixture.NewCleanedTaskList(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		var revs []messages.TaskRevision
		for _, ch := range []int64{second, first, second} {
			revs = append(revs, messages.TaskRevision{TaskID: head(t, env, ch, nil), ChannelID: ch, Revision: 1, Status: "pending", Rank: "a", Subject: "s"})
		}
		sender := view(t, env, a)
		got, err := writeTasks(t.Context(), env, sender, nil, revs...)
		check(t, err)
		p := env.DB.Dialect().Placeholder
		for i, r := range got {
			if r.TaskID != revs[i].TaskID || r.Seq != got[0].Seq+int64(i) || r.UpdatedBy != a.ID || !r.UpdatedAt.Equal(got[0].UpdatedAt) {
				t.Fatalf("revision %d: %+v", i, r)
			}
			n := ownerInt(t, env, "SELECT COUNT(*) FROM messages WHERE seq = "+p(1)+" AND thread_root = seq AND channel_id = "+p(2)+" AND task_id = "+p(3), //nolint:gosec // dialect placeholders only
				r.Seq, revs[i].ChannelID, r.TaskID)
			if n != 1 {
				t.Fatalf("revision %d: no message of seq %d in list %d", i, r.Seq, revs[i].ChannelID)
			}
		}

		counter := func() int64 {
			c, _, err := counters.Read(t.Context(), env.DB.SQL(), env.DB.Dialect())
			check(t, err)
			return c
		}
		before := counter()
		if _, err := writeTasks(t.Context(), env, sender, nil); err == nil {
			t.Fatal("empty call: no error")
		}
		if after := counter(); after != before {
			t.Fatalf("commit_order moved from %d to %d on an empty call", before, after)
		}
	})
}
