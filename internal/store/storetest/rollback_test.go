package storetest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"database/sql/driver"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
)

// A failed setup rolls back only what it created: when the owner's name
// collides with an existing role, no kill or drop is sent for any name.
func TestSetup_CollisionDropsNothing(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	names := mustNames(t)
	rc.failOn[`CREATE ROLE "`+names.Owner.Name+`"`] = []error{&pgconn.PgError{Code: "42710", Message: "role exists"}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	checked, err := setupRun(context.Background(), a, names)
	var partial *CreateRunError
	if !checked || !errors.As(err, &partial) {
		t.Fatalf("setup: checked %v, err %v; want a CreateRunError", checked, err)
	}
	if err := dropOnly(a, partial.Created); err != nil {
		t.Fatal(err)
	}
	for _, s := range rc.all() {
		if strings.Contains(s, "DROP") || strings.Contains(s, "pg_terminate_backend") {
			t.Errorf("the rollback sent %q", s)
		}
	}
}

// A failure after some objects were made rolls back exactly those.
func TestSetup_PartialDropsOnlyCreated(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	names := mustNames(t)
	rc.failOn[`CREATE ROLE "`+names.Role+`"`] = []error{&pgconn.PgError{Code: "42710"}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	_, err := setupRun(context.Background(), a, names)
	var partial *CreateRunError
	if !errors.As(err, &partial) {
		t.Fatal(err)
	}
	c := partial.Created
	if c.Owner.Name != names.Owner.Name || len(c.ExtraOwners) != 1 || c.Role != "" || c.Runtime.Name != "" {
		t.Errorf("created = %+v", c)
	}
	if err := dropOnly(a, c); err != nil {
		t.Fatal(err)
	}
	for _, s := range rc.all() {
		if strings.Contains(s, "DROP") && strings.Contains(s, names.Role) {
			t.Errorf("the rollback dropped the colliding role: %q", s)
		}
	}
}

func TestCreateRun_RefusesPasswordOutsideForm(t *testing.T) {
	for _, pw := range []string{"SENTINEL-pw-7f3a", "short1Aa", strings.Repeat("a", 23) + "'", ""} {
		names := mustNames(t)
		names.Runtime.Password = secret.New(pw)
		for name, mk := range map[string]func(*recordingConnector) Admin{
			"postgres": func(rc *recordingConnector) Admin { return newPgAdmin(testTarget("127.0.0.1"), rc) },
			"oracle":   func(rc *recordingConnector) Admin { return newOraAdmin(rc) },
		} {
			rc := newRecordingConnector("agentmesh_test")
			a := mk(rc)
			p := pinOf(a)
			forceChecked(t, p)
			before := len(rc.all())
			err := a.CreateRun(context.Background(), names)
			if err == nil {
				t.Errorf("%s: a password outside the form was accepted", name)
				continue
			}
			if pw != "" && strings.Contains(err.Error(), pw) {
				t.Errorf("%s: the error holds the password", name)
			}
			if len(rc.all()) != before {
				t.Errorf("%s: a statement was sent before the password check", name)
			}
			_ = p.close()
		}
	}
}

// echoError is a driver error whose text repeats the statement, as some
// drivers' errors do.
type echoError struct{ stmt string }

func (e echoError) Error() string { return "failed: " + e.stmt }

func TestCreateRun_ErrorHoldsNoStatement(t *testing.T) {
	for name, mk := range map[string]func(*recordingConnector) Admin{
		"postgres": func(rc *recordingConnector) Admin { return newPgAdmin(testTarget("127.0.0.1"), rc) },
		"oracle":   func(rc *recordingConnector) Admin { return newOraAdmin(rc) },
	} {
		names := mustNames(t)
		rc := newRecordingConnector("agentmesh_test")
		a := mk(rc)
		p := pinOf(a)
		forceChecked(t, p)
		// The first CREATE fails with an error that echoes its statement.
		frag := map[string]string{"postgres": "CREATE ROLE", "oracle": "CREATE USER"}[name]
		rc.failOn[frag] = []error{echoError{}}
		err := a.CreateRun(context.Background(), names)
		if err == nil {
			t.Fatalf("%s: CreateRun succeeded", name)
		}
		for _, bad := range []string{"IDENTIFIED BY", "PASSWORD '", "SCRAM-SHA-256$", names.Owner.Password.Reveal()} {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("%s: the error holds %q", name, bad)
			}
		}
		_ = p.close()
	}
}

func TestOraDropRun_KillsAllFirst(t *testing.T) {
	old := dropUserPause
	dropUserPause = time.Millisecond
	t.Cleanup(func() { dropUserPause = old })
	rc := newRecordingConnector("x")
	rc.rows["gv$session"] = [][]driver.Value{{int64(1), int64(2), int64(3)}}
	names := mustNames(t)
	// The first DROP USER of the owner finds it still connected once.
	rc.failOn[`DROP USER "`+strings.ToUpper(names.Owner.Name)+`"`] = []error{&network.OracleError{ErrCode: 1940}, nil}
	a := newOraAdmin(rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	if err := a.DropRun(context.Background(), names); err != nil {
		t.Fatal(err)
	}
	stmts := rc.all()
	firstDrop := slices.IndexFunc(stmts, func(s string) bool { return strings.HasPrefix(s, "DROP USER") })
	lastKill := -1
	reads := 0
	for i, s := range stmts {
		if strings.Contains(s, "gv$session") {
			reads++
			if !strings.Contains(s, "status <> 'KILLED'") {
				t.Errorf("the session read does not skip KILLED sessions: %q", s)
			}
		}
		if strings.Contains(s, "gv$session") || strings.HasPrefix(s, "ALTER SYSTEM KILL") {
			lastKill = i
		}
	}
	if reads != 3 {
		t.Errorf("sessions read for %d users, want 3 (owner, extra owner, runtime)", reads)
	}
	if firstDrop < 0 || lastKill > firstDrop {
		t.Errorf("a kill came after the first DROP USER: %q", stmts)
	}
	drops := 0
	for _, s := range stmts {
		if strings.HasPrefix(s, `DROP USER "`+strings.ToUpper(names.Owner.Name)+`"`) {
			drops++
		}
	}
	if drops != 2 {
		t.Errorf("the owner's DROP USER ran %d times, want 2 (ORA-01940 retried)", drops)
	}
	if !strings.HasPrefix(stmts[len(stmts)-1], "DROP ROLE") {
		t.Errorf("the last statement is not DROP ROLE: %q", stmts[len(stmts)-1])
	}
}

func TestNewRunNames_Refuses(t *testing.T) {
	if _, err := NewRunNames(NewRunID(time.Now()), 100); err == nil {
		t.Error("100 extra owners accepted")
	}
	for _, id := range []string{"x", "", "rZZZ", "r123"} {
		if _, err := NewRunNames(id, 1); err == nil {
			t.Errorf("run id %q accepted", id)
		}
	}
	n := RunNames{RunID: "r0000000aaaa", Owner: RunUser{Name: "amtest_r0000000aaaa_"}}
	if err := n.validate(false); err == nil {
		t.Error("a name with an empty suffix accepted")
	}
}

// TestOraDropRun_RoleAlreadyGone: DROP ROLE answered ORA-01924 counts as done
// only when the account's USER_ROLE_PRIVS, re-read on the same session with
// the role's upper-case name bound, no longer lists the role; the absence is
// then reported as inferred. A role still listed stays an error.
func TestOraDropRun_RoleAlreadyGone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed bool
	}{{"absent", false}, {"still listed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			rc := newRecordingConnector("x")
			names := mustNames(t)
			rc.failOn[`DROP ROLE "`+strings.ToUpper(names.Role)+`"`] = []error{&network.OracleError{ErrCode: 1924}}
			if tc.listed {
				rc.rows["user_role_privs"] = [][]driver.Value{{int64(1)}}
			}
			a := newOraAdmin(rc)
			defer func() { _ = a.close() }()
			forceChecked(t, a.p)
			inferred, err := DropRunInferred(context.Background(), a, names)
			if tc.listed == (err == nil) {
				t.Fatalf("DropRun = %v, want an error only when the role is still listed", err)
			}
			if want := !tc.listed; (len(inferred) == 1 && inferred[0] == names.Role) != want {
				t.Errorf("inferred = %v, want [%s] only when absent", inferred, names.Role)
			}
			stmts := rc.statements(1)
			last := stmts[len(stmts)-1]
			if !strings.Contains(last, "user_role_privs") || !strings.Contains(last, ":1") {
				t.Fatalf("the last statement is not the bound USER_ROLE_PRIVS re-read: %q", last)
			}
			if got := rc.args[last]; len(got) != 1 || got[0] != strings.ToUpper(names.Role) {
				t.Errorf("the re-read bound %v, want [%s]", got, strings.ToUpper(names.Role))
			}
		})
	}
	// ORA-01924 from another statement stays an error.
	rc := newRecordingConnector("x")
	names := mustNames(t)
	rc.failOn[`DROP USER "`+strings.ToUpper(names.Owner.Name)+`"`] = []error{&network.OracleError{ErrCode: 1924}}
	a := newOraAdmin(rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	if err := a.DropRun(context.Background(), names); err == nil {
		t.Error("ORA-01924 from DROP USER counted as done")
	}
	// A role dropped outright is not reported as inferred.
	rc2 := newRecordingConnector("x")
	a2 := newOraAdmin(rc2)
	defer func() { _ = a2.close() }()
	forceChecked(t, a2.p)
	if inferred, err := DropRunInferred(context.Background(), a2, names); err != nil || len(inferred) != 0 {
		t.Errorf("a plain drop: inferred %v, err %v", inferred, err)
	}
}

