//go:build store || apitest

package fixture

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
)

// RetirementSession records raw session state even after retirement has
// revoked the caller and removed every subscription. Never log the hash.
type RetirementSession struct {
	Lease                            time.Time
	Closed                           sql.NullTime
	Generation, NextBatch, LastAcked int64
	Pending                          sql.NullInt64
	ResumeHash                       string
}

// ReadRetirementSession reads committed values from the observer pool.
func ReadRetirementSession(t *testing.T, db *store.DB, id int64) RetirementSession {
	t.Helper()
	var v RetirementSession
	q := "SELECT lease_expires_at, closed_at, watch_generation, next_batch_no, last_acked_batch, pending_batch_no, resume_hash FROM sessions WHERE id=" + db.Dialect().Placeholder(1)
	if err := db.SQL().QueryRowContext(t.Context(), q, id).Scan(&v.Lease, &v.Closed, &v.Generation, &v.NextBatch, &v.LastAcked, &v.Pending, &v.ResumeHash); err != nil {
		t.Fatal(db.Describe("read retirement session", err))
	}
	// Compare instants even when the pools return different locations.
	v.Lease = v.Lease.UTC()
	v.Closed.Time = v.Closed.Time.UTC()
	return v
}

// AssertDeliveryRetired checks the raw delivery rows, including the exact
// number of retained session tombstones.
func AssertDeliveryRetired(t *testing.T, db *store.DB, who int64, total int) {
	t.Helper()
	p := db.Dialect().Placeholder(1)
	sessions := "(SELECT id FROM sessions WHERE identity_id=" + p + ")"
	for _, q := range []string{
		"SELECT COUNT(*) FROM sessions WHERE identity_id=" + p + " AND (closed_at IS NULL OR pending_batch_no IS NOT NULL)",
		"SELECT COUNT(*) FROM cursors WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM batch_items WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM batch_channels WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM subscriptions WHERE identity_id=" + p,
		"SELECT COUNT(*) FROM channels WHERE owner_id=" + p + " AND live_name IS NOT NULL",
	} {
		var n int
		if err := db.SQL().QueryRowContext(t.Context(), q, who).Scan(&n); err != nil {
			t.Fatal(db.Describe("test: count retirement state", err))
		}
		if n != 0 {
			t.Fatalf("%s matched %d leftover rows", q, n)
		}
	}
	var n int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE identity_id="+p, who).Scan(&n); err != nil {
		t.Fatal(db.Describe("test: count tombstones", err))
	}
	if n != total {
		t.Fatalf("retained %d session rows, want %d", n, total)
	}
}
