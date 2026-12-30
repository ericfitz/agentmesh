package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// shortcut: a scope is retired in one transaction of at most this long, split
// it into batches when a real scope reaches the limit. Until it commits,
// enrollment, scope and channel creation and arming or ending a watch wait for
// it, and answer unavailable after the lock wait.
const retireScopeLimit = 60 * time.Second

// RetireScope retires a done scope with its agents and channels (access-34).
func (h Handlers) RetireScope(ctx context.Context, req api.RetireScopeRequestObject) (_ api.RetireScopeResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "retire_scope", access.ServerFacts("retire_scope"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	attempt := kit.BeginAttempt(ctx, h.d.Log, "retire_scope")
	attempt.Target(strconv.FormatInt(req.ScopeId, 10))
	defer attempt.Finish(&err)
	txCtx, cancel := context.WithTimeout(ctx, retireScopeLimit)
	defer cancel()
	ids := h.s.Identities
	key, fp := kit.Idem(ctx)
	var scope identities.Scope
	res, replayed, err := h.d.Idem.Run(txCtx, ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "retire_scope", Key: key, Fingerprint: fp}, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		if err := kit.AllowAdmin(p, "retire_scope"); err != nil {
			return err
		}
		_, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		// Global lock order: the bootstrap row, the admins row and the agents'
		// enrollment tokens, the scope, then the caller and the agents.
		if err := channels.LockPrefixes(ctx, tx, h.d.DB); err != nil {
			return ports.IdemResult{}, err
		}
		// The agents of a scope read as done are all there will be.
		before, err := ids.ScopeByID(ctx, tx, req.ScopeId)
		if err != nil && !errors.Is(err, ports.ErrNotFound) {
			return ports.IdemResult{}, err
		}
		var agents []int64
		if before.State == "done" {
			if agents, err = ids.ScopeAgents(ctx, tx, req.ScopeId); err != nil {
				return ports.IdemResult{}, err
			}
		}
		for _, id := range agents {
			if _, err := ids.LockForRetire(ctx, tx, id); err != nil {
				return ports.IdemResult{}, err
			}
		}
		if err := ids.LockScope(ctx, tx, req.ScopeId); err != nil {
			return ports.IdemResult{}, err
		}
		lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, agents...)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := access.Decide(&lp, "retire_scope", access.ServerFacts("retire_scope"))
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !locked.Allowed() {
			return ports.IdemResult{}, problem.New(locked.Code(), "Administrator access is required.")
		}
		if scope, err = ids.ScopeByID(ctx, tx, req.ScopeId); err != nil {
			return ports.IdemResult{}, err
		}
		switch {
		case scope.State == "retired":
			return ports.IdemResult{Status: http.StatusOK, ID: scope.ID}, nil
		case scope.State == "done" && before.State != "done":
			// It was marked done since: the agents above were not read.
			return ports.IdemResult{}, problem.New(problem.Unavailable, "The scope changed during the request; try again.")
		case scope.State != "done":
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The scope is open: mark it done first.")}, nil
		}
		// The channels go before Retire's sessions, against the usual order;
		// Hide also deletes cursors without locking identities. Every session
		// writer holds its identity's row, which is ours by now.
		if err := h.s.Channels.HideScope(ctx, tx, scope.ID); err != nil {
			return ports.IdemResult{}, err
		}
		for _, id := range agents {
			if _, _, err := ids.Retire(ctx, tx, rows[id], false); err != nil {
				return ports.IdemResult{}, err
			}
		}
		if err := ids.MarkScope(ctx, tx, scope.ID, "retired"); err != nil {
			return ports.IdemResult{}, err
		}
		if scope, err = ids.ScopeByID(ctx, tx, scope.ID); err != nil {
			return ports.IdemResult{}, err
		}
		attempt.Attr(slog.Int("agents", len(agents)))
		return ports.IdemResult{Status: http.StatusOK, ID: scope.ID}, nil
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, retireError(ctx, txCtx, h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	if replayed {
		if scope, err = ids.ScopeByID(ctx, h.d.DB.SQL(), res.ID); err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	return api.RetireScope200JSONResponse{Body: kit.Scope(scope)}, nil
}
