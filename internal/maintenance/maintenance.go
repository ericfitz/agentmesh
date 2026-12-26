// Package maintenance is the loop of health-05. It runs one pass; it is not a
// registry of duties.
package maintenance

import (
	"context"
	"crypto/rand"
	"log/slog"
	"time"
)

// Lease is the maintenance lease as the store keeps it.
type Lease interface {
	TakeLease(ctx context.Context, holder string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, holder string) error
}

// releaseTimeout bounds the release, which runs after the loop's context has
// ended.
const releaseTimeout = 5 * time.Second

// Run ticks every interval until ctx ends. A tick takes or renews the lease
// for three intervals under this process's holder id and, when it holds it,
// runs pass and waits for it. A failed take, a pass's error and a failed
// release are logged by their text, so lease and pass return errors whose text
// holds no row's content. When ctx ends Run releases the lease and returns.
func Run(ctx context.Context, lease Lease, interval time.Duration, pass func(context.Context) error, log *slog.Logger) {
	holder := rand.Text()
	warn := func(err error) { log.Warn("maintenance failed", slog.String("error", err.Error())) }
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			held, err := lease.TakeLease(ctx, holder, 3*interval)
			if err == nil && held {
				err = pass(ctx)
			}
			if err != nil && ctx.Err() == nil {
				warn(err)
			}
		}
	}
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := lease.ReleaseLease(release, holder); err != nil {
		warn(err)
	}
}
