package tasks

import (
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// toTask projects an Item for a reader. Optional members that are empty are
// absent (glossary-06), and the derived ones describe the present, so only a
// current revision has them.
func toTask(it storetasks.Item) api.Task {
	out := api.Task{
		Id: it.TaskID, Channel: it.ChannelID, Revision: it.Revision, Comment: it.Comment, Subject: it.Subject,
		Owner: it.OwnerID, Parent: it.ParentID, Priority: it.Priority, ReclaimedFrom: it.ReclaimedFrom,
		LeasedUntil: apiTime(it.LeasedUntil), ReclaimedAt: apiTime(it.ReclaimedAt),
		UpdatedAt: api.Time(it.UpdatedAt), UpdatedBy: it.UpdatedBy,
	}
	if it.Description != "" {
		out.Description = &it.Description
	}
	if it.Status != "" {
		s := api.TaskStatus(it.Status)
		out.Status = &s
	}
	if it.Rank != "" {
		out.Rank = &it.Rank
	}
	if len(it.Metadata) > 0 {
		m := api.Metadata(it.Metadata)
		out.Metadata = &m
	}
	if len(it.Context) > 0 {
		c := api.Context(it.Context)
		out.Context = &c
	}
	if it.Derived {
		blocked := false // nothing can be blocked before references exist
		out.Blocked, out.Ready, out.CommentCount = &blocked, &it.Ready, &it.CommentCount
		if !it.Comment {
			out.Depth = &it.Depth
		}
	}
	return out
}

func apiTime(t *time.Time) *api.Time { return (*api.Time)(t) }

// body is a write's response: the task for a reader, else the receipt
// (access-24). The four writes' response types share this one's underlying type.
func body(it storetasks.Item, mayRead bool) (out api.CreateTask201JSONResponseBody, err error) {
	if mayRead {
		return out, out.FromTask(toTask(it))
	}
	return receipt(it.TaskID, it.Revision)
}

func receipt(task, revision int64) (out api.CreateTask201JSONResponseBody, err error) {
	return out, out.FromRevisionReceipt(api.RevisionReceipt{Id: task, Revision: revision})
}

// storeResult sorts a store write's error. A rule refusal is the request's
// result, stored for a replay (api-52). Every other error (not found, the
// rate limit, a failure) is returned, so nothing is stored.
func storeResult(err error) (ports.IdemResult, error) {
	if r, ok := errors.AsType[*storetasks.Refusal](err); ok {
		return ports.IdemResult{Problem: refusal(r)}, nil
	}
	if errors.Is(err, messages.ErrBadMessage) {
		return ports.IdemResult{Problem: invalid("subject", "invalid subject, description, metadata or context")}, nil
	}
	return ports.IdemResult{}, err
}

// refusal is the problem of a rule refusal. A conflict's detail is the rule's
// fixed word and nothing else (task-12).
func refusal(r *storetasks.Refusal) *problem.Error {
	if r.Member == "" {
		return problem.New(problem.Conflict, r.Word)
	}
	return invalid(r.Member, r.Word)
}
