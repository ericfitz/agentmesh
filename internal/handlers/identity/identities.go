package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// APIToCredentialJWKs converts an OpenAPI Jwks payload to credential.JWK
// entries, filling the default alg for OKP/Ed25519 and EC/P-256 when omitted.
func APIToCredentialJWKs(jwks *api.Jwks) []credential.JWK {
	if jwks == nil {
		return nil
	}
	out := make([]credential.JWK, len(jwks.Keys))
	for i, k := range jwks.Keys {
		j := credential.JWK{
			Kty: string(k.Kty),
			Crv: string(k.Crv),
			X:   k.X,
		}
		if k.Alg != nil {
			j.Alg = string(*k.Alg)
		} else {
			switch {
			case j.Kty == "OKP" && j.Crv == "Ed25519":
				j.Alg = "EdDSA"
			case j.Kty == "EC" && j.Crv == "P-256":
				j.Alg = "ES256"
			}
		}
		if k.Kid != nil {
			j.Kid = *k.Kid
		}
		if k.Y != nil {
			j.Y = *k.Y
		}
		out[i] = j
	}
	return out
}

// ToAPICreatedIdentity converts a created agent record into the API's
// CreatedIdentity response form (including one-time secrets when present).
func ToAPICreatedIdentity(created identities.CreatedAgent) api.CreatedIdentity {
	body := api.CreatedIdentity{
		Identity: ToAPIIdentity(identities.Record{View: created.View, CreatedAt: created.CreatedAt}),
	}
	if sec := created.Secret.Reveal(); sec != "" {
		body.ClientSecret = &sec
	}
	if reg := created.RegToken.Reveal(); reg != "" {
		body.RegistrationAccessToken = &reg
	}
	return body
}

// ToAPIResetCredentialResult converts a reset-credential enrollment token into
// the API's ResetCredentialResult response form.
func ToAPIResetCredentialResult(tok identities.EnrollToken, raw secret.String) api.ResetCredentialResult {
	rawStr := raw.Reveal()
	exp := tok.ExpiresAt
	return api.ResetCredentialResult{
		EnrollmentToken: &rawStr,
		ExpiresAt:       (*api.Time)(&exp),
	}
}

func toAPIIdentitySummary(it identities.Listed) api.IdentitySummary {
	out := api.IdentitySummary{
		Id:    it.View.ID(),
		Name:  it.View.Name(),
		Kind:  api.IdentitySummaryKind(it.View.Kind()),
		Admin: it.View.Admin(),
		Live:  it.Live,
	}
	if sc, ok := it.View.ScopeID(); ok {
		out.Scope = &sc
	}
	if it.InboxID > 0 {
		id := it.InboxID
		out.Inbox = &id
	}
	if it.RetiredAt != nil {
		rt := *it.RetiredAt
		out.RetiredAt = (*api.Time)(&rt)
	}
	return out
}

