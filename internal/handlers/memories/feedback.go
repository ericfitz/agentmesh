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
	// Request validation leaves the verdict's value to here, so that a bad id
	// is named first (memory-31).
	var unknown []problem.MemberError
	for i, f := range req.Body.Feedback {
		ids[i] = f.Memory
		verdicts[i] = storememories.Verdict{Memory: f.Memory, Incorrect: f.Verdict == api.Incorrect}
		logged[i] = fmt.Sprintf("%d:%s", f.Memory, f.Verdict)
		if f.Verdict != api.Used && f.Verdict != api.Incorrect {
			unknown = append(unknown, problem.MemberError{Member: fmt.Sprintf("feedback[%d].verdict", i), Reason: "not_allowed"})
		}
	}

	key, fp := kit.Idem(ctx)
	idem := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "memory_feedback", Key: key, Fingerprint: fp}
	res, replayed, err := h.d.Idem.Run(ctx, idem, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		_, err := kit.Session(ctx, h.d, p, req.Params.AgentmeshSession)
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
		if err := h.judge(ctx, tx, lp, ids, false); err != nil {
			return ports.IdemResult{}, err
		}
		if unknown != nil {
			return ports.IdemResult{Problem: problem.Validation(unknown...)}, nil
		}
		if err := h.s.Memories.Feedback(ctx, tx, verdicts); err != nil {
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
	if replayed {
		// A replay never answers a caller who may no longer read (api-51).
		if err := h.judge(ctx, h.d.DB.SQL(), p, ids, true); err != nil {
			return nil, kit.Problem(h.d, err)
		}
	} else {
		h.log(ctx, slog.LevelInfo, "memory feedback", slog.Int64("identity_id", p.IdentityID()), slog.Any("verdicts", logged))
	}
	return api.MemoryFeedback200JSONResponse{Body: api.MemoryFeedbackResult{Applied: len(ids)}}, nil
}

// judge refuses, as not_found naming each bad pair, the memories p may not
// read and those that are not live, which for an agent includes a pruned one.
// On a replay a memory that is gone or pruned since is no refusal.
func (h Handlers) judge(ctx context.Context, q dialect.Queryer, p access.Principal, ids []int64, replay bool) error {
	places, err := h.s.Memories.Places(ctx, q, ids, !replay && p.Kind() != access.Human)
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
		if (found && !may) || (!found && !replay) {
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
		if dec.Missing() == "human" {
			return nil, problem.New(dec.Code(), "Only a human may do this.")
		}
		if dec.Code() == problem.Forbidden {
			return nil, problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
		}
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	var done bool
	out, err := h.run(ctx, &p, write{
		op: "restore_memory", channel: req.ChannelId, status: http.StatusOK, nothing: "the memory is not pruned",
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
		change: func(ctx context.Context, tx *sql.Tx, _ storememories.Actor) (storememories.Item, error) {
			it, err := h.s.Memories.Restore(ctx, tx, req.ChannelId, req.MemoryId, true)
			done = err == nil
			return it, err
		},
	})
	if err != nil {
		return nil, err
	}
	if done {
		h.log(ctx, slog.LevelInfo, "memory restored", slog.Int64("identity_id", p.IdentityID()), slog.Int64("memory_id", req.MemoryId))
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
		if dec.Missing() == "human" {
			return nil, problem.New(dec.Code(), "Only a human may do this.")
		}
		if dec.Code() == problem.Forbidden {
			return nil, problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
		}
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	if ch.View.Kind() != access.ChannelMemory {
		return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, notMemoryChannel())
	}
	var done bool
	out, err := h.run(ctx, &p, write{
		op: "clear_memory_flag", channel: req.ChannelId, status: http.StatusOK, nothing: "the memory is not flagged",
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
		change: func(ctx context.Context, tx *sql.Tx, _ storememories.Actor) (storememories.Item, error) {
			it, err := h.s.Memories.Restore(ctx, tx, req.ChannelId, req.MemoryId, false)
			done = err == nil
			return it, err
		},
	})
	if err != nil {
		return nil, err
	}
	if done {
		h.log(ctx, slog.LevelInfo, "memory flag cleared", slog.Int64("identity_id", p.IdentityID()), slog.Int64("memory_id", req.MemoryId))
	}
	return api.ClearMemoryFlag200JSONResponse{Body: api.ClearMemoryFlag200JSONResponseBody(out)}, nil
}
