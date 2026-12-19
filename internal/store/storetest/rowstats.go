package storetest

import (
	"context"
	"crypto/md5" //nolint:gosec // Oracle SQL identifiers, never credentials.
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// PlanLine is one line of a statement's plan with the counters of its last
// execution (V$SQL_PLAN_STATISTICS_ALL). ID is the plan line's own id: for a
// resolved adaptive plan the inactive lines are dropped, so ids can have gaps,
// and ParentID is the nearest kept ancestor (-1 on the root line). A NULL
// object column or predicate is "". The helper fails unless every kept line
// has LAST_STARTS, LAST_OUTPUT_ROWS and LAST_CR_BUFFER_GETS, so the counters
// are present.
//
// The predicates show binds as placeholders, never values, but they can carry
// literals written in the measured statement's text: callers must not log or
// print them.
type PlanLine struct {
	ID, ParentID                                 int
	Operation, Options, ObjectOwner, ObjectName  string
	AccessPredicates, FilterPredicates           string
	LastStarts, LastOutputRows, LastCRBufferGets int64
}

// FindPlanLines returns the lines whose object is objectName, compared
// without regard to case.
func FindPlanLines(lines []PlanLine, objectName string) []PlanLine {
	var out []PlanLine
	for _, l := range lines {
		if strings.EqualFold(l.ObjectName, objectName) {
			out = append(out, l)
		}
	}
	return out
}

// The statistics read is retried 20 times, 100 ms apart (at most 2 seconds);
// the pause is a variable so a test can shorten it.
const rowStatsAttempts = 20

var rowStatsPause = 100 * time.Millisecond

// cursorKey names one child cursor.
type cursorKey struct {
	inst  int64
	sqlID string
	child int64
}

// rowStatsMu serializes calls, so two calls in this process never overlap,
// and guards rowStatsSeen: the GV$SQL executions value at the last
// measurement of each cursor.
//
// The cursor is the session's own: a session at STATISTICS_LEVEL = ALL gets a
// child cursor that sessions at TYPICAL (the pool's) never share, so earlier
// executions by ordinary pool sessions neither count nor matter. Measuring
// one text more than once is supported: a cursor that already ran holds LAST_*
// from its earlier execution, so a measurement requires the executions count
// to be stable across the plan read and strictly greater than at the last
// measurement of that cursor (a cursor that aged out and was parsed again
// restarts its count and fails closed). The self-test proves the same text
// measured with different bind limits reads each execution's own counters.
//
// shortcut: not covered is another process measuring identical text in the
// same schema at STATISTICS_LEVEL = ALL at the same time, which per-run
// schemas rule out; upgrade if suites ever share an owner.
var (
	rowStatsMu   sync.Mutex
	rowStatsSeen = map[cursorKey]int64{}
)

// rowStatsTrace is what a call saw, for a test to log: ids and names only,
// never SQL text or predicates.
type rowStatsTrace struct {
	Before, After sessionRow
	Executions    int64
	ParsingSchema string
	Adaptive      string    // IS_RESOLVED_ADAPTIVE_PLAN as last read ("" is NULL)
	Raw           []rawLine // every plan line of the last read, before filtering
}

// RowSourceStats runs fn on one pinned connection of db and returns the actual
// row-source statistics of the last statement fn ran on its transaction.
// Oracle only: on Postgres use EXPLAIN (ANALYZE).
//
// The helper owns the transaction: it begins one on the connection, passes it
// to fn, and always rolls it back, so DML that fn measures never leaves rows
// behind. fn must not commit or roll back tx, and must run its statements on
// tx (never on db: on a full pool a second connection blocks until the
// context ends). The last statement fn runs on tx is the one measured; its
// rows are fetched to the end and closed. fn gets the caller's ctx for its
// statements; the transaction itself runs under a context that never ends
// (go-ora's rollback under a canceled context races a break, after which a
// clean logoff can commit). fn's error is
// returned wrapped.
//
// The rollback runs after the statistics are read (a ROLLBACK replaces the
// session's previous statement), on every path including a panic in fn, and
// before the connection is discarded, so STATISTICS_LEVEL and the identifier
// never return to the pool. A rollback error is joined into the result.
//
// The helper tags the session with a random identifier, reads its user, and
// sets STATISTICS_LEVEL=ALL before fn; those statements precede fn's, so the
// session's PREV_SQL_ID after fn is fn's last statement, and nothing runs on
// the connection between fn's return and the read. The session's last cursor
// is read before fn too, so a fn that ran no statement is an error, as is a
// session still executing after fn returns. The read goes through the harness
// admin, which needs the GV_$SQL grants (the setup tool issues them).
func (env *Env) RowSourceStats(ctx context.Context, db *sql.DB, fn func(ctx context.Context, tx *sql.Tx) error) ([]PlanLine, error) {
	lines, _, err := env.rowSourceStats(ctx, db, fn)
	return lines, err
}

func (env *Env) rowSourceStats(ctx context.Context, db *sql.DB, fn func(ctx context.Context, tx *sql.Tx) error) (lines []PlanLine, trace rowStatsTrace, err error) {
	return env.measureRows(ctx, db, "", func(ctx context.Context, tx *sql.Tx, _ string) error { return fn(ctx, tx) })
}

// TaggedRowSourceStats measures a single statement after an explicit stats
// refresh. A fresh parent cursor keeps invalidation of earlier executions
// from changing the child whose plan we inspect. fn must execute the supplied
// text exactly once and close every row before returning. As in RowSourceStats,
// fn runs once under rollback, even if the cursor disappears.
func (env *Env) TaggedRowSourceStats(ctx context.Context, db *sql.DB, statement string, fn func(context.Context, *sql.Tx, string) error) ([]PlanLine, error) {
	q := strings.TrimSpace(statement)
	if q == "" || strings.HasSuffix(q, ";") || strings.Contains(q[strings.LastIndexByte(q, '\n')+1:], "--") {
		return nil, errors.New("storetest: expected a statement without a terminator or trailing line comment")
	}
	lines, _, err := env.measureRows(ctx, db, statement, fn)
	return lines, err
}

// oracleSQLID reproduces Oracle's cursor identifier for the bytes sent by
// go-ora. The database's format requires MD5, two little-endian words and
// a database-specific alphabet. Only the ID is compared, never SQL text.
func oracleSQLID(q string) string {
	h := md5.Sum([]byte(q + "\x00")) //nolint:gosec // Oracle identifier format only.
	n := uint64(binary.LittleEndian.Uint32(h[8:12]))<<32 | uint64(binary.LittleEndian.Uint32(h[12:]))
	const alphabet = "0123456789abcdfghjkmnpqrstuvwxyz"
	var id [13]byte
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = alphabet[n&31]
		n >>= 5
	}
	return string(id[:])
}

