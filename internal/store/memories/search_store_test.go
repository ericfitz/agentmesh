//go:build store

package memories

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func searchID(t *testing.T, env *storetest.Env, memory int64) int64 {
	t.Helper()
	return ownerInt(t, env, "SELECT search_id FROM memories WHERE id = "+env.DB.Dialect().Placeholder(1), memory)
}

func TestRule_search_01_Rows(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		made, err := create(t.Context(), env, ch, a, New{Subject: "heron", Content: "otters"})
		check(t, err)
		id := searchID(t, env, made.MemoryID)
		fixture.AwaitMatch(t, env, id, "heron otter")

		for _, c := range []struct {
			patch    Patch
			now, old string
		}{
			{Patch{Content: new("walrus")}, "walrus heron", "otter"},
			{Patch{Subject: new("puffin")}, "walrus puffin", "heron"},
		} {
			_, err := edit(t.Context(), env, ch, made.MemoryID, a, c.patch)
			check(t, err)
			fixture.AwaitMatch(t, env, id, c.now)
			if fixture.Matches(t, env, id, c.old) {
				t.Errorf("the row still matches %q", c.old)
			}
		}

		want := fixture.OverwriteWords(t, env, id)
		for _, p := range []Patch{{Tags: []string{"t"}}, {Metadata: map[string]*string{"k": new("v")}}, {Remove: []string{"tags"}}} {
			_, err := edit(t.Context(), env, ch, made.MemoryID, a, p)
			check(t, err)
		}
		if got := fixture.StoredWords(t, env, id); got != want {
			t.Errorf("words were written again: %q", got)
		}
	})
}

func TestRule_search_36(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		ch := fixture.NewMemoryChannel(t, env, x)
		a := actor(t, env, x)
		made, err := create(t.Context(), env, ch, a, New{Content: "c"})
		check(t, err)
		id := searchID(t, env, made.MemoryID)
		total := func() int64 { return ownerInt(t, env, "SELECT COUNT(*) FROM search_items") }

		before, was := total(), fixture.StoredWords(t, env, id)
		refused := errors.New("refused")
		poor := a
		poor.Charge = func(int64) error { return refused }
		if _, err := create(t.Context(), env, ch, poor, New{Content: "c"}); !errors.Is(err, refused) {
			t.Fatalf("refused create: %v", err)
		}
		if _, err := edit(t.Context(), env, ch, made.MemoryID, poor, Patch{Content: new("other")}); !errors.Is(err, refused) {
			t.Fatalf("refused edit: %v", err)
		}
		if _, err := inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
			if _, err := NewStore(env.DB).Create(t.Context(), tx, ch, a, New{Content: "c"}); err != nil {
				return Item{}, err
			}
			return Item{}, refused
		}); !errors.Is(err, refused) {
			t.Fatalf("rolled-back create: %v", err)
		}
		if n := total(); n != before || fixture.StoredWords(t, env, id) != was {
			t.Fatalf("%d search rows, want %d unchanged", n, before)
		}

		_, err = remove(t.Context(), env, ch, made.MemoryID, a)
		check(t, err)
		if n := total(); n != before-1 {
			t.Fatalf("%d search rows after the delete, want %d", n, before-1)
		}
		if n := ownerInt(t, env, "SELECT COUNT(*) FROM search_items WHERE id = "+env.DB.Dialect().Placeholder(1), id); n != 0 {
			t.Fatal("the memory's search row is left")
		}
	})
}
