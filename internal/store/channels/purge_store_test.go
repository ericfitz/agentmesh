//go:build store

package channels_test

import (
	"database/sql"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tasks"
)

func identityView(t *testing.T, db *store.DB, a fixture.Agent) access.IdentityView {
	t.Helper()
	v, err := idrow.View(t.Context(), db.SQL(), db.Dialect(), a.ID)
	check(t, err)
	return v
}

func countQuery(t *testing.T, db *store.DB, stmt string, args ...any) int64 {
	t.Helper()
	var n int64
	check(t, db.SQL().QueryRowContext(t.Context(), stmt, args...).Scan(&n))
	return n
}

// countChannelRows counts the rows that name the channel. Foreign keys rule out
// orphans among their children.
func countChannelRows(t *testing.T, db *store.DB, ch int64) map[string]int64 {
	t.Helper()
	p := db.Dialect().Placeholder(1)
	out := map[string]int64{"channels": countQuery(t, db, "SELECT COUNT(*) FROM channels WHERE id = "+p, ch)}
	for _, table := range []string{"messages", "tasks", "memories", "subscriptions", "acl_identities", "acl_groups"} {
		out[table] = countQuery(t, db, "SELECT COUNT(*) FROM "+table+" WHERE channel_id = "+p, ch)
	}
	return out
}

func channelSearchIDs(t *testing.T, db *store.DB, ch int64) []int64 {
	t.Helper()
	p := db.Dialect().Placeholder(1)
	var out []int64
	for _, q := range []string{
		"SELECT search_id FROM messages WHERE channel_id = " + p + " AND search_id IS NOT NULL",
		"SELECT search_id FROM tasks WHERE channel_id = " + p,
		"SELECT search_id FROM memories WHERE channel_id = " + p,
	} {
		func() {
			rows, err := db.SQL().QueryContext(t.Context(), q, ch)
			check(t, err)
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id int64
				check(t, rows.Scan(&id))
				out = append(out, id)
			}
			check(t, rows.Err())
		}()
	}
	return out
}

func countSearchIDs(t *testing.T, db *store.DB, ids []int64) int64 {
	t.Helper()
	var n int64
	p := db.Dialect().Placeholder(1)
	for _, id := range ids {
		n += countQuery(t, db, "SELECT COUNT(*) FROM search_items WHERE id = "+p, id)
	}
	return n
}

func seedChatMessages(t *testing.T, db *store.DB, ch int64, sender fixture.Agent, count int) []int64 {
	t.Helper()
	ms := messages.NewStore(db)
	v := identityView(t, db, sender)
	seqs := make([]int64, 0, count)
	for i := range count {
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			app, err := ms.Append(t.Context(), tx, messages.NewMessage{
				ChannelID: ch,
				Sender:    v,
				Subject:   "purge subject",
				Content:   "purge content",
				Metadata:  map[string]string{"k": "v", "n": strconv.Itoa(i)},
			})
			if err != nil {
				return err
			}
			seqs = append(seqs, app.Seq)
			return nil
		}))
	}
	return seqs
}

func subscribeAndOpen(t *testing.T, env *storetest.Env, ch int64, agents ...fixture.Agent) {
	t.Helper()
	db := env.DB
	ds := delivery.NewStore(db, channels.NewStore(db), delivery.Options{
		Inboxes: true, SessionLease: time.Minute, SessionRetention: 24 * time.Hour,
		MaxSessionsPerIdentity: 10, MaxSubscriptionsPerIdentity: 100,
		CatchupMaxAge: 24 * time.Hour, CatchupMaxMessages: 100,
	})
	for _, a := range agents {
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(t.Context(), tx, db.Dialect(), a.ID); err != nil {
				return err
			}
			locked, err := ds.LockSubscription(t.Context(), tx, a.ID, ch)
			if err != nil {
				return err
			}
			_, _, err = locked.Subscribe(t.Context(), false)
			return err
		}))
		fixture.OpenSession(t, env, a)
	}
}

func seedTaskTree(t *testing.T, db *store.DB, list int64, sender fixture.Agent) {
	t.Helper()
	ts := tasks.NewStore(db, time.Minute)
	v := identityView(t, db, sender)
	actor := tasks.Actor{
		Sender:   v,
		Context:  map[string]string{"ctx": "val"},
		Charge:   func(int64) error { return nil },
		Readable: map[int64]bool{list: true},
	}
	createTask := func(n tasks.NewTask) int64 {
		var it tasks.Item
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(t.Context(), tx, db.Dialect(), sender.ID); err != nil {
				return err
			}
			var err error
			it, err = ts.Create(t.Context(), tx, list, actor, n)
			return err
		}))
		return it.TaskID
	}
	rootID := createTask(tasks.NewTask{Subject: "root task", Description: "root", Metadata: map[string]string{"m": "1"}})
	childID := createTask(tasks.NewTask{Subject: "child task", Parent: &rootID, Metadata: map[string]string{"m": "2"}})
	grandID := createTask(tasks.NewTask{
		Subject:    "grandchild task",
		Parent:     &childID,
		References: []messages.TaskRef{{Type: "relates_to", Target: rootID}},
	})
	_ = createTask(tasks.NewTask{Comment: true, Subject: "comment", Parent: &grandID})
}

