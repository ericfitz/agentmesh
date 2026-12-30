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

func chat(t *testing.T, env *storetest.Env, a fixture.Agent, ch int64, content string) (seq int64) {
	t.Helper()
	write(t, env, a, func(tx *sql.Tx, who access.IdentityView) error {
		out, err := messages.NewStore(env.DB).Append(t.Context(), tx, messages.NewMessage{ChannelID: ch, Sender: who, Content: content, SenderMayRead: true})
		seq = out.Seq
		return err
	})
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
// prefix. On Oracle the answers are compared while the other team's rows are
// normally still waiting for the index sync, and again from a synced index.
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
		asks := []search.Params{ask(t, env, us.a, w), ask(t, env, us.a, `"`+w+` lantern"`), ask(t, env, us.a, pre+"*"), ask(t, env, us.a, w+" "+pre+"*"),
			ask(t, env, us.a, strings.Repeat(w+" ", 31)+pre+"*"), tagged}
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
		same := func(when string) {
			for i, got := range answers() {
				was := before[i]
				if !slices.Equal(got.seqs, was.seqs) || !slices.Equal(got.scores, was.scores) || got.next != was.next {
					t.Errorf("%s: answer %d changed: %+v, was %+v", when, i, got, was)
				}
			}
		}
		same("before the sync")
		fixture.SyncIndex(t, env)
		same("after the sync")

		// The own team's write made after the sync is found at once.
		late := chat(t, env, us.a, us.ch, w)
		if got := seqs(t, env, ask(t, env, us.a, w)); !slices.Contains(got, late) {
			t.Errorf("own write after the sync: hits %v, want %d among them", got, late)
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

func TestRule_search_10_Filters(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		w := word(env)
		ch, mem, list := fixture.NewChannel(t, env, a), fixture.NewMemoryChannel(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		hidden := fixture.NewChannel(t, env, b, access.NewEntry(b.ID, "", access.Read|access.Write))
		c := chat(t, env, a, ch, w)
		i := chat(t, env, b, a.InboxID, w)
		m := memory(t, env, b, mem, w).Seq
		k := task(t, env, a, list, tasks.NewTask{Subject: w})
		chat(t, env, b, hidden, w)
		at := k.UpdatedAt
		early := at.Add(-time.Hour)
		for name, f := range map[string]struct {
			set  func(*search.Params)
			want []int64
		}{
			"none":        {func(*search.Params) {}, []int64{c, i, m, k.Seq}},
			"inboxes off": {func(p *search.Params) { p.Settings = access.NewSettings(false, false) }, []int64{c, m, k.Seq}},
			"chat":        {func(p *search.Params) { p.Kinds = []string{"chat"} }, []int64{c, i}},
			"memory task": {func(p *search.Params) { p.Kinds = []string{"memory", "task"} }, []int64{m, k.Seq}},
			"channels":    {func(p *search.Params) { p.Channels = []int64{ch, list, hidden} }, []int64{c, k.Seq}},
			"sender":      {func(p *search.Params) { p.Sender = &b.ID }, []int64{i, m}},
			"since":       {func(p *search.Params) { p.Since = &at }, []int64{k.Seq}},
			"until":       {func(p *search.Params) { p.Until = &early }, nil},
			"until, at":   {func(p *search.Params) { p.Until = &at }, []int64{c, i, m, k.Seq}},
		} {
			p := ask(t, env, a, w)
			f.set(&p)
			wantSet(t, name, seqs(t, env, p), f.want...)
		}

		// next does not tell a writer without read that items match.
		unread := fixture.NewChannel(t, env, b, access.NewEntry(a.ID, "", access.Write), access.NewEntry(b.ID, "", access.Read|access.Write))
		chat(t, env, b, unread, w)
		chat(t, env, b, unread, w)
		p := ask(t, env, a, w)
		p.Channels, p.Newest, p.Limit = []int64{unread}, true, 1
		if hits, next := find(t, env, p); len(hits) != 0 || next != 0 {
			t.Errorf("write without read: %d hits, next %d; want none and 0", len(hits), next)
		}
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

// brokenQueryer sends the search statement with a table that does not exist.
type brokenQueryer struct {
	dialect.Queryer
	table string
}

func (b brokenQueryer) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	return b.Queryer.QueryContext(ctx, strings.ReplaceAll(stmt, "search_items", b.table), args...)
}

// An engine error inside the statement fails the search, with no hit, no next
// and none of the engine's text, which can hold the words of a query.
func TestSearch_EngineError(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		chat(t, env, a, fixture.NewChannel(t, env, a), w)
		s := search.NewStore(env.DB, channels.NewStore(env.DB), messages.NewStore(env.DB))
		p := ask(t, env, a, w)
		p.Limit = 50
		hits, next, err := s.Search(t.Context(), brokenQueryer{env.DB.SQL(), w}, p)
		if err == nil || len(hits) != 0 || next != 0 {
			t.Fatalf("%d hits, next %d, error %v", len(hits), next, err)
		}
		if strings.Contains(strings.ToLower(err.Error()), w) {
			t.Errorf("the error holds the engine's text: %v", err)
		}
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

func flag(t *testing.T, env *storetest.Env, it memories.Item) {
	t.Helper()
	check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		return memories.NewStore(env.DB).Feedback(t.Context(), tx, []memories.Verdict{{Memory: it.MemoryID, Incorrect: true}})
	}))
}

// TestRule_memory_33: a flagged memory comes after every other hit in both
// orders, before the limit, and newest pages cross into the flagged ones.
func TestRule_memory_33(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		w := word(env)
		ch, mem, list := fixture.NewChannel(t, env, a), fixture.NewMemoryChannel(t, env, a), fixture.NewCleanedTaskList(t, env, a)
		u1 := chat(t, env, a, ch, w)
		f1 := memory(t, env, a, mem, strings.Repeat(w+" ", 5))
		u2 := memory(t, env, a, mem, w).Seq
		f2 := memory(t, env, a, mem, w)
		u3 := task(t, env, a, list, tasks.NewTask{Subject: w}).Seq
		p := ask(t, env, a, w)
		p.Limit = 1
		want(t, "the best score", seqs(t, env, p), f1.Seq)
		flag(t, env, f1)
		flag(t, env, f2)

		p.Limit = 3
		wantSet(t, "relevance, cut", seqs(t, env, p), u1, u2, u3)
		p.Limit = 50
		hits, _ := find(t, env, p)
		var got []int64
		for _, h := range hits {
			got = append(got, h.Message.Seq)
			if h.Incorrect != (h.Message.Seq == f1.Seq || h.Message.Seq == f2.Seq) {
				t.Errorf("hit %d: incorrect %v", h.Message.Seq, h.Incorrect)
			}
		}
		if len(got) != 5 || got[3] != f1.Seq || got[4] != f2.Seq {
			t.Errorf("relevance: %v", got)
		}

		p.Newest = true
		want(t, "newest", seqs(t, env, p), u3, u2, u1, f2.Seq, f1.Seq)
		for _, limit := range []int{1, 2, 3} {
			p.Limit, p.Before = limit, 0
			var paged []int64
			for pages := 0; pages < 6; pages++ {
				hits, next := find(t, env, p)
				for _, h := range hits {
					paged = append(paged, h.Message.Seq)
				}
				if p.Before = next; next == 0 {
					break
				}
			}
			want(t, "pages of "+strconv.Itoa(limit), paged, u3, u2, u1, f2.Seq, f1.Seq)
		}
	})
}

