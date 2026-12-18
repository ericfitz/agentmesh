package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

const (
	sessionFrag = "prev_sql_id"
	planFrag    = "FROM gv$sql_plan_statistics_all"
	sqlFrag     = "FROM gv$sql WHERE"
)

// planRow is one row of the plan query, in its column order.
func planRow(id int64, parent any, op, name any, starts, out any) []driver.Value {
	return []driver.Value{id, parent, op, nil, nil, name, nil, nil, starts, out, int64(5), nil}
}

type rowStatsFixture struct {
	env   *Env
	admin *recordingConnector
	db    *sql.DB
	dbc   *recordingConnector
	log   []string
	// after is the session's rows once fn has run (the helper's own setup
	// statement is the "before" row); fn installs it.
	after [][]driver.Value
}

// run is RowSourceStats over a fn that installs the fixture's after rows.
func (f *rowStatsFixture) run(t *testing.T, fnErr error) ([]PlanLine, error) {
	t.Helper()
	return f.env.RowSourceStats(t.Context(), f.db, func(context.Context, *sql.Tx) error {
		f.log = append(f.log, "fn")
		f.admin.rows[sessionFrag] = f.after
		return fnErr
	})
}

func newRowStatsFixture(t *testing.T) *rowStatsFixture {
	t.Helper()
	old := rowStatsPause
	clear(rowStatsSeen)
	rowStatsPause = time.Millisecond
	t.Cleanup(func() { rowStatsPause = old })
	f := &rowStatsFixture{admin: newRecordingConnector("x"), dbc: newRecordingConnector("x")}
	a := newOraAdmin(f.admin)
	forceChecked(t, a.p)
	f.env = &Env{Engine: dialect.Oracle, admin: a}
	f.db = sql.OpenDB(f.dbc)
	t.Cleanup(func() { _ = f.db.Close(); _ = a.close() })
	f.dbc.rows["SESSION_USER"] = [][]driver.Value{{"amtest_o"}}
	f.admin.rows[sessionFrag] = [][]driver.Value{{int64(1), "setup", int64(0), nil, "AMTEST_O"}}
	f.after = [][]driver.Value{{int64(1), "abc123", int64(0), nil, "AMTEST_O"}}
	f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", nil}}
	f.admin.rows[planFrag] = [][]driver.Value{
		planRow(0, nil, "SELECT STATEMENT", nil, int64(1), int64(10)),
		planRow(1, int64(0), "INDEX", "T_IDX", int64(1), int64(10)),
	}
	f.admin.onRecord = func(string) { f.log = append(f.log, "admin") }
	return f
}

func TestWaiterDeadline_DropsAdminSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRowStatsFixture(t)
		// The poll returns after both its own and the overlap deadline.
		f.admin.onRecord = func(string) { time.Sleep(1500 * time.Millisecond) }
		f.admin.failOn["blocking_session"] = []error{context.DeadlineExceeded}
		observed, err := waitForLockWaiter(t.Context(), f.env, make(chan error))
		if err != nil || observed || f.env.admin.(*oraAdmin).p.checked {
			t.Fatalf("observed=%t err=%v, want unobserved overlap with dropped session", observed, err)
		}
	})
}

