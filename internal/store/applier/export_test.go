package applier

import (
	"context"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// HookPoint is where a test hook runs.
type HookPoint = hookPoint

// The hook points.
const (
	HookBefore    = hookBefore
	HookAfterExec = hookAfterExec
	HookTolerated = hookTolerated
)

// ErrDie, returned by a hook, ends the run as a killed process would.
var ErrDie = errDie

// WithHook returns o with the test hook h.
func WithHook(o Options, h func(ctx context.Context, p HookPoint, q dialect.Execer, file string, index int) error) Options {
	o.hook = h
	return o
}

// WithRolesView returns o with view read in place of DBA_ROLES (Oracle), to
// reach the branch where it cannot be read.
func WithRolesView(o Options, view string) Options {
	o.rolesView = view
	return o
}

// WithPinnedReleaseFailure returns o whose release on the pinned session
// fails, as on a session that no longer answers.
func WithPinnedReleaseFailure(o Options) Options {
	o.failPinnedRelease = true
	return o
}

// WithTakeCommitUnknown returns o whose take, after it committed, reports its
// commit outcome as unknown (store.ErrCommitUnknown).
func WithTakeCommitUnknown(o Options) Options {
	o.failTakeCommit = true
	return o
}

// Shipped release bounds exposed for test assertions.
const (
	DefaultReleaseTimeout  = releaseTimeout
	DefaultReleaseLockWait = releaseLockWait
)

// WithReleaseTimeouts returns o with test-only releaseTimeout and
// releaseLockWait bounds.
func WithReleaseTimeouts(o Options, timeout, lockWait time.Duration) Options {
	o.releaseTimeout = timeout
	o.releaseLockWait = lockWait
	return o
}
