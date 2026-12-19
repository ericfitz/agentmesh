//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Set the fixture lease as the aggregate reaches the driver,
// after the transaction has read its clock but before it touches any session.
func TestSession_RetentionBoundary(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		for _, offset := range []time.Duration{0, time.Millisecond} {
			a := fixture.NewAgent(t, env)
			old := openFor(t, env.DB, sessionStore(env.DB, 100), a.ID, delivery.OpenParams{})
			seedPending(t, env.DB, old.View.ID())
			traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
				d := db.Dialect()
				v, err := idrow.LockLive(ctx, tx, d, a.ID)
				if err != nil {
					return err
				}
				var cutoff time.Time
				seen := 0
				trace.observe = func(q string, args []driver.NamedValue) {
					if !strings.Contains(q, "lease_expires_at<=") && !strings.Contains(q, "lease_expires_at>") {
						return
					}
					idx := len(args) - 1
					if strings.HasPrefix(q, "SELECT COUNT(") {
						idx = 0
					} else if strings.HasPrefix(q, "SELECT id FROM sessions ") {
						idx = 1
					}
					bound, ok := args[idx].Value.(time.Time)
					if !ok {
						t.Error("expected a bound cutoff")
						return
					}
					if seen == 0 {
						cutoff = bound
						//nolint:gosec // Only dialect placeholders are composed.
						set := "UPDATE sessions SET lease_expires_at=" + d.TimeParam(d.Placeholder(1)) + " WHERE id=" + d.Placeholder(2)
						if _, err := env.Owner.ExecContext(ctx, set, cutoff.Add(offset), old.View.ID()); err != nil {
							t.Error(db.Describe("set boundary", err))
							return
						}
					}
					seen++
					if !bound.Equal(cutoff) {
						t.Error("session cutoff moved during open")
					}
				}
				got, err := sessionStore(db, 100).Open(ctx, tx, delivery.OpenParams{Identity: v, ResumeToken: old.ResumeToken})
				if err != nil {
					return err
				}
				want := 4 // count, id selection, parent update and display name
				if offset > 0 {
					want = 2
				} // count and rotation only
				if got.Resumed != (offset > 0) || seen != want {
					t.Fatalf("offset %v resumed=%v cutoff uses=%d", offset, got.Resumed, seen)
				}
				return tx.Commit()
			})
			checkPending(t, env.DB, old.View.ID(), int(offset/time.Millisecond))
		}
	})
}

type sessionStatement struct {
	sql   string
	args  []any
	child string
	table dialect.SessionChild
}

// Capture exactly the SQL sent to the driver. Both traces roll back.
func sessionStatements(t *testing.T, env *storetest.Env, who int64, chunks int) []sessionStatement {
	t.Helper()
	ctx := t.Context()
	var statements []sessionStatement
	for _, retire := range []bool{false, true} {
		traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
			v, err := idrow.LockLive(ctx, tx, db.Dialect(), who)
			if err != nil {
				return err
			}
			trace.observe = func(q string, binds []driver.NamedValue) {
				var child string
				var table dialect.SessionChild
				switch {
				case strings.HasPrefix(q, "DELETE ") && strings.Contains(q, " FROM cursors WHERE session_id IN "):
					child, table = "curs_pk", dialect.SessionCursors
				case strings.HasPrefix(q, "DELETE ") && strings.Contains(q, " FROM batch_items WHERE session_id IN "):
					child, table = "bitm_pk", dialect.SessionBatchItems
				case strings.HasPrefix(q, "DELETE ") && strings.Contains(q, " FROM batch_channels WHERE session_id IN "):
					child, table = "bchn_pk", dialect.SessionBatchChannels
				case strings.HasPrefix(q, "SELECT id FROM sessions WHERE identity_id="), strings.HasPrefix(q, "UPDATE sessions SET closed_at="), strings.HasPrefix(q, "SELECT COUNT(*),COUNT(CASE WHEN lease_expires_at"), strings.HasPrefix(q, "SELECT display_name FROM sessions "):
				default:
					return
				}
				// A small fixture can use a range even when the hint is missing.
				if child != "" && !strings.HasPrefix(q, "DELETE "+db.Dialect().SessionChildHint(table)+"FROM "+table.Table()+" WHERE ") {
					t.Errorf("unexpected DELETE prefix for %s", child)
				}
				args := make([]any, len(binds))
				for i, b := range binds {
					args[i] = b.Value
				}
				statements = append(statements, sessionStatement{q, args, child, table})
			}
			s := sessionStore(db, 100)
			if retire {
				return s.OnRetire(ctx, tx, who)
			}
			_, err = s.Open(ctx, tx, delivery.OpenParams{Identity: v})
			return err
		})
	}
	if want := 6 + 6*chunks; len(statements) != want {
		t.Fatalf("captured %d session statements, want %d", len(statements), want)
	}
	return statements
}

