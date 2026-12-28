//go:build store

package search_test

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/search"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tasks"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
	"github.com/ericfitz/agentmesh/internal/words"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// Hook points are server-wide: no test here runs in parallel. The database is
// shared, so each test searches for words and tags of its own.

var inboxesOn = access.NewSettings(true, false)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// word is a word no other item holds.
func word(env *storetest.Env) string { return "q" + strings.TrimPrefix(env.Unique("w"), "w_") }

func principal(t *testing.T, env *storetest.Env, a fixture.Agent) access.Principal {
	t.Helper()
	p, err := tokens.NewStore(env.DB).Lookup(t.Context(), credential.Hash(a.Token))
	check(t, err)
	return p
}

func ownerExec(t *testing.T, tx *sql.Tx, env *storetest.Env, stmt string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(context.WithoutCancel(t.Context()), stmt, args...); err != nil {
		t.Fatal(env.DB.Describe("test setup", err))
	}
}

// write runs do in a transaction that holds a's identity row, as a handler's
// does.
func write(t *testing.T, env *storetest.Env, a fixture.Agent, do func(tx *sql.Tx, who access.IdentityView) error) {
	t.Helper()
	check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		who, err := idrow.LockLive(t.Context(), tx, env.DB.Dialect(), a.ID)
		if err != nil {
			return err
		}
		return do(tx, who)
	}))
}

// indexed waits until the item of table's row id is found by the first word of
// text; a text without a word is not waited for.
func indexed(t *testing.T, env *storetest.Env, table, key string, id int64, text string) {
	t.Helper()
	w := strings.Fields(strings.Trim(text, "!"))
	if len(w) == 0 {
		return
	}
	var row int64
	stmt := "SELECT search_id FROM " + table + " WHERE " + key + " = " + env.DB.Dialect().Placeholder(1)
	check(t, env.Owner.QueryRowContext(t.Context(), stmt, id).Scan(&row))
	fixture.AwaitMatch(t, env, row, w[0])
}

func chat(t *testing.T, env *storetest.Env, a fixture.Agent, ch int64, content string) (seq int64) {
	t.Helper()
	write(t, env, a, func(tx *sql.Tx, who access.IdentityView) error {
		out, err := messages.NewStore(env.DB).Append(t.Context(), tx, messages.NewMessage{ChannelID: ch, Sender: who, Content: content, SenderMayRead: true})
		seq = out.Seq
		return err
	})
	indexed(t, env, "messages", "seq", seq, content)
	return seq
}

func memoryActor(who access.IdentityView) memories.Actor {
	return memories.Actor{Sender: who, Charge: func(int64) error { return nil }}
}

func memory(t *testing.T, env *storetest.Env, a fixture.Agent, ch int64, content string, tags ...string) (it memories.Item) {
	t.Helper()
	write(t, env, a, func(tx *sql.Tx, who access.IdentityView) (err error) {
		it, err = memories.NewStore(env.DB).Create(t.Context(), tx, ch, memoryActor(who), memories.New{Content: content, Tags: tags})
		return err
	})
	indexed(t, env, "memories", "id", it.MemoryID, content)
	return it
}

func taskStore(env *storetest.Env) *tasks.Store { return tasks.NewStore(env.DB, 15*time.Minute) }

func taskActor(who access.IdentityView) tasks.Actor {
	return tasks.Actor{Sender: who, Charge: func(int64) error { return nil }}
}

func task(t *testing.T, env *storetest.Env, a fixture.Agent, list int64, n tasks.NewTask) (it tasks.Item) {
	t.Helper()
	write(t, env, a, func(tx *sql.Tx, who access.IdentityView) (err error) {
		it, err = taskStore(env).Create(t.Context(), tx, list, taskActor(who), n)
		return err
	})
	indexed(t, env, "tasks", "id", it.TaskID, n.Subject)
	return it
}

func find(t *testing.T, env *storetest.Env, p search.Params) ([]search.Hit, int64) {
	t.Helper()
	if p.Limit == 0 {
		p.Limit = 50
	}
	s := search.NewStore(env.DB, channels.NewStore(env.DB), messages.NewStore(env.DB))
	hits, next, err := s.Search(t.Context(), env.DB.SQL(), p)
	check(t, err)
	return hits, next
}

func ask(t *testing.T, env *storetest.Env, a fixture.Agent, query string) search.Params {
	t.Helper()
	p := search.Params{Caller: principal(t, env, a), Settings: inboxesOn}
	if query != "" {
		q, err := words.Parse(query)
		check(t, err)
		p.Query = &q
	}
	return p
}

