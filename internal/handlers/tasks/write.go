package tasks

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// write is what differs between the four writes. session and lock are written
// in each operation method, where the handlers' guard tests require them.
type write struct {
	op      string
	list    int64
	status  int
	owner   *int64 // an owner the request names
	context *api.Context
	session func(context.Context) (*access.SessionView, error)
	// lock takes the locks and decides again on them.
	lock   func(context.Context, *sql.Tx) (locked, error)
	change func(context.Context, *sql.Tx, storetasks.Actor) (storetasks.Item, error)
}

// locked is what a write decided on under its locks.
type locked struct {
	principal access.Principal
	sender    access.IdentityView
	channel   access.ChannelView
	acl       []access.Entry
}

// run brings the list up to date and runs w once per Idempotency-Key. The body
// is built in the transaction; a replay builds it again for the caller now.
func (h Handlers) run(ctx context.Context, p *access.Principal, w write) (api.CreateTask201JSONResponseBody, error) {
	var out api.CreateTask201JSONResponseBody
	if err := h.current(ctx, w.list); err != nil {
		return out, err
	}
	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: w.op, Key: key, Fingerprint: fp}
	var session *access.SessionView
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, p, func(ctx context.Context) error {
		var err error
		if session, err = w.session(ctx); err != nil {
			return err
		}
		return h.authorize(ctx, *p, w.op, w.list)
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		// The owner is checked before anything about the task is learned, with
		// no lock on its row: a retired owner is reclaimed later (task-11).
		if w.owner != nil {
			ok, err := h.s.Tasks.Owner(ctx, tx, *p, *w.owner)
			if err != nil {
				return ports.IdemResult{}, err
			}
			if !ok {
				return ports.IdemResult{Problem: refusal(&storetasks.Refusal{Member: "owner", Word: storetasks.OwnerReason})}, nil
			}
		}
		l, err := w.lock(ctx, tx)
		if err != nil {
			return ports.IdemResult{}, err
		}
		actor := storetasks.Actor{Sender: l.sender, Session: session, Charge: func(n int64) error { return middleware.ChargeStored(ctx, n) }}
		if w.context != nil {
			actor.Context = *w.context
		}
		it, err := w.change(ctx, tx, actor)
		if err != nil {
			return storeResult(err)
		}
		// Nothing but the receipt's completion may run after the store call:
		// the commit_order counter is held.
		if out, err = body(it, access.MayRead(l.principal, l.channel, l.acl, h.d.Settings.Access)); err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: w.status, ID: it.TaskID, Ref: it.Revision, Seq: it.Seq, Time: it.UpdatedAt}, nil
	})
	if err != nil {
		return out, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return out, res.Problem
	}
	if replayed {
		if out, err = h.replay(ctx, *p, w.list, res); err != nil {
			return out, kit.Problem(h.d, err)
		}
	}
	return out, nil
}

// replay is the stored revision for a caller who may read the list now, else
// the receipt, also when the revision is gone (api-51).
func (h Handlers) replay(ctx context.Context, p access.Principal, list int64, res ports.IdemResult) (api.CreateTask201JSONResponseBody, error) {
	ch, acl, _, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), list)
	if errors.Is(err, ports.ErrNotFound) {
		return receipt(res.ID, res.Ref)
	}
	if err != nil {
		return api.CreateTask201JSONResponseBody{}, err
	}
	if !access.MayRead(p, ch.View, acl, h.d.Settings.Access) {
		return receipt(res.ID, res.Ref)
	}
	it, ok, err := h.s.Tasks.Revision(ctx, h.d.DB.SQL(), list, res.ID, res.Ref)
	if err != nil {
		return api.CreateTask201JSONResponseBody{}, err
	}
	if !ok {
		return receipt(res.ID, res.Ref)
	}
	return body(it, true)
}

