package wire

import (
	"time"

	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/oauth"
)

// Stream A's wiring. Only this file changes for it.

func identityStores(b *Base) identity.Stores {
	perMin := b.Cfg.RateAuthPerMinute
	if perMin <= 0 {
		perMin = httpserver.DefaultAuthPerMinute
	}
	attempts := oauth.NewAttempts(perMin, time.Now)
	return identity.Stores{
		Identities: b.Identities,
		Tokens:     b.Tokens,
		Attempts:   attempts,
		Auth:       oauth.NewAuthenticator(b.DB, b.Identities, attempts, b.Deps.Settings.Issuer),
	}
}

func identityHandlers(b *Base, s identity.Stores) identity.Handlers { return identity.New(b.Deps, s) }

// bootstrapSteps and adminWarningSteps are Task A.12's.
func bootstrapSteps(*Base) []StartStep { return nil }

func adminWarningSteps(*Base) []StartStep { return nil }
