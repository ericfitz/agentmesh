//go:build store

package memories

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

const day = 24 * time.Hour

// row is the counter columns of a head. A time is how long ago it was, so that
// a test can set it; nil is NULL.
type row struct {
	Pruned                                   bool
	Served, Used, GraceServed, FlaggedServed int64 // FlaggedServed counts only with Flagged
	Grace, Accessed                          time.Duration
	UsedAt, Flagged                          *time.Duration
}

func ago(d time.Duration) *time.Duration { return &d }

// put stores the row on the memory, its times counted back from the database
// clock.
func put(t *testing.T, env *storetest.Env, memory int64, r row) {
	t.Helper()
	d := env.DB.Dialect()
	b := &dialect.Binder{D: d}
	at := func(v *time.Duration) string {
		if v == nil {
			return "NULL"
		}
		return d.NowPlusMillis(b.Bind(-v.Milliseconds()))
	}
	// The values are bound in the order of the text.
	stmt := "UPDATE memories SET pruned = " + b.Bind(d.Bool(r.Pruned)) //nolint:gosec // dialect text only; values are bound
	stmt += ", served_count = " + b.Bind(r.Served)
	stmt += ", used_count = " + b.Bind(r.Used)
	stmt += ", grace_served = " + b.Bind(r.GraceServed)
	if r.Flagged == nil {
		stmt += ", flagged_served = NULL"
	} else {
		stmt += ", flagged_served = " + b.Bind(r.FlaggedServed)
	}
	stmt += ", grace_start = " + at(&r.Grace)
	stmt += ", accessed_at = " + at(&r.Accessed)
	stmt += ", used_at = " + at(r.UsedAt)
	stmt += ", flagged_at = " + at(r.Flagged)
	stmt += " WHERE id = " + b.Bind(memory)
	if _, err := env.Owner.ExecContext(context.WithoutCancel(t.Context()), stmt, b.Args...); err != nil {
		t.Fatal(env.DB.Describe("test setup", err))
	}
}

// stored is the head's counter columns as they are.
type stored struct {
	Pruned                    bool
	Served, Used, GraceServed int64
	FlaggedServed             sql.NullInt64
	Grace, Accessed           time.Time
	UsedAt, Flagged           sql.NullTime
}

func get(t *testing.T, env *storetest.Env, memory int64) (s stored) {
	t.Helper()
	q := "SELECT pruned, served_count, used_count, grace_served, flagged_served, grace_start, accessed_at, used_at, flagged_at FROM memories WHERE id = " +
		env.DB.Dialect().Placeholder(1)
	err := env.Owner.QueryRowContext(t.Context(), q, memory).Scan(&s.Pruned, &s.Served, &s.Used, &s.GraceServed,
		&s.FlaggedServed, &s.Grace, &s.Accessed, &s.UsedAt, &s.Flagged)
	if err != nil {
		t.Fatal(env.DB.Describe("test read", err))
	}
	return s
}

// recent reports a time the database clock gave during this test.
func recent(at time.Time) bool { return time.Since(at).Abs() < time.Hour }

// made creates a memory in a new channel.
func made(t *testing.T, env *storetest.Env) (ch, memory int64, a Actor) {
	t.Helper()
	x := fixture.NewAgent(t, env)
	ch = fixture.NewMemoryChannel(t, env, x)
	a = actor(t, env, x)
	it, err := create(t.Context(), env, ch, a, New{Content: "c"})
	check(t, err)
	return ch, it.MemoryID, a
}

func feedback(ctx context.Context, env *storetest.Env, vs ...Verdict) error {
	return env.DB.InTx(ctx, func(tx *sql.Tx) error { return NewStore(env.DB).Feedback(ctx, tx, vs) })
}

func restore(ctx context.Context, env *storetest.Env, ch, memory int64, a Actor, pruned bool) (Item, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return NewStore(env.DB).Restore(ctx, tx, ch, memory, pruned)
	})
}

