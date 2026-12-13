package wire

import (
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Stream C's wiring. Only this file changes for it.

// crossSeams sets the seams the streams share on b.Deps. Task B.6 replaces the
// sessions line and Task C.5 the idempotency line.
func crossSeams(b *Base) {
	b.Deps.Sessions = ports.NoSessions{}
	b.Deps.Idem = idempotency.NewStore(b.DB, b.Cfg.IdempotencyRetention)
}

// sharedSettingsSteps is Task C.2's.
func sharedSettingsSteps(*Base) []StartStep { return nil }
