//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/words"
)

// canary is a word of no case: once a row matches it, the index holds the row.
const canary = "kumquat"

func searchID(t *testing.T, env *storetest.Env, seq int64) int64 {
	t.Helper()
	return ownerInt(t, env, "SELECT search_id FROM messages WHERE seq = "+env.DB.Dialect().Placeholder(1), seq)
}

func searchRows(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	return ownerInt(t, env, "SELECT COUNT(*) FROM search_items")
}

// insertWords writes one search row for each text, in one transaction.
func insertWords(t *testing.T, env *storetest.Env, texts ...[2]string) []int64 {
	t.Helper()
	var ids []int64
	check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		ids = ids[:0]
		for _, text := range texts {
			id, err := messages.NewStore(env.DB).InsertWords(t.Context(), tx, text[0], text[1])
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}))
	return ids
}

func TestRule_search_01_Rows(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Subject: "heron", Content: "otters swimming"}, nil)
		check(t, err)
		id := searchID(t, env, out.Seq)
		fixture.AwaitMatch(t, env, id, `heron otter "otters swimming"`)

		// An edit past 32767 bytes, the most Oracle takes in a short bind.
		check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			return messages.NewStore(env.DB).UpdateWords(t.Context(), tx, id, "heron", strings.Repeat("filler ", 6000)+"walrus")
		}))
		fixture.AwaitMatch(t, env, id, "heron walrus")
	})
}

// A rolled-back append leaves no search row, and a head cannot be left without
// its row: the foreign key is checked at the commit.
func TestRule_search_36(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		sender := view(t, env, a)
		before := searchRows(t, env)
		refused := errors.New("refused")
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if _, err := messages.NewStore(env.DB).Append(t.Context(), tx, messages.NewMessage{ChannelID: ch, Sender: sender, Content: "c"}); err != nil {
				return err
			}
			return refused
		})
		if !errors.Is(err, refused) {
			t.Fatalf("append: %v", err)
		}
		if n := searchRows(t, env); n != before {
			t.Fatalf("%d search rows after a rollback, %d before", n, before)
		}

		id := searchID(t, env, send(t, env, ch, a, "c").Seq)
		err = env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM search_items WHERE id = "+env.DB.Dialect().Placeholder(1), id) //nolint:gosec // dialect placeholder only
			return err
		})
		if errors.Is(err, store.ErrCommitUnknown) || env.DB.Class(err) != dialect.Constraint {
			t.Fatalf("delete of a named search row: %v, class %v", env.DB.Describe("test", err), env.DB.Class(err))
		}
		if n := searchRows(t, env); n != before+1 {
			t.Fatalf("%d search rows, want %d", n, before+1)
		}
	})
}

// TestRule_search_16_Engines: each engine matches exactly the texts that
// matches.json says, and stores and finds the longest content.
func TestRule_search_16_Engines(t *testing.T) {
	data, err := os.ReadFile("../../words/testdata/matches.json")
	check(t, err)
	var cases []struct {
		Subject, Content, Query string
		Matches                 bool
	}
	check(t, json.Unmarshal(data, &cases))
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var texts [][2]string
		for _, c := range cases {
			texts = append(texts, [2]string{c.Subject, c.Content + " " + canary})
		}
		ids := insertWords(t, env, texts...)
		for _, id := range ids {
			fixture.AwaitMatch(t, env, id, canary)
		}
		for i, c := range cases {
			if got := fixture.Matches(t, env, ids[i], c.Query); got != c.Matches {
				t.Errorf("query %q on %q, %q = %v", c.Query, c.Subject, c.Content, got)
			}
		}

		// 65536 bytes: many distinct words of three-byte characters.
		var b strings.Builder
		for r := rune(0x4e00); b.Len() < 65536-31; r += 10 {
			for i := range rune(10) {
				b.WriteRune(r + i)
			}
			b.WriteByte(' ')
		}
		content := b.String() + strings.Repeat("a", 65536-b.Len())
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		id := searchID(t, env, send(t, env, ch, a, content).Seq)
		last := strings.Fields(b.String())
		fixture.AwaitMatch(t, env, id, last[0]+" "+last[len(last)-1])
	})
}

// score is the score of row id, which matches query.
func score(t *testing.T, env *storetest.Env, id int64, query string) float64 {
	t.Helper()
	q, err := words.Parse(query)
	check(t, err)
	b := &dialect.Binder{D: env.DB.Dialect()}
	// The values are bound in the order of the text.
	stmt := "SELECT " + b.D.WordsScore(b, "s.words", q)
	stmt += " FROM search_items s WHERE s.id = " + b.Bind(id)
	stmt += " AND " + b.D.WordsMatch(b, "s.words", q)
	var n float64
	if err := env.DB.SQL().QueryRowContext(t.Context(), stmt, b.Args...).Scan(&n); err != nil {
		t.Fatal(env.DB.Describe("test score", err))
	}
	return n
}

func TestRule_search_13_Score(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		word := env.Unique("scored")
		query := `"` + word + `"`
		id := insertWords(t, env, [2]string{"", word + " once " + word})[0]
		fixture.AwaitMatch(t, env, id, query)
		before := score(t, env, id, query)
		others := make([][2]string, 50)
		for i := range others {
			others[i] = [2]string{word, "another"}
		}
		for _, other := range insertWords(t, env, others...) {
			fixture.AwaitMatch(t, env, other, query)
		}
		if after := score(t, env, id, query); before <= 0 || after != before {
			t.Fatalf("score %v, then %v", before, after)
		}
	})
}
