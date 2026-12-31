package tasks

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// write is what differs between the writes. session and lock are written
// in each operation method, where the handlers' guard tests require them.
type write struct {
	op      string
	list    int64
	status  int
	owner   *int64 // an owner the request names
	context *api.Context
	task    int64 // 0 on create
	// The request's dependencies: its references (nil when the member is not
	// named), their targets, its blocks entries and the lists of those other
	// than list.
	references *[]messages.TaskRef
	named      []storetasks.Link
	blocks     []storetasks.Link
	blockLists []int64
	session    func(context.Context) (*access.SessionView, error)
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

// run brings the lists up to date and runs w once per Idempotency-Key. The body
// is built in the transaction; a replay builds it again for the caller now.
func (h Handlers) run(ctx context.Context, p *access.Principal, w write) (api.CreateTask201JSONResponseBody, error) {
	var out api.CreateTask201JSONResponseBody
	var tasks []int64
	if w.task != 0 {
		tasks = []int64{w.task}
	}
	also := append(slices.Clone(w.blockLists), w.list)
	readable, err := h.view(ctx, p, w.list, tasks, nil, w.named, also)
	if err != nil {
		return out, kit.Problem(h.d, err)
	}
	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: w.op, Key: key, Fingerprint: fp}
	var session *access.SessionView
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, p, func(ctx context.Context) error {
		if err := kit.AuthorizeChannel(ctx, h.d, h.s.Channels, *p, w.op, w.list); err != nil {
			return err
		}
		var err error
		session, err = w.session(ctx)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		// The cycle walk comes before any row lock (task-21), but a refusal or
		// missing task is held until w.lock decides access under the locks.
		var walked storetasks.Walked
		var walkErr error
		if w.references != nil || len(w.blocks) > 0 {
			walked, walkErr = h.s.Tasks.Walk(ctx, tx, w.list, w.task, w.references, w.blocks)
			if walkErr != nil {
				if _, isRefusal := errors.AsType[*storetasks.Refusal](walkErr); !isRefusal && !errors.Is(walkErr, ports.ErrNotFound) {
					return ports.IdemResult{}, walkErr
				}
			}
		}
		hook.Reach(ctx, "tasks.write.before_lock")
		l, err := w.lock(ctx, tx)
		if err != nil {
			return ports.IdemResult{}, err
		}
		// Recheck readability of referenced lists once inside the transaction
		// against the locked principal, and refuse new cross-list references
		// from that same load (#258).
		var toCheck []int64
		for list, may := range readable {
			if may && list != w.list {
				toCheck = append(toCheck, list)
			}
		}
		for _, ref := range w.named {
			if ref.List != w.list {
				toCheck = append(toCheck, ref.List)
			}
		}
		slices.Sort(toCheck)
		toCheck = slices.Compact(toCheck)
		txReadable, txDenied, err := h.readers(ctx, tx, l.principal, toCheck)
		if err != nil {
			return ports.IdemResult{}, err
		}
		for _, ref := range w.named {
			if ref.List != w.list && !txReadable[ref.List] {
				return ports.IdemResult{}, txDenied[ref.List]
			}
		}
		// The owner is checked before anything about the task is learned, with
		// no lock on its row: a retired owner is reclaimed later (task-11).
		if w.owner != nil {
			ok, err := h.s.Tasks.Owner(ctx, tx, l.principal, *w.owner)
			if err != nil {
				return ports.IdemResult{}, err
			}
			if !ok {
				return ports.IdemResult{Problem: refusal(&storetasks.Refusal{Member: "owner", Word: storetasks.OwnerReason})}, nil
			}
		}
		if walkErr != nil {
			return storeResult(walkErr)
		}
		// Lists not readable before the tx stay false so unswept lists are never shown.
		for list := range txReadable {
			if !readable[list] {
				txReadable[list] = false
			}
		}
		txReadable[w.list] = access.MayRead(l.principal, l.channel, l.acl, h.d.Settings.Access)
		actor := storetasks.Actor{Sender: l.sender, Session: session, Readable: txReadable, Charge: func(n int64) error { return middleware.ChargeStored(ctx, n) }}
		if w.context != nil {
			actor.Context = *w.context
		}
		actor.Walked = walked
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
	if p := res.Problem; p != nil {
		if p.Code == problem.Conflict && len(p.Errors) == 1 {
			p.Detail = p.Errors[0].Reason // as refusal made it, also on a replay
		}
		return out, p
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
	items := []storetasks.Item{it}
	if err := h.show(ctx, p, list, items); err != nil {
		return api.CreateTask201JSONResponseBody{}, err
	}
	return body(items[0], true)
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
	if blank(in.Subject) {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("subject", "blank"))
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
	n.Deferral = deferral(in.Deferred, in.DeferredUntil)
	refs, named, blocks := dependencies(req.ChannelId, in.References, in.Blocks)
	blockLists, _, named, err := h.targets(ctx, p, req.ChannelId, 0, refs, named, blocks)
	if err != nil {
		return nil, err
	}
	n.References, n.Blocks = refs, blocks
	var references *[]messages.TaskRef
	if in.References != nil {
		references = &n.References
	}
	out, err := h.run(ctx, &p, write{
		references: references, named: named, blocks: blocks, blockLists: blockLists,
		op: "create_task", list: req.ChannelId, status: http.StatusCreated, owner: in.Owner, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, blockLists)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "create_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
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
	if in.Subject != nil && blank(*in.Subject) {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("subject", "blank"))
	}
	patch := storetasks.Patch{
		Subject: in.Subject, Description: in.Description, Status: (*string)(in.Status),
		Owner: in.Owner, Parent: in.Parent, Before: in.Before, After: in.After, Priority: in.Priority,
		LeasedUntil: (*time.Time)(in.LeasedUntil), Remove: middleware.PatchNulls(ctx),
	}
	if in.Metadata != nil {
		patch.Metadata = *in.Metadata
	}
	refs, named, blocks := dependencies(req.ChannelId, in.References, in.Blocks)
	// Only a caller who may read the list may write back what the task holds: to
	// any other, keeping a held entry would tell that the task holds it.
	var holder int64
	if access.MayRead(p, ch.View, acl, h.d.Settings.Access) {
		holder = req.TaskId
	}
	blockLists, kept, named, err := h.targets(ctx, p, req.ChannelId, holder, refs, named, blocks)
	if err != nil {
		return nil, err
	}
	// null removes the references; null on blocks does nothing (api-04).
	if in.References != nil || slices.Contains(patch.Remove, "references") {
		patch.References = &refs
	}
	patch.Blocks, patch.Held = blocks, kept
	out, err := h.run(ctx, &p, write{
		task: req.TaskId, references: patch.References, named: named, blocks: blocks, blockLists: blockLists,
		op: "update_task", list: req.ChannelId, status: http.StatusOK, owner: in.Owner, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, blockLists)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "update_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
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
		task: req.TaskId,
		op:   "claim_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, nil)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "claim_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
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
		task: req.TaskId,
		op:   "release_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, nil)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "release_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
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

// DeferTask defers a pending task, until a time or indefinitely (task-50). The
// store judges the deferral, so that its refusal is a stored result.
func (h Handlers) DeferTask(ctx context.Context, req api.DeferTaskRequestObject) (api.DeferTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "defer_task", ch.View, acl, sub, h.d.Settings.Access)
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
	var d storetasks.Deferral
	var note *api.Context
	if req.Body != nil {
		d, note = deferral(req.Body.Deferred, req.Body.DeferredUntil), req.Body.Context
	}
	out, err := h.run(ctx, &p, write{
		task: req.TaskId,
		op:   "defer_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, nil)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "defer_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Defer(ctx, tx, req.ChannelId, req.TaskId, a, d)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.DeferTask200JSONResponse{Body: api.DeferTask200JSONResponseBody(out)}, nil
}

// UndeferTask clears a task's deferral (task-51).
func (h Handlers) UndeferTask(ctx context.Context, req api.UndeferTaskRequestObject) (api.UndeferTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "undefer_task", ch.View, acl, sub, h.d.Settings.Access)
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
		task: req.TaskId,
		op:   "undefer_task", list: req.ChannelId, status: http.StatusOK, context: note,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, nil)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "undefer_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Undefer(ctx, tx, req.ChannelId, req.TaskId, a)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.UndeferTask200JSONResponse{Body: api.UndeferTask200JSONResponseBody(out)}, nil
}

// DeleteTask removes a task or comment with its comments (task-24). The body
// run builds, the receipt, is dropped: the answer is 204.
func (h Handlers) DeleteTask(ctx context.Context, req api.DeleteTaskRequestObject) (api.DeleteTaskResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "delete_task", ch.View, acl, sub, h.d.Settings.Access)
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
	_, err = h.run(ctx, &p, write{
		task: req.TaskId,
		op:   "delete_task", list: req.ChannelId, status: http.StatusNoContent,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, lockedSub, err := h.lockLists(ctx, tx, lp, req.ChannelId, nil)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "delete_task", view, entries, lockedSub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storetasks.Actor) (storetasks.Item, error) {
			return h.s.Tasks.Delete(ctx, tx, req.ChannelId, req.TaskId, a)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.DeleteTask204Response{}, nil
}

// deferral is a request's deferral members: deferred false is as absent.
func deferral(indefinite *bool, until *api.Time) storetasks.Deferral {
	return storetasks.Deferral{Indefinite: indefinite != nil && *indefinite, Until: (*time.Time)(until)}
}
