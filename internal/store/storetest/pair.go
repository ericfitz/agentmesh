package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PairSessionBudget is the most database sessions a pair of real server
// instances may hold with the run's own pools: two instance pools, two wake
// pollers (one session each), the run's owner pool and the run's runtime pool
// (Env.DB, the same database user as the instances).
//
// It is half of 30, the figure the first-slice design gives for the Always
// Free ADB's session limit, and that figure is UNVERIFIED until it is
// measured: TestPair_OracleSessionLimit (store tag, Oracle only) reads the
// limits the test admin can see and fails when the pair's worst case exceeds
// the smaller one.
const PairSessionBudget = 15

// pollerSessions is a wake poller's pool: one connection.
const pollerSessions = 1

// FixedSessions is what the run itself holds at most besides the instances:
// the owner pool and the runtime pool (Env.DB).
func (env *Env) FixedSessions() int { return ownerPoolCap + env.Config.MaxOpenConns }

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

// SessionLimits are the Oracle session limits the test admin could read. A
// field is -1 for "unlimited" and -2 for "not read" (Notes says why).
type SessionLimits struct {
	Profile  int64    // SESSIONS_PER_USER of the runtime user's profile
	Instance int64    // v$parameter sessions
	Notes    []string // each statement tried, its source or its refusal
}

// OracleSessionLimits reads the limits as the harness's admin (am_test_admin),
// not through the run's owner connection. Only Oracle has them.
func (env *Env) OracleSessionLimits(ctx context.Context) (SessionLimits, error) {
	a, ok := env.Admin().(*oraAdmin)
	if !ok {
		return SessionLimits{}, errors.New("storetest: session limits are read on Oracle only")
	}
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return SessionLimits{}, ErrNotChecked
	}
	out := SessionLimits{Profile: -2, Instance: -2}
	one := func(q string, args ...any) (string, error) {
		var v string
		err := a.p.query(ctx, q, func(r *sql.Rows) error { return r.Scan(&v) }, args...)
		return v, err
	}
	parse := func(v string) (int64, bool) {
		if strings.EqualFold(v, "UNLIMITED") {
			return -1, true
		}
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil
	}
	v, err := one("SELECT p.limit FROM dba_users u JOIN dba_profiles p ON p.profile = u.profile AND p.resource_name = 'SESSIONS_PER_USER' WHERE u.username = :1",
		strings.ToUpper(env.RuntimeUser))
	if err == nil && strings.EqualFold(v, "DEFAULT") {
		v, err = one("SELECT limit FROM dba_profiles WHERE profile = 'DEFAULT' AND resource_name = 'SESSIONS_PER_USER'")
	}
	src := "dba_users and dba_profiles, the runtime user's profile"
	if err != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("the runtime user's profile was not readable (%v); falling back to the admin's own", err))
		v, err = one("SELECT limit FROM user_resource_limits WHERE resource_name = 'SESSIONS_PER_USER'")
		src = "user_resource_limits, the admin's own profile"
	}
	if err != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("the profile limit was not readable (%v)", err))
	} else if n, ok := parse(v); ok {
		out.Profile = n
		out.Notes = append(out.Notes, "profile limit "+v+" from "+src)
	} else {
		out.Notes = append(out.Notes, fmt.Sprintf("the profile limit %q is not a number or UNLIMITED", v))
	}
	v, err = one("SELECT value FROM v$parameter WHERE name = 'sessions'")
	if err != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("v$parameter sessions was not readable (%v)", err))
	} else if n, ok := parse(v); ok {
		out.Instance = n
		out.Notes = append(out.Notes, "instance sessions "+v+" from v$parameter")
	}
	return out, nil
}
