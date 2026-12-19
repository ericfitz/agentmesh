//go:build store || apitest

package fixture

import (
	"fmt"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// FillLapsed grows a fresh identity's single session to total rows. The
// copies are lapsed, with no delivery children. Use before racing any calls.
func FillLapsed(t *testing.T, env *storetest.Env, who int64, total int) {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	//nolint:gosec // Fixed fixture SQL with dialect placeholders only.
	q := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,next_batch_no,last_acked_batch,watch_generation) SELECT identity_id," + p(1) + "||CAST(id AS VARCHAR(20))," + p(2) + "||CAST(id AS VARCHAR(20))," + d.NowPlusMillis(p(3)) + "," + d.NowPlusMillis(p(4)) + ",1,0,0 FROM sessions WHERE identity_id=" + p(5) + d.Limit(p(6))
	for n := 1; n < total; n *= 2 {
		prefix := fmt.Sprintf("lapsed-%d-", n)
		rows := min(n, total-n)
		res, err := env.Owner.ExecContext(t.Context(), q, prefix, prefix, (-10 * time.Minute).Milliseconds(), (-5 * time.Minute).Milliseconds(), who, rows)
		if err != nil {
			t.Fatal(env.DB.Describe("fill lapsed sessions", err))
		}
		if got, err := res.RowsAffected(); err != nil || got != int64(rows) {
			t.Fatalf("copied %d sessions, want %d", got, rows)
		}
	}
}