// TestOraDropRun_RetriesLockHeldByKilledSession: DROP USER ... CASCADE
// answered ORA-00604 over ORA-00054 (a killed session's transaction still
// holds a table lock while the server rolls it back; seen on the ADB) is
// retried like ORA-01940; ORA-00604 over any other error is not.
func TestOraDropRun_RetriesLockHeldByKilledSession(t *testing.T) {
	old := dropUserPause
	dropUserPause = time.Millisecond
	t.Cleanup(func() { dropUserPause = old })
	locked := &network.OracleError{ErrCode: 604, ErrMsg: "ORA-00604: Error occurred at recursive SQL level 1.\nORA-00054: Failed to acquire a lock\n"}
	other := &network.OracleError{ErrCode: 604, ErrMsg: "ORA-00604: Error occurred at recursive SQL level 1.\nORA-01031: insufficient privileges\n"}
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
	}{{"lock held", locked, true}, {"other cause", other, false}} {
		t.Run(tc.name, func(t *testing.T) {
			rc := newRecordingConnector("x")
			names := mustNames(t)
			rc.failOn[`DROP USER "`+strings.ToUpper(names.Owner.Name)+`"`] = []error{tc.err, nil}
			a := newOraAdmin(rc)
			defer func() { _ = a.close() }()
			forceChecked(t, a.p)
			if err := a.DropRun(context.Background(), names); (err == nil) != tc.ok {
				t.Fatalf("DropRun = %v, want success %v", err, tc.ok)
			}
		})
	}
}