func TestRowSourceStats_Recheck(t *testing.T) {
	f := newRowStatsFixture(t)
	target := newOraFixture(t)
	target.writeCopy(t, map[string]any{"wallet_dir": target.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	f.admin.rows["SYS_CONTEXT"] = [][]driver.Value{{"FAKEDB1", "x", "y"}}
	d := &fakeDialer{rc: f.admin}
	a := newOraAdminFor(target.keys, target.local, d.dial, nil)
	t.Cleanup(func() { _ = a.close() })
	f.env.admin = a
	if err := a.CheckIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A sent query fails once. Only a separate measurement may reconnect.
	f.admin.failOn[sessionFrag] = []error{network.NewOracleError(3113), nil}
	if _, err := f.run(t, nil); err == nil || a.p.checked || d.calls != 1 {
		t.Fatalf("lost session: err=%v checked=%t dials=%d", err, a.p.checked, d.calls)
	}
	d.err = errors.New("private-marker")
	if _, err := f.run(t, nil); err == nil || strings.Contains(err.Error(), "private-marker") || a.p.checked || d.calls != 2 || f.dbc.dials() != 1 {
		t.Fatal("failed recheck must stop before measurement without disclosing the dial error")
	}
	d.err = nil
	if lines, err := f.run(t, nil); err != nil || len(lines) != 2 || d.calls != 3 {
		t.Fatalf("fresh measurement: lines=%d err=%v dials=%d", len(lines), err, d.calls)
	}
}

func TestRowSourceStats_HappyPath(t *testing.T) {
	f := newRowStatsFixture(t)
	lines, err := f.run(t, nil)
	if err != nil || len(lines) != 2 {
		t.Fatalf("lines %v, err %v", lines, err)
	}
	if lines[0].ParentID != -1 || lines[1].ParentID != 0 || lines[1].ObjectName != "T_IDX" || lines[1].LastOutputRows != 10 || lines[1].LastStarts != 1 {
		t.Errorf("lines scanned wrong: %+v", lines)
	}
	if got := FindPlanLines(lines, "t_idx"); len(got) != 1 || got[0].ID != 1 {
		t.Errorf("FindPlanLines: %+v", got)
	}
	// The user is read and the session tagged before fn; nothing else runs on
	// the pinned connection after it.
	stmts := f.dbc.statements(1)
	if len(stmts) != 3 || !strings.Contains(stmts[0], "SESSION_USER") || !strings.Contains(stmts[1], "SET_IDENTIFIER") ||
		!strings.Contains(stmts[2], "STATISTICS_LEVEL = ALL") {
		t.Errorf("session statements: %q", stmts)
	}
	if strings.Join(f.log, ",") != "admin,fn,admin,admin,admin,admin" {
		t.Errorf("order %v", f.log)
	}
	if got := strings.Join(f.dbc.eventLog(), ","); got != "begin,rollback,close" {
		t.Errorf("session events %s, want begin,rollback,close", got)
	}
	id, _ := f.admin.args[sessionQuery(f)][1].(string)
	if len(id) != 32 {
		t.Errorf("identifier %q is not 32 hex characters", id)
	}
	if f.dbc.dials() != 1 {
		t.Fatalf("dials %d", f.dbc.dials())
	}
	// The connection was discarded: the next one is a new session.
	c, err := f.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if f.dbc.dials() != 2 {
		t.Errorf("the measured connection went back to the pool (%d dials)", f.dbc.dials())
	}
}

func sessionQuery(f *rowStatsFixture) string {
	for q := range f.admin.args {
		if strings.Contains(q, sessionFrag) {
			return q
		}
	}
	return ""
}

func TestRowSourceStats_FailsClosed(t *testing.T) {
	same := []driver.Value{int64(1), "abc123", int64(0), nil, "AMTEST_O"}
	for name, tc := range map[string]struct {
		set  func(f *rowStatsFixture)
		want string
	}{
		"no session row":   {func(f *rowStatsFixture) { f.after = nil }, "0 GV$SESSION rows"},
		"two session rows": {func(f *rowStatsFixture) { f.after = [][]driver.Value{same, same} }, "2 GV$SESSION rows"},
		"NULL prev_sql_id": {func(f *rowStatsFixture) { f.after = [][]driver.Value{{int64(1), nil, nil, nil, "AMTEST_O"}} }, "PREV_SQL_ID is NULL"},
		"fn ran nothing": {func(f *rowStatsFixture) {
			f.after = [][]driver.Value{{int64(1), "setup", int64(0), nil, "AMTEST_O"}}
		}, "fn ran no statement"},
		"same sql_id still open": {func(f *rowStatsFixture) {
			f.after = [][]driver.Value{{int64(1), "abc123", int64(0), "abc123", "AMTEST_O"}}
		}, "still executing"},
		"session still executing": {func(f *rowStatsFixture) {
			f.after = [][]driver.Value{{int64(1), "abc123", int64(0), "other", "AMTEST_O"}}
		}, "still executing"},
		"wrong parsing schema": {func(f *rowStatsFixture) { f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "SOMEONE", nil}} }, "parsed by schema"},
		"two cursor rows": {func(f *rowStatsFixture) {
			f.admin.rows[sqlFrag] = append(f.admin.rows[sqlFrag], f.admin.rows[sqlFrag][0])
			f.admin.onRecord = func(q string) {
				if strings.Contains(q, "LEFT JOIN gv$sql") {
					t.Error("unexpected diagnostic on duplicate rows")
				}
			}
		}, "2 GV$SQL rows"},
		"no plan lines": {func(f *rowStatsFixture) { f.admin.rows[planFrag] = nil }, "no plan lines"},
		"all NULL statistics": {func(f *rowStatsFixture) {
			f.admin.rows[planFrag] = [][]driver.Value{planRow(0, nil, "SELECT STATEMENT", nil, nil, nil)}
		}, "carry no statistics"},
		"NULL rows, starts set": {func(f *rowStatsFixture) {
			f.admin.rows[planFrag] = [][]driver.Value{
				planRow(0, nil, "SELECT STATEMENT", nil, int64(1), int64(1)),
				planRow(1, int64(0), "INDEX", "T_IDX", int64(1), nil),
			}
		}, "line 1 INDEX"},
		"one NULL statistic": {func(f *rowStatsFixture) {
			f.admin.rows[planFrag] = [][]driver.Value{
				planRow(0, nil, "SELECT STATEMENT", nil, int64(1), int64(1)),
				planRow(1, int64(0), "INDEX", "T_IDX", nil, nil),
			}
		}, "carry no statistics"},
	} {
		f := newRowStatsFixture(t)
		tc.set(f)
		lines, err := f.run(t, nil)
		if err == nil || lines != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: lines %v, err %v, want an error holding %q", name, lines, err, tc.want)
		}
	}
}