func (env *Env) measureRows(ctx context.Context, db *sql.DB, statement string, fn func(context.Context, *sql.Tx, string) error) (lines []PlanLine, trace rowStatsTrace, err error) {
	if env.Engine != dialect.Oracle {
		return nil, trace, errors.New("storetest: row-source statistics are read on Oracle only (use EXPLAIN (ANALYZE) on Postgres)")
	}
	a, ok := env.Admin().(*oraAdmin)
	if !ok {
		return nil, trace, errors.New("storetest: row-source statistics need the Oracle test admin")
	}
	rowStatsMu.Lock()
	defer rowStatsMu.Unlock()
	// A previous lock waiter's final poll can time out and drop the
	// shared admin session. Recover only before the measurement starts.
	// A failure during the measurement still stands, with no replay.
	a.p.mu.Lock()
	checked := a.p.checked
	a.p.mu.Unlock()
	if !checked {
		if err := a.CheckIdentity(ctx); err != nil {
			return nil, trace, rowStatsError("recheck the admin session", err)
		}
	}
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, trace, DescribeError("storetest: row-source statistics: take a connection", err)
	}
	// Deferred first, so it runs last: after the rollback.
	defer discardConn(c)

	var idb [16]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return nil, trace, fmt.Errorf("storetest: row-source statistics: random identifier: %w", err)
	}
	id := hex.EncodeToString(idb[:])
	var user string
	if err := c.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','SESSION_USER') FROM dual").Scan(&user); err != nil {
		return nil, trace, DescribeError("storetest: row-source statistics: read the session user", err)
	}
	user = strings.ToUpper(user)
	if _, err := c.ExecContext(ctx, "BEGIN DBMS_SESSION.SET_IDENTIFIER(:1); END;", id); err != nil {
		return nil, trace, DescribeError("storetest: row-source statistics: tag the session", err)
	}
	if _, err := c.ExecContext(ctx, "ALTER SESSION SET STATISTICS_LEVEL = ALL"); err != nil {
		return nil, trace, DescribeError("storetest: row-source statistics: ALTER SESSION SET STATISTICS_LEVEL = ALL was refused", err)
	}
	if statement != "" {
		if _, err := c.ExecContext(ctx, "ALTER SESSION SET CURSOR_SHARING = EXACT"); err != nil {
			return nil, trace, DescribeError("storetest: set exact cursor sharing", err)
		}
	}
	// The transaction's context carries no cancellation and no deadline:
	// database/sql rolls a transaction back when its context ends, which is
	// the race with go-ora's own rollback. fn's statements are bounded by the
	// caller's ctx. shortcut: a rollback on a half-open connection waits on
	// the driver's or kernel's timeouts, which a test helper accepts; upgrade
	// if a run ever hangs there.
	tx, err := c.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return nil, trace, DescribeError("storetest: row-source statistics: begin", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil {
			lines, err = nil, errors.Join(err, DescribeError("storetest: row-source statistics: rollback", rerr))
		}
	}()
	// The first tagged measurement in this run checks the identifier
	// calculation against the probe reported by the same session.
	var probe, expected string
	if statement != "" {
		tag := " /* rs:" + id + " */"
		if !env.sqlIDChecked {
			probe = "SELECT 1 FROM dual /* rs:" + id + "-probe */"
			var n int
			if err := tx.QueryRowContext(ctx, probe).Scan(&n); err != nil {
				return nil, trace, DescribeError("storetest: SQL ID probe", err)
			}
		}
		statement += tag
		expected = oracleSQLID(statement)
	}
	if trace.Before, err = a.readSession(ctx, user, id); err != nil {
		return nil, trace, err
	}
	if probe != "" {
		if trace.Before.prevNull || trace.Before.current.Valid || trace.Before.prevSQL != oracleSQLID(probe) {
			return nil, trace, trace.Before.mismatch("probe", oracleSQLID(probe))
		}
		env.sqlIDChecked = true
	}
	if err := fn(ctx, tx, statement); err != nil {
		return nil, trace, fmt.Errorf("storetest: row-source statistics: fn: %w", err)
	}
	lines, err = a.readRowSource(ctx, user, id, expected, &trace)
	return lines, trace, err
}

