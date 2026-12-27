// Package memories holds the handlers of the memory operations. It never
// imports internal/handlers: the server composes it.
package memories

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
)

// Handlers implements the memory operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the store pointers.
type Stores struct {
	Channels *channels.Store
	Memories *storememories.Store
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented = []string{"createMemory", "editMemory", "deleteMemory", "getMemory", "getMemoryHistory"}

// New builds the handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }

// authorize repeats the channel decision for op, before a write runs or is
// replayed.
func (h Handlers) authorize(ctx context.Context, p access.Principal, op string, channel int64) error {
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), channel)
	if err != nil {
		return err
	}
	dec, err := access.DecideChannel(&p, op, ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return kit.Denied(dec)
	}
	return nil
}

// lockChannel locks the channel's row and reads its ACL under it.
func (h Handlers) lockChannel(ctx context.Context, tx *sql.Tx, channel int64) (access.ChannelView, []access.Entry, error) {
	ch, err := h.s.Channels.LockLive(ctx, tx, channel)
	if err != nil {
		return access.ChannelView{}, nil, err
	}
	acl, err := h.s.Channels.ACL(ctx, tx, channel)
	return ch.View, acl, err
}

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}

// notMemoryChannel refuses a channel of another kind (memory-08). The kind
// never changes, so it is not rechecked under the lock.
func notMemoryChannel() error { return invalid("channel_id", "not a memory channel") }