// A child that reappears during the diagnostic is no substitute for the
// failed lookup. Do not read the plan again or advance the freshness guard.
func TestRowSourceStats_MissingCursor(t *testing.T) {
	const diag = "LEFT JOIN gv$sql"
	for _, tc := range []struct {
		phase   string
		miss    int
		rows    [][]driver.Value
		failure error
		want    []string
	}{
		{"before plan", 1, [][]driver.Value{{int64(2), nil, nil, nil, nil, nil, nil, nil, nil}}, nil, []string{"admin_inst_id=2", "children=none"}},
		{"after plan", 2, [][]driver.Value{
			{int64(2), int64(1), int64(0), int64(9), int64(5), int64(2), "VALID", "N", "AMTEST_O"},
			{int64(2), int64(3), int64(4), int64(7), int64(3), int64(0), "INVALID", "Y", "private-marker"},
		}, nil, []string{
			"admin_inst_id=2",
			"inst_id=1 child_number=0 executions=9 loads=5 invalidations=2 object_status=VALID is_obsolete=N schema_match=true",
			"inst_id=3 child_number=4 executions=7 loads=3 invalidations=0 object_status=INVALID is_obsolete=Y schema_match=false",
		}},
		{"diagnostic error", 1, nil, errors.New("private-marker"), []string{"diagnostic unavailable"}},
		{"interrupted", 1, nil, context.Canceled, []string{"diagnostic unavailable: canceled"}},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			f := newRowStatsFixture(t)
			f.admin.rows[diag] = tc.rows
			if tc.failure != nil {
				f.admin.failOn[diag] = []error{tc.failure}
			}
			lookups, plans, diagnostics := 0, 0, 0
			f.admin.onRecord = func(q string) {
				switch {
				case strings.Contains(q, sqlFrag):
					lookups++
					if lookups == tc.miss {
						f.admin.rows[sqlFrag] = nil
					}
				case strings.Contains(q, planFrag):
					plans++
				case strings.Contains(q, diag):
					diagnostics++
					if strings.Contains(q, "abc123") || strings.Contains(strings.ToUpper(q), "SQL_TEXT") || strings.Contains(strings.ToUpper(q), "BIND_DATA") {
						t.Error("unsafe diagnostic query")
					}
				}
			}
			lines, err := f.run(t, nil)
			if err == nil || len(lines) > 0 || len(rowStatsSeen) != 0 {
				t.Fatal("missing cursor produced statistics")
			}
			phase := "before plan"
			if tc.miss == 2 {
				phase = "after plan"
			}
			got := DescribeError("measure", err).Error()
			for _, want := range append(tc.want, phase, "0 GV$SQL rows", "inst_id=1 prev_sql_id=abc123 prev_child_number=0") {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in diagnostic", want)
				}
			}
			if strings.Contains(got, "private-marker") {
				t.Error("diagnostic exposed driver or schema text")
			}
			if lookups != tc.miss || plans != tc.miss-1 || diagnostics != 1 || len(f.log) != 1 || len(f.dbc.statements(1)) != 3 {
				t.Errorf("lookups=%d plans=%d diagnostics=%d, expected one failed lookup and no retries", lookups, plans, diagnostics)
			}
		})
	}
}

