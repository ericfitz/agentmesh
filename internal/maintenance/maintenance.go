// Package maintenance is the loop of health-05. It runs one pass; it is not a
// registry of duties.
package maintenance

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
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
// runs pass and waits for it. The pass's context ends when that lease can run
// out, so that no other replica runs beside it. A failed take, a pass's error and a failed
// release are logged by their text, one line for each of joined errors, so lease and pass return errors whose text
// holds no row's content. A panic during a tick or release is recovered and
// logged by its type only (never its value, which may hold row content), and
// the loop keeps running. When ctx ends Run releases the lease and returns.
func Run(ctx context.Context, lease Lease, interval time.Duration, pass func(context.Context) error, log *slog.Logger) {
	holder := rand.Text()
	var warn func(error)
	warn = func(err error) {
		// errors.Join puts each error on a line of its own; an error that
		// wraps several with %w is one failure and has no newline.
		if joined, ok := err.(interface{ Unwrap() []error }); ok && strings.Contains(err.Error(), "\n") { //nolint:errorlint // only a join at the top is split
			for _, e := range joined.Unwrap() {
				warn(e)
			}
			return
		}
		log.Warn("maintenance failed", slog.String("error", err.Error()))
	}
	safe := func(fn func() error) (err error) {
		defer func() {
			if v := recover(); v != nil {
				log.Error("maintenance panic", slog.String("panic_type", fmt.Sprintf("%T", v)))
			}
		}()
		return fn()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			err := safe(func() error {
				// Set before the take, so it ends no later than the lease.
				leased, cancel := context.WithTimeout(ctx, 3*interval)
				defer cancel()
				held, err := lease.TakeLease(leased, holder, 3*interval)
				if err == nil && held {
					return pass(leased)
				}
				return err
			})
			if err != nil && ctx.Err() == nil {
				warn(err)
			}
		}
	}
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := safe(func() error { return lease.ReleaseLease(release, holder) }); err != nil {
		warn(err)
	}
}
