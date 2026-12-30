package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// ErrNotChat refuses the redaction of a message that is not of type chat.
var ErrNotChat = errors.New("messages: only a chat message can be redacted")

// Redact removes the text of the channel's chat message seq: its subject,
// content, metadata and search row (message-34). changed is false when it was
// redacted before. ports.ErrNotFound: the channel has no such message. The
// caller holds the channel's row lock.
//
// The table has no tags or origin column yet; when one lands, clear it here too.
//
// This is the one place that changes a stored message (message-03);
// messages_ast_test.go leaves this file out by name.
func (s *Store) Redact(ctx context.Context, tx *sql.Tx, channelID, seq int64) (changed bool, err error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var msgType string
	var redacted int
	var search sql.NullInt64
	//nolint:gosec // dialect placeholders only
	err = tx.QueryRowContext(ctx, "SELECT msg_type, CASE WHEN redacted = "+p(1)+" THEN 1 ELSE 0 END, search_id FROM messages WHERE seq = "+p(2)+" AND channel_id = "+p(3),
		d.Bool(true), seq, channelID).Scan(&msgType, &redacted, &search)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, ports.ErrNotFound
	case err != nil:
		return false, s.db.Describe("messages: redact read", err)
	case msgType != "chat":
		return false, ErrNotChat
	case redacted == 1:
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET subject = NULL, content = NULL, search_id = NULL, size_bytes = 1, redacted = "+p(1)+" WHERE seq = "+p(2), d.Bool(true), seq); err != nil { //nolint:gosec // dialect placeholders only
		return false, s.db.Describe("messages: redact", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM message_metadata WHERE seq = "+p(1), seq); err != nil { //nolint:gosec // dialect placeholder only
		return false, s.db.Describe("messages: redact metadata", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_items WHERE id = "+p(1), search); err != nil { //nolint:gosec // dialect placeholder only
		return false, s.db.Describe("messages: redact search row", err)
	}
	return true, nil
}
