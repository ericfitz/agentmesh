//go:build store

package storetest

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

const rowStatsRows = 5000

// rowStatsHint says which unknown a failure of RowSourceStats probes.
const rowStatsHint = "unknowns this test probes: (1) the GV_$SQL grants (ORA-00942 names them; run bash scripts/provision-test-adb.sh again), " +
	"(2) ALTER SESSION SET STATISTICS_LEVEL = ALL refused, (3) statistics not visible after the cursor closed"

// The statements carry an INDEX hint on the table alias t: this test checks
// the helper, not the optimizer, and with a covering index on (k, n) and every
// row matching k = 1 the optimizer is free to scan the table instead, which
// would leave no index line and fail the test for the wrong reason. The hints
// need a database that honors them (an Autonomous Data Warehouse ignores them
// by default; the shared test database honors them).
//
// The statements' predicates are never logged: they can carry literals from
// the measured statement's text.
//
// The test fails, and does not skip, when the GV_$SQL grants are refused: the
// delivery tasks' Oracle row-count proofs depend on the helper, and a silent
// skip would hide that they cannot run.
//
// TestOra_RowSourceStats measures real statements on Oracle: a limited index
// read stops at its limit, and a limit that cannot reach the index walk does
// not (the control: a helper that always reported a small number would pass
// the first check alone). The same text measured with different bound limits
// reads each execution's own counters. The measured transaction is always
// rolled back, on both pools.
func TestOra_RowSourceStats(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		ctx := t.Context()
		// run runs one setup statement; createTable also registers the
		// table's drop as soon as its CREATE succeeds.
		run := func(st string) {
			t.Helper()
			if _, err := env.Owner.ExecContext(ctx, st); err != nil { //nolint:gosec // test-chosen names
				t.Fatalf("setup: %v", DescribeError("setup", err))
			}
		}
		createTable := func(name, cols string) {
			t.Helper()
			run("CREATE TABLE " + name + " " + cols)
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
				defer cancel()
				if _, err := env.Owner.ExecContext(c, "DROP TABLE "+name+" PURGE"); err != nil { //nolint:gosec // test-chosen name
					t.Errorf("drop %s: %v", name, DescribeError("drop", err))
				}
			})
		}
		tbl := strings.ToUpper(env.Unique("rs"))
		idx := tbl + "_I"
		createTable(tbl, "(k NUMBER NOT NULL, n NUMBER NOT NULL)")
		run("CREATE INDEX " + idx + " ON " + tbl + " (k, n)")
		run("INSERT INTO " + tbl + " SELECT 1, LEVEL FROM dual CONNECT BY LEVEL <= " + strconv.Itoa(rowStatsRows))
		// The runtime user reaches the table through the run's role, as the
		// store's own tables are reached.
		run(`GRANT SELECT, INSERT ON ` + tbl + ` TO "` + strings.ToUpper(env.RuntimeRole) + `"`)
		if _, err := env.Owner.ExecContext(ctx, "BEGIN DBMS_STATS.GATHER_TABLE_STATS(USER, :1, cascade => TRUE); END;", tbl); err != nil {
			t.Fatalf("gather statistics: %v", DescribeError("gather", err))
		}
		limit := ora.Dialect{}.Limit(":2")
		limited := "SELECT /*+ INDEX(t " + idx + ") */ n FROM " + tbl + " t WHERE k = :1 ORDER BY n" + limit              //nolint:gosec // test-chosen names
		unpushed := "SELECT /*+ INDEX(t " + idx + ") */ n FROM " + tbl + " t WHERE k = :1 ORDER BY MOD(n, 97), n" + limit //nolint:gosec // test-chosen names

		dump := func(lines []PlanLine) string {
			var b strings.Builder
			for _, l := range lines {
				b.WriteString("\n  id=" + strconv.Itoa(l.ID) + " parent=" + strconv.Itoa(l.ParentID) + " " + l.Operation + " " + l.Options + " " + l.ObjectName +
					" starts=" + i64(l.LastStarts) + " rows=" + i64(l.LastOutputRows) + " gets=" + i64(l.LastCRBufferGets))
			}
			return b.String()
		}
		// measure runs one query as the last statement of the helper's
		// transaction and logs every plan line (never the predicates).
		measure := func(name string, db *sql.DB, trace bool, fn func(ctx context.Context, tx *sql.Tx) error) []PlanLine {
			t.Helper()
			lines, tr, err := env.rowSourceStats(ctx, db, fn)
			if err != nil {
				t.Fatalf("%s: %v\n%s", name, DescribeError("RowSourceStats", err), rowStatsHint)
			}
			t.Logf("%s:%s", name, dump(lines))
			if trace {
				t.Logf("%s: before sql_id=%q prev_sql_id=%q prev_child=%d schema=%s; after sql_id=%q prev_sql_id=%q prev_child=%d schema=%s; parsing_schema=%s executions=%d",
					name, tr.Before.current.String, tr.Before.prevSQL, tr.Before.prevChild, tr.Before.schema,
					tr.After.current.String, tr.After.prevSQL, tr.After.prevChild, tr.After.schema, tr.ParsingSchema, tr.Executions)
			}
			return lines
		}
		query := func(q string, args ...any) func(ctx context.Context, tx *sql.Tx) error {
			return func(ctx context.Context, tx *sql.Tx) error {
				rows, err := tx.QueryContext(ctx, q, args...)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
				}
				return rows.Err()
			}
		}
		indexLines := func(name string, lines []PlanLine) []PlanLine {
			t.Helper()
			got := FindPlanLines(lines, idx)
			if len(got) == 0 {
				t.Fatalf("%s: no plan line reads index %s (the plan is not the one this test needs):%s", name, idx, dump(lines))
			}
			return got
		}
		hasLine := func(lines []PlanLine, ok func(PlanLine) bool) bool {
			for _, l := range lines {
				if ok(l) {
					return true
				}
			}
			return false
		}
		// atMost checks that the index walk stopped near its limit.
		atMost := func(name string, lines []PlanLine, lo, hi int64) {
			t.Helper()
			for _, l := range indexLines(name, lines) {
				if l.LastStarts != 1 || l.LastOutputRows < lo || l.LastOutputRows > hi {
					t.Errorf("%s: index line starts=%d rows=%d, want 1 start and %d to %d rows:%s", name, l.LastStarts, l.LastOutputRows, lo, hi, dump(lines))
				}
			}
		}
		count := func() int {
			var n int
			if err := env.Owner.QueryRowContext(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil { //nolint:gosec // test-chosen name
				t.Fatal(DescribeError("count", err))
			}
			return n
		}

		// POSITIVE, as the owner: the limit stops the index walk: a stop key
		// and no sort (the dialect's limit is a ROWNUM bound, which Oracle
		// shows as COUNT STOPKEY; FETCH FIRST would show WINDOW NOSORT
		// STOPKEY). The same text with 100, then 10 again, proves each
		// measurement reads its own execution's counters.
		pos := measure("limited read, limit 10", env.Owner, true, query(limited, 1, 10))
		atMost("limited read, limit 10", pos, 0, 11)
		if !hasLine(pos, func(l PlanLine) bool {
			return (l.Operation == "COUNT" && strings.HasPrefix(l.Options, "STOPKEY")) ||
				(l.Operation == "WINDOW" && strings.HasPrefix(l.Options, "NOSORT"))
		}) {
			t.Errorf("limited read: no stop key line:%s", dump(pos))
		}
		if hasLine(pos, func(l PlanLine) bool { return l.Operation == "SORT" || strings.HasPrefix(l.Options, "SORT") }) {
			t.Errorf("limited read: a sort under the stop key:%s", dump(pos))
		}
		atMost("limited read, limit 100", measure("limited read, limit 100", env.Owner, false, query(limited, 1, 100)), 100, 101)
		atMost("limited read, limit 10 again", measure("limited read, limit 10 again", env.Owner, false, query(limited, 1, 10)), 0, 11)

		// The same positive case as the runtime user, whose sessions have the
		// owner as current schema.
		atMost("runtime pool, limit 10", measure("runtime pool, limit 10", env.DB.SQL(), true, query(limited, 1, 10)), 0, 11)

		// NEGATIVE CONTROL: the limit cannot be pushed into the index walk.
		neg := measure("unpushable limit", env.Owner, false, query(unpushed, 1, 10))
		for _, l := range indexLines("unpushable limit", neg) {
			if l.LastOutputRows != rowStatsRows {
				t.Errorf("unpushable limit: index line produced %d rows, want all %d:%s", l.LastOutputRows, rowStatsRows, dump(neg))
			}
		}
		// The dialect's limit is a ROWNUM bound; with the ORDER BY on an
		// unindexed expression the database showed COUNT STOPKEY over a SORT
		// ORDER BY STOPKEY. A window with a SORT option is accepted too.
		if !hasLine(neg, func(l PlanLine) bool {
			return l.Operation == "WINDOW" && strings.HasPrefix(l.Options, "SORT") || l.Operation == "SORT" && strings.HasPrefix(l.Options, "ORDER BY")
		}) {
			t.Errorf("unpushable limit: no sorting line:%s", dump(neg))
		}

		// DML the helper measures is rolled back.
		insert := "INSERT INTO " + tbl + " (k, n) SELECT /*+ INDEX(t " + idx + ") */ 2, n FROM " + tbl + " t WHERE k = :1 ORDER BY n" + limit //nolint:gosec // test-chosen names
		ins := measure("insert-select", env.Owner, false, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, insert, 1, 10)
			return err
		})
		atMost("insert-select", ins, 0, 11)
		if n := count(); n != rowStatsRows {
			t.Errorf("after insert-select the table holds %d rows, want %d", n, rowStatsRows)
		}
		// fn inserts and fails: the error comes back and nothing stays.
		errFn := errors.New("fn failed after its insert")
		_, err := env.RowSourceStats(ctx, env.Owner, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO "+tbl+" (k, n) VALUES (3, 1)"); err != nil { //nolint:gosec // test-chosen name
				return err
			}
			return errFn
		})
		if !errors.Is(err, errFn) {
			t.Errorf("fn's error came back as %v", DescribeError("fn error", err))
		}
		if n := count(); n != rowStatsRows {
			t.Errorf("after the failed fn the table holds %d rows, want %d", n, rowStatsRows)
		}

		// An adaptive join. No hints: the optimizer may or may not make the
		// plan adaptive (it cannot be forced reliably), so the test only logs
		// whether it did and asserts that no inactive line, the statistics
		// collector above all, is returned.
		// ja holds 5,000 rows but its statistics claim 5 and are locked, so the
		// optimizer starts with a nested loop and its statistics collector can
		// switch to a hash join at run time. jb is gathered normally and keeps
		// its index on the join column.
		ja, jb := strings.ToUpper(env.Unique("ja")), strings.ToUpper(env.Unique("jb"))
		createTable(ja, "(id NUMBER NOT NULL, g NUMBER NOT NULL)")
		createTable(jb, "(id NUMBER NOT NULL, v NUMBER NOT NULL)")
		run("CREATE INDEX " + jb + "_I ON " + jb + " (id)")
		run("INSERT INTO " + ja + " SELECT LEVEL, MOD(LEVEL, 50) FROM dual CONNECT BY LEVEL <= 5000")
		run("INSERT INTO " + jb + " SELECT LEVEL, MOD(LEVEL, 7) FROM dual CONNECT BY LEVEL <= 5000")
		for _, st := range []struct {
			plsql string
			arg   string
		}{
			{"BEGIN DBMS_STATS.GATHER_TABLE_STATS(USER, :1, cascade => TRUE); END;", jb},
			{"BEGIN DBMS_STATS.SET_TABLE_STATS(USER, :1, numrows => 5, numblks => 1); END;", ja},
			{"BEGIN DBMS_STATS.LOCK_TABLE_STATS(USER, :1); END;", ja},
		} {
			if _, err := env.Owner.ExecContext(ctx, st.plsql, st.arg); err != nil {
				t.Fatalf("join statistics: %v", DescribeError("statistics", err))
			}
		}
		joinQ := "SELECT COUNT(*) FROM " + ja + " a JOIN " + jb + " b ON a.id = b.id WHERE a.g < :1 AND b.v < :2" //nolint:gosec // test-chosen names
		joined, jt, jerr := env.rowSourceStats(ctx, env.Owner, query(joinQ, 3, 2))
		if jerr != nil {
			t.Fatalf("join: %v\n%s", DescribeError("RowSourceStats", jerr), rowStatsHint)
		}
		t.Logf("join: is_resolved_adaptive_plan=%q (empty is NULL: not adaptive); kept lines:%s", jt.Adaptive, dump(joined))
		for _, l := range jt.Raw {
			t.Logf("join raw line id=%d %s %s skipped=%v starts_null=%v rows_null=%v gets_null=%v starts=%d rows=%d",
				l.ID, l.Operation, l.Options, l.skipped, l.startsNull, l.rowsNull, l.getsNull, l.LastStarts, l.LastOutputRows)
		}
		if jt.Adaptive == "" {
			t.Log("join: the plan is not adaptive on this database; only the no-error check ran")
		}
		if jt.Adaptive == "Y" {
			skipped := false
			for _, l := range jt.Raw {
				skipped = skipped || l.skipped
			}
			if !skipped {
				t.Errorf("a resolved adaptive plan with no skipped line")
			}
			ids, roots := map[int]bool{}, 0
			for _, l := range joined {
				ids[l.ID] = true
				if l.ParentID == -1 {
					roots++
				}
			}
			if roots != 1 {
				t.Errorf("the kept lines have %d roots, want 1:%s", roots, dump(joined))
			}
			for _, l := range joined {
				if l.ParentID != -1 && !ids[l.ParentID] {
					t.Errorf("line %d has parent %d, which was not returned:%s", l.ID, l.ParentID, dump(joined))
				}
			}
		}
		for _, l := range joined {
			if l.Operation == "STATISTICS COLLECTOR" {
				t.Errorf("the join's inactive STATISTICS COLLECTOR line was returned:%s", dump(joined))
			}
		}

		// No connection of the pool carries the tag.
		for range 3 {
			var id sql.NullString
			if err := env.Owner.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','CLIENT_IDENTIFIER') FROM dual").Scan(&id); err != nil {
				t.Fatal(DescribeError("identifier", err))
			}
			if id.Valid {
				t.Errorf("a pooled connection still carries a client identifier of %d characters", len(id.String))
			}
		}
	})
}

func i64(n int64) string { return strconv.FormatInt(n, 10) }

// A deliberately impossible child exercises the diagnostic query and its
// grants even when every real measurement finds its cursor.
func TestOra_MissingRowSourceCursor(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		a := env.Admin().(*oraAdmin)
		// Real SQL ids have 13 characters. A short id leaves the outer join
		// empty on the right and must still report the admin's instance.
		_, err := a.cursorInfo(t.Context(), sessionRow{inst: 1, prevSQL: "absent", prevChild: -1}, "before plan", false)
		if err == nil || !strings.Contains(err.Error(), "admin_inst_id=") || !strings.Contains(err.Error(), "children=none") {
			t.Fatalf("missing cursor: %v", DescribeError("diagnostic", err))
		}
	})
}