func lockSessionStats(t *testing.T, env *storetest.Env, lock bool) {
	t.Helper()
	if env.Engine != dialect.Oracle {
		return
	}
	stmt := "BEGIN DBMS_STATS.LOCK_TABLE_STATS(USER,:1); END;"
	if !lock {
		stmt = "BEGIN DBMS_STATS.UNLOCK_TABLE_STATS(USER,:1); END;"
	}
	for _, table := range []string{"SESSIONS", "CURSORS", "BATCH_ITEMS", "BATCH_CHANNELS"} {
		if _, err := env.Owner.ExecContext(t.Context(), stmt, table); err != nil {
			t.Fatal(env.DB.Describe("change statistics lock", err))
		}
	}
}

func TestSession_OracleClock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			return
		}
		ctx, d := t.Context(), env.DB.Dialect()
		var now time.Time
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT "+d.Now()+" FROM dual").Scan(&now); err != nil {
			t.Fatal(env.DB.Describe("read clock", err))
		}
		var ok int
		//nolint:gosec // Only dialect-generated bind expression.
		q := "SELECT CASE WHEN " + d.TimeParam(d.Placeholder(1)) + " BETWEEN SYS_EXTRACT_UTC(SYSTIMESTAMP)-INTERVAL '5' SECOND AND SYS_EXTRACT_UTC(SYSTIMESTAMP)+INTERVAL '1' SECOND THEN 1 ELSE 0 END FROM dual"
		if err := env.DB.SQL().QueryRowContext(ctx, q, now.UTC().Truncate(time.Millisecond)).Scan(&ok); err != nil || ok != 1 {
			t.Fatal("bound UTC clock does not agree with Oracle")
		}
	})
}

func sessionStats(t *testing.T, env *storetest.Env) {
	t.Helper()
	for _, table := range []string{"sessions", "cursors", "batch_items", "batch_channels"} {
		//nolint:gosec // Fixed table names from the list above.
		q := "ANALYZE " + table
		if env.Engine == dialect.Oracle {
			q = "BEGIN DBMS_STATS.GATHER_TABLE_STATS(ownname=>USER,tabname=>'" + strings.ToUpper(table) + "',cascade=>TRUE,estimate_percent=>100,no_invalidate=>FALSE); END;"
		}
		if _, err := env.Owner.ExecContext(t.Context(), q); err != nil {
			t.Fatal(env.DB.Describe("gather session stats", err))
		}
	}
}

// Clone a ten-session owner into 100 unrelated identities in set operations.
// Each has 1,000 cursors, ten full pending batches and 1,000 closed sessions.
func sessionNoise(t *testing.T, env *storetest.Env, who int64) {
	t.Helper()
	ctx, d := t.Context(), env.DB.Dialect()
	p := d.Placeholder
	prefix := env.Unique("owner") + "-"
	err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		//nolint:gosec // Fixed identifiers, dialect placeholders and clock only.
		agents := "INSERT INTO identities (name,kind,admin,created_at) SELECT " + p(1) + "||CAST(b.id AS VARCHAR(20)),i.kind,i.admin," + d.Now() + " FROM identities i JOIN subscriptions b ON b.identity_id=i.id WHERE i.id=" + p(2)
		if err := seedRows(ctx, tx, 100, agents, prefix, who); err != nil {
			return err
		}
		//nolint:gosec // Values are bound, including the unique fixture prefix.
		subs := "INSERT INTO subscriptions (identity_id,channel_id,created_at,start_seq) SELECT i.id,b.channel_id,b.created_at,0 FROM identities i CROSS JOIN subscriptions b WHERE i.name LIKE " + p(1) + " AND b.identity_id=" + p(2)
		if err := seedRows(ctx, tx, 10000, subs, prefix+"%", who); err != nil {
			return err
		}
		//nolint:gosec // Fixed projection and dialect placeholders.
		sessions := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,next_batch_no,last_acked_batch,pending_batch_no,watch_generation) SELECT i.id,s.display_name,i.name||'-'||CAST(s.id AS VARCHAR(20)),s.opened_at,s.lease_expires_at,2,0,1,0 FROM identities i CROSS JOIN sessions s WHERE i.name LIKE " + p(1) + " AND s.identity_id=" + p(2)
		if err := seedRows(ctx, tx, 1000, sessions, prefix+"%", who); err != nil {
			return err
		}
		source := " FROM sessions s JOIN subscriptions b ON b.identity_id=s.identity_id WHERE s.resume_hash LIKE " + p(1)
		for _, insert := range []string{
			"INSERT INTO cursors (session_id,subscription_id,seq) SELECT s.id,b.id,0",
			"INSERT INTO batch_items (session_id,seq,channel_id) SELECT s.id,b.id,b.channel_id",
			"INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq) SELECT s.id,b.id,b.channel_id,b.id",
			"INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,watch_generation) SELECT s.identity_id,s.display_name,'dead-'||CAST(s.id AS VARCHAR(20))||'-'||CAST(b.id AS VARCHAR(20)),s.opened_at,s.lease_expires_at,s.opened_at,1,0,0",
		} {
			if err := seedRows(ctx, tx, 100000, insert+source, prefix+"%"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(env.DB.Describe("session noise", err))
	}
}

