//go:build store || apitest

package channels

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
)

// SetACLForTest replaces the stored grants of a live ordinary channel.
// The first slice has no public ACL change operation.
func SetACLForTest(ctx context.Context, db *store.DB, id int64, acl []access.Entry) error {
	s := NewStore(db)
	return db.InTx(ctx, func(tx *sql.Tx) error {
		var ids []int64
		for _, e := range acl {
			if e.IdentityID() > 0 {
				ids = append(ids, e.IdentityID())
			}
		}
		if _, err := idrow.LockAll(ctx, tx, db.Dialect(), ids...); err != nil {
			return err
		}
		ch, err := s.LockLive(ctx, tx, id)
		if err != nil {
			return err
		}
		if ch.View.Kind() == access.ChannelInbox {
			return ErrACL
		}
		if err := s.validateACL(ctx, tx, acl); err != nil {
			return err
		}
		for _, stmt := range []string{"DELETE FROM acl_groups WHERE channel_id = ", "DELETE FROM acl_identities WHERE channel_id = "} {
			if _, err := tx.ExecContext(ctx, stmt+db.Dialect().Placeholder(1), id); err != nil {
				return db.Describe("channels: replace ACL", err)
			}
		}
		return s.insertACL(ctx, tx, id, acl)
	})
}