func seedMemories(t *testing.T, db *store.DB, ch int64, sender fixture.Agent, count int) {
	t.Helper()
	ms := memories.NewStore(db)
	v := identityView(t, db, sender)
	actor := memories.Actor{
		Sender:  v,
		Context: map[string]string{"ctx": "mem"},
		Charge:  func(int64) error { return nil },
	}
	for range count {
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(t.Context(), tx, db.Dialect(), sender.ID); err != nil {
				return err
			}
			it, err := ms.Create(t.Context(), tx, ch, actor, memories.New{
				Subject:  "mem subject",
				Content:  "mem body",
				Tags:     []string{"tag-a", "tag-b"},
				Metadata: map[string]string{"mk": "mv"},
			})
			if err != nil {
				return err
			}
			sub := "edited"
			_, err = ms.Edit(t.Context(), tx, ch, it.MemoryID, actor, memories.Patch{Subject: &sub})
			return err
		}))
	}
}

func TestRule_channel_12_PurgeAllData(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		owner := fixture.NewAgent(t, env, fixture.WithAdmin())
		a2 := fixture.NewAgent(t, env)
		a3 := fixture.NewAgent(t, env)
		retiree := fixture.NewAgent(t, env)

		acl := []access.Entry{
			access.NewEntry(owner.ID, "", access.Read|access.Write|access.Admin),
			access.NewEntry(a2.ID, "", access.Read|access.Write),
			access.NewEntry(a3.ID, "", access.Read),
			access.NewEntry(0, "everyone", access.Read),
			access.NewEntry(0, "admins", access.Read|access.Write|access.Admin),
		}

		// Hidden channels covering every kind: chat, tasks, memory, retired inbox.
		chatCh := fixture.NewChannel(t, env, owner, acl...)
		taskCh := fixture.NewTaskList(t, env, owner, acl...)
		memCh := fixture.NewMemoryChannel(t, env, owner, acl...)
		liveChat := fixture.NewChannel(t, env, owner, acl...)
		liveTask := fixture.NewCleanedTaskList(t, env, owner)

		chatSeqs := seedChatMessages(t, db, chatCh, owner, 4)
		// Redact one chat message and append a notice so purge covers NULL search_id and event detail rows.
		ms := messages.NewStore(db)
		ownerView := identityView(t, db, owner)
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := channels.NewStore(db).LockLive(t.Context(), tx, chatCh); err != nil {
				return err
			}
			if _, err := ms.Redact(t.Context(), tx, chatCh, chatSeqs[0]); err != nil {
				return err
			}
			_, err := ms.AppendEvent(t.Context(), tx, ownerView, nil, chatCh, "notice", `{"kind":"redacted","seq":`+strconv.FormatInt(chatSeqs[0], 10)+`}`)
			return err
		}))
		seedChatMessages(t, db, liveChat, owner, 2)
		seedChatMessages(t, db, retiree.InboxID, owner, 3)
		subscribeAndOpen(t, env, chatCh, owner, a2, a3)
		subscribeAndOpen(t, env, liveChat, owner, a2)
		seedTaskTree(t, db, taskCh, owner)
		seedTaskTree(t, db, liveTask, owner)
		seedMemories(t, db, memCh, owner, 3)

		// Retire retiree so its inbox is hidden (channel-20).
		del := delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: true})
		ids := identities.NewStore(db, identities.Seams{Inbox: del, Retire: del})
		check(t, db.InTx(t.Context(), func(tx *sql.Tx) error {
			rv, err := idrow.LockLive(t.Context(), tx, db.Dialect(), retiree.ID)
			if err != nil {
				return err
			}
			_, _, err = ids.Retire(t.Context(), tx, rv, false)
			return err
		}))
		hide(t, env, chatCh)
		hide(t, env, taskCh)
		hide(t, env, memCh)

		hidden := []int64{chatCh, taskCh, memCh, retiree.InboxID}
		var doomedSearch []int64
		for _, ch := range hidden {
			doomedSearch = append(doomedSearch, channelSearchIDs(t, db, ch)...)
		}
		if len(doomedSearch) == 0 {
			t.Fatal("expected search_items rows before purge")
		}
		liveSearch := append(channelSearchIDs(t, db, liveChat), channelSearchIDs(t, db, liveTask)...)
		liveChatBefore := countChannelRows(t, db, liveChat)
		liveTaskBefore := countChannelRows(t, db, liveTask)

		batches := hook.Count(t, "channels.purge.batch")
		cs := channels.NewStore(db)
		check(t, cs.PurgeWithBatch(t.Context(), 2))

		if batches() < 5 {
			t.Fatalf("purge batches = %d, want multiple bounded batches", batches())
		}
		for _, ch := range hidden {
			for table, n := range countChannelRows(t, db, ch) {
				if n != 0 {
					t.Errorf("hidden channel %d: %s still has %d rows", ch, table, n)
				}
			}
		}
		if n := countSearchIDs(t, db, doomedSearch); n != 0 {
			t.Errorf("purged search_items still has %d rows", n)
		}
		if got := countChannelRows(t, db, liveChat); !maps.Equal(got, liveChatBefore) {
			t.Errorf("live chat %v, want %v", got, liveChatBefore)
		}
		if got := countChannelRows(t, db, liveTask); !maps.Equal(got, liveTaskBefore) {
			t.Errorf("live task list %v, want %v", got, liveTaskBefore)
		}
		if got := countSearchIDs(t, db, liveSearch); got != int64(len(liveSearch)) {
			t.Errorf("live search_items = %d, want %d", got, len(liveSearch))
		}
		// Second run is a clean no-op.
		check(t, cs.PurgeWithBatch(t.Context(), 2))
	})
}