// sessionRow is the tagged session's row in GV$SESSION.
type sessionRow struct {
	inst, prevChild int64
	prevSQL         string
	prevNull        bool
	current         sql.NullString // SQL_ID: non-NULL while the session executes
	schema          string         // SCHEMANAME: the current schema (the owner for a runtime session)
}

func (r sessionRow) mismatch(phase, expected string) error {
	return &describedError{text: fmt.Sprintf("storetest: %s: SQL ID or session mismatch (inst_id=%d expected=%s prev_sql_id=%s)", phase, r.inst, expected, r.cursorID())}
}

func (r sessionRow) cursorID() string {
	if !cursorID.MatchString(r.prevSQL) {
		return "?"
	}
	return r.prevSQL
}

// readSession reads the one GV$SESSION row of the user's tagged session.
func (a *oraAdmin) readSession(ctx context.Context, user, id string) (sessionRow, error) {
	var row sessionRow
	rows := 0
	err := a.admin(ctx, "SELECT inst_id, prev_sql_id, prev_child_number, sql_id, schemaname FROM gv$session WHERE username = :1 AND client_identifier = :2",
		func(r *sql.Rows) error {
			rows++
			var sid, schema sql.NullString
			var inst, child sql.NullInt64
			if err := r.Scan(&inst, &sid, &child, &row.current, &schema); err != nil {
				return err
			}
			row.inst, row.prevSQL, row.prevChild, row.schema = inst.Int64, sid.String, child.Int64, schema.String
			row.prevNull = !sid.Valid || !inst.Valid || !child.Valid
			return nil
		}, user, id)
	if err != nil {
		return sessionRow{}, rowStatsError("read the session's last cursor", err)
	}
	if rows != 1 {
		return sessionRow{}, fmt.Errorf("storetest: row-source statistics: %d GV$SESSION rows for user %s with the tag, want 1", rows, user)
	}
	return row, nil
}

