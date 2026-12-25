package middleware

import (
	"context"
	"errors"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// StoreProblem is the one place a store error becomes an answer. Transient
// classes and a refused database login are unavailable and retryable; an
// unknown commit outcome is unavailable and not retryable, whatever the class; a repeated key is
// conflict and any other constraint validation; everything else, and any
// class the table does not name, is internal.
func StoreProblem(c dialect.Class, commitUnknown bool) *problem.Error {
	if commitUnknown {
		e := problem.New(problem.Unavailable, problem.DetailCommitUnknown)
		e.Retryable = false
		return e
	}
	switch c {
	case dialect.LockTimeout, dialect.LostConnection, dialect.SessionLimit, dialect.Serialization, dialect.Deadlock, dialect.LoginRefused:
		return problem.StoreUnavailable()
	case dialect.UniqueViolation:
		return problem.New(problem.Conflict, "The request conflicts with the current state.")
	case dialect.Constraint:
		return problem.New(problem.ValidationFailed, "The request breaks a rule of the stored data.")
	}
	return problem.New(problem.Internal, problem.DetailInternal)
}

// ErrCallCanceled marks the internal problem of a store call the driver
// reports as canceled. When the client has left, that is why.
var ErrCallCanceled = errors.New("middleware: the store call was canceled")

// StoreFailure is the problem of a store call that failed: the answer, and
// the error's class for the log.
type StoreFailure struct {
	Problem *problem.Error
	Class   dialect.Class
	Mark    error // ErrCallCanceled, store.ErrCommitUnknown or nil
}

func (e StoreFailure) Error() string { return e.Problem.Error() }

// Unwrap gives the problem and the mark, never the driver's error.
func (e StoreFailure) Unwrap() []error {
	if e.Mark == nil {
		return []error{e.Problem}
	}
	return []error{e.Problem, e.Mark}
}

// statusClientClosed is the access log's status of a request whose client
// left before it was answered; nobody reads it.
const statusClientClosed = 499

// ClientGone records a request whose client has left as 499, no fault and no
// problem code, and reports whether it did.
func ClientGone(w http.ResponseWriter, r *http.Request) bool {
	if !errors.Is(r.Context().Err(), context.Canceled) {
		return false
	}
	w.WriteHeader(statusClientClosed)
	return true
}
