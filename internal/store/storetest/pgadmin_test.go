package storetest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPgAdmin_RefusesNonLoopbackHost(t *testing.T) {
	for _, host := range []string{"192.0.2.10", "localhost", ""} {
		rc := newRecordingConnector("agentmesh_test")
		a := newPgAdmin(testTarget(host), rc)
		err := a.CheckIdentity(context.Background())
		if err == nil || !strings.Contains(err.Error(), "host") {
			t.Errorf("host %q: err = %v, want one naming host", host, err)
		}
		if rc.dials() != 0 {
			t.Errorf("host %q: dialed before the host check", host)
		}
		_ = a.close()
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		rc := newRecordingConnector("agentmesh_test")
		a := newPgAdmin(testTarget(host), rc)
		if err := a.CheckIdentity(context.Background()); err != nil {
			t.Errorf("host %q: %v", host, err)
		}
		_ = a.close()
	}
}

func TestPgAdmin_RefusesOtherDatabase(t *testing.T) {
	rc := newRecordingConnector("postgres")
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	err := a.CheckIdentity(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database") {
		t.Fatalf("err = %v, want one naming database", err)
	}
	names := mustNames(t)
	if err := a.CreateRun(context.Background(), names); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun after a failed check: %v, want ErrNotChecked", err)
	}
}

func TestPgAdmin_CheckIdentityErrorHoldsNoStatement(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	rc.failOn["current_database()"] = []error{echoError{}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	err := a.CheckIdentity(context.Background())
	if err == nil {
		t.Fatal("CheckIdentity succeeded")
	}
	if strings.Contains(err.Error(), "current_database") {
		t.Errorf("the error holds the statement: %v", err)
	}
	if !strings.Contains(err.Error(), "identity check") {
		t.Errorf("the error lacks the operation label: %v", err)
	}
}

// A schema that exists before the run, with no login of its name, survives a
// failed setup: the rollback drops only a schema this attempt created.
func TestSetup_PreexistingSchemaKept(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	names := mustNames(t)
	rc.failOn[`CREATE SCHEMA "`+names.Owner.Name+`"`] = []error{&pgconn.PgError{Code: "42P06"}}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	_, err := setupRun(context.Background(), a, names)
	var partial *CreateRunError
	if !errors.As(err, &partial) {
		t.Fatal(err)
	}
	if err := dropOnly(a, partial.Created); err != nil {
		t.Fatal(err)
	}
	var droppedRole bool
	for _, s := range rc.all() {
		if strings.HasPrefix(s, "DROP SCHEMA") {
			t.Errorf("the rollback dropped a schema it did not create: %q", s)
		}
		if s == `DROP ROLE "`+names.Owner.Name+`"` {
			droppedRole = true
		}
	}
	if !droppedRole {
		t.Error("the rollback did not drop the role it created")
	}
}

// A check whose context ends while it runs never marks the admin checked.
func TestPgAdmin_CheckEndedCtxNotChecked(t *testing.T) {
	rc := newRecordingConnector("agentmesh_test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc.onRecord = func(q string) {
		if strings.Contains(q, "createrole_self_grant") {
			cancel()
		}
	}
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	if err := a.CheckIdentity(ctx); err == nil {
		t.Fatal("CheckIdentity under an ended ctx passed")
	}
	if err := a.CreateRun(context.Background(), mustNames(t)); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun: %v, want ErrNotChecked", err)
	}
}