// CreateIdentity creates an agent identity (identity-50, identity-67, access-34, access-42, log-05).
func (h Handlers) CreateIdentity(ctx context.Context, req api.CreateIdentityRequestObject) (_ api.CreateIdentityResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "create_identity", access.ServerFacts("create_identity"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited (Decision 34).
	// The target is the name once it validates, never the raw request text.
	attempt := kit.BeginAttempt(ctx, h.d.Log, "create_identity")
	defer attempt.Finish(&err)
	if _, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, problem.Validation(problem.MemberError{Member: "body", Reason: "required"})
	}

	var errs []problem.MemberError
	if req.Body.Kind != api.CreateIdentityRequestKindAgent {
		errs = append(errs, problem.MemberError{Member: "kind", Reason: "must be agent"})
	}
	if req.Body.Issuer != nil {
		errs = append(errs, problem.MemberError{Member: "issuer", Reason: "not allowed for an agent"})
	}
	if req.Body.Email != nil {
		errs = append(errs, problem.MemberError{Member: "email", Reason: "not allowed for an agent"})
	}
	if name.Valid(req.Body.Name) {
		attempt.Target(req.Body.Name)
	} else {
		errs = append(errs, problem.MemberError{Member: "name", Reason: "invalid or reserved name"})
	}

	method := string(api.CreateIdentityRequestTokenEndpointAuthMethodClientSecretBasic)
	if req.Body.TokenEndpointAuthMethod != nil {
		method = string(*req.Body.TokenEndpointAuthMethod)
	}
	var keys []credential.JWK
	switch method {
	case string(api.CreateIdentityRequestTokenEndpointAuthMethodClientSecretBasic):
		if req.Body.Jwks != nil {
			errs = append(errs, problem.MemberError{Member: "jwks", Reason: "must be omitted for client_secret_basic"})
		}
	case string(api.CreateIdentityRequestTokenEndpointAuthMethodPrivateKeyJwt):
		if req.Body.Jwks == nil {
			errs = append(errs, problem.MemberError{Member: "jwks", Reason: "required for private_key_jwt"})
		} else {
			keys = APIToCredentialJWKs(req.Body.Jwks)
			if cerr := credential.CheckJWKS(keys); cerr != nil {
				errs = append(errs, problem.MemberError{Member: "jwks", Reason: "invalid key set"})
			}
		}
	default:
		errs = append(errs, problem.MemberError{Member: "token_endpoint_auth_method", Reason: "must be client_secret_basic or private_key_jwt"})
	}
	if len(errs) > 0 {
		return nil, problem.Validation(errs...)
	}

	hook.Reach(ctx, "identity.create.before_lock")

	var created identities.CreatedAgent
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		// Global lock order: lock scopes before identities (kit.LockCaller),
		// without returning scope existence before caller revalidation.
		if req.Body.Scope != nil {
			if serr := h.s.Identities.LockScope(ctx, tx, *req.Body.Scope); serr != nil {
				return serr
			}
		}
		lp, _, lerr := kit.LockCaller(ctx, h.d, tx, p)
		if lerr != nil {
			return lerr
		}
		d2, derr := access.Decide(&lp, "create_identity", access.ServerFacts("create_identity"))
		if derr != nil {
			return derr
		}
		if !d2.Allowed() {
			return problem.New(d2.Code(), "Administrator access is required.")
		}
		var cerr error
		created, cerr = h.s.Identities.CreateAgent(ctx, tx, identities.NewAgent{
			Name:     req.Body.Name,
			ScopeID:  req.Body.Scope,
			Method:   method,
			Keys:     keys,
			RegToken: true,
		})
		switch {
		case errors.Is(cerr, identities.ErrNameTaken):
			return problem.New(problem.Conflict, "The identity name is already taken.")
		case errors.Is(cerr, identities.ErrScopeNotOpen):
			return problem.New(problem.Conflict, "The scope is not open.")
		case errors.Is(cerr, ports.ErrNotFound):
			return problem.New(problem.NotFound, "The scope was not found.")
		case errors.Is(cerr, credential.ErrBadKeys):
			return problem.Validation(problem.MemberError{Member: "jwks", Reason: "invalid key set"})
		case errors.Is(cerr, identities.ErrBadInput):
			return problem.Validation(problem.MemberError{Member: "name", Reason: "invalid or reserved name"})
		}
		return cerr
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}

	attempt.Target(created.View.Name())

	return api.CreateIdentity201JSONResponse{Body: ToAPICreatedIdentity(created)}, nil
}

// Whoami returns the caller's identity and token expiry (identity-27).
func (h Handlers) Whoami(ctx context.Context, _ api.WhoamiRequestObject) (api.WhoamiResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "whoami", access.ServerFacts("whoami"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "No valid token was presented.")
	}
	it, err := h.s.Identities.Describe(ctx, h.d.DB.SQL(), p, h.d.Settings.Access.Inboxes(), p.IdentityID())
	if errors.Is(err, ports.ErrNotFound) || (err == nil && it.View.Retired()) {
		return nil, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	body := api.WhoAmI{
		Id:        it.View.ID(),
		Name:      it.View.Name(),
		Kind:      api.WhoAmIKind(it.View.Kind()),
		Admin:     it.View.Admin(),
		ExpiresAt: api.Time(p.TokenExpiresAt()),
	}
	if sc, ok := it.View.ScopeID(); ok {
		body.Scope = &sc
	}
	if it.InboxID > 0 {
		id := it.InboxID
		body.Inbox = &id
	}
	return api.Whoami200JSONResponse{Body: body}, nil
}