// TestPinned_DroppedAfterInterruption: a statement whose ctx ended (even one
// that then succeeded), or that was answered ORA-01013, drops the pin: the
// session is not reused and the next operation needs a new check. The
// statement's own result is returned unchanged.
func TestPinned_DroppedAfterInterruption(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fails, drops bool
	}{
		{"ctx ended, error", true, true},
		{"ctx ended, success", false, true},
		{"ORA-01013", true, true},
		{"other error", true, false},
		{"success", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := newRecordingConnector("x")
			a := newOraAdmin(rc)
			defer func() { _ = a.close() }()
			forceChecked(t, a.p)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc.name {
			case "ctx ended, error":
				rc.onRecord = func(string) { cancel() }
				rc.failOn["SELECT 1"] = []error{context.Canceled}
			case "ctx ended, success":
				// The ctx ends while the statement runs; it still succeeds.
				rc.onRecord = func(string) { cancel() }
			case "ORA-01013":
				rc.failOn["SELECT 1"] = []error{&network.OracleError{ErrCode: 1013}}
			case "other error":
				rc.failOn["SELECT 1"] = []error{&network.OracleError{ErrCode: 942}}
			}
			a.p.mu.Lock()
			err := a.p.exec(ctx, "SELECT 1 FROM dual")
			dropped := a.p.conn == nil && !a.p.checked
			next := a.p.exec(t.Context(), "SELECT 2 FROM dual")
			a.p.mu.Unlock()
			if (err != nil) != tc.fails {
				t.Fatalf("the statement returned %v, want failure %v", err, tc.fails)
			}
			if dropped != tc.drops {
				t.Errorf("pin dropped %v, want %v", dropped, tc.drops)
			}
			if tc.drops && !errors.Is(next, ErrNotChecked) {
				t.Errorf("the next operation: %v, want ErrNotChecked (a new check)", next)
			}
		})
	}
}

// TestCreateRun_SuccessUnderEndedCtxRecorded: a CREATE that succeeds while
// its ctx ends is still reported and recorded; the pin is dropped, so the
// next CREATE is not sent on the session.
func TestCreateRun_SuccessUnderEndedCtxRecorded(t *testing.T) {
	rc := newRecordingConnector("x")
	var noted []string
	a := newOraAdmin(rc)
	a.onCreated = func(n string) error { noted = append(noted, n); return nil }
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	names := mustNames(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rc.onRecord = func(q string) {
		if strings.HasPrefix(q, "CREATE ROLE") {
			cancel()
		}
	}
	err := a.CreateRun(ctx, names)
	var ce *CreateRunError
	if !errors.As(err, &ce) || !errors.Is(err, ErrNotChecked) {
		t.Fatalf("CreateRun = %v, want a CreateRunError stopping at the unchecked session", err)
	}
	if ce.Created.Role != names.Role || !slices.Contains(noted, names.Role) {
		t.Errorf("the role created under the ended ctx was not reported (%v) or recorded (%v)", ce.Created, noted)
	}
	for _, q := range rc.all() {
		if strings.Contains(q, strings.ToUpper(names.Runtime.Name)) {
			t.Errorf("a statement after the interruption was sent: %q", q)
		}
	}
}