func TestSession_UnclosedPlans(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		// Unrelated sessions and children make a full scan visible.
		who := retiringOwner(t, env, 10)
		sessionNoise(t, env, who)
		traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
			v, err := idrow.LockLive(t.Context(), tx, db.Dialect(), who)
			if err != nil {
				return err
			}
			_, err = sessionStore(db, 100).Open(t.Context(), tx, delivery.OpenParams{Identity: v})
			for _, q := range trace.log {
				if strings.HasPrefix(q, "DELETE ") {
					t.Fatal("nothing expired but open issued a delete")
				}
			}
			return err
		})
		ctx, d := t.Context(), env.DB.Dialect()
		p := d.Placeholder
		expireSessions(t, env, who)
		// One row crosses a second, earlier cutoff. No replica clock is used.
		//nolint:gosec // Fixed statement with dialect placeholders.
		one := "UPDATE sessions SET lease_expires_at=" + d.NowPlusMillis(p(1)) + " WHERE id=(SELECT MIN(id) FROM sessions WHERE identity_id=" + p(2) + ")"
		if _, err := env.Owner.ExecContext(ctx, one, (-4 * time.Hour).Milliseconds(), who); err != nil {
			t.Fatal(env.DB.Describe("expire one", err))
		}
		addClosed := func(who int64) {
			t.Helper()
			//nolint:gosec // Dialect expressions only.
			q := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,watch_generation) SELECT s.identity_id,s.display_name,'dead-'||CAST(s.id AS VARCHAR(20))||'-'||CAST(b.id AS VARCHAR(20))||'-'||CAST(x.id AS VARCHAR(20)),s.opened_at,s.lease_expires_at," + d.Now() + ",1,0,0 FROM sessions s JOIN subscriptions b ON b.identity_id=s.identity_id JOIN subscriptions x ON x.identity_id=s.identity_id WHERE s.identity_id=" + p(1)
			res, err := env.Owner.ExecContext(ctx, q, who)
			if err != nil {
				t.Fatal(env.DB.Describe("insert tombstones", err))
			}
			if n, err := res.RowsAffected(); err != nil || n != 100000 {
				t.Fatalf("inserted %d tombstones", n)
			}
		}

		stmts := sessionStatements(t, env, who, 1)
		sessionStats(t, env)
		for _, phase := range []string{"base", "stale", "fresh"} {
			if phase == "stale" {
				lockSessionStats(t, env, true)
				addClosed(who)
			}
			if phase == "fresh" {
				lockSessionStats(t, env, false)
				sessionStats(t, env)
			}
			for i, st := range stmts {
				check := func(expired int) {
					rows := expired
					if st.child == "curs_pk" {
						rows *= 100
					}
					t.Logf("%s statement %d expired=%d", phase, i, expired)
					if env.Engine == dialect.Oracle {
						st.oraclePlan(t, env, rows)
					} else {
						st.pgPlan(t, env, rows)
					}
				}
				check(10)
				if st.child != "" {
					if len(st.args) != 100 {
						t.Fatalf("child binds=%d", len(st.args))
					}
					original := st.args
					st.args = make([]any, 100)
					for j := range st.args {
						st.args[j] = original[0]
					}
					check(1)
					st.args = original
				} else if i == 0 || i == 1 || i == 5 {
					idx := 1
					if i == 0 {
						idx = 0
					}
					bound := st.args[idx].(time.Time)
					if i == 0 {
						st.args[idx] = bound.Add(-5 * time.Hour)
						check(0)
					}
					st.args[idx] = bound.Add(-2 * time.Hour)
					check(1)
					st.args[idx] = bound
				}
			}
		}
	})
}