// cursorInfo is a child cursor's row in GV$SQL.
type cursorInfo struct {
	execs    int64
	schema   string
	adaptive sql.NullString // IS_RESOLVED_ADAPTIVE_PLAN: NULL, 'N' or 'Y'
}

var cursorID = regexp.MustCompile(`^[a-z0-9]{1,13}$`)

// cursorInfo reads the child cursor's execution count, parsing schema and
// adaptive-plan state from GV$SQL.
func (a *oraAdmin) cursorInfo(ctx context.Context, r sessionRow, phase string, tagged bool) (info cursorInfo, err error) {
	q := "SELECT executions, parsing_schema_name, is_resolved_adaptive_plan FROM gv$sql WHERE inst_id = :1 AND sql_id = :2 AND child_number = :3"
	args := []any{r.inst, r.prevSQL, r.prevChild}
	if tagged {
		// Inspect every child of the nonce parent. A sibling makes the
		// result ambiguous even if one child matches PREV_CHILD_NUMBER.
		q = "SELECT executions, parsing_schema_name, is_resolved_adaptive_plan, child_number, object_status FROM gv$sql WHERE inst_id = :1 AND sql_id = :2"
		args = args[:2]
	}
	rows := 0
	var child sql.NullInt64
	var status sql.NullString
	err = a.admin(ctx, q, func(rs *sql.Rows) error {
		rows++
		var e sql.NullInt64
		var sc sql.NullString
		cols := []any{&e, &sc, &info.adaptive}
		if tagged {
			cols = append(cols, &child, &status)
		}
		if err := rs.Scan(cols...); err != nil {
			return err
		}
		info.execs, info.schema = e.Int64, sc.String
		return nil
	}, args...)
	if err == nil && rows == 1 {
		if tagged && (!child.Valid || child.Int64 != r.prevChild || status.String != "VALID" || info.execs != 1 || info.schema == "" || info.schema != r.schema) {
			return cursorInfo{}, fmt.Errorf("storetest: %s: tagged cursor is not the expected single valid execution", phase)
		}
		return info, nil
	}
	id := r.cursorID()
	if err != nil {
		return cursorInfo{}, rowStatsError(phase+": read the cursor of sql_id "+id, err)
	}
	msg := fmt.Sprintf("storetest: row-source statistics: %s: %d GV$SQL rows, want 1 (inst_id=%d prev_sql_id=%s prev_child_number=%d)", phase, rows, r.inst, id, r.prevChild)
	if rows == 0 {
		// shortcut: no retry on a lost child. Add one if it recurs with tagged statements.
		msg += " " + a.cursorDiagnostic(ctx, r)
	}
	return cursorInfo{}, &describedError{text: msg}
}