func seqs(t *testing.T, env *storetest.Env, p search.Params) []int64 {
	t.Helper()
	hits, _ := find(t, env, p)
	var out []int64
	for _, h := range hits {
		out = append(out, h.Message.Seq)
	}
	return out
}

func want(t *testing.T, what string, got []int64, wanted ...int64) {
	t.Helper()
	if !slices.Equal(got, wanted) {
		t.Errorf("%s: got %v, want %v", what, got, wanted)
	}
}

// wantSet is want in any order.
func wantSet(t *testing.T, what string, got []int64, wanted ...int64) {
	t.Helper()
	slices.Sort(got)
	slices.Sort(wanted)
	want(t, what, got, wanted...)
}

func selectedIDs(t *testing.T, env *storetest.Env, stmt string, args []any) map[int64]bool {
	t.Helper()
	rows, err := env.DB.SQL().QueryContext(t.Context(), stmt, args...)
	if err != nil {
		t.Fatal(env.DB.Describe("test condition", err))
	}
	defer func() { _ = rows.Close() }()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		check(t, rows.Scan(&id))
		ids[id] = true
	}
	check(t, rows.Err())
	return ids
}

// TestRule_search_20_Condition: the SQL condition selects exactly the channels
// that access.MayRead allows, and without read those that access-13 shows.
func TestRule_search_20_Condition(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		scopeA, scopeB := fixture.NewScope(t, env, env.Unique("cond")), fixture.NewScope(t, env, env.Unique("cond"))
		agents := []fixture.Agent{ // each pair: named in the ACLs, then not
			fixture.NewAgent(t, env), fixture.NewAgent(t, env),
			fixture.NewAgent(t, env, fixture.WithScope(scopeA)), fixture.NewAgent(t, env, fixture.WithScope(scopeA)),
			fixture.NewAgent(t, env), fixture.NewAgent(t, env), // as humans
			fixture.NewAgent(t, env, fixture.WithAdmin()), fixture.NewAgent(t, env, fixture.WithAdmin()),
		}
		creators := []fixture.Agent{agents[1], agents[3], fixture.NewAgent(t, env, fixture.WithScope(scopeB))}
		var callers []access.Principal
		var ids []int64
		for i, a := range agents {
			p := principal(t, env, a)
			if i == 4 || i == 5 { // no operation creates a human yet
				p = access.NewPrincipal(a.ID, a.Name, access.Human, false, nil, time.Now().Add(time.Hour))
			}
			callers = append(callers, p)
			ids = append(ids, a.InboxID)
		}
		ids = append(ids, creators[2].InboxID)
		acls := [][]access.Entry{{}}
		for _, perm := range []access.Permissions{access.Read, access.Write, access.Admin, access.Read | access.Admin, access.Write | access.Admin} {
			for _, group := range []string{"everyone", "humans", "admins"} {
				acls = append(acls, []access.Entry{access.NewEntry(0, group, perm)})
			}
			acls = append(acls, []access.Entry{
				access.NewEntry(agents[0].ID, "", perm), access.NewEntry(agents[2].ID, "", perm),
				access.NewEntry(agents[4].ID, "", perm), access.NewEntry(agents[6].ID, "", perm)})
		}
		newKind := []func(*testing.T, *storetest.Env, fixture.Agent, ...access.Entry) int64{fixture.NewChannel, fixture.NewTaskList, fixture.NewMemoryChannel}
		for _, creator := range creators {
			for i, acl := range acls {
				ids = append(ids, newKind[i%len(newKind)](t, env, creator, acl...))
			}
		}

		type loaded struct {
			view access.ChannelView
			acl  []access.Entry
		}
		chs := channels.NewStore(db)
		var all []loaded
		for _, id := range ids {
			ch, err := chs.Get(ctx, db.SQL(), id)
			check(t, err)
			acl, err := chs.ACL(ctx, db.SQL(), id)
			check(t, err)
			all = append(all, loaded{ch.View, acl})
		}
		for _, enabled := range []bool{false, true} {
			settings := access.NewSettings(enabled, false)
			for i, p := range callers {
				for _, read := range []bool{false, true} {
					b := &dialect.Binder{D: db.Dialect()}
					// The values are bound in the order of the text.
					stmt := "SELECT v.id FROM " + channels.LiveView(b) + " v WHERE v.id IN ("
					for j, id := range ids {
						if j > 0 {
							stmt += ", "
						}
						stmt += b.Bind(id)
					}
					stmt += ") AND " + channels.Condition(b, p, settings, read)
					selected := selectedIDs(t, env, stmt, b.Args)
					allowed := 0
					for j, id := range ids {
						ch, acl := all[j].view, all[j].acl
						var may bool
						if read {
							may = access.MayRead(p, ch, acl, settings)
						} else {
							d, err := access.DecideChannel(&p, "get_channel", ch, acl, false, settings)
							check(t, err)
							may = d.Allowed()
						}
						if may {
							allowed++
						}
						if may != selected[id] {
							t.Errorf("caller %d, inboxes %v, read %v, %s with %d entries: access %v, condition %v", i, enabled, read, ch.Name(), len(acl), may, selected[id])
						}
					}
					// An administrator sees every channel here (access-13).
					if allowed == 0 || (read && allowed == len(ids)) {
						t.Errorf("caller %d, read %v: %d of %d allowed, the fixture decides nothing", i, read, allowed, len(ids))
					}
				}
			}
		}
	})
}

