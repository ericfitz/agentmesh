package channels

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// EnsureGeneral creates general exactly once (channel-15). Only a duplicate
// marker means success by another replica. Never swallow rollback failures.
func (s *Store) EnsureGeneral(ctx context.Context) (bool, error) {
	already := errors.New("channels: general already initialized")
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO markers (name,created_at) VALUES ('general', "+s.db.Dialect().Now()+")"); err != nil { //nolint:gosec // Only dialect SQL is interpolated.
			if s.db.Class(err) == dialect.UniqueViolation {
				return already
			}
			return s.db.Describe("channels: create general marker", err)
		}
		hook.Reach(ctx, "channels.general.after_marker")
		// general cannot be a scope, and no identities are named.
		_, err := s.CreateChannel(ctx, tx, ports.NewChannel{Name: "general", DefaultACL: true})
		return err
	})
	if errors.Is(err, already) && !errors.Is(err, store.ErrNotRetried) {
		return false, nil
	}
	return err == nil, err
}
