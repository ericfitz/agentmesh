// Package memories holds the handlers of the memory operations. It never
// imports internal/handlers: the server composes it.
package memories

import (
	"context"
	"log/slog"

	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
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
var Implemented = []string{"createMemory", "editMemory", "deleteMemory", "getMemory", "getMemoryHistory", "memoryFeedback", "restoreMemory", "clearMemoryFlag"}

// New builds the handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }

// log writes one line of the request: ids and verdicts, never content.
func (h Handlers) log(ctx context.Context, level slog.Level, msg string, attrs ...slog.Attr) {
	if h.d.Log != nil {
		h.d.Log.LogAttrs(ctx, level, msg, append(attrs, slog.String("request_id", middleware.RequestIDFrom(ctx)))...)
	}
}

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}

// notMemoryChannel refuses a channel of another kind (memory-08). The kind
// never changes, so it is not rechecked under the lock.
func notMemoryChannel() error { return invalid("channel_id", "not a memory channel") }
