package fixture

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Handlers is a fixture for the guard test: open, administrator and list rows.
type Handlers struct{ d kit.Deps }

func (h Handlers) GetInfo(ctx context.Context, req api.GetInfoRequestObject) (api.GetInfoResponseObject, error) {
	dec, err := access.Decide(nil, "get_info", access.ServerFacts("get_info"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
	}
	_, _ = ctx, req
	return nil, nil
}

func (h Handlers) CreateEnrollmentToken(ctx context.Context, req api.CreateEnrollmentTokenRequestObject) (api.CreateEnrollmentTokenResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "create_enrollment_token", access.ServerFacts("create_enrollment_token"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
	}
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		lp, _, lerr := kit.LockCaller(ctx, h.d, tx, p)
		if lerr != nil {
			return lerr
		}
		d2, derr := access.Decide(&lp, "create_enrollment_token", access.ServerFacts("create_enrollment_token"))
		if derr != nil {
			return derr
		}
		if !d2.Allowed() {
			return problem.New(d2.Code(), "refused")
		}
		return nil
	})
	_ = req
	return nil, err
}

func (h Handlers) ListIdentities(ctx context.Context, req api.ListIdentitiesRequestObject) (api.ListIdentitiesResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "list_identities", access.ServerFacts("list_identities"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
	}
	if !access.CanSeeIdentity(p, access.Agent, false, nil) {
		return nil, nil
	}
	_ = req
	return nil, nil
}

func (h Handlers) ListChannels(ctx context.Context, req api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "list_channels", access.ServerFacts("list_channels"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
	}
	ch := cv
	if d := access.FilterChannel(p, ch, nil, false, h.d.Settings.Access); !d.Allowed() || !access.MayRead(p, ch, nil, h.d.Settings.Access) {
		return nil, nil
	}
	_ = req
	return nil, nil
}

// Keep every import used in the fixtures that do not need it.
var (
	_  access.Principal
	cv access.ChannelView
	sv access.SessionView
	_  = sql.ErrNoRows
	_  = problem.New
	_  = cv
	_  = sv
)