func TestRule_memory_40(t *testing.T) {
	noise := Limits{NoiseServes: 3, NoiseDays: 2}
	incorrect := Limits{IncorrectServes: 3, IncorrectDays: 2}
	// due under each rule, and each case one step from it.
	quiet := row{Served: 5, GraceServed: 2, Grace: 2*day + time.Hour}
	wrong := row{Served: 9, FlaggedServed: 5, Flagged: ago(2*day + time.Hour), Grace: 3 * day}
	with := func(r row, change func(*row)) row { change(&r); return r }
	cases := []struct {
		name   string
		l      Limits
		r      row
		pruned bool
	}{
		{"noise", noise, quiet, true},
		{"noise: too few serves since the start", noise, with(quiet, func(r *row) { r.GraceServed = 3 }), false},
		{"noise: too soon", noise, with(quiet, func(r *row) { r.Grace = 2*day - time.Hour }), false},
		{"noise: used before the start", noise, with(quiet, func(r *row) { r.UsedAt = ago(3 * day) }), true},
		{"noise: used since the start", noise, with(quiet, func(r *row) { r.UsedAt = ago(day) }), false},
		{"noise: no serves limit", Limits{NoiseDays: 2}, quiet, false},
		{"noise: no days limit", Limits{NoiseServes: 3}, quiet, false},
		{"incorrect", incorrect, wrong, true},
		{"incorrect: not more serves than the limit", incorrect, with(wrong, func(r *row) { r.FlaggedServed = 6 }), false},
		{"incorrect: too soon", incorrect, with(wrong, func(r *row) { r.Flagged = ago(2*day - time.Hour) }), false},
		{"incorrect: used before the flag", incorrect, with(wrong, func(r *row) { r.UsedAt = ago(3 * day) }), true},
		{"incorrect: used since the flag", incorrect, with(wrong, func(r *row) { r.UsedAt = ago(day) }), false},
		{"incorrect: not flagged", incorrect, with(wrong, func(r *row) { r.Flagged = nil }), false},
		{"incorrect: no serves limit", Limits{IncorrectDays: 2}, wrong, false},
		{"incorrect: no days limit", Limits{IncorrectServes: 3}, wrong, false},
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		s := NewStore(env.DB)
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				_, memory, _ := made(t, env)
				put(t, env, memory, c.r)
				check(t, s.Prune(t.Context(), c.l))
				after := get(t, env, memory)
				if after.Pruned != c.pruned {
					t.Fatalf("pruned %v, want %v", after.Pruned, c.pruned)
				}
				check(t, s.Prune(t.Context(), c.l))
				if again := get(t, env, memory); again != after {
					t.Fatalf("a second pass changed %+v to %+v", after, again)
				}
			})
		}

		t.Run("both rules, in batches", func(t *testing.T) {
			var due []int64
			// Due under the incorrect rule alone: no serve since the grace start.
			flagged := with(wrong, func(r *row) { r.GraceServed = r.Served })
			for _, r := range []row{quiet, quiet, quiet, flagged, flagged, flagged} {
				_, memory, _ := made(t, env)
				put(t, env, memory, r)
				due = append(due, memory)
			}
			small := NewStore(env.DB)
			small.batch = 2
			check(t, small.Prune(t.Context(), Limits{NoiseServes: 3, NoiseDays: 2, IncorrectServes: 3, IncorrectDays: 2}))
			for i, memory := range due {
				if !get(t, env, memory).Pruned {
					t.Errorf("memory %d was not pruned", i)
				}
			}
		})
	})
}

func TestRule_memory_44_PruneDeletesNothing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, memory, _ := made(t, env)
		put(t, env, memory, row{Served: 5, Grace: 3 * day})
		p := env.DB.Dialect().Placeholder
		q := "SELECT COUNT(*) FROM memories h JOIN messages m ON m.memory_id = h.id" +
			" JOIN memory_revisions r ON r.memory_id = h.id AND r.revision = m.memory_revision" +
			" JOIN search_items s ON s.id = h.search_id WHERE h.id = " + p(1)
		kept := func() (n int) {
			check(t, env.Owner.QueryRowContext(t.Context(), q, memory).Scan(&n))
			return n
		}
		if n := kept(); n != 1 {
			t.Fatalf("%d rows before the pass", n)
		}
		check(t, NewStore(env.DB).Prune(t.Context(), Limits{NoiseServes: 3, NoiseDays: 2}))
		if !get(t, env, memory).Pruned || kept() != 1 {
			t.Fatalf("pruned %v, %d rows: want it marked and all of it kept", get(t, env, memory).Pruned, kept())
		}
	})
}

func TestRule_memory_04_Flag(t *testing.T) {
	before := row{Served: 7, Used: 2, GraceServed: 1, FlaggedServed: 3, Grace: 40 * day, Accessed: day, UsedAt: ago(2 * day), Flagged: ago(3 * day)}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ch, memory, a := made(t, env)
		put(t, env, memory, before)
		was := get(t, env, memory)

		same := "c"
		it, err := edit(t.Context(), env, ch, memory, a, Patch{Content: &same})
		check(t, err)
		if got := get(t, env, memory); got != was {
			t.Fatalf("an edit that changes nothing: %+v, was %+v", got, was)
		}
		if !it.Incorrect || it.Pruned || it.Served != 7 || it.Used != 2 {
			t.Fatalf("item %+v", it)
		}

		content := "new"
		it, err = edit(t.Context(), env, ch, memory, a, Patch{Content: &content})
		check(t, err)
		got := get(t, env, memory)
		if got.Flagged.Valid || got.FlaggedServed.Valid || got.GraceServed != 7 || !recent(got.Grace) || !recent(got.Accessed) ||
			got.Pruned || got.Served != 7 || got.Used != 2 || got.UsedAt != was.UsedAt {
			t.Fatalf("edited %+v, was %+v", got, was)
		}
		if it.Incorrect || it.Pruned || it.Served != 7 || it.Used != 2 {
			t.Fatalf("item %+v", it)
		}
	})
}

