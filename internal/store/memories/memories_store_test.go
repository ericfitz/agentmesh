//go:build store

package memories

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
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// The commit_order counter is server-wide, and so is a hook point: no test
// here runs in parallel.

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// actor reads the writer's stored row; its charge accepts everything.
func actor(t *testing.T, env *storetest.Env, a fixture.Agent) Actor {
	t.Helper()
	v, err := idrow.View(t.Context(), env.DB.SQL(), env.DB.Dialect(), a.ID)
	check(t, err)
	return Actor{Sender: v, Charge: func(int64) error { return nil }}
}

// inTx runs one write as a handler does: under the writer's identity row lock.
func inTx[T any](ctx context.Context, env *storetest.Env, who access.IdentityView, write func(*sql.Tx) (T, error)) (out T, err error) {
	err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), who.ID()); err != nil {
			return err
		}
		var err error
		out, err = write(tx)
		return err
	})
	return out, err
}

func create(ctx context.Context, env *storetest.Env, ch int64, a Actor, n New) (Item, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return NewStore(env.DB).Create(ctx, tx, ch, a, n)
	})
}

func edit(ctx context.Context, env *storetest.Env, ch, memory int64, a Actor, p Patch) (Item, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return NewStore(env.DB).Edit(ctx, tx, ch, memory, a, p)
	})
}

func remove(ctx context.Context, env *storetest.Env, ch, memory int64, a Actor) (messages.RevisionKey, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (messages.RevisionKey, error) {
		return NewStore(env.DB).Delete(ctx, tx, ch, memory, a)
	})
}

func history(t *testing.T, env *storetest.Env, ch, memory, before int64, limit int) ([]Item, int64) {
	t.Helper()
	items, next, err := NewStore(env.DB).History(t.Context(), env.DB.SQL(), ch, memory, before, limit, false)
	check(t, err)
	return items, next
}

func revisions(items []Item) (out []int64) {
	for _, it := range items {
		out = append(out, it.Revision)
	}
	return out
}

func ownerInt(t *testing.T, env *storetest.Env, stmt string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := env.Owner.QueryRowContext(t.Context(), stmt, args...).Scan(&n); err != nil {
		t.Fatal(env.DB.Describe("test read", err))
	}
	return n
}

// named counts the rows that name the memory: head, revisions, maps, tags and
// messages.
func named(t *testing.T, env *storetest.Env, memory int64) (n [5]int64) {
	t.Helper()
	p := env.DB.Dialect().Placeholder(1)
	for i, q := range []string{
		"SELECT COUNT(*) FROM memories WHERE id = ",
		"SELECT COUNT(*) FROM memory_revisions WHERE memory_id = ",
		"SELECT COUNT(*) FROM memory_revision_maps WHERE memory_id = ",
		"SELECT COUNT(*) FROM memory_revision_tags WHERE memory_id = ",
		"SELECT COUNT(*) FROM messages WHERE memory_id = ",
	} {
		n[i] = ownerInt(t, env, q+p, memory)
	}
	return n
}

// full is a memory with every optional field.
func full() New {
	return New{Subject: "s", Content: "c", Tags: []string{"b", "A"}, Metadata: map[string]string{"k": "v", "j": "w"}}
}

func TestRule_memory_01(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		a.Context = map[string]string{"host": "one"}
		var charged []int64
		a.Charge = func(n int64) error { charged = append(charged, n); return nil }
		made, err := create(t.Context(), env, ch, a, full())
		check(t, err)
		want := Item{MemoryRevision: messages.MemoryRevision{
			MemoryID: made.MemoryID, ChannelID: ch, Revision: 1, Subject: "s", Content: "c", Tags: []string{"a", "b"},
			Metadata: map[string]string{"k": "v", "j": "w"}, Context: a.Context,
			CreatedBy: x.ID, CreatedAt: made.UpdatedAt, Seq: made.Seq, UpdatedBy: x.ID, UpdatedAt: made.UpdatedAt,
		}, AccessedAt: made.AccessedAt}
		if made.MemoryID <= 0 || made.Seq <= 0 || made.UpdatedAt.IsZero() || made.AccessedAt.IsZero() || !reflect.DeepEqual(made, want) {
			t.Fatalf("created %+v", made)
		}
		// subject 1, content 1, tags 2, metadata 4, context 7.
		if !slices.Equal(charged, []int64{15}) {
			t.Fatalf("charged %v, want 15 once", charged)
		}
		got, err := NewStore(env.DB).Get(t.Context(), env.DB.SQL(), ch, made.MemoryID, false)
		check(t, err)
		if !reflect.DeepEqual(got, made) {
			t.Fatalf("get %+v, want %+v", got, made)
		}
	})
}