// cursorDiagnostic is a later observation, never a replacement for the
// failed lookup. Show the requested child first if it reappears, then
// siblings on its instance before rows elsewhere can fill the sample.
// The outer join retains the admin instance even without a visible child.
// A schema mismatch can suggest a recursive cursor. Report only the
// comparison, never names, SQL text or bind data.
func (a *oraAdmin) cursorDiagnostic(ctx context.Context, r sessionRow) string {
	// Starting a canceled query would discard the pinned admin session.
	if err := ctx.Err(); err != nil {
		return DescribeError("diagnostic unavailable", err).Error()
	}
	const q = `SELECT SYS_CONTEXT('USERENV','INSTANCE'), s.inst_id, s.child_number,
       s.executions, s.loads, s.invalidations, s.object_status, s.is_obsolete, s.parsing_schema_name
  FROM dual LEFT JOIN gv$sql s ON s.sql_id = :1
 ORDER BY CASE WHEN s.inst_id = :2
               THEN CASE WHEN s.child_number = :3 THEN 0 ELSE 1 END
               ELSE 2 END, s.inst_id, s.child_number, s.child_address
 FETCH FIRST 5 ROWS ONLY`
	var admin int64
	var children []string
	err := a.admin(ctx, q, func(row *sql.Rows) error {
		var inst, child, execs, loads, invalidations sql.NullInt64
		var status, obsolete, schema sql.NullString
		if err := row.Scan(&admin, &inst, &child, &execs, &loads, &invalidations, &status, &obsolete, &schema); err != nil {
			return err
		}
		if !inst.Valid || len(children) > 4 {
			return nil
		}
		if len(children) == 4 {
			children = append(children, "more")
			return nil
		}
		switch status.String {
		case "VALID", "VALID_AUTH_ERROR", "VALID_COMPILE_ERROR", "VALID_UNAUTH", "INVALID_UNAUTH", "INVALID":
		default:
			status.String = "?"
		}
		if obsolete.String != "Y" && obsolete.String != "N" {
			obsolete.String = "?"
		}
		number := func(n sql.NullInt64) string {
			if !n.Valid {
				return "?"
			}
			return strconv.FormatInt(n.Int64, 10)
		}
		match := "?"
		if schema.Valid {
			match = strconv.FormatBool(schema.String == r.schema)
		}
		children = append(children, fmt.Sprintf("inst_id=%d child_number=%s executions=%s loads=%s invalidations=%s object_status=%s is_obsolete=%s schema_match=%s",
			inst.Int64, number(child), number(execs), number(loads), number(invalidations), status.String, obsolete.String, match))
		return nil
	}, r.prevSQL, r.inst, r.prevChild)
	if err != nil {
		return DescribeError("diagnostic unavailable", err).Error()
	}
	if admin == 0 {
		return "diagnostic unavailable (no admin instance)"
	}
	if len(children) == 0 {
		children = append(children, "none")
	}
	return fmt.Sprintf("admin_inst_id=%d children=%s", admin, strings.Join(children, ", "))
}

// readRowSource checks that fn's last statement is the session's last cursor
// and reads its plan. The caller holds rowStatsMu.
func (a *oraAdmin) readRowSource(ctx context.Context, user, id, expected string, trace *rowStatsTrace) ([]PlanLine, error) {
	before := trace.Before
	after, err := a.readSession(ctx, user, id)
	if err != nil {
		return nil, err
	}
	trace.After = after
	switch {
	case after.prevNull:
		return nil, errors.New("storetest: row-source statistics: the session has no previous statement (PREV_SQL_ID is NULL)")
	// A closed statement leaves SQL_ID NULL, so any value (the previous
	// statement's own id included: fn ran the text twice and left the second
	// cursor open) means a statement is still open.
	case after.current.Valid:
		return nil, fmt.Errorf("storetest: row-source statistics: the session is still executing sql_id %s (fn must fetch and close its rows)", after.current.String)
	case !before.prevNull && before.inst == after.inst && before.prevSQL == after.prevSQL && before.prevChild == after.prevChild:
		return nil, errors.New("storetest: row-source statistics: fn ran no statement on the connection")
	}
	tagged := expected != ""
	if tagged && (after.prevSQL != expected || after.inst != before.inst || after.schema != before.schema) {
		return nil, after.mismatch("measurement", expected)
	}
	sqlID := after.prevSQL
	first, err := a.cursorInfo(ctx, after, "before plan", tagged)
	if err != nil {
		return nil, err
	}
	execs, schema := first.execs, first.schema
	trace.Executions, trace.ParsingSchema = execs, schema
	// The parsing schema is the session's current schema (the owner, for a
	// runtime session), not its login user.
	if schema != after.schema {
		return nil, fmt.Errorf("storetest: row-source statistics: sql_id %s was parsed by schema %s, not the session's schema %s", sqlID, schema, after.schema)
	}
	key := cursorKey{after.inst, sqlID, after.prevChild}
	if seen, ok := rowStatsSeen[key]; !tagged && ok && execs <= seen {
		return nil, fmt.Errorf("storetest: row-source statistics: sql_id %s executions %d, not above %d at its last measurement (its counters would be an earlier execution's)", sqlID, execs, seen)
	}
	var lastErr error
	for range rowStatsAttempts {
		raw, xmls, err := a.readPlan(ctx, after.inst, sqlID, after.prevChild)
		if err != nil {
			return nil, rowStatsError("read the plan of sql_id "+sqlID, err)
		}
		trace.Raw = raw
		// Read after the plan, so an adaptive plan that resolved meanwhile is
		// seen as resolved.
		again, err := a.cursorInfo(ctx, after, "after plan", tagged)
		if err != nil {
			return nil, err
		}
		if again.execs != execs {
			return nil, fmt.Errorf("storetest: row-source statistics: sql_id %s ran again while its plan was read (executions %d, then %d)", sqlID, execs, again.execs)
		}
		trace.Adaptive = again.adaptive.String
		switch {
		case len(raw) == 0:
			lastErr = fmt.Errorf("no plan lines for sql_id %s (the cursor aged out or the view is not readable)", sqlID)
		case again.adaptive.Valid && again.adaptive.String != "N" && again.adaptive.String != "Y":
			return nil, fmt.Errorf("storetest: row-source statistics: sql_id %s: unrecognized IS_RESOLVED_ADAPTIVE_PLAN value (not NULL, N or Y)", sqlID)
		case again.adaptive.Valid && again.adaptive.String == "N":
			lastErr = fmt.Errorf("the adaptive plan of sql_id %s never resolved (the execution may have ended before its statistics collector ran; IS_RESOLVED_ADAPTIVE_PLAN is N)", sqlID)
		default:
			lines, incomplete, err := keepActive(raw, again.adaptive.String == "Y", xmls)
			if err != nil {
				return nil, fmt.Errorf("storetest: row-source statistics: sql_id %s: %w", sqlID, err)
			}
			if len(incomplete) > 0 {
				lastErr = fmt.Errorf("plan lines of sql_id %s carry no statistics (a counter is NULL): %s", sqlID, strings.Join(incomplete, ", "))
				break
			}
			if !tagged {
				rowStatsSeen[key] = execs
			}
			return lines, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("storetest: row-source statistics: %w", ctx.Err())
		case <-time.After(rowStatsPause):
		}
	}
	return nil, fmt.Errorf("storetest: row-source statistics: statistics not visible after %d reads: %w", rowStatsAttempts, lastErr)
}

