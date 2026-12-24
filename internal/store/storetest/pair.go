package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// OracleSessionCap is the Always Free ADB's session limit: "Maximum of 30
// simultaneous database sessions" (Oracle's Always Free documentation, read
// 2026-12-09; docs/test-databases.md, "Store suite on the ADB"). The database
// does not report it to the test admin (ORA-00942 on V$PARAMETER;
// SESSIONS_PER_USER is UNLIMITED), so it is a documented figure, and the pair
// test checks the worst case against the sessions it counts, not against this.
const OracleSessionCap = 30

// ConcurrentSuiteSessions is what one store suite holds at once under the
// ADR 0009 session budget: up to 2 admin sessions, 1 owner session, 4 runtime
// sessions, and 2 to 4 sessions across SecondPool calls (secondPoolCap = 2,
// extra owner pools idle at 0): 9 to 11 sessions at peak.
const ConcurrentSuiteSessions = 11

// AdminSessions is the test admin's pinned sessions in one suite.
const AdminSessions = 2

// PairSessionBudget is the most sessions one suite's pair of real server
// instances may hold, with the run's own pools (ADR 0009). It counts both
// instance pools, both wake pollers (one session each), the owner pool (1),
// the runtime pool (Env.DB, 4) and the admin's pinned sessions (2). With
// FixedSessions at 7 it gives each instance a pool of 2 (the least that serves
// requests: AuthLookups is half the pool) and a pair worst case of 13, leaving
// 17 of OracleSessionCap for another concurrent suite (a store suite peaks at
// about ConcurrentSuiteSessions, or a second pair at 13 for 26 total). A larger
// budget would flake with ORA-12516 or ORA-00018 when suites overlap.
const PairSessionBudget = 13

// pollerSessions is a wake poller's pool: one connection.
const pollerSessions = 1

// FixedSessions is what the run itself holds at most besides the instances:
// the owner pool, the runtime pool (Env.DB) and the admin's pinned sessions.
func (env *Env) FixedSessions() int { return ownerPoolCap + env.Config.MaxOpenConns + AdminSessions }

// PairPoolSize is each instance's db_max_open_conns in a pair, so that
// PairSessions stays within PairSessionBudget.
func (env *Env) PairPoolSize() int {
	return (PairSessionBudget - 2*pollerSessions - env.FixedSessions()) / 2
}

// PairSessions is the worst case of a pair whose instances each have a pool of
// pool connections and a wake poller, with the run's own pools.
func (env *Env) PairSessions(pool int) int {
	return 2*(pool+pollerSessions) + env.FixedSessions()
}

// CountSessions counts the sessions of the named database users in GV$SESSION,
// as the harness's admin (am_test_admin, which the ADB grants GV_$SESSION to;
// it cannot read DBA_USERS, DBA_PROFILES or V$PARAMETER). A session the server
// has killed but not yet released still holds its slot and is counted. It
// fails when the count cannot be read: a number never silently stands for one.
func (env *Env) CountSessions(ctx context.Context, users ...string) (int, error) {
	a, ok := env.Admin().(*oraAdmin)
	if !ok {
		return 0, errors.New("storetest: sessions are counted on Oracle only")
	}
	if len(users) == 0 {
		return 0, errors.New("storetest: CountSessions needs at least one user")
	}
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return 0, ErrNotChecked
	}
	marks := make([]string, len(users))
	args := make([]any, len(users))
	for i, u := range users {
		marks[i] = ":" + strconv.Itoa(i+1)
		args[i] = strings.ToUpper(u)
	}
	n, rows := 0, 0
	err := a.p.query(ctx, "SELECT count(*) FROM gv$session WHERE username IN ("+strings.Join(marks, ", ")+")", //nolint:gosec // placeholders only; the names are bound
		func(r *sql.Rows) error { rows++; return r.Scan(&n) }, args...)
	if err != nil {
		return 0, fmt.Errorf("storetest: count sessions: %w", err)
	}
	if rows != 1 {
		return 0, fmt.Errorf("storetest: count sessions: %d rows, want 1", rows)
	}
	return n, nil
}

// RunUsers are the run's database users whose sessions the pair test counts:
// the owner and the runtime user.
func (env *Env) RunUsers() []string { return []string{env.OwnerName, env.RuntimeUser} }
