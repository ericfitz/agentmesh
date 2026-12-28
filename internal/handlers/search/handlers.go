// Package search holds the handler of the search operation (search-10). It
// never imports internal/handlers: the server composes it. It logs only the ids
// of a serve that failed, so no query, prepared word or engine text reaches a
// log.
package search

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/memories"
	storesearch "github.com/ericfitz/agentmesh/internal/store/search"
	"github.com/ericfitz/agentmesh/internal/words"
)

// defaultLimit is the page size of a request that names none (search-10).
const defaultLimit = 20

// queryReason is the one reason against a query, or for the lack of one: it
// never repeats the query (search-11, search-14).
const queryReason = "a search needs a tag or a query of 1 to 32 words, each prefix at least 3 characters"

// Handlers implements the search operation, named by its operationId with the
// first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the store pointers.
type Stores struct {
	Search   *storesearch.Store
	Memories *memories.Store
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented = []string{"search"}

// New builds the handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}

// Search finds what the caller may read by words and tags (search-10 to
// search-21). Request validation has bounded the members by the API document.
func (h Handlers) Search(ctx context.Context, req api.SearchRequestObject) (api.SearchResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "search", access.ServerFacts("search"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "No valid token was presented.")
	}
	params, err := params(*req.Body)
	if err != nil {
		return nil, err
	}
	params.Caller, params.Settings = p, h.d.Settings.Access
	// The newest cursor is the list cursor with the last seq as its id.
	pg, err := kit.Page(ctx, h.d, &params.Limit, req.Body.Cursor)
	if err != nil {
		return nil, err
	}
	params.Before = pg.After
	hits, next, err := h.s.Search.Search(ctx, h.d.DB.SQL(), params)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	var q words.Query // zero: a snippet from the start
	if params.Query != nil {
		q = *params.Query
	}
	items := make([]api.SearchHit, len(hits))
	for i, hit := range hits {
		items[i] = toHit(hit, q)
	}
	if p.Kind() != access.Human {
		h.serve(ctx, hits)
	}
	return api.Search200JSONResponse{Body: api.SearchPage{Items: items, NextCursor: pg.Next(next)}}, nil
}

// serve counts an agent's hits as serves of their memories, one for each
// (search-22). The answer does not depend on it.
func (h Handlers) serve(ctx context.Context, hits []storesearch.Hit) {
	var ids []int64
	for _, hit := range hits {
		if m := hit.Message.Memory; m != nil {
			ids = append(ids, m.MemoryID)
		}
	}
	if err := h.s.Memories.Serve(ctx, ids); err != nil && h.d.Log != nil {
		h.d.Log.LogAttrs(ctx, slog.LevelWarn, "memory serve not counted", slog.Any("memory_ids", ids),
			slog.String("error_class", h.d.DB.Class(err).String()), slog.String("request_id", middleware.RequestIDFrom(ctx)))
	}
}

// params reads the request; Newest is set for the only order without a query.
func params(r api.SearchRequest) (out storesearch.Params, err error) {
	out = storesearch.Params{Limit: defaultLimit, Since: (*time.Time)(r.Since), Until: (*time.Time)(r.Until), Sender: r.Sender}
	if r.Limit != nil {
		out.Limit = *r.Limit
	}
	if r.Kinds != nil {
		for _, k := range *r.Kinds {
			out.Kinds = append(out.Kinds, string(k))
		}
	}
	if r.Channels != nil {
		out.Channels = *r.Channels
	}
	if r.Tags != nil {
		for _, t := range *r.Tags {
			out.Tags = append(out.Tags, strings.ToLower(t))
		}
	}
	out.Comments = r.IncludeComments != nil && *r.IncludeComments
	out.Deferred = r.IncludeDeferred != nil && *r.IncludeDeferred
	if r.Query == nil {
		// The mode says nothing without a query (search-11).
		if len(out.Tags) == 0 {
			return out, invalid("query", queryReason)
		}
		if r.Order != nil && *r.Order != api.Newest {
			return out, invalid("order", "only newest without a query")
		}
		out.Newest = true
	} else {
		if r.Mode != nil && *r.Mode != api.Text {
			return out, problem.NotImplementedInput("search", "mode", string(*r.Mode))
		}
		q, err := words.Parse(*r.Query)
		if err != nil {
			return out, invalid("query", queryReason) // words.ErrQuery
		}
		out.Query = &q
		out.Newest = r.Order != nil && *r.Order == api.Newest
	}
	if !out.Newest && r.Cursor != nil {
		return out, invalid("cursor", "relevance order takes no cursor")
	}
	return out, nil
}

// toHit projects a hit (search-13).
func toHit(hit storesearch.Hit, q words.Query) api.SearchHit {
	m := hit.Message
	out := api.SearchHit{
		Kind: api.SearchHitKind(m.Type), Channel: m.ChannelID, Seq: m.Seq, Sender: m.SenderID,
		Time: api.Time(m.CreatedAt), Score: float32(hit.Score),
	}
	subject, content := m.Subject, m.Content
	switch {
	case m.Memory != nil:
		out.Memory, out.Incorrect = &m.Memory.MemoryID, &hit.Incorrect
		subject, content = m.Memory.Subject, m.Memory.Content
	case m.Task != nil:
		out.Task = &m.Task.TaskID
		subject, content = m.Task.Subject, m.Task.Description
	}
	out.Snippet = q.Snippet(subject, content)
	return out
}