// admin runs one query on the harness admin's pinned session.
func (a *oraAdmin) admin(ctx context.Context, q string, fn func(*sql.Rows) error, args ...any) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return ErrNotChecked
	}
	return a.p.query(ctx, q, fn, args...)
}

// rawLine is a plan line as read, before the adaptive filter, with which of
// its counters are NULL. skipped is set by keepActive.
type rawLine struct {
	PlanLine
	startsNull, rowsNull, getsNull, skipped bool
}

// readPlan reads one child cursor's plan lines and each non-NULL OTHER_XML
// (a CLOB). OTHER_XML can hold the peeked bind values of the measured
// statement: it is parsed for the display map and never logged, returned or
// put in an error, for the same reason as the predicates.
func (a *oraAdmin) readPlan(ctx context.Context, inst int64, sqlID string, child int64) (lines []rawLine, xmls []string, err error) {
	err = a.admin(ctx, `SELECT id, parent_id, operation, options, object_owner, object_name, access_predicates, filter_predicates,
		last_starts, last_output_rows, last_cr_buffer_gets, other_xml
		FROM gv$sql_plan_statistics_all WHERE inst_id = :1 AND sql_id = :2 AND child_number = :3 ORDER BY id`,
		func(r *sql.Rows) error {
			var id, parent, starts, out, gets sql.NullInt64
			var op, opts, owner, name, access, filter, xml sql.NullString
			if err := r.Scan(&id, &parent, &op, &opts, &owner, &name, &access, &filter, &starts, &out, &gets, &xml); err != nil {
				return err
			}
			l := rawLine{PlanLine: PlanLine{ID: int(id.Int64), ParentID: -1, Operation: op.String, Options: opts.String,
				ObjectOwner: owner.String, ObjectName: name.String, AccessPredicates: access.String, FilterPredicates: filter.String,
				LastStarts: starts.Int64, LastOutputRows: out.Int64, LastCRBufferGets: gets.Int64},
				startsNull: !starts.Valid, rowsNull: !out.Valid, getsNull: !gets.Valid}
			if parent.Valid {
				l.ParentID = int(parent.Int64)
			}
			if xml.Valid {
				xmls = append(xmls, xml.String)
			}
			lines = append(lines, l)
			return nil
		}, inst, sqlID, child)
	return lines, xmls, err
}

