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
