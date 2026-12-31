//go:build store

package delivery

import (
	"testing"
	"time"
)

// ReceiveOn lets a store test record the real page queries in the same
// transaction as the receive. Only the production entry point takes *sql.Tx.
var ReceiveOn = (*Store).receive

// ArmSessionOn runs ArmWatch's session update on a wrapping transaction.
var ArmSessionOn = (*Store).armSession

// SetRetireDeadlineForTest overrides OnRetire's outer deadline until t ends.
func SetRetireDeadlineForTest(t *testing.T, d time.Duration) {
	t.Helper()
	old := retireDeadlineOverride.Swap(int64(d))
	t.Cleanup(func() { retireDeadlineOverride.Store(old) })
}