func TestRule_memory_42(t *testing.T) {
	flagged := row{Served: 7, Used: 2, GraceServed: 1, FlaggedServed: 3, Grace: 40 * day, Accessed: 5 * day, UsedAt: ago(2 * day), Flagged: ago(3 * day)}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ch, memory, a := made(t, env)
		if got := get(t, env, memory); got.Pruned || got.Served != 0 || got.Used != 0 || got.GraceServed != 0 ||
			!recent(got.Grace) || got.UsedAt.Valid || got.Flagged.Valid || got.FlaggedServed.Valid {
			t.Fatalf("created %+v", got)
		}
		refused := func(t *testing.T, ch int64, pruned bool, want error) {
			t.Helper()
			was := get(t, env, memory)
			if _, err := restore(t.Context(), env, ch, memory, a, pruned); !errors.Is(err, want) {
				t.Fatalf("%v, want %v", err, want)
			}
			if got := get(t, env, memory); got != was {
				t.Fatalf("changed %+v to %+v", was, got)
			}
		}
		other := fixture.NewMemoryChannel(t, env, fixture.NewAgent(t, env))

		// restore
		put(t, env, memory, flagged)
		refused(t, ch, true, ErrNothingToClear) // flagged, not pruned
		r := flagged
		r.Pruned = true
		put(t, env, memory, r)
		refused(t, other, true, ports.ErrNotFound)
		was := get(t, env, memory)
		it, err := restore(t.Context(), env, ch, memory, a, true)
		check(t, err)
		got := get(t, env, memory)
		if got.Flagged.Valid || got.FlaggedServed.Valid || got.GraceServed != 7 || !recent(got.Grace) ||
			got.Served != 7 || got.Used != 2 || got.UsedAt != was.UsedAt || got.Pruned || !recent(got.Accessed) {
			t.Fatalf("restored %+v", got)
		}
		if it.Pruned || it.Incorrect || it.Revision != 1 || it.Served != 7 || it.Used != 2 || !it.AccessedAt.Equal(got.Accessed) {
			t.Fatalf("item %+v", it)
		}

		// clear the flag alone: the grace period, accessed_at and the pruned mark stay
		put(t, env, memory, r)
		was = get(t, env, memory)
		it, err = restore(t.Context(), env, ch, memory, a, false)
		check(t, err)
		got = get(t, env, memory)
		want := was
		want.Flagged, want.FlaggedServed = sql.NullTime{}, sql.NullInt64{}
		if got != want || !it.Pruned || it.Incorrect {
			t.Fatalf("flag cleared %+v, item %+v", got, it)
		}
		refused(t, ch, false, ErrNothingToClear)
		refused(t, other, false, ports.ErrNotFound)
	})
}

func TestRule_memory_31_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ch, memory, a := made(t, env)
		_, second, _ := made(t, env)
		put(t, env, memory, row{Served: 4, Accessed: 5 * day})
		put(t, env, second, row{Served: 1, Accessed: 5 * day})

		// Named twice, counted once per verdict.
		check(t, feedback(t.Context(), env, Verdict{Memory: memory}, Verdict{Memory: memory},
			Verdict{Memory: memory, Incorrect: true}, Verdict{Memory: second, Incorrect: true}))
		got := get(t, env, memory)
		if got.Used != 1 || !got.UsedAt.Valid || !recent(got.UsedAt.Time) || !recent(got.Accessed) ||
			!got.Flagged.Valid || !recent(got.Flagged.Time) || got.UsedAt.Time.Before(got.Flagged.Time) || got.FlaggedServed.Int64 != 4 {
			t.Fatalf("after feedback %+v", got)
		}
		// incorrect alone does not count as a use or an access.
		if got := get(t, env, second); got.Used != 0 || got.UsedAt.Valid || recent(got.Accessed) || got.FlaggedServed.Int64 != 1 {
			t.Fatalf("incorrect alone %+v", got)
		}

		// A second incorrect keeps the first flag, and a used does not clear it.
		put(t, env, memory, row{Served: 9, Used: 1, FlaggedServed: 4, Flagged: ago(3 * day)})
		was := get(t, env, memory)
		check(t, feedback(t.Context(), env, Verdict{Memory: memory, Incorrect: true}))
		check(t, feedback(t.Context(), env, Verdict{Memory: memory}))
		got = get(t, env, memory)
		if got.Flagged != was.Flagged || got.FlaggedServed != was.FlaggedServed || got.Used != 2 {
			t.Fatalf("second feedback %+v, was %+v", got, was)
		}
		it, err := NewStore(env.DB).Get(t.Context(), env.DB.SQL(), ch, memory, false)
		check(t, err)
		if !it.Incorrect || it.Used != 2 || it.Served != 9 {
			t.Fatalf("item %+v", it)
		}

		// One id is gone: nothing is applied, whatever its verdict.
		_, live, _ := made(t, env)
		gone := memory
		_, err = remove(t.Context(), env, ch, gone, a)
		check(t, err)
		was = get(t, env, second)
		for _, incorrect := range []bool{false, true} {
			err := feedback(t.Context(), env, Verdict{Memory: second}, Verdict{Memory: live, Incorrect: true},
				Verdict{Memory: gone, Incorrect: incorrect})
			if !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("a deleted memory: %v", err)
			}
			if got := get(t, env, second); got != was {
				t.Fatalf("applied: %+v, was %+v", got, was)
			}
		}
	})
}

