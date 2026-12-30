package memories

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// MemoryFeedback counts the memories the caller used and flags the wrong ones,
// all or none (memory-31).
func (h Handlers) MemoryFeedback(ctx context.Context, req api.MemoryFeedbackRequestObject) (api.MemoryFeedbackResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "memory_feedback", access.ServerFacts("memory_feedback"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "No valid token was presented.")
	}
	if req.Body == nil {
		return nil, invalid("feedback", "required")
	}
	ids := make([]int64, len(req.Body.Feedback))
	verdicts := make([]storememories.Verdict, len(ids))
	logged := make([]string, len(ids))
	for i, f := range req.Body.Feedback {
		ids[i] = f.Memory
		verdicts[i] = storememories.Verdict{Memory: f.Memory, Incorrect: f.Verdict == api.Incorrect}
		logged[i] = fmt.Sprintf("%d:%s", f.Memory, f.Verdict)
	}

	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "memory_feedback", Key: key, Fingerprint: fp}
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		dec, err := access.Decide(&p, "memory_feedback", access.ServerFacts("memory_feedback"))
		if err != nil {
			return err
		}
		if !dec.Allowed() {
			return kit.Denied(dec)
		}
		_, err = kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p)
		if err != nil {
			return ports.IdemResult{}, err
		}
		current, err := access.Decide(&lp, "memory_feedback", access.ServerFacts("memory_feedback"))
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !current.Allowed() {
			return ports.IdemResult{}, kit.Denied(current)
		}
		if err := h.judge(ctx, tx, lp, ids); err != nil {
			return ports.IdemResult{}, err
		}
		hook.Reach(ctx, "memories.feedback.before_update")
		if err := h.s.Memories.Feedback(ctx, tx, verdicts); err != nil {
			if errors.Is(err, ports.ErrNotFound) {
				if rerr := h.judge(ctx, tx, lp, ids); rerr != nil {
					return ports.IdemResult{}, rerr
				}
			}
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: http.StatusOK}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	// A replay only echoes the request, so it judges no id again (api-51).
	if !replayed {
		h.log(ctx, slog.LevelInfo, "memory feedback", slog.Int64("identity_id", p.IdentityID()), slog.Any("verdicts", logged))
	}
	return api.MemoryFeedback200JSONResponse{Body: api.MemoryFeedbackResult{Applied: len(ids)}}, nil
}

// judge refuses, as not_found naming each bad pair, the memories p may not
// read and those that are not live, which for an agent includes a pruned one.
func (h Handlers) judge(ctx context.Context, q dialect.Queryer, p access.Principal, ids []int64) error {
	places, err := h.s.Memories.Places(ctx, q, p, h.d.Settings.Access, ids, kit.IsAgent(p))
	if err != nil {
		return err
	}
	readable := map[int64]bool{} // by channel
	var bad []problem.MemberError
	for i, id := range ids {
		channel, found := places[id]
		may, seen := readable[channel]
		if found && !seen {
			ch, acl, _, err := h.s.Channels.Load(ctx, q, p.IdentityID(), channel)
			if err != nil && !errors.Is(err, ports.ErrNotFound) {
				return err
			}
			may = err == nil && access.MayRead(p, ch.View, acl, h.d.Settings.Access)
			readable[channel] = may
		}
		if !found || !may {
			bad = append(bad, problem.MemberError{Member: fmt.Sprintf("feedback[%d].memory", i), Reason: "not_found"})
		}
	}
	if bad == nil {
		return nil
	}
	refusal := problem.New(problem.NotFound, "The object was not found.")
	refusal.Errors = bad
	return refusal
}

// RestoreMemory brings a pruned memory back (memory-42).
func (h Handlers) RestoreMemory(ctx context.Context, req api.RestoreMemoryRequestObject) (api.RestoreMemoryResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "restore_memory", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	out, err := h.unmark(ctx, &p, write{
		op: "restore_memory", channel: req.ChannelId, nothing: "the memory is not pruned",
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
			current, err := access.DecideChannel(&lp, "restore_memory", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
	}, req.MemoryId, true, "memory restored")
	if err != nil {
		return nil, err
	}
	return api.RestoreMemory200JSONResponse{Body: api.RestoreMemory200JSONResponseBody(out)}, nil
}

// ClearMemoryFlag clears a memory's incorrect flag alone (memory-42).
func (h Handlers) ClearMemoryFlag(ctx context.Context, req api.ClearMemoryFlagRequestObject) (api.ClearMemoryFlagResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "clear_memory_flag", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), dec.Refusal())
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	out, err := h.unmark(ctx, &p, write{
		op: "clear_memory_flag", channel: req.ChannelId, nothing: "the memory is not flagged",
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
			current, err := access.DecideChannel(&lp, "clear_memory_flag", view, entries, sub, h.d.Settings.Access)
			if err != nil {
				return locked{}, err
			}
			if !current.Allowed() {
				return locked{}, kit.Denied(current)
			}
			return locked{principal: lp, sender: rows[lp.IdentityID()], channel: view, acl: entries}, nil
		},
	}, req.MemoryId, false, "memory flag cleared")
	if err != nil {
		return nil, err
	}
	return api.ClearMemoryFlag200JSONResponse{Body: api.ClearMemoryFlag200JSONResponseBody(out)}, nil
}

// unmark runs restore's (pruned) or clear's write. w holds what differs between
// them and what their methods must write themselves: the session and the lock.
func (h Handlers) unmark(ctx context.Context, p *access.Principal, w write, memory int64, pruned bool, logged string) (api.CreateMemory201JSONResponseBody, error) {
	var changed bool // not on a replay
	w.status = http.StatusOK
	w.change = func(ctx context.Context, tx *sql.Tx, _ storememories.Actor) (storememories.Item, error) {
		it, err := h.s.Memories.Restore(ctx, tx, w.channel, memory, pruned)
		changed = err == nil
		return it, err
	}
	out, err := h.run(ctx, p, w)
	if err == nil && changed {
		h.log(ctx, slog.LevelInfo, logged, slog.Int64("identity_id", p.IdentityID()), slog.Int64("memory_id", memory))
	}
	return out, err
}