// lockList locks the list's row and reads its ACL under it.
func (h Handlers) lockList(ctx context.Context, tx *sql.Tx, list int64) (access.ChannelView, []access.Entry, error) {
	ch, err := h.s.Channels.LockLive(ctx, tx, list)
	if err != nil {
		return access.ChannelView{}, nil, err
	}
	acl, err := h.s.Channels.ACL(ctx, tx, list)
	return ch.View, acl, err
}

// notTaskList refuses a channel of another kind (task-18). The kind never
// changes, so it is not rechecked under the lock.
func notTaskList() error { return invalid("channel_id", "not a task list") }

// CreateTask creates a task or comment.
func (h Handlers) CreateTask(ctx context.Context, req api.CreateTaskRequestObject) (api.CreateTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "create_task", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notTaskList())
	}
	in := req.Body
	if in == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("subject", "required"))
	}
	n := storetasks.NewTask{Subject: in.Subject, Owner: in.Owner, Priority: in.Priority, Parent: in.Parent, Before: in.Before, After: in.After}
	if in.Comment != nil {
		n.Comment = *in.Comment
	}
	if in.Description != nil {
		n.Description = *in.Description
	}
	if in.Metadata != nil {
		n.Metadata = *in.Metadata
	}
	out, err := h.run(ctx, &p, write{
		op: "create_task", list: req.ChannelId, status: http.StatusCreated, owner: in.Owner, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := h.lockList(ctx, tx, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "create_task", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Create(ctx, tx, req.ChannelId, a, n)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.CreateTask201JSONResponse{Body: out}, nil
}

// UpdateTask changes a task or comment (JSON Merge Patch).
func (h Handlers) UpdateTask(ctx context.Context, req api.UpdateTaskRequestObject) (api.UpdateTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "update_task", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notTaskList())
	}
	in := req.ApplicationMergePatchPlusJSONBody
	if in == nil {
		in = req.JSONBody
	}
	if in == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("subject", "required"))
	}
	patch := storetasks.Patch{
		Subject: in.Subject, Description: in.Description, Status: (*string)(in.Status),
		Owner: in.Owner, Parent: in.Parent, Before: in.Before, After: in.After, Priority: in.Priority,
		LeasedUntil: (*time.Time)(in.LeasedUntil), Remove: middleware.PatchNulls(ctx),
	}
	if in.Metadata != nil {
		patch.Metadata = *in.Metadata
	}
	out, err := h.run(ctx, &p, write{
		op: "update_task", list: req.ChannelId, status: http.StatusOK, owner: in.Owner, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := h.lockList(ctx, tx, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "update_task", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Update(ctx, tx, req.ChannelId, req.TaskId, a, patch)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.UpdateTask200JSONResponse{Body: api.UpdateTask200JSONResponseBody(out)}, nil
}

// ClaimTask makes the caller the owner of a pending task.
func (h Handlers) ClaimTask(ctx context.Context, req api.ClaimTaskRequestObject) (api.ClaimTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "claim_task", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notTaskList())
	}
	var until *time.Time
	var note *api.Context
	if req.Body != nil {
		until, note = (*time.Time)(req.Body.LeasedUntil), req.Body.Context
	}
	out, err := h.run(ctx, &p, write{
		op: "claim_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := h.lockList(ctx, tx, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "claim_task", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Claim(ctx, tx, req.ChannelId, req.TaskId, a, until)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.ClaimTask200JSONResponse{Body: api.ClaimTask200JSONResponseBody(out)}, nil
}

// ReleaseTask returns an in_progress task to pending.
func (h Handlers) ReleaseTask(ctx context.Context, req api.ReleaseTaskRequestObject) (api.ReleaseTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "release_task", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notTaskList())
	}
	var note *api.Context
	if req.Body != nil {
		note = req.Body.Context
	}
	out, err := h.run(ctx, &p, write{
		op: "release_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := h.lockList(ctx, tx, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "release_task", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Release(ctx, tx, req.ChannelId, req.TaskId, a)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.ReleaseTask200JSONResponse{Body: api.ReleaseTask200JSONResponseBody(out)}, nil
}
