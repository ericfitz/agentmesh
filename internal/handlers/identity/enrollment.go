package identity

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	defaultListLimit = 50
	maxListLimit     = 200
	minExpiresInSec  = 1
	maxExpiresInSec  = 604800 // 7 days (ADR 0005 Decision 31)
)

func toAPIEnrollToken(t identities.EnrollToken) api.EnrollmentToken {
	out := api.EnrollmentToken{
		Id:        t.ID,
		UsesLeft:  t.UsesLeft,
		ExpiresAt: t.ExpiresAt,
		CreatedAt: t.CreatedAt,
	}
	if t.Label != "" {
		l := t.Label
		out.Label = &l
	}
	if t.IdentityName != "" {
		n := t.IdentityName
		out.IdentityName = &n
	}
	if t.ScopeID != nil {
		sc := *t.ScopeID
		out.Scope = &sc
	}
	if t.Replaces {
		rep := true
		out.Replaces = &rep
	}
	if t.RevokedAt != nil {
		rt := *t.RevokedAt
		out.RevokedAt = &rt
	}
	return out
}

// CreateEnrollmentToken creates an enrollment token (identity-54, identity-15, ADR 0005 Decision 31).
func (h Handlers) CreateEnrollmentToken(ctx context.Context, req api.CreateEnrollmentTokenRequestObject) (_ api.CreateEnrollmentTokenResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "create_enrollment_token", access.ServerFacts("create_enrollment_token"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited (Decision 34).
	// The target is the new token's id, so a failed attempt has none.
	attempt := kit.BeginAttempt(ctx, h.d.Log, "create_enrollment_token")
	defer attempt.Finish(&err)
	if _, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, problem.Validation(problem.MemberError{Member: "body", Reason: "required"})
	}
	var errs []problem.MemberError
	if req.Body.Uses < 1 || req.Body.Uses > 1000 {
		errs = append(errs, problem.MemberError{Member: "uses", Reason: "must be between 1 and 1000"})
	}
	lifetime := identities.DefaultEnrollLifetime
	if req.Body.ExpiresIn != nil {
		sec := *req.Body.ExpiresIn
		if sec < minExpiresInSec || sec > maxExpiresInSec {
			errs = append(errs, problem.MemberError{Member: "expires_in", Reason: "must be between 1 and 604800"})
		} else {
			lifetime = time.Duration(sec) * time.Second
		}
	}
	var label string
	if req.Body.Label != nil {
		label = *req.Body.Label
		if !name.ValidComponent(label) {
			errs = append(errs, problem.MemberError{Member: "label", Reason: "invalid name"})
		}
	}
	var identityName string
	if req.Body.IdentityName != nil {
		identityName = *req.Body.IdentityName
		if !name.Valid(identityName) {
			errs = append(errs, problem.MemberError{Member: "identity_name", Reason: "invalid or reserved name"})
		}
	}
	if len(errs) > 0 {
		return nil, problem.Validation(errs...)
	}

	var (
		tok identities.EnrollToken
		raw secret.String
	)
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
		d2, derr := access.Decide(&lp, "create_enrollment_token", access.ServerFacts("create_enrollment_token"))
		if derr != nil {
			return derr
		}
		if !d2.Allowed() {
			return problem.New(d2.Code(), "Administrator access is required.")
		}
		var ierr error
		tok, raw, ierr = h.s.Identities.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
			Label:        label,
			IdentityName: identityName,
			ScopeID:      req.Body.Scope,
			Uses:         req.Body.Uses,
			Lifetime:     lifetime,
		})
		switch {
		case errors.Is(ierr, identities.ErrScopeNotOpen):
			return problem.New(problem.Conflict, "The scope is not open.")
		case errors.Is(ierr, ports.ErrNotFound):
			return problem.New(problem.NotFound, "The scope was not found.")
		case errors.Is(ierr, identities.ErrBadInput):
			return problem.Validation(problem.MemberError{Member: "body", Reason: "invalid"})
		}
		return ierr
	})
	if err != nil {
		return nil, enrollTxError(h.d, attempt, tok.ID, err)
	}
	attempt.Target(strconv.FormatInt(tok.ID, 10))
	return api.CreateEnrollmentToken201JSONResponse{
		Body: api.CreatedEnrollmentToken{
			EnrollmentToken: toAPIEnrollToken(tok),
			Token:           raw.Reveal(),
		},
	}, nil
}

