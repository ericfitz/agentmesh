package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
)

// Stream A's wiring. Only this file changes for it.

func identityStores(b *Base) identity.Stores {
	return identity.Stores{Identities: b.Identities, Tokens: b.Tokens}
}

func identityHandlers(b *Base, s identity.Stores) identity.Handlers { return identity.New(b.Deps, s) }

// bootstrapSteps and adminWarningSteps are Task A.12's.
func bootstrapSteps(*Base) []StartStep { return nil }

func adminWarningSteps(*Base) []StartStep { return nil }