func TestRule_memory_02(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		made, err := create(t.Context(), env, ch, actor(t, env, x), full())
		check(t, err)
		content, value := "new", "z"
		got, err := edit(t.Context(), env, ch, made.MemoryID, actor(t, env, y),
			Patch{Content: &content, Metadata: map[string]*string{"k": &value, "m": &value}})
		check(t, err)
		if got.Revision != 2 || got.Content != "new" || got.Subject != "s" || !slices.Equal(got.Tags, made.Tags) ||
			!reflect.DeepEqual(got.Metadata, map[string]string{"k": "z", "j": "w", "m": "z"}) ||
			got.UpdatedBy != y.ID || got.CreatedBy != x.ID || !got.CreatedAt.Equal(made.CreatedAt) || got.AccessedAt.Before(made.AccessedAt) {
			t.Fatalf("edited %+v", got)
		}
		items, next := history(t, env, ch, made.MemoryID, 0, 10)
		old := got                               // the head of now
		old.MemoryRevision = made.MemoryRevision // the stored fields of then
		if next != 0 || !reflect.DeepEqual(items, []Item{got, old}) {
			t.Fatalf("history %d %+v", next, items)
		}
		first, ok, err := NewStore(env.DB).Revision(t.Context(), env.DB.SQL(), ch, made.MemoryID, 1, false)
		check(t, err)
		if !ok || !reflect.DeepEqual(first, old) {
			t.Fatalf("revision 1: %v %+v", ok, first)
		}
	})
}

func TestRule_memory_02_Remove(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		made, err := create(t.Context(), env, ch, a, full())
		check(t, err)
		empty := ""
		got, err := edit(t.Context(), env, ch, made.MemoryID, a, Patch{Metadata: map[string]*string{"k": &empty}})
		check(t, err)
		if !reflect.DeepEqual(got.Metadata, map[string]string{"j": "w"}) {
			t.Fatalf("metadata %v", got.Metadata)
		}
		got, err = edit(t.Context(), env, ch, made.MemoryID, a, Patch{Remove: []string{"subject", "tags", "metadata"}})
		check(t, err)
		read, err := NewStore(env.DB).Get(t.Context(), env.DB.SQL(), ch, made.MemoryID, false)
		check(t, err)
		for _, it := range []Item{got, read} {
			if it.Revision != 3 || it.Subject != "" || it.Tags != nil || it.Metadata != nil || it.Content != "c" {
				t.Fatalf("removed: %+v", it)
			}
		}

		many, more := map[string]string{}, "v"
		for i := range 32 {
			many[fmt.Sprint(i)] = "v"
		}
		wide, err := create(t.Context(), env, ch, a, New{Content: "c", Metadata: many})
		check(t, err)
		before := named(t, env, wide.MemoryID)
		_, err = edit(t.Context(), env, ch, wide.MemoryID, a, Patch{Metadata: map[string]*string{"one more": &more}})
		if !errors.Is(err, ErrMetadata) || named(t, env, wide.MemoryID) != before {
			t.Fatalf("33 entries: %v", err)
		}
	})
}

