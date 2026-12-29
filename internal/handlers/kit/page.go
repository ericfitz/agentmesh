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
	return problem.New(dec.Code(), dec.Refusal())
}

// Paging is an id-ordered page request: the store's cursor is After (0: from the start).
type Paging struct {
	Limit int
	After int64
	now   time.Time // the database clock, which dates the next cursor
}

// NamedPaging is a name-then-id page request: After is nil from the start.
type NamedPaging struct {
	Limit int
	After *cursor.Position
	now   time.Time // the database clock, which dates the next cursor
}

func readPage(ctx context.Context, d Deps, limit *api.Limit, c *api.Cursor, named bool) (int, *cursor.Position, time.Time, error) {
	n := 50
	if limit != nil {
		n = *limit
	}
	if n < 1 || n > 200 {
		return 0, nil, time.Time{}, problem.Validation(problem.MemberError{Member: "limit", Reason: "must be between 1 and 200"})
	}
	now, err := d.DB.Now(ctx)
	if err != nil {
		return 0, nil, time.Time{}, Problem(d, err)
	}
	var after *cursor.Position
	if c != nil && *c != "" {
		pos, err := cursor.Decode(*c, now)
		if errors.Is(err, cursor.ErrExpired) {
			return 0, nil, time.Time{}, problem.Validation(problem.MemberError{Member: "cursor", Reason: "cursor_expired"})
		}
		if err != nil || (pos.Name != "") != named {
			return 0, nil, time.Time{}, invalidCursor()
		}
		after = &pos
	}
	return n, after, now, nil
}

// Page reads the limit and id-only cursor of a paged read.
func Page(ctx context.Context, d Deps, limit *api.Limit, c *api.Cursor) (Paging, error) {
	n, after, now, err := readPage(ctx, d, limit, c, false)
	if err != nil {
		return Paging{}, err
	}
	out := Paging{Limit: n, now: now}
	if after != nil {
		out.After = after.ID
	}
	return out, nil
}

// NamedPage reads the limit and name-then-id cursor of a paged read.
func NamedPage(ctx context.Context, d Deps, limit *api.Limit, c *api.Cursor) (NamedPaging, error) {
	n, after, now, err := readPage(ctx, d, limit, c, true)
	if err != nil {
		return NamedPaging{}, err
	}
	return NamedPaging{Limit: n, After: after, now: now}, nil
}

// Next is the cursor of the page after id, nil when id is 0.
func (p Paging) Next(id int64) *api.OpaqueCursor {
	if id == 0 {
		return nil
	}
	c := cursor.Encode(cursor.Position{ID: id}, p.now)
	return &c
}

// Next is the cursor of the page after (name, id), nil when name is empty or id <= 0.
func (p NamedPaging) Next(name string, id int64) *api.OpaqueCursor {
	if name == "" || id <= 0 {
		return nil
	}
	c := cursor.Encode(cursor.Position{Name: name, ID: id}, p.now)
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