func TestRule_memory_30_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, memory, _ := made(t, env)
		put(t, env, memory, row{Served: 4, Accessed: 5 * day, Grace: day})
		was := get(t, env, memory)
		// The request may have ended: the serve is still counted.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		check(t, NewStore(env.DB).Serve(ctx, []int64{memory, memory}))
		got := get(t, env, memory)
		if got.Served != 5 || !recent(got.Accessed) || got.Used != 0 || !got.Grace.Equal(was.Grace) {
			t.Fatalf("served %+v, was %+v", got, was)
		}
		check(t, NewStore(env.DB).Serve(ctx, nil))
	})
}

// TestPrune_RacesUsed: a pass that waits on a head judges the values the other
// transaction commits.
func TestPrune_RacesUsed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, memory, _ := made(t, env)
		put(t, env, memory, row{Served: 5, Grace: 3 * day})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		s := NewStore(env.DB)
		held, release := make(chan struct{}), make(chan struct{})
		used := make(chan error, 1)
		free := sync.OnceFunc(func() { close(release) })
		defer free()
		go func() {
			used <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				if err := s.Feedback(ctx, tx, []Verdict{{Memory: memory}}); err != nil {
					return err
				}
				close(held)
				<-release
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-used:
			t.Fatalf("the feedback ended early: %v", err)
		}
		pruned := make(chan error, 1)
		go func() { pruned <- s.Prune(ctx, Limits{NoiseServes: 3, NoiseDays: 2}) }()
		env.WaitForLockWaiter(t, pruned)
		free()
		check(t, <-used)
		check(t, <-pruned)
		if got := get(t, env, memory); got.Pruned {
			t.Fatalf("pruned on the old values: %+v", got)
		}
	})
}

// TestPlaces_ReadableOnly: Places omits memories whose channel the caller
// cannot read, matching an unknown id so feedback runs no extra channel load.
func TestPlaces_ReadableOnly(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		grant := func(id int64, perms ...string) access.Entry {
			t.Helper()
			e, err := channels.CreationEntry(id, "", perms)
			check(t, err)
			return e
		}
		x, other := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x, grant(x.ID, "read", "write"))
		otherCh := fixture.NewMemoryChannel(t, env, x, grant(x.ID, "read", "write"), grant(other.ID, "write"))
		m1, err := create(t.Context(), env, ch, actor(t, env, x), New{Content: "hidden"})
		check(t, err)
		m2, err := create(t.Context(), env, otherCh, actor(t, env, x), New{Content: "write-only"})
		check(t, err)
		p, err := tokens.NewStore(env.DB).Lookup(t.Context(), credential.Hash(other.Token))
		check(t, err)
		s := NewStore(env.DB)
		// other has no read on ch or otherCh (only write on otherCh).
		got, err := s.Places(t.Context(), env.DB.SQL(), p, access.Settings{}, []int64{m1.MemoryID, m2.MemoryID, 999999999}, true)
		check(t, err)
		if len(got) != 0 {
			t.Fatalf("unreadable memories returned: %v", got)
		}
		// A memory in a channel other can read is returned.
		ownCh := fixture.NewMemoryChannel(t, env, other, grant(other.ID, "read", "write"))
		it, err := create(t.Context(), env, ownCh, actor(t, env, other), New{Content: "own"})
		check(t, err)
		got, err = s.Places(t.Context(), env.DB.SQL(), p, access.Settings{}, []int64{it.MemoryID, m1.MemoryID, m2.MemoryID, 999999999}, true)
		check(t, err)
		if len(got) != 1 || got[it.MemoryID] != ownCh {
			t.Fatalf("got %v, want only {%d: %d}", got, it.MemoryID, ownCh)
		}
	})
}
