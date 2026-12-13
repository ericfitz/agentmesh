// Package kit holds the helpers the handler packages share: the request's
// principal and session, the mapping of seam and store errors to problems,
// the idempotency key and the audit line. It holds no operation.
package kit

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Settings are the server settings a handler reads. Each duration carries
// its unit in the config key that sets it (api-03).
type Settings struct {
	Access               access.Settings
	Registration         string // "open" or "enrollment"
	Issuer               string // the issuer identifier (identity-29): public_base_url, or the loopback listener's origin
	AgentTokenLifetime   time.Duration
	SessionLease         time.Duration
	SessionRetention     time.Duration
	WatchMax             time.Duration
	CatchupMaxAge        time.Duration
	CatchupMaxMessages   int
	IdempotencyRetention time.Duration
}

// Deps are what every handler package is built from.
type Deps struct {
	DB       *store.DB
	Log      *slog.Logger
	Settings Settings
	Sessions ports.SessionResolver
	Idem     ports.Idempotency
}

// Principal returns the request's authenticated principal, or an
// unauthenticated problem when the context holds none.
func Principal(ctx context.Context) (access.Principal, error) {
	p, ok := access.PrincipalFrom(ctx)
	if !ok {
		return access.Principal{}, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	return p, nil
}

// Session resolves the Agentmesh-Session header for p. It runs before any
// decision, so it must only read: no lease renewal, last-seen update or
// lapse-to-live change happens here (a state change belongs after the gate).
// It returns nil, nil when header is nil; not_found for a session that does
// not exist or is not p's; session_lapsed for a lapsed one (delivery-07).
func Session(ctx context.Context, d Deps, p access.Principal, header *string) (*access.SessionView, error) {
	if header == nil {
		return nil, nil
	}
	if d.Sessions == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}
	v, err := d.Sessions.ResolveSession(ctx, p.IdentityID(), *header)
	if err != nil {
		return nil, Problem(d, err)
	}
	return &v, nil
}

// Problem returns err as a *problem.Error (api-11, api-12): a problem passes
// through; the seams' errors map to their codes; a store error is classified
// by the store's dialect; anything else is internal with the fixed detail,
// its text never returned. The result is never nil.
func Problem(d Deps, err error) error {
	if e, ok := errors.AsType[*problem.Error](err); ok && e != nil {
		return e
	}
	switch {
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, ports.ErrSessionNotFound):
		return problem.New(problem.NotFound, "The object was not found.")
	case errors.Is(err, ports.ErrSessionLapsed):
		return problem.New(problem.SessionLapsed, "The session has lapsed.")
	case errors.Is(err, ports.ErrRetired):
		return problem.New(problem.Unauthenticated, "No valid token was presented.")
	case errors.Is(err, ports.ErrKeyMismatch):
		// api-73: another operation or body never succeeds on a retry.
		return problem.New(problem.Conflict, "The Idempotency-Key was used with another request.")
	case errors.Is(err, ports.ErrKeyInUse):
		// api-73: the one retryable conflict besides inspect-06: the first request with the key
		// is still running, so a retry replays it or, if it failed, runs again.
		e := problem.New(problem.Conflict, "A request with this Idempotency-Key is still in progress.")
		e.Retryable = true
		return e
	}
	if err == nil {
		return problem.New(problem.Internal, problem.DetailInternal)
	}
	commitUnknown := errors.Is(err, store.ErrCommitUnknown)
	class := dialect.Other
	switch {
	case d.DB != nil:
		class = d.DB.Class(err)
	default:
		if c, ok := dialect.ClassifyGo(err); ok {
			class = c
		}
	}
	if class == dialect.Other && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		class = dialect.LostConnection
	}
	return middleware.StoreProblem(class, commitUnknown)
}

// Idem returns the request's Idempotency-Key ("" when it carries none) and
// the fingerprint of the request, both set by the chain's idempotency step.
func Idem(ctx context.Context) (key string, fingerprint [32]byte) {
	key, fingerprint, _ = middleware.IdemFrom(ctx)
	return key, fingerprint
}

// Audit writes one administrative-action line (log-05): level info, audit
// true, the operation, the acting identity, the target and the outcome. It
// never takes a secret: the caller passes names and ids only.
func Audit(ctx context.Context, log *slog.Logger, operation, target, outcome string, attrs ...slog.Attr) {
	if log == nil {
		return
	}
	a := []slog.Attr{
		slog.Bool("audit", true),
		slog.String("request_id", middleware.RequestIDFrom(ctx)),
		slog.String("operation", operation),
		slog.String("target", target),
		slog.String("outcome", outcome),
	}
	if p, ok := access.PrincipalFrom(ctx); ok {
		a = append(a, slog.Int64("identity_id", p.IdentityID()), slog.String("actor", p.Name()))
	}
	for _, at := range attrs {
		switch at.Key {
		case "audit", "outcome", "operation", "target", "request_id", "identity_id", "actor":
			continue // the fixed keys are the caller's to read, never to repeat
		}
		a = append(a, at)
	}
	log.LogAttrs(ctx, slog.LevelInfo, "audit", a...)
}

// LockCaller locks the caller's identities row and the others' in ascending id
// (idrow.LockAll), answers unauthenticated when the caller is retired or is the
// server identity, and returns the caller rebuilt from the locked row (current
// admin flag and scope) with the others' views. A handler decides again with
// the returned principal before it writes.
//
// idrow.LockAll leaves an id with no row out of its result: every requested
// id must be in it, or LockCaller answers ports.ErrNotFound (an id that is not
// positive too). On any error the returned principal is the zero value, never p.
func LockCaller(ctx context.Context, d Deps, tx *sql.Tx, p access.Principal, others ...int64) (access.Principal, map[int64]access.IdentityView, error) {
	if d.DB == nil {
		return access.Principal{}, nil, errors.New("kit: LockCaller needs a store")
	}
	ids := append([]int64{p.IdentityID()}, others...)
	rows, err := idrow.LockAll(ctx, tx, d.DB.Dialect(), ids...)
	if err != nil {
		return access.Principal{}, nil, err
	}
	return rebuild(p, rows, others)
}

// rebuild judges the locked rows: every requested id present, the caller live
// and not the server identity. It is LockCaller's decision, apart from the
// locking.
func rebuild(p access.Principal, rows map[int64]access.IdentityView, others []int64) (access.Principal, map[int64]access.IdentityView, error) {
	for _, id := range append([]int64{p.IdentityID()}, others...) {
		if _, ok := rows[id]; id <= 0 || !ok {
			return access.Principal{}, nil, ports.ErrNotFound
		}
	}
	me := rows[p.IdentityID()]
	if me.Retired() || me.Kind() == access.Server {
		return access.Principal{}, nil, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	out := make(map[int64]access.IdentityView, len(others))
	for _, id := range others {
		out[id] = rows[id]
	}
	scope, hasScope := me.ScopeID()
	var scopePtr *int64
	if hasScope {
		scopePtr = &scope
	}
	return access.NewPrincipal(me.ID(), me.Name(), me.Kind(), me.Admin(), scopePtr, p.TokenExpiresAt()), out, nil
}
