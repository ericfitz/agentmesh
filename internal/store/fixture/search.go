//go:build store || apitest

package fixture

import (
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/words"
)

// NewSearchRow inserts a search row without a word, for a test that inserts a
// head itself.
func NewSearchRow(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	b := &dialect.Binder{D: env.DB.Dialect()}
	stmt := "INSERT INTO search_items (words) VALUES (" + b.D.WordsParam(words.Text{}, b) + ")"
	id, err := b.D.InsertReturningID(t.Context(), env.Owner, stmt, b.Args...)
	if err != nil {
		t.Fatal(env.DB.Describe("fixture: search row", err))
	}
	return id
}

// Matches reports whether search row id matches query now. A query that
// matches nothing runs no statement.
func Matches(t *testing.T, env *storetest.Env, id int64, query string) bool {
	t.Helper()
	q, err := words.Parse(query)
	if err != nil {
		t.Fatal(err)
	}
	if q.MatchesNothing() {
		return false
	}
	b := &dialect.Binder{D: env.DB.Dialect()}
	stmt := "SELECT COUNT(*) FROM search_items s WHERE s.id = " + b.Bind(id)
	stmt += " AND " + b.D.WordsMatch(b, "s.words", q)
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(), stmt, b.Args...).Scan(&n); err != nil {
		t.Fatal(env.DB.Describe("fixture: search", err))
	}
	return n == 1
}

// AwaitMatch waits up to 30 seconds for search row id to match query: Oracle
// keeps its text index up in the background.
func AwaitMatch(t *testing.T, env *storetest.Env, id int64, query string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !Matches(t, env, id, query); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("search row %d does not match %q", id, query)
		}
	}
}
