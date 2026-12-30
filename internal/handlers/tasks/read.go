package tasks

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

func (h Handlers) refreshCaller(ctx context.Context, p *access.Principal) error {
	me, err := idrow.View(ctx, h.d.DB.SQL(), h.d.DB.Dialect(), p.IdentityID())
	if err != nil {
		return kit.Problem(h.d, err)
	}
	current, err := kit.RefreshCaller(*p, me)
	if err != nil {
		return err
	}
	*p = current
	return nil
}

// Every read decides on the channel and checks its kind before currentForRead,
// so a caller who may not read cannot start reclaim work. When the reclaim ran,
// currentForRead checks the caller and channel access again before the read.
func (h Handlers) currentForRead(ctx context.Context, p *access.Principal, op string, channel int64) error {
	swept, err := h.current(ctx, channel)
	if err != nil {
		return err
	}
	if !swept {
		return nil
	}
	if err := h.refreshCaller(ctx, p); err != nil {
		return err
	}
	if err := kit.AuthorizeChannel(ctx, h.d, h.s.Channels, *p, op, channel); err != nil {
		return kit.Problem(h.d, err)
	}
	return nil
}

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
	if err := h.currentForRead(ctx, &p, "get_task", req.ChannelId); err != nil {
		return nil, err
	}
	hook.Reach(ctx, "tasks.get.before_read")
	it, err := h.s.Tasks.Get(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId)
	hook.Reach(ctx, "tasks.get.after_read")
	if err == nil && it.Comment {
		err = ports.ErrNotFound // Store.Get serves a comment's replay too
	}
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	items := []storetasks.Item{it}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, kit.ReadProblem(h.d, err)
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
	pg, err := kit.Page(ctx, h.d, req.Params.Limit, req.Params.Cursor)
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
	if err := h.currentForRead(ctx, &p, "list_tasks", req.ChannelId); err != nil {
		return nil, err
	}
	items, next, leftOut, err := h.s.Tasks.List(ctx, h.d.DB.SQL(), req.ChannelId, f, pg.After, pg.Limit)
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	return api.ListTasks200JSONResponse{Body: api.TaskPage{Items: toTasks(items), NextCursor: pg.Next(next), DeferredLeftOut: &leftOut}}, nil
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
	pg, err := kit.Page(ctx, h.d, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	if err := h.currentForRead(ctx, &p, "list_task_comments", req.ChannelId); err != nil {
		return nil, err
	}
	items, next, err := h.s.Tasks.Comments(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId, pg.After, pg.Limit)
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	return api.ListTaskComments200JSONResponse{Body: api.TaskPage{Items: toTasks(items), NextCursor: pg.Next(next)}}, nil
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
	pg, err := kit.Page(ctx, h.d, req.Params.Limit, req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	if err := h.currentForRead(ctx, &p, "get_task_history", req.ChannelId); err != nil {
		return nil, err
	}
	items, next, err := h.s.Tasks.History(ctx, h.d.DB.SQL(), req.ChannelId, req.TaskId, pg.After, pg.Limit)
	if err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	if err := h.show(ctx, p, req.ChannelId, items); err != nil {
		return nil, kit.ReadProblem(h.d, err)
	}
	return api.GetTaskHistory200JSONResponse{Body: api.TaskHistoryPage{Items: toTasks(items), NextCursor: pg.Next(next)}}, nil
}

func toTasks(items []storetasks.Item) []api.Task {
	out := make([]api.Task, len(items))
	for i, it := range items {
		out[i] = toTask(it)
	}
	return out
}