// Run alone for the half-share fixture. In the full suite other owners can
// already exist. Capture once: a second unordered ID selection could put
// different sessions in a chunk, making its buffer comparison meaningless.
func TestSession_CapPlans(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		who := retiringOwner(t, env, 200)
		expireSessions(t, env, who)
		statements := sessionStatements(t, env, who, 2)
		// Both operations delete two groups from each of the three tables.
		measure := func(peers int) []childWork {
			t.Helper()
			sessionStats(t, env)
			var measured []childWork
			for i, st := range statements {
				if st.child == "" {
					continue
				}
				ids := st.distinctIDs()
				if ids != 100 || len(st.args) != ids {
					t.Fatalf("chunk has %d distinct ids in %d binds", ids, len(st.args))
				}
				rows := ids * 101
				if st.child == "bitm_pk" {
					rows = ids * 100
				}
				t.Logf("peers=%d statement=%d child=%s ids=%d", peers, i, st.child, ids)
				if env.Engine == dialect.Oracle {
					measured = append(measured, st.oraclePlan(t, env, rows))
				} else {
					measured = append(measured, st.pgPlan(t, env, rows)...)
				}
			}
			want := 12
			if env.Engine == dialect.Postgres {
				want *= 2
			}
			if len(measured) != want {
				t.Fatalf("measured %d deletes, want %d", len(measured), want)
			}
			return measured
		}
		retiringOwner(t, env, 200)
		first := measure(1)
		for range 9 {
			retiringOwner(t, env, 200)
		}
		for i, w := range measure(10) {
			// One extra B-tree level per index probe is acceptable.
			delta := w.blocks - first[i].blocks
			t.Logf("probe=%d blocks1=%d blocks10=%d growth=%d limit=%d", i, first[i].blocks, w.blocks, delta, w.starts)
			if delta > w.starts {
				t.Errorf("probe %d grew by %d blocks, limit %d", i, delta, w.starts)
			}
		}
	})
}

func (st sessionStatement) distinctIDs() int {
	ids := make(map[any]bool, len(st.args))
	for _, id := range st.args {
		ids[id] = true
	}
	return len(ids)
}