// displayMap is the part of OTHER_XML that says which lines of a resolved
// adaptive plan are active.
type displayMap struct {
	Rows []struct {
		Op  int    `xml:"op,attr"`
		Skp string `xml:"skp,attr"`
	} `xml:"display_map>row"`
}

// keepActive returns the plan lines to report and names each kept line (id
// and operation) that lacks a counter. A resolved adaptive plan lists the
// inactive alternatives too, and those lines can carry counters that look
// real (the test database showed starts 1 and rows 300 on skipped join and
// collector lines), so a line is never judged by its counters: the lines
// dropped are the display_map rows with skp="1", and a kept line whose parent was
// dropped takes its nearest kept ancestor. Nothing is guessed: a resolved
// adaptive plan with no display map, or XML that does not parse, is an error.
// Observed for ordinary plans only: a line that never ran has 0 starts, not
// NULL.
func keepActive(raw []rawLine, resolvedAdaptive bool, xmls []string) (lines []PlanLine, incomplete []string, err error) {
	skip, named := map[int]bool{}, map[int]bool{}
	if resolvedAdaptive {
		// Use the one OTHER_XML that holds a display map; two is ambiguous.
		var dm displayMap
		found := 0
		for _, x := range xmls {
			if !strings.Contains(x, "<display_map") {
				continue
			}
			found++
			if err := xml.Unmarshal([]byte(x), &dm); err != nil {
				return nil, nil, errors.New("OTHER_XML of a resolved adaptive plan does not parse as XML")
			}
		}
		switch {
		case found > 1:
			return nil, nil, errors.New("more than one OTHER_XML of a resolved adaptive plan holds a display map")
		case found == 0 || len(dm.Rows) == 0:
			return nil, nil, errors.New("a resolved adaptive plan has no display map in its OTHER_XML")
		}
		for _, r := range dm.Rows {
			switch r.Skp {
			case "", "0":
			case "1":
				skip[r.Op] = true
			default:
				return nil, nil, errors.New("a display map row has an unrecognized skp value (not 0 or 1)")
			}
			named[r.Op] = true
		}
	}
	parent := make(map[int]int, len(raw))
	for i := range raw {
		raw[i].skipped = skip[raw[i].ID]
		parent[raw[i].ID] = raw[i].ParentID
	}
	for op := range named {
		if _, ok := parent[op]; !ok {
			return nil, nil, fmt.Errorf("the display map names plan line %d, which the plan does not have", op)
		}
	}
	for _, l := range raw {
		if l.skipped {
			continue
		}
		p := l.ParentID
		for hops := 0; p >= 0; hops++ {
			if _, ok := parent[p]; !ok || hops > len(raw) {
				return nil, nil, fmt.Errorf("the parent chain of plan line %d is broken at line %d (not in the plan, or a cycle)", l.ID, p)
			}
			if !skip[p] {
				break
			}
			p = parent[p]
		}
		l.ParentID = p
		if l.startsNull || l.rowsNull || l.getsNull {
			incomplete = append(incomplete, "line "+strconv.Itoa(l.ID)+" "+l.Operation)
		}
		lines = append(lines, l.PlanLine)
	}
	return lines, incomplete, nil
}

// rowStatsError names a database code only: never the statement text, a
// credential or the connect string.
func rowStatsError(what string, err error) error {
	var oe *network.OracleError
	if errors.As(err, &oe) && oe.ErrCode == 942 {
		return fmt.Errorf("storetest: row-source statistics: %s: ORA-00942 (the test admin lacks SELECT on GV_$SQL or GV_$SQL_PLAN_STATISTICS_ALL): run bash scripts/provision-test-adb.sh again; if it reports the grant as refused, the database administrator account cannot grant these views and the Oracle row-count assertions cannot run", what)
	}
	return DescribeError("storetest: row-source statistics: "+what, err)
}

// discardConn closes c's session instead of returning it to the pool:
// database/sql closes a connection whose Raw callback returns
// driver.ErrBadConn. database/sql can panic on a double release when the
// context ended; the panic is recovered (the session is closed either way).
func discardConn(c *sql.Conn) {
	defer func() { _ = recover() }()
	_ = c.Raw(func(any) error { return driver.ErrBadConn })
	_ = c.Close()
}