func TestRule_memory_02_NoChange(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		made, err := create(t.Context(), env, ch, a, New{Content: "c", Tags: []string{"a", "b"}})
		check(t, err)
		before := named(t, env, made.MemoryID)
		a.Context = map[string]string{"host": "two"}
		a.Charge = func(int64) error { t.Error("charged for no change"); return nil }
		content := "c"
		got, err := edit(t.Context(), env, ch, made.MemoryID, a, Patch{Content: &content, Tags: []string{"B", "a"}})
		check(t, err)
		if !reflect.DeepEqual(got, made) || named(t, env, made.MemoryID) != before {
			t.Fatalf("no change: %+v, was %+v", got, made)
		}
	})
}

func TestRule_memory_03(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		ax, ay := actor(t, env, x), actor(t, env, y)
		one := int64(1)
		for name, revision := range map[string]*int64{"with if_revision": &one, "without": nil} {
			t.Run(name, func(t *testing.T) {
				made, err := create(t.Context(), env, ch, ax, New{Content: "c"})
				check(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				reached, release := hook.Pause(t, "memories.write.locked")
				var a, b Item
				var errA, errB error
				doneA, doneB := make(chan struct{}), make(chan struct{})
				write := func(done chan struct{}, out *Item, outErr *error, by Actor, content string) {
					defer close(done)
					*out, *outErr = edit(ctx, env, ch, made.MemoryID, by, Patch{Content: &content, IfRevision: revision})
				}
				go write(doneA, &a, &errA, ax, "x")
				select {
				case <-reached:
				case <-doneA:
					t.Fatalf("the first edit ended before the lock: %v", errA)
				}
				go write(doneB, &b, &errB, ay, "y")
				select {
				case <-doneB:
					t.Fatalf("the second edit did not wait: %v", errB)
				case <-time.After(300 * time.Millisecond):
				}
				release()
				<-doneA
				<-doneB
				check(t, errA)
				if a.Revision != 2 {
					t.Fatalf("first edit: revision %d", a.Revision)
				}
				if revision != nil {
					if !errors.Is(errB, ErrRevision) {
						t.Fatalf("second edit: %v, want ErrRevision", errB)
					}
				} else if errB != nil || b.Revision != 3 {
					t.Fatalf("second edit: revision %d, %v", b.Revision, errB)
				}
			})
		}

		made, err := create(t.Context(), env, ch, ax, New{Content: "c"})
		check(t, err)
		content, stale := "c", int64(2)
		if _, err := edit(t.Context(), env, ch, made.MemoryID, ax, Patch{Content: &content, IfRevision: &stale}); !errors.Is(err, ErrRevision) {
			t.Fatalf("a stale if_revision that changes nothing: %v", err)
		}
	})
}

func TestRule_memory_05(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a, s := actor(t, env, x), NewStore(env.DB)
		a.Context = map[string]string{"host": "one"}
		made, err := create(t.Context(), env, ch, a, full())
		check(t, err)
		kept, err := create(t.Context(), env, ch, a, full())
		check(t, err)
		content := "new"
		_, err = edit(t.Context(), env, ch, made.MemoryID, a, Patch{Content: &content})
		check(t, err)
		others := named(t, env, kept.MemoryID)

		var charged []int64
		a.Charge = func(n int64) error { charged = append(charged, n); return nil }
		key, err := remove(t.Context(), env, ch, made.MemoryID, a)
		check(t, err)
		if key != (messages.RevisionKey{ID: made.MemoryID, Revision: 3}) || !slices.Equal(charged, []int64{1}) {
			t.Fatalf("delete: %+v, charged %v", key, charged)
		}
		if got := named(t, env, made.MemoryID); got != [5]int64{0, 0, 0, 0, 1} {
			t.Fatalf("rows left %v", got)
		}
		p := env.DB.Dialect().Placeholder(1)
		if n := ownerInt(t, env, "SELECT memory_revision FROM messages WHERE memory_id = "+p, made.MemoryID); n != 3 {
			t.Fatalf("final message revision %d", n)
		}
		if got := named(t, env, kept.MemoryID); got != others {
			t.Fatalf("another memory: %v, was %v", got, others)
		}

		_, getErr := s.Get(t.Context(), env.DB.SQL(), ch, made.MemoryID, false)
		_, editErr := edit(t.Context(), env, ch, made.MemoryID, a, Patch{Content: &content})
		_, againErr := remove(t.Context(), env, ch, made.MemoryID, a)
		for what, err := range map[string]error{"get": getErr, "edit": editErr, "delete": againErr} {
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("%s after delete: %v", what, err)
			}
		}
		if _, ok, err := s.Revision(t.Context(), env.DB.SQL(), ch, made.MemoryID, 1, false); ok || err != nil {
			t.Errorf("revision after delete: %v, %v", ok, err)
		}
	})
}