func TestRule_search_20(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		owner, reader := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		admin := fixture.NewAgent(t, env, fixture.WithAdmin())
		w := word(env)
		ch := fixture.NewChannel(t, env, owner, access.NewEntry(reader.ID, "", access.Read), access.NewEntry(owner.ID, "", access.Write))
		inChannel := chat(t, env, owner, ch, w)
		inInbox := chat(t, env, owner, reader.InboxID, w)

		wantSet(t, "reader", seqs(t, env, ask(t, env, reader, w)), inChannel, inInbox)
		want(t, "writer without read, and another's inbox", seqs(t, env, ask(t, env, owner, w)))
		want(t, "administrator without read", seqs(t, env, ask(t, env, admin, w)))
		p := ask(t, env, reader, w)
		p.Settings = access.NewSettings(false, false)
		want(t, "inboxes disabled", seqs(t, env, p), inChannel)

		check(t, channels.SetACLForTest(t.Context(), env.DB, ch, []access.Entry{access.NewEntry(reader.ID, "", access.Write)}))
		want(t, "revoked", seqs(t, env, ask(t, env, reader, w)), inInbox)
	})
}

// TestRule_search_21: a deleted item is not found while its search row is still
// there, nor is anything of a deleted channel.
func TestRule_search_21(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		ch, mem, list := fixture.NewChannel(t, env, a), fixture.NewMemoryChannel(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		c := chat(t, env, a, ch, w)
		m := memory(t, env, a, mem, w, "t-"+w)
		k := task(t, env, a, list, tasks.NewTask{Subject: w})
		wantSet(t, "before", seqs(t, env, ask(t, env, a, w)), c, m.Seq, k.Seq)

		// The items go and their search rows stay (an identity column takes no
		// old id, so the rows cannot be put back after a delete).
		p := env.DB.Dialect().Placeholder(1)
		tx, err := env.Owner.BeginTx(t.Context(), nil)
		check(t, err)
		defer func() { _ = tx.Rollback() }()
		ownerExec(t, tx, env, "DELETE FROM messages WHERE seq = "+p, c)
		for _, table := range []string{"memory_revision_tags", "memory_revisions", "messages"} {
			ownerExec(t, tx, env, "DELETE FROM "+table+" WHERE memory_id = "+p, m.MemoryID)
		}
		ownerExec(t, tx, env, "DELETE FROM memories WHERE id = "+p, m.MemoryID)
		for _, table := range []string{"task_revisions", "messages"} {
			ownerExec(t, tx, env, "DELETE FROM "+table+" WHERE task_id = "+p, k.TaskID)
		}
		ownerExec(t, tx, env, "DELETE FROM tasks WHERE id = "+p, k.TaskID)
		check(t, tx.Commit())
		want(t, "deleted", seqs(t, env, ask(t, env, a, w)))
		tagged := ask(t, env, a, "")
		tagged.Tags = []string{"t-" + w}
		want(t, "deleted, by tag", seqs(t, env, tagged))

		kept := chat(t, env, a, ch, w)
		want(t, "a new item", seqs(t, env, ask(t, env, a, w)), kept)
		check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			s := channels.NewStore(env.DB)
			if _, err := s.LockLive(t.Context(), tx, ch); err != nil {
				return err
			}
			return s.Hide(t.Context(), tx, ch)
		}))
		want(t, "deleted channel", seqs(t, env, ask(t, env, a, w)))
	})
}

