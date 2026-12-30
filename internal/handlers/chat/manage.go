package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// manage is what differs between the operations that change a channel. session
// and lock are written in each operation method, where the handlers' guard
// tests require them.
type manage struct {
	op      string
	channel int64
	status  int // 204, or 200 with the channel as body
	session func(context.Context) (*access.SessionView, error)
	// lock takes the locks and decides again on them.
	lock func(context.Context, *sql.Tx) (managed, error)
	// change writes. Its *problem.Error is the request's final answer.
	change func(context.Context, *sql.Tx, managed, *access.SessionView) (api.Channel, error)
}

// managed is what an operation decided on under its locks.
type managed struct {
	principal access.Principal
	rows      map[int64]access.IdentityView // the caller's and those of the identities it asked to lock
	channel   channels.Channel
}

// lockChannel locks the channel's row and reads its ACL and the caller's
// subscription under it.
func (h Handlers) lockChannel(ctx context.Context, tx *sql.Tx, callerID, id int64) (channels.Channel, []access.Entry, bool, error) {
	ch, err := h.s.Channels.LockLive(ctx, tx, id)
	if err != nil {
		return channels.Channel{}, nil, false, err
	}
	acl, err := h.s.Channels.ACL(ctx, tx, id)
	if err != nil {
		return channels.Channel{}, nil, false, err
	}
	sub, err := h.s.Channels.IsSubscribed(ctx, tx, callerID, id)
	return ch, acl, sub, err
}

// manage runs m once per Idempotency-Key. A replay is authorized again and
// returns the channel as it is now.
func (h Handlers) manage(ctx context.Context, p *access.Principal, m manage) (out api.Channel, replayed bool, err error) {
	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: m.op, Key: key, Fingerprint: fp}
	var session *access.SessionView
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, p, func(ctx context.Context) error {
		if err := kit.AuthorizeChannel(ctx, h.d, h.s.Channels, *p, m.op, m.channel); err != nil {
			return err
		}
		var err error
		session, err = m.session(ctx)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		l, err := m.lock(ctx, tx)
		if err != nil {
			return ports.IdemResult{}, err
		}
		out, err = m.change(ctx, tx, l, session)
		if final, ok := errors.AsType[*problem.Error](err); ok && !final.Retryable && (final.Code == problem.Conflict || final.Code == problem.ValidationFailed) {
			return ports.IdemResult{Problem: final}, nil
		}
		if err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: m.status, ID: m.channel}, nil
	})
	if err != nil {
		return out, replayed, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return out, replayed, res.Problem
	}
	if replayed && m.status == http.StatusOK {
		ch, err := h.s.Channels.Get(ctx, h.d.DB.SQL(), m.channel)
		if err != nil {
			return out, replayed, kit.Problem(h.d, err)
		}
		out = toChannel(ch)
	}
	return out, replayed, nil
}

// inboxFixed refuses a rename, delete or ACL change of an inbox (channel-09).
func inboxFixed() *problem.Error {
	return problem.New(problem.Conflict, "An inbox cannot be renamed or deleted, and its ACL cannot change.")
}

// appendEvent writes the acl_change or notice message whose member is detail.
func (h Handlers) appendEvent(ctx context.Context, tx *sql.Tx, l managed, session *access.SessionView, msgType string, detail []byte) error {
	_, err := h.s.Messages.AppendEvent(ctx, tx, l.rows[l.principal.IdentityID()], session, l.channel.View.ID(), msgType, string(detail))
	return err
}

func toACL(entries []access.Entry) []api.AclEntry {
	out := make([]api.AclEntry, len(entries))
	for i, e := range entries {
		if id := e.IdentityID(); id != 0 {
			out[i].Identity = &id
		} else {
			g := api.AclEntryGroup(e.Group())
			out[i].Group = &g
		}
		for _, n := range channels.PermissionNames(e) {
			out[i].Permissions = append(out[i].Permissions, api.AclEntryPermissions(n))
		}
	}
	return out
}

// GetAcl returns the channel's ACL (access-21); an inbox's is computed (channel-08).
func (h Handlers) GetAcl(ctx context.Context, req api.GetAclRequestObject) (api.GetAclResponseObject, error) { //nolint:revive // the operationId's name
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_acl", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	entries := toACL(acl)
	if owner, ok := ch.View.Owner(); ok {
		id, group := owner.ID(), api.AclEntryGroup("visible_to_owner")
		entries = []api.AclEntry{
			{Group: &group, Permissions: []api.AclEntryPermissions{"write"}},
			{Identity: &id, Permissions: []api.AclEntryPermissions{"read"}},
		}
	}
	return api.GetAcl200JSONResponse{Body: api.Acl{Entries: entries}}, nil
}

