package kit

import (
	"context"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Denied is the problem of a refused channel decision.
func Denied(dec access.Decision) error {
	if dec.Code() == problem.Forbidden {
		if dec.Missing() == "human" {
			return problem.New(dec.Code(), "Only a human may do this.")
		}
		return problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
	}
	return problem.New(dec.Code(), "The object was not found.")
}

// Paging is a page request: the store's cursor is After (0: from the start).
type Paging struct {
	Limit int
	After int64
	now   time.Time // the database clock, which dates the next cursor
}

// Page reads the limit and cursor of a paged read.
func Page(ctx context.Context, d Deps, limit *api.Limit, c *api.Cursor) (Paging, error) {
	out := Paging{Limit: 50}
	if limit != nil {
		out.Limit = *limit
	}
	if out.Limit < 1 || out.Limit > 200 {
		return Paging{}, problem.Validation(problem.MemberError{Member: "limit", Reason: "must be between 1 and 200"})
	}
	var err error
	if out.now, err = d.DB.Now(ctx); err != nil {
		return Paging{}, Problem(d, err)
	}
	if c != nil && *c != "" {
		pos, err := cursor.Decode(*c, out.now)
		if errors.Is(err, cursor.ErrExpired) {
			return Paging{}, problem.Validation(problem.MemberError{Member: "cursor", Reason: "cursor_expired"})
		}
		if err != nil || pos.Name != "" { // these cursors carry no name
			return Paging{}, invalidCursor()
		}
		out.After = pos.ID
	}
	return out, nil
}

// Next is the cursor of the page after id, nil when id is 0.
func (p Paging) Next(id int64) *api.OpaqueCursor {
	if id == 0 {
		return nil
	}
	c := cursor.Encode(cursor.Position{ID: id}, p.now)
	return &c
}

func invalidCursor() *problem.Error {
	return problem.Validation(problem.MemberError{Member: "cursor", Reason: "invalid"})
}

// ReadProblem maps a store read's error. Every cause of not found is one
// answer, and no error's text reaches the caller.
func ReadProblem(d Deps, err error) error {
	if errors.Is(err, cursor.ErrInvalid) {
		return invalidCursor()
	}
	return Problem(d, err)
}
