package memories

import (
	"context"
	"log/slog"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// GetMemory returns a memory's current revision (memory-10).
func (h Handlers) GetMemory(ctx context.Context, req api.GetMemoryRequestObject) (api.GetMemoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_memory", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		if dec.Code() == problem.Forbidden {
			return nil, problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
		}
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, notMemoryChannel()
	}
	human := p.Kind() == access.Human
	it, err := h.s.Memories.Get(ctx, h.d.DB.SQL(), req.ChannelId, req.MemoryId, !human)
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	// An agent's read is a serve (memory-30); the answer does not depend on it.
	if !human {
		if err := h.s.Memories.Serve(ctx, []int64{it.MemoryID}); err != nil {
			h.log(ctx, slog.LevelWarn, "memory serve not counted", slog.Int64("memory_id", it.MemoryID), slog.String("error_class", h.d.DB.Class(err).String()))
		}
	}
	return api.GetMemory200JSONResponse{Body: toMemory(it, human)}, nil
}

// GetMemoryHistory pages a memory's revisions, newest first (memory-07).
func (h Handlers) GetMemoryHistory(ctx context.Context, req api.GetMemoryHistoryRequestObject) (api.GetMemoryHistoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_memory_history", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		if dec.Code() == problem.Forbidden {
			return nil, problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
		}
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, notMemoryChannel()
	}
	pg, err := kit.Page(ctx, h.d, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	human := p.Kind() == access.Human
	items, next, err := h.s.Memories.History(ctx, h.d.DB.SQL(), req.ChannelId, req.MemoryId, pg.After, pg.Limit, !human)
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	out := make([]api.Memory, len(items))
	for i, it := range items {
		out[i] = toMemory(it, human)
	}
	return api.GetMemoryHistory200JSONResponse{Body: api.MemoryHistoryPage{Items: out, NextCursor: pg.Next(next)}}, nil
}