// ListIdentities lists identities ordered by name bytes then id (identity-53, access-30, api-40).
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
		return nil, problem.New(dec.Code(), "No valid token was presented.")
	}

	limit := defaultListLimit
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > MaxListLimit {
		return nil, problem.Validation(problem.MemberError{Member: "limit", Reason: "must be between 1 and 200"})
	}
	var kindFilter *access.Kind
	if req.Params.Kind != nil {
		switch *req.Params.Kind {
		case api.ListIdentitiesParamsKindAgent:
			k := access.Agent
			kindFilter = &k
		case api.ListIdentitiesParamsKindHuman:
			k := access.Human
			kindFilter = &k
		default:
			return nil, problem.Validation(problem.MemberError{Member: "kind", Reason: "must be agent or human"})
		}
	}
	includeRetired := req.Params.IncludeRetired != nil && *req.Params.IncludeRetired

	now, err := h.d.DB.Now(ctx)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	var after *cursor.Position
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		pos, cerr := cursor.Decode(*req.Params.Cursor, now)
		switch {
		case errors.Is(cerr, cursor.ErrExpired):
			return nil, problem.Validation(problem.MemberError{Member: "cursor", Reason: "cursor_expired"})
		case cerr != nil || pos.Name == "":
			return nil, problem.Validation(problem.MemberError{Member: "cursor", Reason: "invalid"})
		}
		after = &pos
	}

	items, more, err := h.s.Identities.List(ctx, h.d.DB.SQL(), identities.ListFilter{
		Caller:         p,
		Inboxes:        h.d.Settings.Access.Inboxes(),
		Kind:           kindFilter,
		IncludeRetired: includeRetired,
		After:          after,
		Limit:          limit,
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}

	out := make([]api.IdentitySummary, len(items))
	for i, it := range items {
		out[i] = toAPIIdentitySummary(it)
	}
	page := api.IdentityPage{Items: out}
	if more && len(items) > 0 {
		last := items[len(items)-1]
		next := cursor.Encode(cursor.Position{Name: last.View.Name(), ID: last.View.ID()}, now)
		page.NextCursor = &next
	}
	return api.ListIdentities200JSONResponse{Body: page}, nil
}

// ResetCredential revokes an agent's credentials, registration access token,
// server tokens, and earlier unspent reset tokens, and returns a single-use
// reset enrollment token bound to the agent (identity-52, identity-23, log-05).
func (h Handlers) ResetCredential(ctx context.Context, req api.ResetCredentialRequestObject) (_ api.ResetCredentialResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "reset_credential", access.ServerFacts("reset_credential"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited (Decision 34).
	// The target is always the path id (an integer); the name goes in target_name on success.
	attempt := kit.BeginAttempt(ctx, h.d.Log, "reset_credential")
	defer attempt.Finish(&err)
	if _, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession); err != nil {
		return nil, err
	}
	if req.IdentityId <= 0 {
		return nil, problem.New(problem.NotFound, "The identity was not found.")
	}

	attempt.Target(strconv.FormatInt(req.IdentityId, 10))
	hook.Reach(ctx, "identity.reset.before_lock")

	var (
		tok        identities.EnrollToken
		rawTok     secret.String
		targetName string
	)
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		// Global lock order: lock_rows("admins") -> bound reset enroll_tokens
		// before kit.LockCaller locks identities.
		if lerr := h.s.Identities.LockForReset(ctx, tx, req.IdentityId); lerr != nil {
			return lerr
		}
		lp, locked, lerr := kit.LockCaller(ctx, h.d, tx, p, req.IdentityId)
		if lerr != nil {
			return lerr
		}
		d2, derr := access.Decide(&lp, "reset_credential", access.ServerFacts("reset_credential"))
		if derr != nil {
			return derr
		}
		if !d2.Allowed() {
			return problem.New(d2.Code(), "Administrator access is required.")
		}
		target, ok := locked[req.IdentityId]
		if !ok {
			return problem.New(problem.NotFound, "The identity was not found.")
		}
		issued, raw, rerr := h.s.Identities.ResetCredential(ctx, tx, target)
		switch {
		case errors.Is(rerr, ports.ErrNotFound):
			return problem.New(problem.NotFound, "The identity was not found.")
		case errors.Is(rerr, ports.ErrRetired):
			return problem.New(problem.Conflict, "Cannot reset credential of a retired identity.")
		case errors.Is(rerr, identities.ErrReserved):
			return problem.New(problem.Conflict, "Cannot reset credential of the server identity.")
		case errors.Is(rerr, identities.ErrBadInput):
			return problem.New(problem.Conflict, "Cannot reset credential of this identity.")
		case rerr != nil:
			return rerr
		}
		tok = issued
		rawTok = raw
		targetName = target.Name()
		return nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}

	attempt.Attr(slog.String("target_name", targetName))

	return api.ResetCredential200JSONResponse{
		Body: ToAPIResetCredentialResult(tok, rawTok),
	}, nil
}

