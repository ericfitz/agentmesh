package middleware

import (
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// StoreProblem is the one place a store error becomes an answer. Transient
// classes and a refused database login are unavailable and retryable; an unknown commit outcome is
// unavailable and not retryable, whatever the class; a repeated key is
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