// ChangeAcl sets the permissions of the principals it names (access-23).
func (h Handlers) ChangeAcl(ctx context.Context, req api.ChangeAclRequestObject) (_ api.ChangeAclResponseObject, err error) { //nolint:revive // the operationId's name
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "change_acl", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "change_acl")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	header := req.Params.AgentmeshSession
	if ch.View.Kind() == access.ChannelInbox {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, inboxFixed())
	}
	if req.Body == nil || len(req.Body.Entries) == 0 {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("entries", "required"))
	}
	// A bad session answers before any grantee is looked up.
	if header != nil && slices.ContainsFunc(req.Body.Entries, func(e api.AclEntryInput) bool { return e.Identity != nil }) {
		if h.d.Sessions == nil {
			return nil, problem.New(problem.Internal, problem.DetailInternal)
		}
		if err := h.d.Sessions.CheckSession(ctx, p.IdentityID(), *header); err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	changes, ids, err := h.prepareACL(ctx, p, "entries", &req.Body.Entries, channels.ChangeEntry)
	if err != nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, err)
	}
	_, replayed, err := h.manage(ctx, &p, manage{
		op: "change_acl", channel: req.ChannelId, status: http.StatusNoContent,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, append(ids, p.IdentityID())...)
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "change_acl", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, l managed, session *access.SessionView) (api.Channel, error) {
			for i, e := range changes {
				if e.IdentityID() != 0 && !channels.GranteeVisible(l.principal, l.rows[e.IdentityID()]) {
					return api.Channel{}, unknownGrantee("entries", i)
				}
			}
			before, after, err := h.s.Channels.ChangeACL(ctx, tx, l.principal, req.ChannelId, changes, l.rows)
			switch {
			case errors.Is(err, channels.ErrProtected):
				return api.Channel{}, problem.New(problem.Forbidden, "Only a human or an administrator may take permissions from this entry.")
			case errors.Is(err, channels.ErrACLDuplicate):
				return api.Channel{}, invalid("entries", "a principal may only be named once")
			case errors.Is(err, channels.ErrACLRetired):
				return api.Channel{}, invalid("entries", "cannot grant permissions to a retired identity")
			case errors.Is(err, channels.ErrACLTooLarge):
				return api.Channel{}, invalid("entries", "at most 1000 entries")
			case errors.Is(err, channels.ErrACL):
				return api.Channel{}, invalid("entries", "invalid ACL entries")
			case err != nil:
				return api.Channel{}, err
			}
			if slices.Equal(before, after) {
				return api.Channel{}, nil
			}
			was, now := toACL(before), toACL(after)
			var member api.AclChange
			if len(was) > 0 {
				member.Before = &was
			}
			if len(now) > 0 {
				member.After = &now
			}
			detail, err := json.Marshal(member)
			if err != nil {
				return api.Channel{}, err
			}
			// A refusal rolls the change back, so nothing is written (api-30).
			if err := middleware.ChargeStored(ctx, int64(len(detail))); err != nil {
				return api.Channel{}, err
			}
			return api.Channel{}, h.appendEvent(ctx, tx, l, session, "acl_change", detail)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.ChangeAcl204Response{}, nil
}