// ToAPIIdentity converts a stored identity record into the API's Identity form.
func ToAPIIdentity(rec identities.Record) api.Identity {
	id := api.Identity{
		Id:        rec.View.ID(),
		Name:      rec.View.Name(),
		Kind:      api.IdentityKind(rec.View.Kind()),
		Admin:     rec.View.Admin(),
		CreatedAt: api.Time(rec.CreatedAt),
	}
	if rec.RetiredAt != nil {
		rt := *rec.RetiredAt
		id.RetiredAt = (*api.Time)(&rt)
	}
	if sc, ok := rec.View.ScopeID(); ok {
		id.Scope = &sc
	}
	return id
}

// retireError maps retirement failures to API problems, falling back to
// retryable 503 unavailable when the outer txCtx deadline expired (while
// reqCtx stayed live) and an unclassified driver error (such as bare Oracle
// ORA-01013) caused kit.Problem to return internal.
func retireError(reqCtx, txCtx context.Context, d kit.Deps, err error) error {
	p := kit.Problem(d, err)
	if pe, ok := errors.AsType[*problem.Error](p); ok && pe.Code == problem.Internal &&
		errors.Is(txCtx.Err(), context.DeadlineExceeded) && reqCtx.Err() == nil {
		return middleware.StoreProblem(dialect.LostConnection, false)
	}
	return p
}

// A receipt lookup can wait behind a concurrent writer. Recheck the
// administrator and session before returning either kind of replay (api-51).
func (h Handlers) authorizeAdminReplay(ctx context.Context, p access.Principal, op string, session *string) error {
	rec, err := h.s.Identities.RecordByID(ctx, h.d.DB.SQL(), p.IdentityID())
	if err != nil {
		return kit.Problem(h.d, err)
	}
	current, err := kit.RefreshCaller(p, rec.View)
	if err != nil {
		return err
	}
	dec, err := access.Decide(&current, op, access.ServerFacts(op))
	if err != nil {
		return kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return problem.New(dec.Code(), "Administrator access is required.")
	}
	// The initial check already renewed this session.
	if session != nil {
		if err := h.d.Sessions.CheckSession(ctx, current.IdentityID(), *session); err != nil {
			return kit.Problem(h.d, err)
		}
	}
	return nil
}

