//go:build store || apitest

package fixture

import (
	"context"
	"fmt"
	"os"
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

// AwaitMatch waits until search row id matches query (AwaitIndex).
func AwaitMatch(t *testing.T, env *storetest.Env, id int64, query string) {
	t.Helper()
	if !AwaitIndex(t, env, func() bool { return Matches(t, env, id, query) }) {
		t.Fatalf("search row %d does not match %q", id, query)
	}
}

// AwaitIndex polls found for up to 2 minutes and reports whether it held.
// Oracle keeps its text index up in the background, normally within 4 seconds,
// but on the test ADB a row once took over 7 minutes (2026-12-28, cause not
// found). So after 30 seconds AwaitIndex asks Oracle to
// index what waits, once, and prints that it did.
func AwaitIndex(t *testing.T, env *storetest.Env, found func() bool) bool {
	t.Helper()
	start, synced := time.Now(), env.Engine != dialect.Oracle
	for ; !found(); time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > 2*time.Minute {
			return false
		}
		if !synced && time.Since(start) > 30*time.Second {
			synced = true
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			_, err := env.Owner.ExecContext(ctx, "BEGIN CTX_DDL.SYNC_INDEX('sitem_words_ix'); END;")
			cancel()
			fmt.Fprintf(os.Stderr, "fixture: %s: Oracle's text index is over 30 s late, asked it to sync: err=%v\n", t.Name(), err)
		}
	}
	return true
}