// TestRule_search_20_OtherTeam: what another team writes changes no hit, score,
// order or next, although it holds the same words and many more under the same
// prefix.
func TestRule_search_20_OtherTeam(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var teams [2]struct {
			a              fixture.Agent
			ch, mem, tasks int64
		}
		for i := range teams {
			x := &teams[i]
			x.a = fixture.NewAgent(t, env, fixture.WithScope(fixture.NewScope(t, env, env.Unique("team"))))
			x.ch, x.mem = fixture.NewChannel(t, env, x.a), fixture.NewMemoryChannel(t, env, x.a)
			x.tasks = fixture.NewTaskList(t, env, x.a)
		}
		us, them := teams[0], teams[1]
		w, pre, tag := word(env), word(env), "t-"+word(env)
		chat(t, env, us.a, us.ch, w+" lantern "+w+" lantern "+w)
		chat(t, env, us.a, us.ch, w+" lantern")
		chat(t, env, us.a, us.ch, pre+"aa "+pre+"bb "+pre+"bb")
		memory(t, env, us.a, us.mem, pre+"aa "+w, tag)
		memory(t, env, us.a, us.mem, w+" "+w, tag)
		task(t, env, us.a, us.tasks, tasks.NewTask{Subject: w + " " + pre + "cc"})

		tagged := ask(t, env, us.a, "")
		tagged.Tags = []string{tag}
		asks := []search.Params{ask(t, env, us.a, w), ask(t, env, us.a, `"`+w+` lantern"`), ask(t, env, us.a, pre+"*"), ask(t, env, us.a, w+" "+pre+"*"), tagged}
		type answer struct {
			seqs   []int64
			scores []float64
			next   int64
		}
		answers := func() (out []answer) {
			for _, p := range asks {
				for _, limit := range []int{2, 50} {
					p.Limit = limit
					hits, next := find(t, env, p)
					if len(hits) == 0 {
						t.Fatal("a search of the own team found nothing")
					}
					a := answer{next: next}
					for _, h := range hits {
						a.seqs, a.scores = append(a.seqs, h.Message.Seq), append(a.scores, h.Score)
					}
					out = append(out, a)
				}
			}
			return out
		}
		before := answers()

		many := strings.Repeat(w+" lantern "+pre+"aa ", 5)
		for i := range 40 {
			many += " " + pre + "x" + strconv.Itoa(i)
		}
		for range 4 {
			chat(t, env, them.a, them.ch, many)
			chat(t, env, them.a, them.a.InboxID, many)
		}
		memory(t, env, them.a, them.mem, many, tag)
		task(t, env, them.a, them.tasks, tasks.NewTask{Subject: w + " " + pre + "aa", Description: many})

		for i, got := range answers() {
			was := before[i]
			if !slices.Equal(got.seqs, was.seqs) || !slices.Equal(got.scores, was.scores) || got.next != was.next {
				t.Errorf("answer %d changed: %+v, was %+v", i, got, was)
			}
		}
	})
}

func TestRule_search_12(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w, tag := word(env), word(env)
		mem := fixture.NewMemoryChannel(t, env, a)
		both := memory(t, env, a, mem, w, tag+":one", tag+"-two").Seq
		one := memory(t, env, a, mem, w, tag+":one").Seq
		wordless := memory(t, env, a, mem, "!!!", tag+":one").Seq
		chat(t, env, a, fixture.NewChannel(t, env, a), w+" "+tag)
		for _, c := range []struct {
			query string
			tags  []string
			want  []int64
		}{
			{"", []string{tag + ":one"}, []int64{wordless, one, both}},
			{"", []string{tag + "*"}, []int64{wordless, one, both}},
			{"", []string{tag + "-*"}, []int64{both}},
			{"", []string{tag + ":*", tag + "-two"}, []int64{both}},
			{"", []string{tag}, nil},
			{"", []string{tag + ":one", tag + "-none"}, nil},
			{w, []string{tag + ":one"}, []int64{one, both}},
		} {
			p := ask(t, env, a, c.query)
			p.Tags, p.Newest = c.tags, true
			want(t, c.query+" "+strings.Join(c.tags, " "), seqs(t, env, p), c.want...)
		}
		p := ask(t, env, a, "")
		p.Tags, p.Kinds = []string{tag + "*"}, []string{"chat", "task"}
		want(t, "tags rule out other kinds", seqs(t, env, p))
	})
}

