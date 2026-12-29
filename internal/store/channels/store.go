// Package channels stores channels and their ACLs.
package channels

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Store reads and writes channels.
type Store struct{ db *store.DB }

// NewStore returns the channel store over db.
func NewStore(db *store.DB) *Store { return &Store{db: db} }

// ErrInvalidInboxOwner indicates invalid identity data found before any
// inbox SQL. Startup may skip that owner without hiding database failures.
var ErrInvalidInboxOwner = errors.New("channels: invalid inbox owner")

// InsertInbox inserts owner's dm/<name> inbox channel inside tx (channel-05,
// channel-19), with no stored ACL rows (channel-07). The caller holds the
// owner identity's row lock.
func (s *Store) InsertInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (id int64, err error) {
	if owner.ID() <= 0 || owner.Retired() || (owner.Kind() != access.Agent && owner.Kind() != access.Human) {
		return 0, ErrInvalidInboxOwner
	}
	ownerScope, hasScope := owner.ScopeID()
	if hasScope && (owner.Admin() || owner.Kind() == access.Human) {
		return 0, ErrInvalidInboxOwner
	}
	if !name.Valid(owner.Name()) {
		return 0, ErrInvalidInboxOwner
	}
	d := s.db.Dialect()
	p := d.Placeholder
	chName := "dm/" + owner.Name()
	var scope sql.NullInt64
	if hasScope {
		scope = sql.NullInt64{Int64: ownerScope, Valid: true}
	}
	id, err = d.InsertReturningID(ctx, tx,
		"INSERT INTO channels (name, live_name, kind, scope_id, creator_id, owner_id, created_at)"+
			" VALUES ("+p(1)+", "+p(2)+", 'inbox', "+p(3)+", NULL, "+p(4)+", "+d.Now()+")",
		chName, chName, scope, owner.ID())
	if err != nil {
		return 0, err // already described
	}
	return id, nil
}

// Channel is a live channel, its optional creator, its stored timestamp and
// its overrides of the server's settings.
type Channel struct {
	View       access.ChannelView
	CreatorID  *int64
	CreatedAt  time.Time
	CatchupMax *int64 // catchup_max_messages (delivery-41); nil: unset
	Retention  Retention
}

// Retention is a channel's retention overrides in days (channel-16); nil: the
// server's setting.
type Retention struct {
	ChatDays, TaskRevisionDays, MemoryDays, IdleDays *int64
}

// LiveName returns the active name for the bootstrap binding check.
func (s *Store) LiveName(ctx context.Context, q dialect.Queryer, id int64) (string, error) {
	var n string
	err := q.QueryRowContext(ctx, "SELECT live_name FROM channels WHERE id = "+s.db.Dialect().Placeholder(1)+" AND live_name IS NOT NULL", id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ports.ErrNotFound
	}
	if err != nil {
		return "", s.db.Describe("channels: live name", err)
	}
	return n, nil
}

// HasFirstComponent checks both an exact match and the byte range of
// descendants. '/' and '0' are adjacent, and '_' stays a literal.
func (s *Store) HasFirstComponent(ctx context.Context, q dialect.Queryer, first string) (bool, error) {
	if !name.ValidComponent(first) {
		return false, nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var one int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM channels WHERE live_name = "+p(1)+" OR (live_name >= "+p(2)+" AND live_name < "+p(3)+")"+d.Limit(p(4)), first, first+"/", first+"0", 1).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, s.db.Describe("channels: first component", err)
	}
	return true, nil
}

// A single statement reads the owner together with the inbox. The same
// projection builds views for Get, List and LiveView. admin is the placeholder
// bound to true.
func channelColumns(admin string) string {
	return "c.id, c.live_name, c.kind, c.scope_id, c.creator_id, c.created_at, c.catchup_max_messages, c.chat_days, c.task_revision_days, c.memory_days, c.idle_days, " +
		"o.id AS inbox_owner, o.name AS owner_name, o.kind AS owner_kind, CASE WHEN o.admin = " + admin + " THEN 1 ELSE 0 END AS owner_admin, o.scope_id AS owner_scope, o.retired_at AS owner_retired"
}

const channelFrom = " FROM channels c LEFT JOIN identities o ON o.id = c.owner_id"

func optional(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

type scanner interface{ Scan(...any) error }

func scanChannel(row scanner, extra ...any) (Channel, error) {
	var id, admin int64
	var n, kind string
	var scope, creator, owner, ownerScope, catchup, chat, task, memory, idle sql.NullInt64
	var ownerName, ownerKind sql.NullString
	var retired sql.NullTime
	var created time.Time
	dest := []any{&id, &n, &kind, &scope, &creator, &created, &catchup, &chat, &task, &memory, &idle, &owner, &ownerName, &ownerKind, &admin, &ownerScope, &retired}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return Channel{}, err
	}
	var o *access.IdentityView
	if owner.Valid {
		v := access.NewIdentityView(owner.Int64, ownerName.String, access.Kind(ownerKind.String), admin == 1, optional(ownerScope), retired.Valid)
		o = &v
	}
	return Channel{View: access.NewChannelView(id, n, access.ChannelKind(kind), optional(scope), o, false), CreatorID: optional(creator), CreatedAt: created.UTC(), CatchupMax: optional(catchup),
		Retention: Retention{ChatDays: optional(chat), TaskRevisionDays: optional(task), MemoryDays: optional(memory), IdleDays: optional(idle)}}, nil
}

// Get reads a live channel. Hidden and missing channels have the same answer.
func (s *Store) Get(ctx context.Context, q dialect.Queryer, id int64) (Channel, error) {
	d := s.db.Dialect()
	stmt := "SELECT " + channelColumns(d.Placeholder(1)) + channelFrom + " WHERE c.id = " + d.Placeholder(2) + " AND c.live_name IS NOT NULL"
	ch, err := scanChannel(q.QueryRowContext(ctx, stmt, d.Bool(true), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{}, ports.ErrNotFound
	}
	if err != nil {
		return Channel{}, s.db.Describe("channels: get", err)
	}
	return ch, nil
}

// LockLive locks only the channel row. Joining its owner in the locking
// SELECT would also lock an identity after the channel. Recheck liveness
// under the lock in case Hide committed while the SELECT was waiting.
// Writers relying on owner state must lock that identity before LockLive.
func (s *Store) LockLive(ctx context.Context, tx *sql.Tx, id int64) (Channel, error) {
	d := s.db.Dialect()
	var locked int64
	found, err := store.LockRead(ctx, tx, d, store.LockWait, "channels: lock", func(suffix string) error {
		stmt := "SELECT id FROM channels WHERE id = " + d.Placeholder(1) + " AND live_name IS NOT NULL" + suffix
		return tx.QueryRowContext(ctx, stmt, id).Scan(&locked)
	})
	if err != nil {
		return Channel{}, err
	}
	if !found {
		return Channel{}, ports.ErrNotFound
	}
	return s.Get(ctx, tx, locked)
}

// Hide tombstones a channel and frees its name. The caller holds LockLive.
func (s *Store) Hide(ctx context.Context, tx *sql.Tx, id int64) error {
	d := s.db.Dialect()
	stmt := "UPDATE channels SET deleted_at = " + d.Now() + ", live_name = NULL WHERE id = " + d.Placeholder(1) + " AND live_name IS NOT NULL" //nolint:gosec // Only dialect SQL is interpolated.
	r, err := tx.ExecContext(ctx, stmt, id)
	if err != nil {
		return s.db.Describe("channels: hide", err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return s.db.Describe("channels: hide count", err)
	}
	if n == 0 {
		return ports.ErrNotFound
	}
	return nil
}
