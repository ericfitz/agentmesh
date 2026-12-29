package channels

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

// shortcut: each purge transaction removes at most 500 parent rows; tune when
// channel sizes or purge latency justify it.
const purgeBatch = 500

type purgeChild struct {
	table, fkCol, selCol string
}

type purgeStage struct {
	table, idCol, extra string
	untilEmpty          bool
	children            []purgeChild
}

// purgeStages orders every child table of a hidden channel before its parent
// and places deferred search_items deletes in the same transaction as the row
// referencing them.
var purgeStages = []purgeStage{
	{
		table: "messages", idCol: "seq",
		children: []purgeChild{
			{"search_items", "id", "search_id"},
			{"message_metadata", "seq", "seq"},
		},
	},
	{
		table: "tasks", idCol: "id",
		extra:      " AND NOT EXISTS (SELECT 1 FROM tasks child WHERE child.parent_id = p.id)",
		untilEmpty: true,
		children: []purgeChild{
			{"search_items", "id", "search_id"},
			{"task_revision_refs", "task_id", "id"},
			{"task_revision_maps", "task_id", "id"},
			{"task_revisions", "task_id", "id"},
		},
	},
	{
		table: "memories", idCol: "id",
		children: []purgeChild{
			{"search_items", "id", "search_id"},
			{"memory_revision_tags", "memory_id", "id"},
			{"memory_revision_maps", "memory_id", "id"},
			{"memory_revisions", "memory_id", "id"},
		},
	},
	{
		table: "subscriptions", idCol: "id",
		children: []purgeChild{
			{"cursors", "subscription_id", "id"},
		},
	},
	{
		table: "acl_identities", idCol: "identity_id",
	},
}

// Purge removes the stored data of every hidden channel (channel-12), inboxes
// of retired identities included, in bounded transactions of at most purgeBatch
// parent rows each, removing each channel row last. Only channels with
// deleted_at set are chosen, and every delete repeats that condition. It
// continues past a channel that fails and returns the joined errors.
func (s *Store) Purge(ctx context.Context) error {
	return s.purge(ctx, purgeBatch)
}

func (s *Store) purge(ctx context.Context, batch int) error {
	if batch <= 0 || batch > purgeBatch {
		batch = purgeBatch
	}
	var after int64
	var failed []error
	for {
		ids, err := s.hiddenChannels(ctx, after, batch)
		if err != nil {
			failed = append(failed, err)
			return errors.Join(failed...)
		}
		if len(ids) == 0 {
			return errors.Join(failed...)
		}
		for _, id := range ids {
			if err := s.purgeChannel(ctx, id, batch); err != nil {
				failed = append(failed, fmt.Errorf("channel %d: %w", id, err))
				if ctx.Err() != nil {
					return errors.Join(failed...)
				}
			}
			after = id
		}
		if len(ids) < batch {
			return errors.Join(failed...)
		}
	}
}

func (s *Store) hiddenChannels(ctx context.Context, after int64, limit int) ([]int64, error) {
	d := s.db.Dialect()
	b := &dialect.Binder{D: d}
	stmt := "SELECT id FROM channels WHERE deleted_at IS NOT NULL AND id > " + b.Bind(after) +
		" ORDER BY id" + d.Limit(b.Bind(limit))
	return s.scanIDs(ctx, s.db.SQL(), "channels: purge list", stmt, b.Args)
}

func (s *Store) purgeChannel(ctx context.Context, ch int64, batch int) error {
	for _, st := range purgeStages {
		if err := s.purgeStage(ctx, ch, st, batch); err != nil {
			return err
		}
	}
	return s.purgeChannelRow(ctx, ch)
}

