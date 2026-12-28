package memories

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// write is what differs between the writes. session and lock are written
// in each operation method, where the handlers' guard tests require them.
type write struct {
	op      string
	channel int64
	status  int
	context *api.Context
	nothing string // the reason of restore's and clear's refusal
	session func(context.Context) (*access.SessionView, error)
	// lock takes the locks and decides again on them.
	lock   func(context.Context, *sql.Tx) (locked, error)
	change func(context.Context, *sql.Tx, storememories.Actor) (storememories.Item, error)
}

// locked is what a write decided on under its locks.
type locked struct {
	principal access.Principal
	sender    access.IdentityView
	channel   access.ChannelView
	acl       []access.Entry
}

// run runs w once per Idempotency-Key. The body is built in the transaction,
// none for a 204; a replay builds it again for the caller now.
func (h Handlers) run(ctx context.Context, p *access.Principal, w write) (api.CreateMemory201JSONResponseBody, error) {
	var out api.CreateMemory201JSONResponseBody
	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: w.op, Key: key, Fingerprint: fp}
	var session *access.SessionView
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, p, func(ctx context.Context) error {
		var err error
		if session, err = w.session(ctx); err != nil {
			return err
		}
		return kit.AuthorizeChannel(ctx, h.d, h.s.Channels, *p, w.op, w.channel)
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		l, err := w.lock(ctx, tx)
		if err != nil {
			return ports.IdemResult{}, err
		}
		actor := storememories.Actor{Sender: l.sender, Session: session, Charge: func(n int64) error { return middleware.ChargeStored(ctx, n) }}
		if w.context != nil {
			actor.Context = *w.context
		}
		it, err := w.change(ctx, tx, actor)
		if err != nil {
			return storeResult(err, w.nothing)
		}
		// Nothing but the receipt's completion may run after the store call:
		// the commit_order counter is held.
		if w.status != http.StatusNoContent {
			if out, err = body(it, access.MayRead(l.principal, l.channel, l.acl, h.d.Settings.Access), l.principal.Kind() == access.Human); err != nil {
				return ports.IdemResult{}, err
			}
		}
		return ports.IdemResult{Status: w.status, ID: it.MemoryID, Ref: it.Revision, Seq: it.Seq, Time: it.UpdatedAt}, nil
	})
	if err != nil {
		return out, kit.Problem(h.d, err)
	}
	if p := res.Problem; p != nil {
		if p.Code == problem.Conflict && len(p.Errors) == 1 {
			p.Detail = p.Errors[0].Reason // as conflict made it, also on a replay
		}
		return out, p
	}
	if replayed && w.status != http.StatusNoContent {
		if out, err = h.replay(ctx, *p, w.channel, res); err != nil {
			return out, kit.Problem(h.d, err)
		}
	}
	return out, nil
}

// replay is the stored revision for a caller who may read the channel now, else
// the receipt, also when the revision is gone (api-51).
func (h Handlers) replay(ctx context.Context, p access.Principal, channel int64, res ports.IdemResult) (api.CreateMemory201JSONResponseBody, error) {
	ch, acl, _, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), channel)
	if errors.Is(err, ports.ErrNotFound) {
		return receipt(res.ID, res.Ref)
	}
	if err != nil {
		return api.CreateMemory201JSONResponseBody{}, err
	}
	if !access.MayRead(p, ch.View, acl, h.d.Settings.Access) {
		return receipt(res.ID, res.Ref)
	}
	it, ok, err := h.s.Memories.Revision(ctx, h.d.DB.SQL(), channel, res.ID, res.Ref, p.Kind() != access.Human)
	if err != nil {
		return api.CreateMemory201JSONResponseBody{}, err
	}
	if !ok {
		return receipt(res.ID, res.Ref)
	}
	return body(it, true, p.Kind() == access.Human)
}

// CreateMemory adds a memory to a memory channel (memory-01).
func (h Handlers) CreateMemory(ctx context.Context, req api.CreateMemoryRequestObject) (api.CreateMemoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "create_memory", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	in := req.Body
	if in == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("content", "required"))
	}
	n := storememories.New{Content: in.Content}
	if in.Subject != nil {
		n.Subject = *in.Subject
	}
	if in.Tags != nil {
		n.Tags = *in.Tags
	}
	if in.Metadata != nil {
		n.Metadata = *in.Metadata
	}
	out, err := h.run(ctx, &p, write{
		op: "create_memory", channel: req.ChannelId, status: http.StatusCreated, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := kit.LockChannel(ctx, tx, h.s.Channels, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "create_memory", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storememories.Actor) (storememories.Item, error) {
			return h.s.Memories.Create(ctx, tx, req.ChannelId, a, n)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.CreateMemory201JSONResponse{Body: out}, nil
}

// EditMemory writes a memory's next revision (JSON Merge Patch, memory-02).
func (h Handlers) EditMemory(ctx context.Context, req api.EditMemoryRequestObject) (api.EditMemoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "edit_memory", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	in := req.ApplicationMergePatchPlusJSONBody
	if in == nil {
		in = req.JSONBody
	}
	if in == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("content", "required"))
	}
	patch := storememories.Patch{Content: in.Content, Subject: in.Subject, IfRevision: in.IfRevision, Remove: middleware.PatchNulls(ctx)}
	if in.Tags != nil {
		patch.Tags = *in.Tags
	}
	if in.Metadata != nil {
		patch.Metadata = *in.Metadata
	}
	out, err := h.run(ctx, &p, write{
		op: "edit_memory", channel: req.ChannelId, status: http.StatusOK, context: in.Context,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := kit.LockChannel(ctx, tx, h.s.Channels, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "edit_memory", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storememories.Actor) (storememories.Item, error) {
			return h.s.Memories.Edit(ctx, tx, req.ChannelId, req.MemoryId, a, patch)
		},
	})
	if err != nil {
		return nil, err
	}
	return api.EditMemory200JSONResponse{Body: api.EditMemory200JSONResponseBody(out)}, nil
}

// DeleteMemory removes a memory and writes its final message (memory-05).
func (h Handlers) DeleteMemory(ctx context.Context, req api.DeleteMemoryRequestObject) (api.DeleteMemoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "delete_memory", ch.View, acl, sub, h.d.Settings.Access)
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
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	_, err = h.run(ctx, &p, write{
		op: "delete_memory", channel: req.ChannelId, status: http.StatusNoContent,
		session: func(ctx context.Context) (*access.SessionView, error) {
			return kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		},
		lock: func(ctx context.Context, tx *sql.Tx) (locked, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID()) // rows holds the sender
			if err != nil {
				return locked{}, err
			}
			view, entries, err := kit.LockChannel(ctx, tx, h.s.Channels, req.ChannelId)
			if err != nil {
				return locked{}, err
			}
			current, err := access.DecideChannel(&lp, "delete_memory", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, a storememories.Actor) (storememories.Item, error) {
			key, err := h.s.Memories.Delete(ctx, tx, req.ChannelId, req.MemoryId, a)
			var it storememories.Item // the receipt's: a 204 has no body
			it.MemoryID, it.Revision = key.ID, key.Revision
			return it, err
		},
	})
	if err != nil {
		return nil, err
	}
	return api.DeleteMemory204Response{}, nil
}
