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
		if err := kit.AllowAdmin(p, "create_scope"); err != nil {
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
		case errors.Is(err, ports.ErrPrefixInUse):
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
	return api.CreateScope201JSONResponse{Body: kit.Scope(scope)}, nil
}

// ListScopes pages the scopes in creation order (access-33, api-40).
func (h Handlers) ListScopes(ctx context.Context, req api.ListScopesRequestObject) (api.ListScopesResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "list_scopes", access.ServerFacts("list_scopes"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	pg, err := kit.Page(ctx, h.d, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	items, more, err := identities.NewStore(h.d.DB, identities.Seams{}).ListScopes(ctx, h.d.DB.SQL(), pg.After, pg.Limit)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	page := api.ScopePage{Items: make([]api.Scope, len(items))}
	for i, s := range items {
		page.Items[i] = kit.Scope(s)
	}
	if more {
		page.NextCursor = pg.Next(items[len(items)-1].ID)
	}
	return api.ListScopes200JSONResponse{Body: page}, nil
}

// MarkScopeDone closes an open scope to new identities and channels (access-34).
func (h Handlers) MarkScopeDone(ctx context.Context, req api.MarkScopeDoneRequestObject) (_ api.MarkScopeDoneResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "mark_scope_done", access.ServerFacts("mark_scope_done"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	attempt := kit.BeginAttempt(ctx, h.d.Log, "mark_scope_done")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ScopeId))
	ids := identities.NewStore(h.d.DB, identities.Seams{})
	key, fp := kit.Idem(ctx)
	var scope identities.Scope
	res, replayed, err := h.d.Idem.Run(ctx, ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "mark_scope_done", Key: key, Fingerprint: fp}, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		if err := kit.AllowAdmin(p, "mark_scope_done"); err != nil {
			return err
		}
		_, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		if err := ids.LockScope(ctx, tx, req.ScopeId); err != nil {
			return ports.IdemResult{}, err
		}
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := access.Decide(&lp, "mark_scope_done", access.ServerFacts("mark_scope_done"))
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !locked.Allowed() {
			return ports.IdemResult{}, problem.New(locked.Code(), "Administrator access is required.")
		}
		if scope, err = ids.ScopeByID(ctx, tx, req.ScopeId); err != nil {
			return ports.IdemResult{}, err
		}
		switch scope.State {
		case "retired":
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The scope is retired.")}, nil
		case "open":
			if err := ids.MarkScope(ctx, tx, scope.ID, "done"); err != nil {
				return ports.IdemResult{}, err
			}
			if scope, err = ids.ScopeByID(ctx, tx, scope.ID); err != nil {
				return ports.IdemResult{}, err
			}
		}
		return ports.IdemResult{Status: http.StatusOK, ID: scope.ID}, nil
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	if replayed {
		if scope, err = ids.ScopeByID(ctx, h.d.DB.SQL(), res.ID); err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	return api.MarkScopeDone200JSONResponse{Body: kit.Scope(scope)}, nil
}