func (s *Store) purgeStage(ctx context.Context, ch int64, st purgeStage, batch int) error {
	for {
		ids, err := s.selectBatch(ctx, ch, st.table, st.idCol, st.extra, batch)
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := s.db.InTx(ctx, func(tx *sql.Tx) error {
			for _, child := range st.children {
				if err := s.deleteChild(ctx, tx, ch, child, st.table, st.idCol, ids); err != nil {
					return err
				}
			}
			return s.deleteParent(ctx, tx, ch, st.table, st.idCol, ids)
		}); err != nil {
			return err
		}
		hook.Reach(ctx, "channels.purge.batch")
		if !st.untilEmpty && len(ids) < batch {
			return nil
		}
	}
}

func (s *Store) purgeChannelRow(ctx context.Context, ch int64) error {
	d := s.db.Dialect()
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		b := &dialect.Binder{D: d}
		stmt := "DELETE FROM acl_groups WHERE channel_id = " + b.Bind(ch) + " AND " + isHidden(b, ch)
		if err := s.execPurge(ctx, tx, "channels: purge acl_groups", stmt, b.Args); err != nil {
			return err
		}
		b = &dialect.Binder{D: d}
		stmt = "DELETE FROM channels WHERE id = " + b.Bind(ch) + " AND deleted_at IS NOT NULL"
		return s.execPurge(ctx, tx, "channels: purge channel", stmt, b.Args)
	})
}

func (s *Store) selectBatch(ctx context.Context, ch int64, table, idCol, extra string, batch int) ([]int64, error) {
	d := s.db.Dialect()
	b := &dialect.Binder{D: d}
	stmt := "SELECT p." + idCol + " FROM " + table + " p JOIN channels c ON c.id = p.channel_id" +
		" WHERE p.channel_id = " + b.Bind(ch) + " AND c.deleted_at IS NOT NULL" + extra +
		" ORDER BY p." + idCol + d.Limit(b.Bind(batch))
	return s.scanIDs(ctx, s.db.SQL(), "channels: purge "+table+" list", stmt, b.Args)
}

func (s *Store) deleteChild(ctx context.Context, tx *sql.Tx, ch int64, child purgeChild, parent, idCol string, ids []int64) error {
	b := &dialect.Binder{D: s.db.Dialect()}
	stmt := "DELETE FROM " + child.table + " WHERE " + child.fkCol + " IN (" +
		"SELECT p." + child.selCol + " FROM " + parent + " p JOIN channels c ON c.id = p.channel_id" +
		" WHERE p.channel_id = " + b.Bind(ch) + " AND c.deleted_at IS NOT NULL" +
		" AND p." + idCol + " IN " + inList(b, ids) + ")"
	return s.execPurge(ctx, tx, "channels: purge "+child.table, stmt, b.Args)
}

func (s *Store) deleteParent(ctx context.Context, tx *sql.Tx, ch int64, table, idCol string, ids []int64) error {
	b := &dialect.Binder{D: s.db.Dialect()}
	stmt := "DELETE FROM " + table + " WHERE channel_id = " + b.Bind(ch) +
		" AND " + idCol + " IN " + inList(b, ids) + " AND " + isHidden(b, ch)
	return s.execPurge(ctx, tx, "channels: purge "+table, stmt, b.Args)
}

func (s *Store) scanIDs(ctx context.Context, q dialect.Queryer, op, stmt string, args []any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, stmt, args...) //nolint:gosec // fixed table names and dialect placeholders; values are bound
	if err != nil {
		return nil, s.db.Describe(op, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, s.db.Describe(op, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe(op, err)
	}
	return ids, nil
}

func (s *Store) execPurge(ctx context.Context, tx *sql.Tx, op, stmt string, args []any) error {
	if _, err := tx.ExecContext(ctx, stmt, args...); err != nil { //nolint:gosec // fixed table names and dialect placeholders; values are bound
		return s.db.Describe(op, err)
	}
	return nil
}

func isHidden(b *dialect.Binder, ch int64) string {
	return "EXISTS (SELECT 1 FROM channels c WHERE c.id = " + b.Bind(ch) + " AND c.deleted_at IS NOT NULL)"
}

func inList(b *dialect.Binder, ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = b.Bind(id)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}