// RenameChannel changes the name and nothing else (channel-11).
func (h Handlers) RenameChannel(ctx context.Context, req api.RenameChannelRequestObject) (_ api.RenameChannelResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "rename_channel", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "rename_channel")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	header := req.Params.AgentmeshSession
	if ch.View.Kind() == access.ChannelInbox {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, inboxFixed())
	}
	if req.Body == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("name", "required"))
	}
	out, replayed, err := h.manage(ctx, &p, manage{
		op: "rename_channel", channel: req.ChannelId, status: http.StatusOK,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			if err := channels.LockScopes(ctx, tx, h.d.DB, &p, req.Body.Name); err != nil {
				return managed{}, err
			}
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "rename_channel", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, l managed, session *access.SessionView) (api.Channel, error) {
			out, old := toChannel(l.channel), l.channel.View.Name()
			if out.Name = req.Body.Name; out.Name == old {
				return out, nil
			}
			if err := h.s.Channels.Rename(ctx, tx, l.channel, out.Name); err != nil {
				res, err := createFailure(err)
				if res.Problem != nil {
					return out, res.Problem
				}
				return out, err
			}
			detail, err := json.Marshal(api.Notice{Kind: "renamed", OldName: &old, NewName: &out.Name})
			if err != nil {
				return out, err
			}
			return out, h.appendEvent(ctx, tx, l, session, "notice", detail)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.RenameChannel200JSONResponse{Body: out}, nil
}

// DeleteChannel hides the channel and everything in it at once (channel-12);
// maintenance purges the data. A repeat is not_found, like any request on it.
func (h Handlers) DeleteChannel(ctx context.Context, req api.DeleteChannelRequestObject) (_ api.DeleteChannelResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "delete_channel", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "delete_channel")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	header := req.Params.AgentmeshSession
	if ch.View.Kind() == access.ChannelInbox {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, inboxFixed())
	}
	_, replayed, err := h.manage(ctx, &p, manage{
		op: "delete_channel", channel: req.ChannelId, status: http.StatusNoContent,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			// A starting replica that applies its bootstrap file holds this row.
			if err := channels.LockPrefixes(ctx, tx, h.d.DB); err != nil {
				return managed{}, err
			}
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "delete_channel", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, _ managed, _ *access.SessionView) (api.Channel, error) {
			return api.Channel{}, h.s.Channels.Hide(ctx, tx, req.ChannelId)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.DeleteChannel204Response{}, nil
}

// SetChannelCatchupBound stores or clears the catch-up bound (delivery-41).
func (h Handlers) SetChannelCatchupBound(ctx context.Context, req api.SetChannelCatchupBoundRequestObject) (_ api.SetChannelCatchupBoundResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "set_channel_catchup_bound", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "set_channel_catchup_bound")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	header := req.Params.AgentmeshSession
	if req.Body == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("(body)", "required"))
	}
	out, replayed, err := h.manage(ctx, &p, manage{
		op: "set_channel_catchup_bound", channel: req.ChannelId, status: http.StatusOK,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "set_channel_catchup_bound", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, l managed, _ *access.SessionView) (api.Channel, error) {
			l.channel.CatchupMax = req.Body.CatchupMaxMessages
			return toChannel(l.channel), h.s.Channels.SetCatchup(ctx, tx, req.ChannelId, l.channel.CatchupMax)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.SetChannelCatchupBound200JSONResponse{Body: out}, nil
}

// SetChannelRetention replaces the retention overrides (channel-16). They are
// stored and returned; nothing is deleted by age yet.
func (h Handlers) SetChannelRetention(ctx context.Context, req api.SetChannelRetentionRequestObject) (_ api.SetChannelRetentionResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "set_channel_retention", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "set_channel_retention")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	header := req.Params.AgentmeshSession
	if req.Body == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("(body)", "required"))
	}
	out, replayed, err := h.manage(ctx, &p, manage{
		op: "set_channel_retention", channel: req.ChannelId, status: http.StatusOK,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "set_channel_retention", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, l managed, _ *access.SessionView) (api.Channel, error) {
			b := req.Body
			l.channel.Retention = channels.Retention{ChatDays: b.ChatDays, TaskRevisionDays: b.TaskRevisionDays, MemoryDays: b.MemoryDays, IdleDays: b.IdleDays}
			return toChannel(l.channel), h.s.Channels.SetRetention(ctx, tx, req.ChannelId, l.channel.Retention)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.SetChannelRetention200JSONResponse{Body: out}, nil
}

// RedactMessage removes a chat message's text for good (message-34).
func (h Handlers) RedactMessage(ctx context.Context, req api.RedactMessageRequestObject) (_ api.RedactMessageResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "redact_message", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	attempt := kit.BeginAttempt(ctx, h.d.Log, "redact_message")
	defer attempt.Finish(&err)
	attempt.Target(targetID(req.ChannelId))
	attempt.Attr(slog.Int64("seq", req.Seq))
	header := req.Params.AgentmeshSession
	_, replayed, err := h.manage(ctx, &p, manage{
		op: "redact_message", channel: req.ChannelId, status: http.StatusNoContent,
		session: func(ctx context.Context) (*access.SessionView, error) { return kit.Session(ctx, h.d, p, header) },
		lock: func(ctx context.Context, tx *sql.Tx) (managed, error) {
			lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
			if err != nil {
				return managed{}, err
			}
			ch, acl, lockedSub, err := h.lockChannel(ctx, tx, lp.IdentityID(), req.ChannelId)
			if err != nil {
				return managed{}, err
			}
			current, err := access.DecideChannel(&lp, "redact_message", ch.View, acl, lockedSub, h.d.Settings.Access)
			if err != nil {
				return managed{}, err
			}
			if !current.Allowed() {
				return managed{}, kit.Denied(current)
			}
			return managed{principal: lp, rows: rows, channel: ch}, nil
		},
		change: func(ctx context.Context, tx *sql.Tx, l managed, session *access.SessionView) (api.Channel, error) {
			changed, err := h.s.Messages.Redact(ctx, tx, req.ChannelId, req.Seq)
			if errors.Is(err, messages.ErrNotChat) {
				return api.Channel{}, problem.New(problem.Conflict, "Only a chat message can be redacted.")
			}
			if err != nil || !changed {
				return api.Channel{}, err
			}
			detail, err := json.Marshal(api.Notice{Kind: "redacted", Seq: &req.Seq})
			if err != nil {
				return api.Channel{}, err
			}
			return api.Channel{}, h.appendEvent(ctx, tx, l, session, "notice", detail)
		},
	})
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if err != nil {
		return nil, err
	}
	return api.RedactMessage204Response{}, nil
}
