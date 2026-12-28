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

// StoredWords is the words column of search row id, as stored.
func StoredWords(t *testing.T, env *storetest.Env, id int64) (s string) {
	t.Helper()
	if err := env.Owner.QueryRowContext(t.Context(), "SELECT words FROM search_items WHERE id = "+env.DB.Dialect().Placeholder(1), id).Scan(&s); err != nil {
		t.Fatal(env.DB.Describe("fixture: search words", err))
	}
	return s
}

// OverwriteWords replaces the words of search row id behind the product's back,
// so that a test sees whether it writes them again. It returns what is stored.
func OverwriteWords(t *testing.T, env *storetest.Env, id int64) string {
	t.Helper()
	b := &dialect.Binder{D: env.DB.Dialect()}
	stmt := "UPDATE search_items SET words = " + b.D.WordsParam(words.Prepare("", "untouched"), b) //nolint:gosec // dialect text only; values are bound
	stmt += " WHERE id = " + b.Bind(id)
	if _, err := env.Owner.ExecContext(t.Context(), stmt, b.Args...); err != nil {
		t.Fatal(env.DB.Describe("fixture: search words", err))
	}
	return StoredWords(t, env, id)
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

// AwaitMatch waits up to 2 minutes for search row id to match query: Oracle
// keeps its text index up in the background, at times more than 30 seconds
// late on a busy test database.
func AwaitMatch(t *testing.T, env *storetest.Env, id int64, query string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); !Matches(t, env, id, query); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("search row %d does not match %q", id, query)
		}
	}
}
