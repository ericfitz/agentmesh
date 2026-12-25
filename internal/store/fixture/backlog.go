//go:build store || apitest

package fixture

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// GrowBacklog grows a contiguous run of real, metadata-free appends in this isolated
// schema. Doubling the run keeps large fixtures logarithmic in
// database round trips. Reserve the seqs and copy the rows in one transaction.
func GrowBacklog(t *testing.T, env *storetest.Env, who int64, subs []delivery.Subscription, first int64, existing, total int) {
	t.Helper()
	db, ctx := env.DB, t.Context()
	d := db.Dialect()
	p := d.Placeholder
	if existing < 1 || total <= existing {
		t.Fatal("invalid backlog fixture")
	}
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		ch := channels.NewStore(db)
		// The fixture creates these in ascending id order.
		for _, sub := range subs {
			if _, err := ch.LockLive(ctx, tx, sub.ChannelID); err != nil {
				return err
			}
		}
		next, created, err := counters.NextSeq(ctx, tx, d, 1, store.LockWait)
		if err != nil {
			return err
		}
		if next != first+int64(existing) {
			return errors.New("backlog template is not the end of the isolated run")
		}
		//nolint:gosec // Only dialect placeholders are interpolated. All values are bound.
		if _, err := tx.ExecContext(ctx, "UPDATE counters SET value=value+"+p(1)+" WHERE name="+p(2), total-existing-1, counters.CommitOrder); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and dialect placeholders only.
		stmt := "INSERT INTO messages (seq,channel_id,sender_id,sender_kind,session_id,display_name,created_at,msg_type,subject,content,thread_root,redacted,size_bytes)" +
			" SELECT seq+" + p(1) + ",channel_id,sender_id,sender_kind,session_id,display_name," + d.TimeParam(p(2)) + ",msg_type,subject,content,seq+" + p(3) + ",redacted,size_bytes" +
			" FROM messages WHERE seq>=" + p(4) + " AND seq<" + p(5)
		for n := existing; n < total; {
			take := min(n, total-n)
			res, err := tx.ExecContext(ctx, stmt, n, created, n, first, first+int64(take))
			if err != nil {
				return err
			}
			added, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if added != int64(take) {
				return fmt.Errorf("added %d backlog rows, want %d", added, take)
			}
			n += take
		}
		return nil
	}); err != nil {
		t.Fatal(db.Describe("grow test backlog", err))
	}
}
