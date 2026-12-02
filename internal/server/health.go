package server

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/health"
	"github.com/ericfitz/agentmesh/internal/gen"
)

// Health answers GET /v1/health: the document tiered by the caller (Decision
// 73). The operation's security is optional, so the validator never refuses
// it; a credential the Authenticator rejected is a 401 here (spec 2026-10-25,
// agent decision 2), never the probe tier.
func (a *api) Health(ctx context.Context, _ gen.HealthRequestObject) (gen.HealthResponseObject, error) {
	// While the server drains the probe fails first, before the listener
	// closes (issue #36); the detail is fixed text.
	if a.opts.Drain.isNotReady() {
		return nil, &bus.Error{Code: bus.CodeUnavailable, Retryable: true, Message: ShuttingDown}
	}
	if err := authErrorFrom(ctx); err != nil {
		return nil, core.E(bus.CodeUnauthenticated, "invalid credential: %s", err.Error())
	}
	h, err := health.Service{Core: a.core}.Health(ctx, IdentityFrom(ctx), a.version)
	if err != nil {
		return nil, err
	}
	return gen.Health200JSONResponse(healthToGen(h)), nil
}
