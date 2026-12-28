package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/words"
)

// Every chat message that is not redacted, task, comment and memory has one row
// of search_items, which its own row names. The row is written in the item's
// transaction before the commit_order counter, and is never logged.

// InsertWords writes the search row of a new item and returns its id.
func (s *Store) InsertWords(ctx context.Context, tx *sql.Tx, subject, content string) (int64, error) {
	b := &dialect.Binder{D: s.db.Dialect()}
	stmt := "INSERT INTO search_items (words) VALUES (" + b.D.WordsParam(words.Prepare(subject, content), b) + ")"
	id, err := b.D.InsertReturningID(ctx, tx, stmt, b.Args...)
	if err != nil {
		return 0, err // already described
	}
	return id, nil
}

// UpdateWords writes an item's words again, after its subject, description or
// content changed. Nothing else writes them: on Oracle an updated row is not
// found until the index catches up. The item is row id of table, which names
// the search row; table is a constant of the caller, never a value from
// outside.
func (s *Store) UpdateWords(ctx context.Context, tx *sql.Tx, table string, id int64, subject, content string) error {
	b := &dialect.Binder{D: s.db.Dialect()}
	// The values are bound in the order of the text.
	//nolint:gosec // only dialect text, a constant table and placeholders are interpolated
	stmt := "UPDATE search_items SET words = " + b.D.WordsParam(words.Prepare(subject, content), b)
	stmt += " WHERE id = (SELECT search_id FROM " + table + " WHERE id = " + b.Bind(id) + ")"
	res, err := tx.ExecContext(ctx, stmt, b.Args...)
	if err != nil {
		return s.db.Describe("messages: search words", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return s.db.Describe("messages: search words", err)
	}
	if n != 1 {
		return errors.New("messages: search words: the item has no search row")
	}
	return nil
}