func TestRule_memory_07(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		revise := func(memory int64, from, to int, size int) {
			t.Helper()
			for i := from; i <= to; i++ {
				content := fmt.Sprintf("%0*d", size, i)
				_, err := edit(t.Context(), env, ch, memory, a, Patch{Content: &content})
				check(t, err)
			}
		}
		made, err := create(t.Context(), env, ch, a, New{Content: "1"})
		check(t, err)
		revise(made.MemoryID, 2, 5, 1)
		var before int64
		for _, want := range [][]int64{{5, 4}, {3, 2}, {1}} {
			items, next := history(t, env, ch, made.MemoryID, before, 2)
			wantNext := want[len(want)-1]
			if wantNext == 1 {
				wantNext = 0
			}
			if !slices.Equal(revisions(items), want) || next != wantNext {
				t.Fatalf("page %v, next %d; want %v", revisions(items), next, want)
			}
			before = next
		}
		_, _, err = NewStore(env.DB).History(t.Context(), env.DB.SQL(), ch, made.MemoryID, 6, 2, false)
		if !errors.Is(err, cursor.ErrInvalid) {
			t.Fatalf("before a revision that does not exist: %v", err)
		}

		// 17 revisions of 60000 bytes fit in 1 MiB; 18 do not.
		big, err := create(t.Context(), env, ch, a, New{Content: strings.Repeat("c", 60000)})
		check(t, err)
		revise(big.MemoryID, 2, 20, 60000)
		first, next := history(t, env, ch, big.MemoryID, 0, 200)
		rest, end := history(t, env, ch, big.MemoryID, next, 200)
		all := append(revisions(first), revisions(rest)...)
		if len(first) != 17 || end != 0 || len(all) != 20 {
			t.Fatalf("pages of %d and %d, next %d", len(first), len(rest), end)
		}
		for i, r := range all {
			if r != int64(20-i) {
				t.Fatalf("revisions %v", all)
			}
		}
	})
}

// TestMemory_ReadRacesDelete: a read held after its head read, while a delete
// commits, is ErrNotFound.
func TestMemory_ReadRacesDelete(t *testing.T) {
	history := func(before int64) func(context.Context, *Store, *sql.DB, int64, int64) error {
		return func(ctx context.Context, s *Store, db *sql.DB, ch, memory int64) error {
			_, _, err := s.History(ctx, db, ch, memory, before, 10, false)
			return err
		}
	}
	reads := []struct {
		name, point string
		read        func(context.Context, *Store, *sql.DB, int64, int64) error
	}{
		{"get", "memories.get.after_head", func(ctx context.Context, s *Store, db *sql.DB, ch, memory int64) error {
			_, err := s.Get(ctx, db, ch, memory, false)
			return err
		}},
		{"history from the newest", "memories.history.after_head", history(0)},
		{"history with before", "memories.history.after_head", history(2)},
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		for _, r := range reads {
			t.Run(r.name, func(t *testing.T) {
				made, err := create(t.Context(), env, ch, a, full())
				check(t, err)
				content := "new"
				_, err = edit(t.Context(), env, ch, made.MemoryID, a, Patch{Content: &content})
				check(t, err)
				reached, release := hook.Pause(t, r.point)
				done := make(chan error, 1)
				go func() { done <- r.read(t.Context(), NewStore(env.DB), env.DB.SQL(), ch, made.MemoryID) }()
				select {
				case <-reached:
				case err := <-done:
					t.Fatalf("the read ended before the hook: %v", err)
				}
				_, err = remove(t.Context(), env, ch, made.MemoryID, a)
				check(t, err)
				release()
				if err := <-done; !errors.Is(err, ports.ErrNotFound) {
					t.Fatalf("read = %v, want ErrNotFound", err)
				}
			})
		}
	})
}