func TestRule_search_17(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		ch := fixture.NewChannel(t, env, a)
		three := chat(t, env, a, ch, w+" "+w+" "+w)
		first := chat(t, env, a, ch, w+" and more")
		second := chat(t, env, a, ch, w+" and more")
		p := ask(t, env, a, w)
		want(t, "relevance", seqs(t, env, p), three, second, first)
		p.Newest = true
		want(t, "newest", seqs(t, env, p), second, first, three)
		hits, _ := find(t, env, ask(t, env, a, w))
		if hits[0].Score <= hits[1].Score || hits[1].Score != hits[2].Score || hits[0].Message.Content != w+" "+w+" "+w {
			t.Errorf("scores %v %v %v, content %q", hits[0].Score, hits[1].Score, hits[2].Score, hits[0].Message.Content)
		}
	})
}

func TestRule_search_18(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		ch := fixture.NewChannel(t, env, a)
		var written []int64
		for range 3 {
			written = append(written, chat(t, env, a, ch, w))
		}
		p := ask(t, env, a, w)
		p.Newest, p.Limit = true, 2
		hits, next := find(t, env, p)
		if len(hits) != 2 || next != written[1] {
			t.Fatalf("first page of %d hits, next %d, want %d", len(hits), next, written[1])
		}
		chat(t, env, a, ch, w)
		p.Before, p.Limit = next, 1 // the page ends exactly at its limit
		hits, next = find(t, env, p)
		if len(hits) != 1 || hits[0].Message.Seq != written[0] || next != 0 {
			t.Fatalf("second page %v, next %d", hits, next)
		}
	})
}

func TestRule_search_10_Filters(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		w := word(env)
		ch, mem, list := fixture.NewChannel(t, env, a), fixture.NewMemoryChannel(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		hidden := fixture.NewChannel(t, env, b, access.NewEntry(b.ID, "", access.Read|access.Write))
		c := chat(t, env, a, ch, w)
		m := memory(t, env, b, mem, w).Seq
		k := task(t, env, a, list, tasks.NewTask{Subject: w})
		chat(t, env, b, hidden, w)
		at := k.UpdatedAt
		early := at.Add(-time.Hour)
		for name, f := range map[string]struct {
			set  func(*search.Params)
			want []int64
		}{
			"none":        {func(*search.Params) {}, []int64{c, m, k.Seq}},
			"chat":        {func(p *search.Params) { p.Kinds = []string{"chat"} }, []int64{c}},
			"memory task": {func(p *search.Params) { p.Kinds = []string{"memory", "task"} }, []int64{m, k.Seq}},
			"channels":    {func(p *search.Params) { p.Channels = []int64{ch, list, hidden} }, []int64{c, k.Seq}},
			"sender":      {func(p *search.Params) { p.Sender = &b.ID }, []int64{m}},
			"since":       {func(p *search.Params) { p.Since = &at }, []int64{k.Seq}},
			"until":       {func(p *search.Params) { p.Until = &early }, nil},
			"until, at":   {func(p *search.Params) { p.Until = &at }, []int64{c, m, k.Seq}},
		} {
			p := ask(t, env, a, w)
			f.set(&p)
			wantSet(t, name, seqs(t, env, p), f.want...)
		}
	})
}

func TestRule_task_42_Search(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		list := fixture.NewCleanedTaskList(t, env, a)
		k := task(t, env, a, list, tasks.NewTask{Subject: w})
		comment := task(t, env, a, list, tasks.NewTask{Comment: true, Parent: &k.TaskID, Subject: w})
		p := ask(t, env, a, w)
		want(t, "without comments", seqs(t, env, p), k.Seq)
		p.Comments, p.Newest = true, true
		want(t, "with comments", seqs(t, env, p), comment.Seq, k.Seq)
	})
}

