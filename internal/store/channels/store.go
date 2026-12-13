// Package channels stores channel rows and ACLs. Foundation 4 wires only the
// inbox insert; Stream B adds the remaining channel operations.
package channels

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
)

// Store reads and writes channels.
type Store struct{ db *store.DB }

// NewStore returns the channel store over db.
func NewStore(db *store.DB) *Store { return &Store{db: db} }

// InsertInbox inserts owner's dm/<name> inbox channel inside tx (channel-05,
// channel-19), with no stored ACL rows (channel-07). The caller holds the
// owner identity's row lock.
func (s *Store) InsertInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (id int64, err error) {
	if owner.ID() <= 0 || owner.Retired() || (owner.Kind() != access.Agent && owner.Kind() != access.Human) {
		return 0, errors.New("channels: invalid inbox owner")
	}
	ownerScope, hasScope := owner.ScopeID()
	if hasScope && (owner.Admin() || owner.Kind() == access.Human) {
		return 0, errors.New("channels: inbox owner violates access-04")
	}
	if !name.Valid(owner.Name()) {
		return 0, errors.New("channels: invalid inbox owner name")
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