// TestRule_memory_41_Search: a pruned memory is no hit for an agent, by word
// and by tag, and takes no place on its page; a human finds it.
func TestRule_memory_41_Search(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, person := fixture.NewAgent(t, env), fixture.NewAgent(t, env, fixture.WithHuman())
		p := env.DB.Dialect().Placeholder
		w, tag := word(env), "t-"+word(env)
		mem := fixture.NewMemoryChannel(t, env, a, access.NewEntry(a.ID, "", access.Read|access.Write), access.NewEntry(person.ID, "", access.Read))
		kept := memory(t, env, a, mem, w, tag).Seq
		gone := memory(t, env, a, mem, w, tag)
		_, err := env.Owner.ExecContext(t.Context(), "UPDATE memories SET pruned = "+p(1)+" WHERE id = "+p(2), env.DB.Dialect().Bool(true), gone.MemoryID) //nolint:gosec // dialect placeholders only
		check(t, err)
		for name, c := range map[string]struct {
			query string
			tags  []string
		}{"word": {query: w}, "tag": {tags: []string{tag}}, "word and tag prefix": {w, []string{tag + "*"}}} {
			q := ask(t, env, a, c.query)
			q.Tags, q.Newest, q.Limit = c.tags, true, 1
			hits, next := find(t, env, q)
			if len(hits) != 1 || hits[0].Message.Seq != kept || next != 0 {
				t.Errorf("an agent, by %s: %d hits, next %d; want the live one and 0", name, len(hits), next)
			}
			q.Caller, q.Limit = principal(t, env, person), 50
			hits, _ = find(t, env, q)
			if len(hits) != 2 || hits[0].Message.Seq != gone.Seq || !hits[0].Pruned || hits[1].Message.Seq != kept || hits[1].Pruned {
				t.Errorf("a human, by %s: %+v; want the pruned one, marked, and the live one", name, hits)
			}
		}
	})
}
