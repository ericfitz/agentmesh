// Package tasks holds the handlers of the task operations. It never imports
// internal/handlers: the server composes it.
package tasks

import (
	"context"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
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
}

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported = []opmeta.Input{
	{Operation: "createTask", In: "body", Name: "references"},
	{Operation: "createTask", In: "body", Name: "blocks"},
	{Operation: "createTask", In: "body", Name: "deferred"},
	{Operation: "createTask", In: "body", Name: "deferred_until"},
	{Operation: "updateTask", In: "body", Name: "references"},
	{Operation: "updateTask", In: "body", Name: "blocks"},
	{Operation: "listTasks", In: "query", Name: "ready"},
	{Operation: "listTasks", In: "query", Name: "owner"},
	{Operation: "listTasks", In: "query", Name: "include_deferred"},
}

// New builds the handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }

// current reclaims the list's due tasks before it is read or written. A list
// that cannot be brought up to date is a retryable unavailable (task-16).
func (h Handlers) current(ctx context.Context, list int64) error {
	ctx, cancel := context.WithTimeout(ctx, currentTimeout)
	defer cancel()
	err := h.s.Tasks.Current(ctx, list)
	if err == nil {
		return nil
	}
	p := problem.New(problem.Unavailable, "The task list could not be brought up to date; try again.")
	p.Retryable = true
	// StoreFailure logs the error's class, never its text.
	return middleware.StoreFailure{Problem: p, Class: h.d.DB.Class(err)}
}

// authorize repeats the channel decision for op, before a write runs or is
// replayed (kit.Authorizer).
func (h Handlers) authorize(ctx context.Context, p access.Principal, op string, list int64) error {
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), list)
	if err != nil {
		return err
	}
	dec, err := access.DecideChannel(&p, op, ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return denied(dec)
	}
	return nil
}

func denied(dec access.Decision) error {
	if dec.Code() == problem.Forbidden {
		return problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
	}
	return problem.New(dec.Code(), "The object was not found.")
}

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}
