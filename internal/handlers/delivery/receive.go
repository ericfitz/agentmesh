package delivery

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// The caller and access settings come from the server, never the request.
func receiveParams(body *api.ReceiveJSONRequestBody) storedelivery.ReceiveParams {
	var p storedelivery.ReceiveParams
	if body == nil {
		return p
	}
	if body.Ack != nil {
		p.Ack = *body.Ack
	}
	if body.Count != nil {
		p.Count = *body.Count
	}
	if body.IncludeOwn != nil {
		p.IncludeOwn = *body.IncludeOwn
	}
	if body.Channels != nil && len(*body.Channels) > 0 {
		p.Filter = *body.Channels
	}
	return p
}

// An idle batch and a pending batch rebuilt without any readable messages
// both have an empty messages array. Only the latter carries a token.
func batchBody(batch storedelivery.Batch) (api.Batch, error) {
	out := api.Batch{Messages: make([]api.DeliveredMessage, 0, len(batch.Messages))}
	if batch.Token != "" {
		out.BatchToken = &batch.Token
	}
	if len(batch.Gaps) > 0 {
		gaps := make([]api.Gap, 0, len(batch.Gaps))
		for _, g := range batch.Gaps {
			gaps = append(gaps, api.Gap{Channel: &g.ChannelID, FromSeq: g.FromSeq, ToSeq: g.ToSeq, Reason: api.GapReason(g.Reason)})
		}
		out.Gaps = &gaps
	}
	for _, m := range batch.Messages {
		item := api.DeliveredMessage{
			Seq: m.Seq, Channel: m.ChannelID, CreatedAt: api.Time(m.CreatedAt),
			Sender: m.SenderID, SenderKind: api.DeliveredMessageSenderKind(m.SenderKind),
			Type: api.DeliveredMessageType(m.Type), ThreadRoot: m.ThreadRoot, ReplyTo: m.ReplyTo, Redacted: m.Redacted,
		}
		if m.SessionID != nil {
			id := storedelivery.FormatSessionID(*m.SessionID)
			item.Session = &id
			item.DisplayName = &m.DisplayName
		}
		if !m.Redacted {
			if m.Type == "chat" {
				item.Content = &m.Content
			}
			if m.Type == "task" {
				item.Task = new(api.DeliveredMessage_Task)
				if err := kit.SetTask(item.Task, m); err != nil {
					return api.Batch{}, err
				}
			}
			if m.Type == "memory" {
				item.Memory = new(api.DeliveredMessage_Memory)
				if err := kit.SetMemory(item.Memory, m); err != nil {
					return api.Batch{}, err
				}
			}
			var err error
			if item.AclChange, item.Notice, err = kit.EventMember(m); err != nil {
				return api.Batch{}, err
			}
			if m.Subject != "" {
				item.Subject = &m.Subject
			}
			if len(m.Metadata) > 0 {
				meta := api.Metadata(m.Metadata)
				item.Metadata = &meta
			}
		}
		out.Messages = append(out.Messages, item)
	}
	return out, nil
}

// Receive acknowledges and hands out a batch under the caller and session locks.
func (h Handlers) Receive(ctx context.Context, req api.ReceiveRequestObject) (api.ReceiveResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.s.Delivery.SessionView(ctx, h.d.DB.SQL(), p.IdentityID(), req.SessionId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideSession(&p, "receive", v)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteSession(ctx, v)
	if v.State() == access.SessionLapsed {
		return nil, kit.Problem(h.d, ports.ErrSessionLapsed)
	}
	params := receiveParams(req.Body)
	params.SessionID = v.ID()
	params.Settings = h.d.Settings.Access
	if err := h.s.Delivery.CheckFilter(ctx, h.d.DB.SQL(), p, params.Filter, params.Settings); err != nil {
		return nil, kit.Problem(h.d, err)
	}
	var batch storedelivery.Batch
	hook.Reach(ctx, "delivery.receive.before_lock")
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p)
		if err != nil {
			return err
		}
		current, err := access.DecideSession(&lp, "receive", v)
		if err != nil {
			return err
		}
		if !current.Allowed() {
			return problem.New(current.Code(), "The object was not found.")
		}
		if err := h.s.Delivery.CheckFilter(ctx, tx, lp, params.Filter, params.Settings); err != nil {
			return err
		}
		params.Caller = lp
		batch, err = h.s.Delivery.Receive(ctx, tx, params)
		return err
	})
	if errors.Is(err, storedelivery.ErrBadAck) {
		return nil, problem.Validation(problem.MemberError{Member: "ack", Reason: "must name a batch issued to this session"})
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	body, err := batchBody(batch)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	return api.Receive200JSONResponse{Body: body}, nil
}