// Bound the diagnostic even when a SQL id has many child cursors.
// Scanner and driver values outside the metadata vocabulary stay private.
func TestRowSourceStats_CursorDiagnosticLimits(t *testing.T) {
	f := newRowStatsFixture(t)
	f.after[0][1] = "private-marker!"
	f.admin.rows[sqlFrag] = nil
	const diag = "LEFT JOIN gv$sql"
	for range 6 {
		f.admin.rows[diag] = append(f.admin.rows[diag], []driver.Value{int64(2), int64(1), int64(0), nil, nil, nil, "private-marker", "private-marker", nil})
	}
	_, err := f.run(t, nil)
	if err == nil {
		t.Fatal("accepted missing cursor")
	}
	got := err.Error()
	if strings.Contains(got, "private-marker") || strings.Count(got, "executions=? loads=? invalidations=? object_status=? is_obsolete=?") != 4 || !strings.HasSuffix(got, ", more") {
		t.Fatal("missing or unsafe bounded cursor diagnostic")
	}
}

// A canceled diagnostic must not invalidate the admin's checked session.
func TestRowSourceStats_CanceledDiagnostic(t *testing.T) {
	f := newRowStatsFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a := f.env.Admin().(*oraAdmin)
	_ = a.cursorDiagnostic(ctx, sessionRow{})
	if !a.p.checked {
		t.Fatal("diagnostic dropped a healthy admin session")
	}
}

// Another execution of the cursor while the plan is read is an error.
func TestRowSourceStats_ExecutionsChanged(t *testing.T) {
	f := newRowStatsFixture(t)
	n := 0
	f.admin.onRecord = func(q string) {
		if strings.Contains(q, sqlFrag) {
			n++
			f.admin.rows[sqlFrag] = [][]driver.Value{{int64(n), "AMTEST_O", nil}}
		}
	}
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "ran again") {
		t.Errorf("err %v", err)
	}
}

// The same cursor measured again needs a higher executions count than at its
// last measurement.
func TestRowSourceStats_Freshness(t *testing.T) {
	f := newRowStatsFixture(t)
	setExecs := func(n int64) { f.admin.rows[sqlFrag] = [][]driver.Value{{n, "AMTEST_O", nil}} }
	setExecs(1)
	if _, err := f.run(t, nil); err != nil {
		t.Fatal(err)
	}
	f.after = [][]driver.Value{{int64(1), "abc123", int64(0), nil, "AMTEST_O"}}
	f.admin.rows[sessionFrag] = [][]driver.Value{{int64(1), "setup", int64(0), nil, "AMTEST_O"}}
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "not above 1") {
		t.Errorf("a cursor not run again passed: %v", err)
	}
	f.admin.rows[sessionFrag] = [][]driver.Value{{int64(1), "setup", int64(0), nil, "AMTEST_O"}}
	setExecs(2)
	if _, err := f.run(t, nil); err != nil {
		t.Errorf("a cursor run again failed: %v", err)
	}
}

func TestRowSourceStats_WrongEngine(t *testing.T) {
	f := newRowStatsFixture(t)
	f.env.Engine = dialect.Postgres
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "Oracle only") {
		t.Errorf("err %v", err)
	}
	if f.dbc.dials() != 0 {
		t.Error("a connection was taken on the wrong engine")
	}
}

func TestRowSourceStats_GrantMissing(t *testing.T) {
	for _, frag := range []string{planFrag, sqlFrag} {
		f := newRowStatsFixture(t)
		f.admin.failOn[frag] = []error{network.NewOracleError(942)}
		_, err := f.run(t, nil)
		if err == nil || !strings.Contains(err.Error(), "ORA-00942") || !strings.Contains(err.Error(), "bash scripts/provision-test-adb.sh again") {
			t.Errorf("%s: err %v", frag, err)
		}
	}
}