// Hidden channels do not count against the subscription limit, so their
// cursors go with the delete, not with the purge (ADR 0005 Decision 60).
func TestRule_channel_12_HideDropsCursors(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		owner := fixture.NewAgent(t, env)
		acl := access.NewEntry(owner.ID, "", access.Read|access.Write|access.Admin)
		gone, kept := fixture.NewChannel(t, env, owner, acl), fixture.NewChannel(t, env, owner, acl)
		subscribeAndOpen(t, env, gone, owner)
		subscribeAndOpen(t, env, kept, owner)
		cursors := func(ch int64) int64 {
			return countQuery(t, env.DB, "SELECT COUNT(*) FROM cursors c JOIN subscriptions s ON s.id = c.subscription_id WHERE s.channel_id = "+env.DB.Dialect().Placeholder(1), ch)
		}
		live := cursors(kept)
		if cursors(gone) == 0 || live == 0 {
			t.Fatal("expected cursors on both channels")
		}
		hide(t, env, gone)
		if n := cursors(gone); n != 0 {
			t.Errorf("hidden channel keeps %d cursors", n)
		}
		if n := cursors(kept); n != live {
			t.Errorf("live channel has %d cursors, want %d", n, live)
		}
	})
}

// An open that read the channel as live may commit its cursor after the purge
// removed the cursors and before it removes the subscriptions. The purge leaves
// that channel for its next pass and reports nothing.
func TestRule_channel_12_PurgeCursorFromOpen(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		owner := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, owner, access.NewEntry(owner.ID, "", access.Read|access.Write|access.Admin))
		subscribeAndOpen(t, env, ch, owner)
		cs := channels.NewStore(db)
		check(t, cs.PurgeWithBatch(t.Context(), 100)) // what earlier tests hid would reach the pause first

		seeded, commit := hook.Pause(t, "delivery.open.after_cursors")
		opened := make(chan error, 1)
		go func() {
			ds := delivery.NewStore(db, channels.NewStore(db), delivery.Options{
				Inboxes: true, SessionLease: time.Minute, SessionRetention: 24 * time.Hour, MaxSessionsPerIdentity: 10,
				CatchupMaxAge: 24 * time.Hour, CatchupMaxMessages: 100,
			})
			opened <- db.InTx(t.Context(), func(tx *sql.Tx) error {
				v, err := idrow.LockLive(t.Context(), tx, db.Dialect(), owner.ID)
				if err != nil {
					return err
				}
				_, err = ds.Open(t.Context(), tx, delivery.OpenParams{Identity: v})
				return err
			})
		}()
		<-seeded
		hide(t, env, ch)

		between, deleteParents := hook.Pause(t, "channels.purge.children")
		purged := make(chan error, 1)
		go func() { purged <- cs.PurgeWithBatch(t.Context(), 100) }()
		<-between
		commit()
		check(t, <-opened)
		deleteParents()
		check(t, <-purged)
		if countChannelRows(t, db, ch)["channels"] != 1 {
			t.Fatal("the race did not happen: the channel is already gone")
		}
		check(t, cs.PurgeWithBatch(t.Context(), 100))
		for table, n := range countChannelRows(t, db, ch) {
			if n != 0 {
				t.Errorf("%s still has %d rows", table, n)
			}
		}
	})
}

func TestRule_channel_12_PurgeConcurrentOverlap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		owner := fixture.NewAgent(t, env, fixture.WithAdmin())
		ch := fixture.NewChannel(t, env, owner)
		seedChatMessages(t, db, ch, owner, 5)
		hide(t, env, ch)

		reached, release := hook.Pause(t, "channels.purge.batch")
		cs := channels.NewStore(db)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- cs.PurgeWithBatch(t.Context(), 2)
		}()
		<-reached
		// Second overlapping pass simulates a lost maintenance lease.
		errs <- cs.PurgeWithBatch(t.Context(), 2)
		release()
		wg.Wait()
		close(errs)

		for err := range errs {
			check(t, err)
		}
		for table, n := range countChannelRows(t, db, ch) {
			if n != 0 {
				t.Errorf("after overlapping purge %s = %d, want 0", table, n)
			}
		}
	})
}
