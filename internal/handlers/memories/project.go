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
// has them, and those of the head. Feedback is not built, so nothing is flagged.
func toMemory(it storememories.Item) api.Memory {
	m := kit.MemoryMember(it.MemoryRevision)
	return api.Memory{
		Id: m.Id, Channel: m.Channel, Revision: m.Revision, Subject: m.Subject, Content: m.Content,
		Tags: m.Tags, Metadata: m.Metadata, Context: m.Context,
		CreatedAt: m.CreatedAt, CreatedBy: m.CreatedBy, UpdatedAt: m.UpdatedAt, UpdatedBy: m.UpdatedBy,
		Incorrect: false, AccessedAt: api.Time(it.AccessedAt),
	}
}

// body is a write's answer: the memory for a caller who may read the channel,
// else the receipt (access-24).
func body(it storememories.Item, mayRead bool) (out api.CreateMemory201JSONResponseBody, err error) {
	if mayRead {
		return out, out.FromMemory(toMemory(it))
	}
	return receipt(it.MemoryID, it.Revision)
}

func receipt(memory, revision int64) (out api.CreateMemory201JSONResponseBody, err error) {
	return out, out.FromRevisionReceipt(api.RevisionReceipt{Id: memory, Revision: revision})
}

// storeResult sorts a store write's error. A rule refusal is the request's
// result, stored for a replay (api-52). Every other error (not found, the
// rate limit, a failure) is returned, so nothing is stored.
func storeResult(err error) (ports.IdemResult, error) {
	switch {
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
