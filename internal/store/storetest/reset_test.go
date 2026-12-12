package storetest

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// resetFake is an Admin that records its calls and lists fixed names.
type resetFake struct {
	calls        []string
	dropped      []RunNames
	users, roles []string
	checkErr     error
	listErr      error
	dropErr      error
	engine       dialect.Engine
}

func (f *resetFake) CreateRun(context.Context, RunNames) error {
	f.calls = append(f.calls, "CreateRun")
	return nil
}

func (f *resetFake) DropRun(_ context.Context, n RunNames) error {
	f.calls = append(f.calls, "DropRun")
	f.dropped = append(f.dropped, n)
	return f.dropErr
}

func (f *resetFake) KillSessions(context.Context, string) error {
	f.calls = append(f.calls, "KillSessions")
	return nil
}

func (f *resetFake) Engine() dialect.Engine {
	if f.engine == "" {
		return dialect.Oracle
	}
	return f.engine
}

func (f *resetFake) CheckIdentity(context.Context) error {
	f.calls = append(f.calls, "CheckIdentity")
	return f.checkErr
}

func (f *resetFake) ListRunNames(context.Context) ([]string, []string, error) {
	f.calls = append(f.calls, "ListRunNames")
	return f.users, f.roles, f.listErr
}

// runOf is the run id a test encodes for t (4 fixed random digits).
func runOf(t time.Time, rnd string) string { return NewRunID(t)[:8] + rnd }

