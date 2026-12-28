package storetest

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Connect runs open, which opens a pool of the run's database, and on Oracle
// runs it again, up to three times in all, when the connection was lost or
// timed out: the test ADB is remote, and one dropped login must not fail a
// suite of hours. Every retry is printed. Any other error is returned at once.
func Connect[T any](ctx context.Context, e dialect.Engine, open func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		v, err := open()
		dropped := errors.Is(err, context.DeadlineExceeded) || store.DialectFor(e).Classify(err) == dialect.LostConnection
		if err == nil || e != dialect.Oracle || !dropped || try == 3 || ctx.Err() != nil {
			return v, err
		}
		fmt.Fprintf(os.Stderr, "storetest: connecting to the test ADB failed, trying again: %v\n", err)
	}
}