func TestRule_task_52_Search(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		list := fixture.NewCleanedTaskList(t, env, a)
		top := task(t, env, a, list, tasks.NewTask{Subject: "top"})
		parent := top.TaskID
		for range 6 {
			parent = task(t, env, a, list, tasks.NewTask{Subject: "between", Parent: &parent}).TaskID
		}
		deepest := task(t, env, a, list, tasks.NewTask{Subject: w, Parent: &parent})
		comment := task(t, env, a, list, tasks.NewTask{Comment: true, Parent: &deepest.TaskID, Subject: w})
		until := time.Now().Add(time.Hour)
		timed := task(t, env, a, list, tasks.NewTask{Subject: w, Deferral: tasks.Deferral{Until: &until}})
		passed := task(t, env, a, list, tasks.NewTask{Subject: w, Deferral: tasks.Deferral{Until: &until}})
		tx, err := env.Owner.BeginTx(t.Context(), nil)
		check(t, err)
		defer func() { _ = tx.Rollback() }()
		d := env.DB.Dialect()
		ownerExec(t, tx, env, "UPDATE tasks SET deferred_until = "+d.NowPlusMillis(d.Placeholder(1))+" WHERE id = "+d.Placeholder(2), -60000, passed.TaskID)
		check(t, tx.Commit())

		p := ask(t, env, a, w)
		p.Comments = true
		wantSet(t, "nothing above deferred", seqs(t, env, p), deepest.Seq, comment.Seq, passed.Seq)
		write(t, env, a, func(tx *sql.Tx, who access.IdentityView) error {
			_, err := taskStore(env).Defer(t.Context(), tx, list, top.TaskID, taskActor(who), tasks.Deferral{Indefinite: true})
			return err
		})
		wantSet(t, "the top task deferred", seqs(t, env, p), passed.Seq)
		p.Deferred = true
		wantSet(t, "deferred asked for", seqs(t, env, p), deepest.Seq, comment.Seq, timed.Seq, passed.Seq)
	})
}

// An item deleted after the statement is left out; one edited then comes back
// as it was; one whose channel the caller may no longer read is left out, by the
// second decision alone; next holds when every hit of the page is gone.
func TestSearch_RacesDelete(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		mem, list := fixture.NewMemoryChannel(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		edited := memory(t, env, a, mem, w+" as before")
		gone := memory(t, env, a, mem, w)
		k := task(t, env, a, list, tasks.NewTask{Subject: w})
		p := ask(t, env, a, w)
		p.Newest = true
		s := search.NewStore(env.DB, channels.NewStore(env.DB), messages.NewStore(env.DB))
		// A subtest of its own releases the hook point for the next call.
		during := func(name string, limit int, do func(*testing.T)) (hits []search.Hit, next int64) {
			p.Limit = limit
			t.Run(name, func(t *testing.T) {
				reached, release := hook.Pause(t, "search.before_read")
				defer release()
				type answer struct {
					hits []search.Hit
					next int64
					err  error
				}
				done := make(chan answer, 1)
				go func() {
					hits, next, err := s.Search(t.Context(), env.DB.SQL(), p)
					done <- answer{hits, next, err}
				}()
				select {
				case <-reached:
				case got := <-done:
					t.Fatalf("search ended before the hook: %v", got.err)
				}
				do(t)
				release()
				got := <-done
				check(t, got.err)
				hits, next = got.hits, got.next
			})
			return hits, next
		}

		hits, _ := during("deleted and edited", 3, func(t *testing.T) {
			write(t, env, a, func(tx *sql.Tx, who access.IdentityView) error {
				if _, err := memories.NewStore(env.DB).Delete(t.Context(), tx, mem, gone.MemoryID, memoryActor(who)); err != nil {
					return err
				}
				_, err := memories.NewStore(env.DB).Edit(t.Context(), tx, mem, edited.MemoryID, memoryActor(who), memories.Patch{Content: new(w + " as after")})
				return err
			})
		})
		if len(hits) != 2 || hits[0].Message.Seq != k.Seq || hits[1].Message.Seq != edited.Seq || hits[1].Message.Memory == nil || hits[1].Message.Memory.Content != w+" as before" {
			t.Fatalf("hits %+v", hits)
		}

		last := task(t, env, a, list, tasks.NewTask{Subject: w})
		hits, next := during("the whole page", 1, func(t *testing.T) {
			write(t, env, a, func(tx *sql.Tx, who access.IdentityView) error {
				_, err := taskStore(env).Delete(t.Context(), tx, list, last.TaskID, taskActor(who))
				return err
			})
		})
		if len(hits) != 0 || next != last.Seq {
			t.Fatalf("hits %v, next %d, want none and %d", hits, next, last.Seq)
		}

		p.Limit = 1
		first, was := find(t, env, p)
		if len(first) != 1 || was == 0 {
			t.Fatalf("before the revocation: %d hits, next %d", len(first), was)
		}
		hits, next = during("revoked", 1, func(t *testing.T) {
			check(t, channels.SetACLForTest(t.Context(), env.DB, first[0].Message.ChannelID, nil))
		})
		if len(hits) != 0 || next != was {
			t.Fatalf("revoked: hits %v, next %d, want none and %d", hits, next, was)
		}
	})
}