// TestReset_UsesDropRun: one check, one listing, one DropRun per run with
// that run's names, and no statement of Reset's own; a failed check stops
// everything after it.
func TestReset_UsesDropRun(t *testing.T) {
	now := time.Now()
	a, b := runOf(now.Add(-5*time.Hour), "aaaa"), runOf(now.Add(-6*time.Hour), "bbbb")
	f := &resetFake{
		users: []string{RunName(a, "o"), RunName(a, "u"), RunName(b, "u"), RunName(b, "a2o")},
		roles: []string{RunName(a, "g"), RunName(b, "g")},
	}
	res, err := Reset(t.Context(), f, ResetOptions{Stale: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"CheckIdentity", "ListRunNames", "DropRun", "DropRun"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	byID := map[string]RunNames{}
	for _, n := range f.dropped {
		byID[n.RunID] = n
	}
	na, nb := byID[a], byID[b]
	if na.Owner.Name != RunName(a, "o") || na.Runtime.Name != RunName(a, "u") || na.Role != RunName(a, "g") || len(na.ExtraOwners) != 0 {
		t.Errorf("run a: %+v", na)
	}
	// A partial run: no owner; its lone second extra owner keeps its slot.
	if nb.Owner.Name != "" || nb.Runtime.Name != RunName(b, "u") || nb.Role != RunName(b, "g") ||
		len(nb.ExtraOwners) != 2 || nb.ExtraOwners[0].Name != "" || nb.ExtraOwners[1].Name != RunName(b, "a2o") {
		t.Errorf("run b: %+v", nb)
	}
	for _, n := range f.dropped {
		if err := n.validate(false); err != nil {
			t.Errorf("handed DropRun invalid names: %v", err)
		}
	}
	wantUsers := []string{RunName(a, "o"), RunName(a, "u"), RunName(b, "a2o"), RunName(b, "u")}
	slices.Sort(wantUsers)
	wantRoles := []string{RunName(a, "g"), RunName(b, "g")}
	slices.Sort(wantRoles)
	if !slices.Equal(res.Users, wantUsers) || !slices.Equal(res.Roles, wantRoles) || len(res.Schemas) != 0 {
		t.Errorf("result %+v", res)
	}

	failing := &resetFake{checkErr: errors.New("not the test database"), users: f.users}
	if _, err := Reset(t.Context(), failing, ResetOptions{Stale: true, Now: now}); !errors.Is(err, failing.checkErr) {
		t.Errorf("Reset returned %v, want the check's error", err)
	}
	if !slices.Equal(failing.calls, []string{"CheckIdentity"}) {
		t.Errorf("calls after a failed check: %v", failing.calls)
	}
}

// TestReset_Selection: --run takes exactly its run; --stale takes runs older
// than StaleAfter; names ParseRunName refuses are never handed on.
func TestReset_Selection(t *testing.T) {
	now := time.Now()
	old, fresh := runOf(now.Add(-5*time.Hour), "cccc"), runOf(now.Add(-time.Hour), "dddd")
	users := []string{RunName(old, "o"), RunName(fresh, "o"), "amtest_zz", "am_test_admin", "AMTEST_" + old + "_U"}
	roles := []string{RunName(old, "g"), "amtest_zz_g"}
	f := &resetFake{users: users, roles: roles}
	if _, err := Reset(t.Context(), f, ResetOptions{Stale: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	if len(f.dropped) != 1 || f.dropped[0].RunID != old || f.dropped[0].Runtime.Name != "" {
		t.Errorf("stale dropped %+v", f.dropped)
	}
	f = &resetFake{users: users, roles: roles}
	res, err := Reset(t.Context(), f, ResetOptions{RunID: fresh})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.dropped) != 1 || f.dropped[0].RunID != fresh || !slices.Equal(res.Users, []string{RunName(fresh, "o")}) || len(res.Roles) != 0 {
		t.Errorf("run dropped %+v, result %+v", f.dropped, res)
	}
	// Nothing found: no DropRun, an empty result.
	f = &resetFake{}
	res, err = Reset(t.Context(), f, ResetOptions{RunID: fresh})
	if err != nil || len(f.dropped) != 0 || !reflect.DeepEqual(res, ResetResult{}) {
		t.Errorf("empty: %v %+v %+v", err, f.dropped, res)
	}
}

// TestReset_RefusesOptions: exactly one mode, a valid run id, and a time for
// --stale; anything else is refused before the check.
func TestReset_RefusesOptions(t *testing.T) {
	for name, o := range map[string]ResetOptions{
		"no mode":       {},
		"both modes":    {RunID: "r0000000aaaa", Stale: true, Now: time.Now()},
		"bad run id":    {RunID: "r0000000AAAA"},
		"short run id":  {RunID: "r000"},
		"stale no time": {Stale: true},
	} {
		f := &resetFake{}
		if _, err := Reset(t.Context(), f, o); err == nil || len(f.calls) != 0 {
			t.Errorf("%s: err %v, calls %v", name, err, f.calls)
		}
	}
}

// TestReset_StopsAtDropError: a failed DropRun is returned, naming the run.
func TestReset_StopsAtDropError(t *testing.T) {
	id := runOf(time.Now(), "eeee")
	f := &resetFake{users: []string{RunName(id, "o")}, dropErr: errors.New("boom")}
	if _, err := Reset(t.Context(), f, ResetOptions{RunID: id}); !errors.Is(err, f.dropErr) || !strings.Contains(err.Error(), id) {
		t.Errorf("err %v", err)
	}
}

// TestListRunNames_Queries: the account lists users from ALL_USERS and roles
// from USER_ROLE_PRIVS, ADMIN from DBA_ROLES; `_` is escaped, the Oracle
// pattern is upper case; names ParseRunName refuses are dropped.
func TestListRunNames_Queries(t *testing.T) {
	id := "r0000000aaaa"
	for _, tc := range []struct {
		name     string
		admin    func(rc *recordingConnector) Admin
		rolesSrc string
	}{
		{"account", func(rc *recordingConnector) Admin { return newOraAdmin(rc) }, "user_role_privs"},
		{"ADMIN", func(rc *recordingConnector) Admin { a := newOraAdmin(rc); a.dbaRoles = true; return a }, "dba_roles"},
	} {
		rc := newRecordingConnector("x")
		up := strings.ToUpper
		rc.rows["all_users"] = [][]driver.Value{
			{up(RunName(id, "o")), "u"}, {up(RunName(id, "g")), "r"}, {"AMTEST_ZZ", "u"}, {up(RunName(id, "u")), "u"},
			// A quoted mixed-case name is never ours.
			{"AMTEST_" + strings.ToUpper(id[:6]) + id[6:] + "_O", "u"}, {RunName("r0000000bbbb", "o"), "u"},
		}
		a := tc.admin(rc)
		forceChecked(t, pinOf(a))
		users, roles, err := a.ListRunNames(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(users, []string{RunName(id, "o"), RunName(id, "u")}) || !slices.Equal(roles, []string{RunName(id, "g")}) {
			t.Errorf("%s: users %v roles %v", tc.name, users, roles)
		}
		q := rc.all()[len(rc.all())-1]
		if !strings.Contains(q, tc.rolesSrc) || !strings.Contains(q, `LIKE 'AMTEST\_%' ESCAPE '\'`) || strings.Contains(q, "amtest") {
			t.Errorf("%s: query %s", tc.name, q)
		}
		_ = a.(closingAdmin).close()
	}
	rc := newRecordingConnector("x")
	rc.rows["pg_roles"] = [][]driver.Value{{RunName(id, "o"), "u"}, {RunName(id, "g"), "r"}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	users, roles, err := a.ListRunNames(t.Context())
	if err != nil || !slices.Equal(users, []string{RunName(id, "o")}) || !slices.Equal(roles, []string{RunName(id, "g")}) {
		t.Errorf("postgres: %v %v %v", users, roles, err)
	}
	if q := rc.all()[len(rc.all())-1]; !strings.Contains(q, `LIKE 'amtest\_%'`) || strings.Contains(q, "pg_namespace") {
		t.Errorf("postgres query %s", q)
	}
}

// TestPgDropRun_LocksRun: Postgres's DropRun holds the run's advisory lock
// (its key bound, never written into the statement) around every kill and
// drop, so overlapping resets of one run are serialized.
func TestPgDropRun_LocksRun(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	id := "r0000000aaaa"
	if err := a.DropRun(t.Context(), RunNames{RunID: id, Role: RunName(id, "g")}); err != nil {
		t.Fatal(err)
	}
	got := rc.all()
	if len(got) < 3 || !strings.Contains(got[0], "pg_advisory_lock(1634562163, hashtext($1))") || !strings.Contains(got[len(got)-1], "pg_advisory_unlock(1634562163, hashtext($1))") {
		t.Fatalf("statements %v", got)
	}
	if strings.Contains(got[0], id) {
		t.Errorf("the lock key is written into the statement: %s", got[0])
	}
}

// TestPgDropRun_UnlocksAfterFailure: a DropRun whose drop fails still
// releases the run's lock, and returns the drop's error.
func TestPgDropRun_UnlocksAfterFailure(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	boom := &pgconn.PgError{Code: "42501", Severity: "ERROR"}
	rc.failOn["DROP ROLE"] = []error{boom}
	rc.rows["pg_advisory_unlock"] = [][]driver.Value{{true}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	id := "r0000000aaaa"
	if err := a.DropRun(t.Context(), RunNames{RunID: id, Role: RunName(id, "g")}); err == nil {
		t.Fatal("the failed drop returned nil")
	}
	got := rc.all()
	if !strings.Contains(got[len(got)-1], "pg_advisory_unlock(1634562163, hashtext($1))") {
		t.Errorf("no unlock after the failure: %v", got)
	}
	if !a.p.checked {
		t.Error("a confirmed release dropped the pin")
	}
}

// TestPgDropRun_UnconfirmedUnlockDropsPin: when the release fails or is not
// confirmed, the pin is dropped (closing the session releases the lock) and
// the drops' own error is returned.
func TestPgDropRun_UnconfirmedUnlockDropsPin(t *testing.T) {
	boom := &pgconn.PgError{Code: "42501", Severity: "ERROR"}
	for name, setup := range map[string]func(rc *recordingConnector){
		"unlock fails": func(rc *recordingConnector) {
			rc.failOn["pg_advisory_unlock"] = []error{&pgconn.PgError{Code: "XX000", Severity: "ERROR"}}
		},
		"unlock answers false": func(rc *recordingConnector) { rc.rows["pg_advisory_unlock"] = [][]driver.Value{{false}} },
	} {
		rc := newRecordingConnector("agentmesh_test")
		rc.failOn["DROP ROLE"] = []error{boom}
		setup(rc)
		a := newPgAdmin(testTarget("127.0.0.1"), rc)
		forceChecked(t, a.p)
		id := "r0000000aaaa"
		err := a.DropRun(t.Context(), RunNames{RunID: id, Role: RunName(id, "g")})
		if !errors.Is(err, boom) && (err == nil || !strings.Contains(err.Error(), "42501")) {
			t.Errorf("%s: err %v, want the drop's own error", name, err)
		}
		if a.p.checked || a.p.conn != nil {
			t.Errorf("%s: the pin was kept", name)
		}
		_ = a.close()
	}
}

// TestReset_RefusesKindMismatch: a user named with a role's suffix, or a
// role with a user's, is refused, naming it, and nothing of its run is
// dropped; other runs still are.
func TestReset_RefusesKindMismatch(t *testing.T) {
	bad, good := "r0000000aaaa", "r0000000bbbb"
	for name, f := range map[string]*resetFake{
		"user with a role suffix": {users: []string{RunName(bad, "o"), RunName(bad, "g"), RunName(good, "o")}},
		"role with a user suffix": {users: []string{RunName(good, "o")}, roles: []string{RunName(bad, "u")}},
	} {
		_, err := Reset(t.Context(), f, ResetOptions{Stale: true, Now: time.Now()})
		if err == nil || !strings.Contains(err.Error(), NamePrefix+bad) {
			t.Errorf("%s: err %v", name, err)
		}
		if len(f.dropped) != 1 || f.dropped[0].RunID != good {
			t.Errorf("%s: dropped %+v", name, f.dropped)
		}
	}
}

// wrapped hides the admin's concrete type, as dbreset's wrapper does.
type wrapped struct{ Admin }

// TestReset_EngineFromAdmin: the engine comes from the admin, so a wrapped
// Postgres admin still reports its owners' schemas.
func TestReset_EngineFromAdmin(t *testing.T) {
	id := "r0000000aaaa"
	f := &resetFake{engine: dialect.Postgres, users: []string{RunName(id, "o")}}
	res, err := Reset(t.Context(), wrapped{f}, ResetOptions{RunID: id})
	if err != nil || !slices.Equal(res.Schemas, []string{RunName(id, "o")}) {
		t.Errorf("%+v %v", res, err)
	}
}

// TestOracleNames_ExactGrammar: only catalog bytes of the upper-case ASCII
// run-name grammar are folded; a name with U+212A KELVIN SIGN (which
// Unicode lowercases to k) or a mixed-case name is never ours.
func TestOracleNames_ExactGrammar(t *testing.T) {
	id := "r0000000kaaa"
	kelvin := strings.Replace(strings.ToUpper(RunName(id, "o")), "K", "K", 1)
	mixed := "AMTEST_R0000000kAAA_O"
	rc := newRecordingConnector("x")
	rc.rows["all_users"] = [][]driver.Value{{kelvin, "u"}, {mixed, "u"}, {strings.ToUpper(RunName(id, "u")), "u"}}
	a := newOraAdmin(rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	users, _, err := a.ListRunNames(t.Context())
	if err != nil || !slices.Equal(users, []string{RunName(id, "u")}) {
		t.Errorf("users %q %v", users, err)
	}
	others, err := otherRunNames(t.Context(), a.p, dialect.Oracle, "r0000000zzzz")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range others {
		if n == RunName(id, "o") {
			t.Errorf("the Kelvin name was folded into %q", n)
		}
	}
	if !slices.Contains(others, kelvin) || !slices.Contains(others, mixed) {
		t.Errorf("non-grammar names not reported as stored: %q", others)
	}
	for _, listed := range [][]string{{kelvin}, {strings.ToUpper(RunName(id, "o"))}, {strings.Replace(RunName(id, "o"), "k", "K", 1)}} {
		if _, ok := ListedNames(id, listed); ok {
			t.Errorf("ListedNames accepted %q", listed)
		}
	}
	if _, ok := ListedNames(id, []string{RunName(id, "o")}); !ok {
		t.Error("ListedNames refused the exact name")
	}
}

// TestPgDropRun_SchemaOwnerMissing: a schema whose owner row is missing
// fails closed, named, with nothing killed or dropped.
func TestPgDropRun_SchemaOwnerMissing(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	id := "r0000000aaaa"
	rc.rows["pg_namespace n LEFT JOIN"] = [][]driver.Value{{nil}}
	rc.rows["pg_advisory_unlock"] = [][]driver.Value{{true}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	err := a.DropRun(t.Context(), RunNames{RunID: id, Owner: RunUser{Name: RunName(id, "o")}})
	if err == nil || !strings.Contains(err.Error(), RunName(id, "o")) {
		t.Errorf("err %v", err)
	}
	for _, q := range rc.all() {
		if strings.HasPrefix(q, "DROP") || strings.Contains(q, "pg_terminate_backend") {
			t.Errorf("sent %s", q)
		}
	}
}