func (st sessionStatement) oraclePlan(t *testing.T, env *storetest.Env, childRows int) childWork {
	t.Helper()
	lines, err := env.TaggedRowSourceStats(t.Context(), env.DB.SQL(), st.sql, func(ctx context.Context, tx *sql.Tx, q string) error {
		if !strings.HasPrefix(st.sql, "SELECT") {
			_, err := tx.ExecContext(ctx, q, st.args...)
			if err != nil {
				return env.DB.Describe("measure session DML", err)
			}
			return nil
		}
		rows, err := tx.QueryContext(ctx, q, st.args...)
		if err != nil {
			return env.DB.Describe("measure session query", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			return env.DB.Describe("read session query", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	indexed := false
	for _, line := range lines {
		t.Logf("%s %s %s starts=%d rows=%d gets=%d", line.Operation, line.Options, line.ObjectName, line.LastStarts, line.LastOutputRows, line.LastCRBufferGets)
		if line.ObjectName == "SESS_UNCLOSED_IX" {
			t.Logf("sessions rows=%d gets=%d", line.LastOutputRows, line.LastCRBufferGets)
			indexed = line.Options == "RANGE SCAN" && strings.Contains(line.AccessPredicates, "CLOSED_AT") && line.LastOutputRows <= 200
		}

	}
	if st.child == "" {
		if !indexed {
			t.Error("missing bounded unclosed session range")
		}
		return childWork{}
	}
	work, err := oracleChildWork(lines, st.child, st.distinctIDs())
	if err != nil {
		t.Fatal(err)
	}
	st.checkWork(t, childRows, work.blocks)
	return work
}

type sessionPlan struct {
	Relation string  `json:"Relation Name"`
	Kind     string  `json:"Node Type"`
	Index    string  `json:"Index Name"`
	Cond     string  `json:"Index Cond"`
	Rows     float64 `json:"Actual Rows"`
	Loops    float64 `json:"Actual Loops"`
	Hits     int     `json:"Shared Hit Blocks"`
	Reads    int     `json:"Shared Read Blocks"`
	Plans    []sessionPlan
}

func (st sessionStatement) checkWork(t *testing.T, rows int, blocks int64) {
	t.Helper()
	limit := int64(8 + 4*rows)
	t.Logf("%s blocks=%d limit=%d", st.child, blocks, limit)
	if blocks > limit {
		t.Errorf("%s visited %d child blocks, limit %d", st.child, blocks, limit)
	}
}

func (st sessionStatement) pgPlan(t *testing.T, env *storetest.Env, childRows int) []childWork {
	t.Helper()
	ctx := t.Context()
	params := make([]string, len(st.args))
	for i, arg := range st.args {
		switch v := arg.(type) {
		case int:
			params[i] = strconv.Itoa(v)
		case int64:
			params[i] = strconv.FormatInt(v, 10)
		case string:
			if v != "" {
				t.Fatal("expected a token-free plan fixture")
			}
			params[i] = "''"
		case time.Time:
			params[i] = "'" + v.UTC().Format(time.RFC3339Nano) + "'"
		default:
			t.Fatalf("unexpected session plan bind %T", v)
		}
	}
	var work []childWork
	for _, mode := range []string{"force_generic_plan", "force_custom_plan"} {
		tx, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(env.DB.Describe("begin plan", err))
		}
		defer func() { _ = tx.Rollback() }()
		//nolint:gosec // Two fixed modes, captured SQL with original placeholders.
		if _, err := tx.ExecContext(ctx, "SET LOCAL plan_cache_mode = "+mode); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // SQL from the traced store call.
		if _, err := tx.ExecContext(ctx, "PREPARE session_plan AS "+st.sql); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		//nolint:gosec // Only decimal integers and formatted UTC timestamps.
		if err := tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE,BUFFERS,TIMING OFF,FORMAT JSON) EXECUTE session_plan("+strings.Join(params, ",")+")").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "DEALLOCATE session_plan"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		t.Log(mode)
		work = append(work, st.inspectPlan(t, raw, childRows))
	}
	return work
}

func (st sessionStatement) inspectPlan(t *testing.T, raw []byte, childRows int) childWork {
	t.Helper()
	var plans []struct{ Plan sessionPlan }
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatal("bad plan")
	}
	var work childWork
	indexed, child := st.child != "", st.child == ""
	var inspect func(sessionPlan)
	inspect = func(p sessionPlan) {
		if p.Relation == "sessions" || p.Index == "sess_identity_id_ix" {
			t.Logf("session node=%s index=%s blocks=%d rows=%.0f", p.Kind, p.Index, p.Hits+p.Reads, p.Rows*p.Loops)
		}
		if p.Index == "sess_unclosed_ix" {
			t.Logf("sessions %s rows=%.0f gets=%d closed_key=%t", p.Kind, p.Rows*p.Loops, p.Hits+p.Reads, strings.Contains(p.Cond, "closed_at IS NULL"))
			indexed = strings.Contains(p.Cond, "closed_at IS NULL") && p.Rows*p.Loops <= 200
		}
		if st.child != "" && p.Index == st.child && strings.Contains(p.Cond, "session_id") {
			if child || p.Loops != 1 {
				t.Errorf("expected one scan of %s", st.child)
			}
			child = true
		}
		if st.child != "" && p.Relation == st.table.Table() && p.Kind != "ModifyTable" {
			if work.starts != 0 || (p.Kind != "Index Scan" && p.Kind != "Bitmap Heap Scan") {
				t.Errorf("unexpected child access %s", p.Kind)
			}
			// PostgreSQL reports one loop for an array of IDs. Allow
			// one additional B-tree level for each distinct key.
			work = childWork{int64(st.distinctIDs()), int64(p.Hits + p.Reads)}
			st.checkWork(t, childRows, work.blocks)
		}
		for _, sub := range p.Plans {
			inspect(sub)
		}
	}
	inspect(plans[0].Plan)
	if !indexed || !child {
		t.Errorf("unclosed range=%v child %s range=%v", indexed, st.child, child)
	}
	if st.child != "" && work.starts == 0 {
		t.Fatalf("missing %s block counts", st.child)
	}
	return work
}