// The transaction is rolled back exactly once, after fn and the reads, and
// before the session closes, on every path.
func TestRowSourceStats_RollbackOnEveryPath(t *testing.T) {
	boom := errors.New("fn failed")
	for name, tc := range map[string]struct {
		set       func(f *rowStatsFixture)
		fnErr     error
		panics    bool
		wantAdmin bool // the admin read after fn
	}{
		"success":    {func(*rowStatsFixture) {}, nil, false, true},
		"fn error":   {func(*rowStatsFixture) {}, boom, false, false},
		"read error": {func(f *rowStatsFixture) { f.after = nil }, nil, false, true},
		"panic":      {func(*rowStatsFixture) {}, nil, true, false},
	} {
		f := newRowStatsFixture(t)
		tc.set(f)
		var err error
		func() {
			defer func() {
				if (recover() != nil) != tc.panics {
					t.Errorf("%s: panic propagation wrong", name)
				}
			}()
			_, err = f.env.RowSourceStats(t.Context(), f.db, func(context.Context, *sql.Tx) error {
				if tc.panics {
					panic("boom")
				}
				f.admin.rows[sessionFrag] = f.after
				return tc.fnErr
			})
		}()
		if tc.fnErr != nil && !errors.Is(err, tc.fnErr) {
			t.Errorf("%s: err %v does not wrap fn's", name, err)
		}
		if got := strings.Join(f.dbc.eventLog(), ","); got != "begin,rollback,close" {
			t.Errorf("%s: session events %s, want begin,rollback,close", name, got)
		}
		reads := 0
		for _, q := range f.admin.all() {
			if strings.Contains(q, "gv$session") {
				reads++
			}
		}
		if want := map[bool]int{true: 2, false: 1}[tc.wantAdmin]; reads != want {
			t.Errorf("%s: %d session reads, want %d", name, reads, want)
		}
	}
}

func TestFindPlanLines(t *testing.T) {
	lines := []PlanLine{{ID: 0}, {ID: 1, ObjectName: "T_IDX"}, {ID: 2, ObjectName: "T"}, {ID: 3, ObjectName: "t_idx"}}
	if got := FindPlanLines(lines, "t_Idx"); len(got) != 2 || got[0].ID != 1 || got[1].ID != 3 {
		t.Errorf("got %+v", got)
	}
}

// adaptiveXML is OTHER_XML of a resolved adaptive plan as the database writes
// it (the parts the helper reads, with the usual neighbors): the hash join
// (2), the statistics collector (4) and the full scan of b (7) are the
// inactive alternative.
const adaptiveXML = `<other_xml><info type="db_version">19.0.0.0</info><info type="parse_schema"><![CDATA["AMTEST_O"]]></info>` +
	`<info type="plan_hash_full">1234567890</info><info type="adaptive_plan">yes</info>` +
	`<outline_data><hint><![CDATA[IGNORE_OPTIM_EMBEDDED_HINTS]]></hint></outline_data>` +
	`<display_map>` +
	`<row op="1" dis="1" par="0" prt="0" dep="1" skp="0"/>` +
	`<row op="2" dis="2" par="1" prt="0" dep="2" skp="1"/>` +
	`<row op="3" dis="2" par="1" prt="0" dep="2" skp="0"/>` +
	`<row op="4" dis="3" par="2" prt="0" dep="3" skp="1"/>` +
	`<row op="5" dis="3" par="2" prt="0" dep="3" skp="0"/>` +
	`<row op="6" dis="3" par="2" prt="0" dep="3" skp="0"/>` +
	`<row op="7" dis="3" par="1" prt="0" dep="2" skp="1"/>` +
	`</display_map></other_xml>`

// adaptiveRaw is the plan's lines as the view lists them, inactive ones with
// NULL or 0 counters.
func adaptiveRaw() []rawLine {
	mk := func(id, parent int, op string, nul bool, n int64) rawLine {
		return rawLine{PlanLine: PlanLine{ID: id, ParentID: parent, Operation: op, LastStarts: n, LastOutputRows: n, LastCRBufferGets: n},
			startsNull: nul, rowsNull: nul, getsNull: nul}
	}
	return []rawLine{
		mk(0, -1, "SELECT STATEMENT", false, 1), mk(1, 0, "SORT", false, 1),
		mk(2, 1, "HASH JOIN", true, 0), mk(3, 2, "NESTED LOOPS", false, 1),
		mk(4, 3, "STATISTICS COLLECTOR", true, 0), mk(5, 4, "TABLE ACCESS", false, 7),
		mk(6, 3, "INDEX", false, 7), mk(7, 2, "TABLE ACCESS", false, 0),
	}
}