// RetireIdentity retires an identity and revokes all of its credentials,
// tokens, sessions, subscriptions, and inbox in one transaction (identity-51,
// identity-55 to identity-59, identity-69, identity-70, identity-43,
// identity-07, log-05, ADR 0005 Decision 56).
func (h Handlers) RetireIdentity(ctx context.Context, req api.RetireIdentityRequestObject) (_ api.RetireIdentityResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "retire_identity", access.ServerFacts("retire_identity"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited (Decision 34).
	attempt := kit.BeginAttempt(ctx, h.d.Log, "retire_identity")
	attempt.Target(strconv.FormatInt(req.IdentityId, 10))
	defer attempt.Finish(&err)
	if _, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession); err != nil {
		return nil, err
	}

	hook.Reach(ctx, "identity.retire.before_lock")

	// Bound the total lock-wait + set-based retirement transaction.
	// 3 * LockWait (15 s) leaves headroom above OnRetire's 10 s inner deadline
	// (LockWait + 5 s workAllowance, Decision 56).
	txCtx, cancel := context.WithTimeout(ctx, 3*store.LockWait)
	defer cancel()

	key, fp := kit.Idem(ctx)
	var (
		rec     identities.Record
		changed bool
	)
	res, replayed, err := h.d.Idem.Run(txCtx, ports.IdemRequest{
		IdentityID:  p.IdentityID(),
		Operation:   "retire_identity",
		Key:         key,
		Fingerprint: fp,
	}, func(context.Context) error {
		// Current authorization and session validation already ran above
		// before Idem.Run, so both fresh runs and replays are authorized
		// before touching receipts.
		return nil
	}, func(txCtx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		// Global lock order: lock_rows("admins") -> bound enroll_tokens ->
		// identities (caller and target in ascending id) -> Stream A/B writes.
		// When found is false, never lock or adopt a target that commits later
		// in READ COMMITTED without prelocking its bound tokens; still revalidate
		// the caller first so 401/403 precede 404.
		found, lerr := h.s.Identities.LockForRetire(txCtx, tx, req.IdentityId)
		if lerr != nil {
			return ports.IdemResult{}, lerr
		}
		var others []int64
		if found {
			others = []int64{req.IdentityId}
		}
		lp, locked, lerr := kit.LockCaller(txCtx, h.d, tx, p, others...)
		if lerr != nil {
			return ports.IdemResult{}, lerr
		}
		d2, derr := access.Decide(&lp, "retire_identity", access.ServerFacts("retire_identity"))
		if derr != nil {
			return ports.IdemResult{}, derr
		}
		if !d2.Allowed() {
			return ports.IdemResult{}, problem.New(d2.Code(), "Administrator access is required.")
		}
		if !found {
			return ports.IdemResult{Problem: problem.New(problem.NotFound, "The identity was not found.")}, nil
		}
		target := locked[req.IdentityId]
		_, chg, rerr := h.s.Identities.Retire(txCtx, tx, target, false)
		switch {
		case errors.Is(rerr, identities.ErrReserved):
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "Cannot retire the server identity.")}, nil
		case errors.Is(rerr, identities.ErrLastAdmin):
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "Cannot retire the last live administrator.")}, nil
		case rerr != nil:
			return ports.IdemResult{}, rerr
		}
		// Read the full record inside tx before commit (avoids #106 read-after-commit).
		r, rerr := h.s.Identities.RecordByID(txCtx, tx, target.ID())
		if rerr != nil {
			return ports.IdemResult{}, rerr
		}
		rec = r
		changed = chg
		return ports.IdemResult{Status: http.StatusOK, ID: target.ID()}, nil
	})
	if err != nil {
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			attempt.Attr(slog.String("cancel_cause", "client_canceled"))
		case errors.Is(txCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			attempt.Attr(slog.String("cancel_cause", "deadline_exceeded"))
		}
		return nil, retireError(ctx, txCtx, h.d, err)
	}
	if replayed {
		if err := h.authorizeAdminReplay(ctx, p, "retire_identity", req.Params.AgentmeshSession); err != nil {
			return nil, err
		}
		attempt.Skip()
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	if replayed {
		rec, err = h.s.Identities.RecordByID(ctx, h.d.DB.SQL(), res.ID)
		if err != nil {
			return nil, kit.Problem(h.d, err)
		}
	} else {
		attempt.Attr(slog.String("target_name", rec.View.Name()))
		attempt.Attr(slog.Bool("changed", changed))
	}
	return api.RetireIdentity200JSONResponse{Body: ToAPIIdentity(rec)}, nil
}
