package wake

import (
	"context"
	"testing"
	"time"
)

// Hooks are the poller's test hooks; a nil field is no hook.
type Hooks struct {
	Connect func(ctx context.Context) error // under the connect bound, before each connection is taken
	Poll    func(ctx context.Context)       // at the start of each poll, under the poller's context
	Read    func(ctx context.Context) error // under the read's bound, before the read; its error is the read's
}

// SetHooks installs h until the test ends. Call it before Start so the
// restore runs after the poller's Stop.
func SetHooks(t *testing.T, h Hooks) {
	t.Helper()
	connectHook, pollHook, readHook = h.Connect, h.Poll, h.Read
	t.Cleanup(func() { connectHook, pollHook, readHook = nil, nil, nil })
}

// SetOutageRepeat shortens OutageRepeat to d until the test ends. Call it
// before Start.
func SetOutageRepeat(t *testing.T, d time.Duration) {
	t.Helper()
	old := outageRepeat.Swap(int64(d))
	t.Cleanup(func() { outageRepeat.Store(old) })
}

// SetConnectTimeout overrides ConnectTimeout to d until the test ends. Call it
// before Start.
func SetConnectTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := connectTimeout.Swap(int64(d))
	t.Cleanup(func() { connectTimeout.Store(old) })
}

// SetMaxBackoff overrides MaxBackoff to d until the test ends. Call it before
// Start.
func SetMaxBackoff(t *testing.T, d time.Duration) {
	t.Helper()
	old := maxBackoff.Swap(int64(d))
	t.Cleanup(func() { maxBackoff.Store(old) })
}

// TimedOut is timedOut.
var TimedOut = timedOut
