package chat

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func messageDenied(dec access.Decision) error {
	if dec.Code() == problem.Forbidden {
		return problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
	}
	return problem.New(dec.Code(), "The object was not found.")
}

// sendBody projects the receipt for the current reader, including on replay.
// A write-only sender never learns another message's thread root.
func (h Handlers) sendBody(ctx context.Context, p access.Principal, res ports.IdemResult) (api.SendResult, error) {
	out := api.SendResult{Seq: res.Seq, CreatedAt: api.Time(res.Time)}
	ch, acl, _, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), res.ID)
	if errors.Is(err, ports.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return api.SendResult{}, err
	}
	if access.MayRead(p, ch.View, acl, h.d.Settings.Access) {
		out.ThreadRoot = &res.Ref
	}
	return out, nil
}

func (h Handlers) authorizeSend(ctx context.Context, p access.Principal, req api.SendMessageRequestObject) error {
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return err
	}
	dec, err := access.DecideChannel(&p, "send_message", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return messageDenied(dec)
	}
	return nil
}

// SendMessage appends after rechecking the caller and channel under lock.
func (h Handlers) SendMessage(ctx context.Context, req api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "send_message", ch.View, acl, sub, h.d.Settings.Access)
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
	// A task list and a memory channel take only their own operations
	// (channel-03, channel-04). The kind never changes, so no recheck under lock.
	if k := ch.View.Kind(); k != access.ChannelChat && k != access.ChannelInbox {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("channel_id", "not a chat channel"))
	}
	if req.Body == nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, invalid("content", "required"))
	}
	body := req.Body
	// LockCaller returns the locked view for each requested identity. Include
	// the sender for Append and the inbox owner for the scope decision.
	ids := []int64{p.IdentityID()}
	if owner, ok := ch.View.Owner(); ok {
		ids = append(ids, owner.ID())
	}
	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "send_message", Key: key, Fingerprint: fp}
	// Project a new result under the locks. A post-commit read failure
	// would otherwise invite a duplicate keyless send on retry.
	var out api.SendResult
	var session *access.SessionView
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		if err := h.authorizeSend(ctx, p, req); err != nil {
			return err
		}
		var err error
		session, err = kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		hook.Reach(ctx, "chat.send.before_lock")
		lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, ids...)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := h.s.Channels.LockLive(ctx, tx, req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		entries, err := h.s.Channels.ACL(ctx, tx, req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		// send_message depends on write permission, never on subscription.
		current, err := access.DecideChannel(&lp, "send_message", locked.View, entries, sub, h.d.Settings.Access)
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !current.Allowed() {
			return ports.IdemResult{}, messageDenied(current)
		}
		m := messages.NewMessage{ChannelID: req.ChannelId, Sender: rows[lp.IdentityID()], Session: session, Content: body.Content, ReplyTo: body.ReplyTo, SenderMayRead: access.MayRead(lp, locked.View, entries, h.d.Settings.Access)}
		if body.Metadata != nil {
			m.Metadata = *body.Metadata
		}
		if body.Subject != nil {
			m.Subject = *body.Subject
		}
		r, err := h.s.Messages.Append(ctx, tx, m)
		switch {
		case errors.Is(err, messages.ErrChannelGone):
			return ports.IdemResult{}, ports.ErrNotFound
		case errors.Is(err, messages.ErrReplyTarget):
			return ports.IdemResult{Problem: invalid("reply_to", "reply_target_invalid")}, nil
		case errors.Is(err, messages.ErrBadMessage):
			return ports.IdemResult{Problem: invalid("content", "invalid message content, subject or metadata")}, nil
		case err != nil:
			return ports.IdemResult{}, err
		}
		// Match the message row and the stored receipt on both engines.
		out = api.SendResult{Seq: r.Seq, CreatedAt: api.Time(r.CreatedAt)}
		if m.SenderMayRead {
			out.ThreadRoot = &r.ThreadRoot
		}
		return ports.IdemResult{Status: http.StatusCreated, ID: req.ChannelId, Seq: r.Seq, Ref: r.ThreadRoot, Time: r.CreatedAt}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	if replayed {
		out, err = h.sendBody(ctx, p, res)
		if err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	return api.SendMessage201JSONResponse{Body: out}, nil
}

func toMessage(m messages.Message) (api.Message, error) {
	out := api.Message{Channel: m.ChannelID, Seq: m.Seq, CreatedAt: api.Time(m.CreatedAt), Sender: m.SenderID, SenderKind: api.MessageSenderKind(m.SenderKind), Type: api.MessageType(m.Type), ThreadRoot: m.ThreadRoot, ReplyTo: m.ReplyTo, Redacted: m.Redacted}
	if m.SessionID != nil {
		id := strconv.FormatInt(*m.SessionID, 10)
		out.Session = &id
		out.DisplayName = &m.DisplayName
	}
	if !m.Redacted {
		if m.Type == "chat" {
			out.Content = &m.Content
		}
		if m.Type == "task" {
			out.Task = new(api.Message_Task)
			if err := kit.SetTask(out.Task, m); err != nil {
				return api.Message{}, err
			}
		}
		if m.Type == "memory" {
			out.Memory = new(api.Message_Memory)
			if err := kit.SetMemory(out.Memory, m); err != nil {
				return api.Message{}, err
			}
		}
		if m.Subject != "" {
			out.Subject = &m.Subject
		}
		if len(m.Metadata) > 0 {
			meta := api.Metadata(m.Metadata)
			out.Metadata = &meta
		}
	}
	return out, nil
}

// GetHistory reads the channel in the direction selected by the cursor.
func (h Handlers) GetHistory(ctx context.Context, req api.GetHistoryRequestObject) (api.GetHistoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_history", ch.View, acl, sub, h.d.Settings.Access)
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
	q := req.Params
	if q.Before != nil && q.After != nil {
		return nil, invalid("before", "cannot be combined with after")
	}
	filter := messages.HistoryQuery{HidePruned: p.Kind() != access.Human && ch.View.Kind() == access.ChannelMemory, ChannelID: req.ChannelId, Before: q.Before, After: q.After, Limit: 50, SenderID: q.Sender, ThreadRoot: q.ThreadRoot, Since: (*time.Time)(q.Since), Until: (*time.Time)(q.Until)}
	if q.Limit != nil {
		filter.Limit = *q.Limit
	}
	hook.Reach(ctx, "chat.history.before_read")
	page, err := h.s.Messages.History(ctx, h.d.DB.SQL(), filter)
	hook.Reach(ctx, "chat.history.after_read")
	if errors.Is(err, messages.ErrBadQuery) {
		return nil, invalid("query", "invalid history filter or page size")
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	out := api.HistoryPage{
		Items:             make([]api.Message, 0, len(page.Items)),
		HasOlder:          page.HasOlder,
		HasNewer:          page.HasNewer,
		NextBefore:        page.NextBefore,
		NextAfter:         page.NextAfter,
		LowestRetainedSeq: page.LowestRetained,
	}
	for _, m := range page.Items {
		item, err := toMessage(m)
		if err != nil {
			return nil, kit.Problem(h.d, err)
		}
		out.Items = append(out.Items, item)
	}
	return api.GetHistory200JSONResponse{Body: out}, nil
}
