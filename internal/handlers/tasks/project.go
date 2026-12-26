package tasks

import (
	"errors"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// toTask projects an Item for a reader: the stored fields as a task message
// has them, and the derived ones, which describe the present and so only a
// current revision has.
func toTask(it storetasks.Item) api.Task {
	m := kit.TaskMember(it.TaskRevision)
	out := api.Task{
		Id: m.Id, Channel: m.Channel, Revision: m.Revision, Comment: m.Comment, Subject: m.Subject,
		Description: m.Description, Status: (*api.TaskStatus)(m.Status), Rank: m.Rank,
		Owner: m.Owner, Parent: m.Parent, Priority: m.Priority, Metadata: m.Metadata, Context: m.Context,
		LeasedUntil: m.LeasedUntil, ReclaimedFrom: m.ReclaimedFrom, ReclaimedAt: m.ReclaimedAt,
		Deferred: m.Deferred, DeferredUntil: m.DeferredUntil,
		UpdatedAt: m.UpdatedAt, UpdatedBy: m.UpdatedBy,
	}
	if len(it.Refs) > 0 {
		refs := make([]api.TaskReference, len(it.Refs))
		for i, r := range it.Refs {
			refs[i] = api.TaskReference{Type: api.TaskReferenceType(r.Type), Task: r.Task}
			if r.List != 0 { // readable
				refs[i].Channel, refs[i].Subject = &r.List, &r.Subject
				if r.Status != "" {
					refs[i].Status = (*api.TaskReferenceStatus)(&r.Status)
				}
			}
			if r.Missing {
				refs[i].Missing = &r.Missing
			}
		}
		out.References = &refs
	}
	out.OpenBlockers, out.Blocks = toLinks(it.OpenBlockers), toLinks(it.Blocks)
	if it.Derived {
		out.Blocked, out.Ready, out.CommentCount = &it.Blocked, &it.Ready, &it.CommentCount
		if !it.Comment {
			out.Depth = &it.Depth
		}
	}
	return out
}

// toLinks is nil for no link: an empty member is absent (glossary-06).
func toLinks(links []storetasks.Link) *[]api.TaskLink {
	if len(links) == 0 {
		return nil
	}
	out := make([]api.TaskLink, len(links))
	for i, l := range links {
		out[i] = api.TaskLink{Task: l.Task, Channel: l.List}
	}
	return &out
}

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
// fixed word and nothing else (task-12). errors carries the word too: a stored
// refusal keeps only its code and errors (api-52).
func refusal(r *storetasks.Refusal) *problem.Error {
	if r.Member == "" {
		e := problem.New(problem.Conflict, r.Word)
		e.Errors = []problem.MemberError{{Member: "task", Reason: r.Word}}
		return e
	}
	return invalid(r.Member, r.Word)
}