func TestKeepActive_Adaptive(t *testing.T) {
	lines, incomplete, err := keepActive(adaptiveRaw(), true, []string{"<other_xml><info/></other_xml>", adaptiveXML})
	if err != nil || len(incomplete) != 0 {
		t.Fatalf("err %v, incomplete %v", err, incomplete)
	}
	got := map[int]int{}
	for _, l := range lines {
		got[l.ID] = l.ParentID
		if l.Operation == "STATISTICS COLLECTOR" || l.Operation == "HASH JOIN" {
			t.Errorf("a skipped line was returned: %+v", l)
		}
	}
	want := map[int]int{0: -1, 1: 0, 3: 1, 5: 3, 6: 3}
	if len(got) != len(want) {
		t.Fatalf("lines %v, want parents %v", got, want)
	}
	for id, p := range want {
		if pp, ok := got[id]; !ok || pp != p {
			t.Errorf("line %d: parent %d (present %v), want %d", id, pp, ok, p)
		}
	}
	// Not adaptive: every line is kept and a NULL counter is incomplete.
	_, incomplete, err = keepActive(adaptiveRaw(), false, nil)
	if err != nil || len(incomplete) != 2 {
		t.Errorf("not adaptive: err %v, incomplete %v", err, incomplete)
	}
}

func TestKeepActive_FailsClosed(t *testing.T) {
	for name, x := range map[string][]string{
		"no OTHER_XML":   nil,
		"no display map": {`<other_xml><info type="db_version">19.0.0.0</info></other_xml>`},
		"malformed":      {`<other_xml><display_map><row op="1" skp="1"></other_xml>`},
		"two maps":       {adaptiveXML, adaptiveXML},
		"bad skp":        {`<other_xml><display_map><row op="1" skp="2"/></display_map></other_xml>`},
		"unknown op":     {`<other_xml><display_map><row op="99" skp="1"/></display_map></other_xml>`},
	} {
		if lines, _, err := keepActive(adaptiveRaw(), true, x); err == nil || lines != nil {
			t.Errorf("%s: lines %v, err %v", name, lines, err)
		}
	}
}

// Through the reader: an unresolved adaptive plan is not ready, and a
// resolved one is filtered by the XML on the plan's lines.
func TestRowSourceStats_AdaptivePlans(t *testing.T) {
	f := newRowStatsFixture(t)
	f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", "N"}}
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "never resolved") {
		t.Errorf("N: %v", err)
	}
	f = newRowStatsFixture(t)
	f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", "Y"}}
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "OTHER_XML") {
		t.Errorf("Y without XML: %v", err)
	}
	f = newRowStatsFixture(t)
	f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", "Y"}}
	rows := [][]driver.Value{}
	for _, l := range adaptiveRaw() {
		r := planRow(int64(l.ID), int64(l.ParentID), l.Operation, nil, int64(1), int64(1))
		if l.startsNull {
			r[8], r[9], r[10] = nil, nil, nil
		}
		if l.ID == 1 {
			r[11] = adaptiveXML
		}
		if l.ID == 0 {
			r[1] = nil
		}
		rows = append(rows, r)
	}
	f.admin.rows[planFrag] = rows
	lines, err := f.run(t, nil)
	if err != nil || len(lines) != 5 {
		t.Errorf("Y with XML: %d lines, err %v", len(lines), err)
	}
}

// The harness admin can read other sessions' cursors, so no non-test file of
// the package may select the statement text columns of the SQL views.
func TestNoSQLTextColumns(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob: %v, %d files", err, len(files))
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f) //nolint:gosec // a glob of this directory
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(b))
		for _, bad := range []string{"sql_text", "sql_fulltext"} {
			if strings.Contains(low, bad) {
				t.Errorf("%s names %s: the harness must never read other sessions' SQL text", f, bad)
			}
		}
	}
}

// A parent that is not in the plan is an error, not a re-parent to line 0.
func TestKeepActive_MissingParent(t *testing.T) {
	raw := adaptiveRaw()
	raw[6].ParentID = 42
	if lines, _, err := keepActive(raw, true, []string{adaptiveXML}); err == nil || lines != nil {
		t.Errorf("lines %v, err %v", lines, err)
	}
}

// An unrecognized IS_RESOLVED_ADAPTIVE_PLAN value is an error.
func TestRowSourceStats_UnknownAdaptiveValue(t *testing.T) {
	f := newRowStatsFixture(t)
	f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", "X"}}
	if _, err := f.run(t, nil); err == nil || !strings.Contains(err.Error(), "unrecognized IS_RESOLVED_ADAPTIVE_PLAN") {
		t.Errorf("err %v", err)
	}
}
