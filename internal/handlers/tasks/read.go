package tasks

import (
	"context"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// Every read decides on the channel and checks its kind before h.current, so a
// caller who may not read cannot start reclaim work.

// GetTask returns a task's current revision. A comment id is not_found: only
// ListTaskComments returns comments (task-42).
func (h Handlers) GetTask(ctx context.Context, req api.GetTaskRequestObject) (api.GetTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_task", ch.View, acl, sub, h.d.Settings.Access)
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
	if ch.View.Kind() != access.ChannelTasks {
		return nil, notTaskList()
	}
	if err := h.current(ctx, req.ChannelId); err != nil {
		return nil, err
	}
	hook.Reach(ctx, "tasks.get.before_read")
	it, err := h.s.Tasks.Get(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId)
	hook.Reach(ctx, "tasks.get.after_read")
	if err == nil && it.Comment {
		err = ports.ErrNotFound // Store.Get serves a comment's replay too
	}
	if err != nil {
		return nil, h.readProblem(err)
	}
	items := []storetasks.Item{it}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, h.readProblem(err)
	}
	return api.GetTask200JSONResponse{Body: toTask(items[0])}, nil
}

// ListTasks pages the list's tasks in tree order, or with ready its ready ones
// by priority, comments left out (task-32, task-35).
func (h Handlers) ListTasks(ctx context.Context, req api.ListTasksRequestObject) (api.ListTasksResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "list_tasks", ch.View, acl, sub, h.d.Settings.Access)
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
	if ch.View.Kind() != access.ChannelTasks {
		return nil, notTaskList()
	}
	pg, err := h.page(ctx, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	f := storetasks.Filter{
		Ready:    req.Params.Ready != nil && *req.Params.Ready,
		Deferred: req.Params.IncludeDeferred != nil && *req.Params.IncludeDeferred,
	}
	if req.Params.Owner != nil {
		if !f.Ready {
			return nil, invalid("owner", "is only allowed with ready")
		}
		f.Owner = *req.Params.Owner // not looked up: an unknown identity owns nothing
	}
	if err := h.current(ctx, req.ChannelId); err != nil {
		return nil, err
	}
	items, next, leftOut, err := h.s.Tasks.List(ctx, h.d.DB.SQL(), req.ChannelId, f, pg.after, pg.limit)
	if err != nil {
		return nil, h.readProblem(err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, h.readProblem(err)
	}
	return api.ListTasks200JSONResponse{Body: api.TaskPage{Items: toTasks(items), NextCursor: pg.next(next), DeferredLeftOut: &leftOut}}, nil
}

// ListTaskComments pages one task's comments, oldest first (task-42).
func (h Handlers) ListTaskComments(ctx context.Context, req api.ListTaskCommentsRequestObject) (api.ListTaskCommentsResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "list_task_comments", ch.View, acl, sub, h.d.Settings.Access)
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
	if ch.View.Kind() != access.ChannelTasks {
		return nil, notTaskList()
	}
	pg, err := h.page(ctx, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	if err := h.current(ctx, req.ChannelId); err != nil {
		return nil, err
	}
	items, next, err := h.s.Tasks.Comments(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId, pg.after, pg.limit)
	if err != nil {
		return nil, h.readProblem(err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, h.readProblem(err)
	}
	return api.ListTaskComments200JSONResponse{Body: api.TaskPage{Items: toTasks(items), NextCursor: pg.next(next)}}, nil
}

// GetTaskHistory pages a task's revisions, newest first (task-63).
func (h Handlers) GetTaskHistory(ctx context.Context, req api.GetTaskHistoryRequestObject) (api.GetTaskHistoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_task_history", ch.View, acl, sub, h.d.Settings.Access)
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
	if ch.View.Kind() != access.ChannelTasks {
		return nil, notTaskList()
	}
	pg, err := h.page(ctx, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	if err := h.current(ctx, req.ChannelId); err != nil {
		return nil, err
	}
	items, next, err := h.s.Tasks.History(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId, pg.after, pg.limit)
	if err != nil {
		return nil, h.readProblem(err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, h.readProblem(err)
	}
	return api.GetTaskHistory200JSONResponse{Body: api.TaskHistoryPage{Items: toTasks(items), NextCursor: pg.next(next)}}, nil
}

// paging is a page request: the store's cursor is after (0: from the start).
type paging struct {
	limit int
	after int64
	now   time.Time // the database clock, which dates the next cursor
}

func (h Handlers) page(ctx context.Context, limit *api.Limit, c *api.Cursor) (paging, error) {
	out := paging{limit: 50}
	if limit != nil {
		out.limit = *limit
	}
	if out.limit < 1 || out.limit > 200 {
		return paging{}, invalid("limit", "must be between 1 and 200")
	}
	var err error
	if out.now, err = h.d.DB.Now(ctx); err != nil {
		return paging{}, kit.Problem(h.d, err)
	}
	if c != nil && *c != "" {
		pos, err := cursor.Decode(*c, out.now)
		if errors.Is(err, cursor.ErrExpired) {
			return paging{}, invalid("cursor", "cursor_expired")
		}
		if err != nil || pos.Name != "" { // a task cursor carries no name
			return paging{}, invalidCursor()
		}
		out.after = pos.ID
	}
	return out, nil
}

func (p paging) next(id int64) *api.OpaqueCursor {
	if id == 0 {
		return nil
	}
	c := cursor.Encode(cursor.Position{ID: id}, p.now)
	return &c
}

func invalidCursor() *problem.Error { return invalid("cursor", "invalid") }

// readProblem maps a store read's error. Every cause of not found is one
// answer, and no error's text reaches the caller.
func (h Handlers) readProblem(err error) error {
	if errors.Is(err, cursor.ErrInvalid) {
		return invalidCursor()
	}
	return kit.Problem(h.d, err)
}

func toTasks(items []storetasks.Item) []api.Task {
	out := make([]api.Task, len(items))
	for i, it := range items {
		out[i] = toTask(it)
	}
	return out
}
