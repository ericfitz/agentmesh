// Package tasks holds the handlers of the task operations. It never imports
// internal/handlers: the server composes it.
package tasks

import (
	"context"
	"time"

	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// currentTimeout bounds how long a request brings its list up to date.
const currentTimeout = 10 * time.Second

// Handlers implements the task operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the store pointers.
type Stores struct {
	Channels *channels.Store
	Tasks    *storetasks.Store
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented = []string{
	"createTask", "updateTask", "claimTask", "releaseTask",
	"getTask", "listTasks", "listTaskComments", "getTaskHistory",
	"deferTask", "undeferTask", "deleteTask",
}

// New builds the handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }

// current reclaims the lists' due tasks before they are read or written. A list
// that cannot be brought up to date is a retryable unavailable (task-16).
func (h Handlers) current(ctx context.Context, lists ...int64) error {
	ctx, cancel := context.WithTimeout(ctx, currentTimeout)
	defer cancel()
	err := h.s.Tasks.Current(ctx, lists...)
	if err == nil {
		return nil
	}
	p := problem.New(problem.Unavailable, "The task list could not be brought up to date; try again.")
	p.Retryable = true
	// StoreFailure logs the error's class, never its text.
	return middleware.StoreFailure{Problem: p, Class: h.d.DB.Class(err)}
}

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}
