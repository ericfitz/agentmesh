package chat

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// allowCreateScope is the decision Idem.Run repeats before a replay.
func allowCreateScope(p access.Principal) error {
	dec, err := access.Decide(&p, "create_scope", access.ServerFacts("create_scope"))
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return problem.New(dec.Code(), "Administrator access is required.")
	}
	return nil
}

func toScope(s identities.Scope) api.Scope {
	return api.Scope{
		Id: s.ID, Name: s.Name, State: api.ScopeState(s.State), CreatedAt: api.Time(s.CreatedAt),
		DoneAt: (*api.Time)(s.DoneAt), RetiredAt: (*api.Time)(s.RetiredAt),
	}
}

// CreateScope creates an open scope (access-33, access-42, log-05).
func (h Handlers) CreateScope(ctx context.Context, req api.CreateScopeRequestObject) (_ api.CreateScopeResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "create_scope", access.ServerFacts("create_scope"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited. The
	// target is the new scope's id; the requested name goes in target_name.
	attempt := kit.BeginAttempt(ctx, h.d.Log, "create_scope")
	defer attempt.Finish(&err)
	header := req.Params.AgentmeshSession
	if req.Body == nil || !name.Valid(req.Body.Name) {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("name", "invalid or reserved name"))
	}
	attempt.Attr(slog.String("target_name", req.Body.Name))
	ids := identities.NewStore(h.d.DB, identities.Seams{})
	key, fp := kit.Idem(ctx)
	r := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "create_scope", Key: key, Fingerprint: fp}
	var scope identities.Scope
	res, replayed, err := h.d.Idem.Run(ctx, r, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		if err := allowCreateScope(p); err != nil {
			return err
		}
		_, err := kit.Session(ctx, h.d, p, header)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		hook.Reach(ctx, "chat.create_scope.before_lock")
		// Global lock order: the bootstrap row before the caller's identity.
		if err := channels.LockPrefixes(ctx, tx, h.d.DB); err != nil {
			return ports.IdemResult{}, err
		}
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := access.Decide(&lp, "create_scope", access.ServerFacts("create_scope"))
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !locked.Allowed() {
			return ports.IdemResult{}, problem.New(locked.Code(), "Administrator access is required.")
		}
		id, err := h.s.Channels.CreateScope(ctx, tx, req.Body.Name)
		switch {
		case errors.Is(err, channels.ErrPrefixInUse):
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The name is the first component of an existing channel.")}, nil
		case errors.Is(err, identities.ErrNameTaken):
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The scope name is taken.")}, nil
		case err != nil:
			return ports.IdemResult{}, err
		}
		// A read failure must roll back the creation, as for a channel.
		if scope, err = ids.ScopeByID(ctx, tx, id); err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: http.StatusCreated, ID: id}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	attempt.Target(strconv.FormatInt(res.ID, 10))
	if replayed {
		if scope, err = ids.ScopeByID(ctx, h.d.DB.SQL(), res.ID); err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	return api.CreateScope201JSONResponse{Body: toScope(scope)}, nil
}
