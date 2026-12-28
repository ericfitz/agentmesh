package memories

import (
	"errors"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// toMemory projects an Item for a reader: the stored fields as a memory message
// has them, and those of the head. Only a human gets pruned and the counts
// (memory-30, memory-31, memory-41).
func toMemory(it storememories.Item, human bool) api.Memory {
	m := kit.MemoryMember(it.MemoryRevision)
	out := api.Memory{
		Id: m.Id, Channel: m.Channel, Revision: m.Revision, Subject: m.Subject, Content: m.Content,
		Tags: m.Tags, Metadata: m.Metadata, Context: m.Context,
		CreatedAt: m.CreatedAt, CreatedBy: m.CreatedBy, UpdatedAt: m.UpdatedAt, UpdatedBy: m.UpdatedBy,
		Incorrect: it.Incorrect, AccessedAt: api.Time(it.AccessedAt),
	}
	if human {
		out.Pruned, out.ServedCount, out.UsedCount = &it.Pruned, new(int(it.Served)), new(int(it.Used))
	}
	return out
}

// body is a write's answer: the memory for a caller who may read the channel,
// else the receipt (access-24).
func body(it storememories.Item, mayRead, human bool) (out api.CreateMemory201JSONResponseBody, err error) {
	if mayRead {
		return out, out.FromMemory(toMemory(it, human))
	}
	return receipt(it.MemoryID, it.Revision)
}

func receipt(memory, revision int64) (out api.CreateMemory201JSONResponseBody, err error) {
	return out, out.FromRevisionReceipt(api.RevisionReceipt{Id: memory, Revision: revision})
}

// storeResult sorts a store write's error; nothing is the reason against a
// restore or a clear that had nothing to do. A rule refusal is the request's
// result, stored for a replay (api-52). Every other error (not found, the
// rate limit, a failure) is returned, so nothing is stored.
func storeResult(err error, nothing string) (ports.IdemResult, error) {
	switch {
	case errors.Is(err, storememories.ErrNothingToClear):
		return ports.IdemResult{Problem: invalid("memory_id", nothing)}, nil
	case errors.Is(err, storememories.ErrRevision):
		return ports.IdemResult{Problem: conflict("if_revision")}, nil
	case errors.Is(err, storememories.ErrMetadata):
		return ports.IdemResult{Problem: invalid("metadata", messages.MetadataReason)}, nil
	case errors.Is(err, messages.ErrBadMessage):
		return ports.IdemResult{Problem: invalid("content", "invalid content, subject, tags, metadata or context")}, nil
	}
	return ports.IdemResult{}, err
}

// conflict is a conflict whose detail is the rule's fixed word. errors carries
// the word too: a stored refusal keeps only its code and errors (api-52).
func conflict(word string) *problem.Error {
	e := problem.New(problem.Conflict, word)
	e.Errors = []problem.MemberError{{Member: "memory", Reason: word}}
	return e
}
