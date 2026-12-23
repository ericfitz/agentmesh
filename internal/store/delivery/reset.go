package delivery

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

var _ ports.CredentialResetter = (*Store)(nil)

// OnCredentialReset runs in the reset transaction under the identity lock.
// It ends every unclosed session and, only if any ended, bumps the watch
// counter last so held watches end as on close (delivery-32). It leaves
// subscriptions and the inbox alone. Never write a message here.
func (s *Store) OnCredentialReset(ctx context.Context, tx *sql.Tx, identityID int64) error {
	return bounded(ctx, func(ctx context.Context) error {
		n, err := s.endSessions(ctx, tx, identityID, nil, nil)
		if err != nil || n == 0 {
			return err
		}
		_, err = counters.Bump(ctx, tx, s.db.Dialect(), counters.Watch, store.LockWait)
		return err
	})
}