func TestMemory_WrongChannel(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch, other := fixture.NewMemoryChannel(t, env, x), fixture.NewMemoryChannel(t, env, x)
		list := fixture.NewTaskList(t, env, x)
		a, s := actor(t, env, x), NewStore(env.DB)
		made, err := create(t.Context(), env, ch, a, full())
		check(t, err)
		before := named(t, env, made.MemoryID)

		content := "new"
		_, getErr := s.Get(t.Context(), env.DB.SQL(), other, made.MemoryID, false)
		_, editErr := edit(t.Context(), env, other, made.MemoryID, a, Patch{Content: &content})
		_, deleteErr := remove(t.Context(), env, other, made.MemoryID, a)
		_, _, historyErr := s.History(t.Context(), env.DB.SQL(), other, made.MemoryID, 0, 10, false)
		_, createErr := create(t.Context(), env, list, a, full())
		for what, err := range map[string]error{"get": getErr, "edit": editErr, "delete": deleteErr, "history": historyErr, "create in a task list": createErr} {
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("%s: %v, want ErrNotFound", what, err)
			}
		}
		if _, ok, err := s.Revision(t.Context(), env.DB.SQL(), other, made.MemoryID, 1, false); ok || err != nil {
			t.Errorf("revision: %v, %v", ok, err)
		}
		if named(t, env, made.MemoryID) != before {
			t.Error("the memory changed")
		}
	})
}

// TestMemory_ChargeRefused commits after the refusal, so that a row written
// before the charge or sender check would show.
func TestMemory_ChargeRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		good, s := actor(t, env, x), NewStore(env.DB)
		made, err := create(t.Context(), env, ch, good, full())
		check(t, err)
		refused := errors.New("refused")
		counts := func() [2]int64 {
			p := env.DB.Dialect().Placeholder(1)
			return [2]int64{
				ownerInt(t, env, "SELECT COUNT(*) FROM memories WHERE channel_id = "+p, ch),
				ownerInt(t, env, "SELECT COUNT(*) FROM messages WHERE channel_id = "+p, ch),
			}
		}
		heads, rows := counts(), named(t, env, made.MemoryID)
		content := "new"
		var charged bool
		badCharge := good
		badCharge.Charge = func(int64) error { return refused }
		badSender := Actor{Charge: func(int64) error { charged = true; return nil }}
		for label, tc := range map[string]struct {
			a     Actor
			want  error
			noChg bool
		}{
			"charge refused": {badCharge, refused, false},
			"bad sender":     {badSender, messages.ErrBadMessage, true},
		} {
			for what, write := range map[string]func(*sql.Tx) error{
				"create": func(tx *sql.Tx) error { _, err := s.Create(t.Context(), tx, ch, tc.a, full()); return err },
				"edit": func(tx *sql.Tx) error {
					_, err := s.Edit(t.Context(), tx, ch, made.MemoryID, tc.a, Patch{Content: &content})
					return err
				},
				"delete": func(tx *sql.Tx) error { _, err := s.Delete(t.Context(), tx, ch, made.MemoryID, tc.a); return err },
			} {
				charged = false
				got, err := inTx(t.Context(), env, good.Sender, func(tx *sql.Tx) (error, error) { return write(tx), nil })
				check(t, err)
				if !errors.Is(got, tc.want) || (tc.noChg && charged) || counts() != heads || named(t, env, made.MemoryID) != rows {
					t.Errorf("%s/%s: %v, charged=%v, rows %v %v", label, what, got, charged, counts(), named(t, env, made.MemoryID))
				}
			}
		}
	})
}