// enrollTxError maps an enrollment-token creation transaction error to its
// problem while attaching the allocated numeric token id to the audit target
// when the commit outcome is unknown (#132).
func enrollTxError(d kit.Deps, attempt *kit.Attempt, tokID int64, err error) error {
	if errors.Is(err, store.ErrCommitUnknown) && tokID > 0 {
		attempt.Target(strconv.FormatInt(tokID, 10))
	}
	return kit.Problem(d, err)
}

// ListEnrollmentTokens lists enrollment tokens ordered by id (identity-54, api-40).
func (h Handlers) ListEnrollmentTokens(ctx context.Context, req api.ListEnrollmentTokensRequestObject) (api.ListEnrollmentTokensResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "list_enrollment_tokens", access.ServerFacts("list_enrollment_tokens"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	limit := defaultListLimit
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > maxListLimit {
		return nil, problem.Validation(problem.MemberError{Member: "limit", Reason: "must be between 1 and 200"})
	}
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
		case cerr != nil:
			return nil, problem.Validation(problem.MemberError{Member: "cursor", Reason: "invalid"})
		}
		after = &pos
	}
	items, more, err := h.s.Identities.ListEnrollTokens(ctx, h.d.DB.SQL(), after, limit)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	out := make([]api.EnrollmentToken, len(items))
	for i, it := range items {
		out[i] = toAPIEnrollToken(it)
	}
	page := api.EnrollmentTokenPage{Items: out}
	if more && len(items) > 0 {
		next := cursor.Encode(cursor.Position{ID: items[len(items)-1].ID}, now)
		page.NextCursor = &next
	}
	return api.ListEnrollmentTokens200JSONResponse{Body: page}, nil
}

// RevokeEnrollmentToken revokes an enrollment token by id (identity-54).
func (h Handlers) RevokeEnrollmentToken(ctx context.Context, req api.RevokeEnrollmentTokenRequestObject) (_ api.RevokeEnrollmentTokenResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "revoke_enrollment_token", access.ServerFacts("revoke_enrollment_token"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// From here the caller is an administrator: every result is audited (Decision 34).
	// The target is the path id (an integer).
	attempt := kit.BeginAttempt(ctx, h.d.Log, "revoke_enrollment_token")
	attempt.Target(strconv.FormatInt(req.TokenId, 10))
	defer attempt.Finish(&err)
	if _, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession); err != nil {
		return nil, err
	}
	key, fp := kit.Idem(ctx)
	var tok identities.EnrollToken
	res, replayed, err := h.d.Idem.Run(ctx, ports.IdemRequest{
		IdentityID:  p.IdentityID(),
		Operation:   "revoke_enrollment_token",
		Key:         key,
		Fingerprint: fp,
	}, func(context.Context) error {
		// Current authorization (access.Decide on the fresh DB-loaded principal)
		// and session validation (kit.Session) already ran above before Idem.Run,
		// so both fresh runs and replays are authorized before touching receipts.
		return nil
	}, func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		// Global lock order: lock enroll_tokens before identities (kit.LockCaller),
		// without returning token existence before caller revalidation.
		if lerr := h.s.Identities.LockEnrollToken(ctx, tx, req.TokenId); lerr != nil {
			return ports.IdemResult{}, lerr
		}
		lp, _, lerr := kit.LockCaller(ctx, h.d, tx, p)
		if lerr != nil {
			return ports.IdemResult{}, lerr
		}
		d2, derr := access.Decide(&lp, "revoke_enrollment_token", access.ServerFacts("revoke_enrollment_token"))
		if derr != nil {
			return ports.IdemResult{}, derr
		}
		if !d2.Allowed() {
			return ports.IdemResult{}, problem.New(d2.Code(), "Administrator access is required.")
		}
		var rerr error
		tok, rerr = h.s.Identities.RevokeEnrollToken(ctx, tx, req.TokenId)
		if errors.Is(rerr, ports.ErrNotFound) {
			return ports.IdemResult{Problem: problem.New(problem.NotFound, "The enrollment token was not found.")}, nil
		}
		if rerr != nil {
			return ports.IdemResult{}, rerr
		}
		return ports.IdemResult{Status: http.StatusOK, ID: tok.ID}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if replayed {
		// A replay (of a result or a stored problem) repeats an attempt already audited: no second line.
		attempt.Skip()
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	if replayed {
		tok, err = h.s.Identities.EnrollTokenByID(ctx, h.d.DB.SQL(), res.ID)
		if err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	return api.RevokeEnrollmentToken200JSONResponse{Body: toAPIEnrollToken(tok)}, nil
}
