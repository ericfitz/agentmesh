package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"
)

func mustNames(t *testing.T) RunNames {
	t.Helper()
	n, err := NewRunNames(NewRunID(time.Now()), 1)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type callRecorder struct {
	calls    []string
	checkErr error
}

func (r *callRecorder) CreateRun(context.Context, RunNames) error {
	r.calls = append(r.calls, "CreateRun")
	return nil
}
func (r *callRecorder) DropRun(context.Context, RunNames) error {
	r.calls = append(r.calls, "DropRun")
	return nil
}
func (r *callRecorder) KillSessions(context.Context, string) error {
	r.calls = append(r.calls, "KillSessions")
	return nil
}
func (r *callRecorder) CheckIdentity(context.Context) error {
	r.calls = append(r.calls, "CheckIdentity")
	return r.checkErr
}

func TestRun_ChecksIdentityBeforeCreate(t *testing.T) {
	failing := &callRecorder{checkErr: errors.New("not the test database")}
	if _, err := setupRun(context.Background(), failing, mustNames(t)); !errors.Is(err, failing.checkErr) {
		t.Errorf("setup returned %v, want the check's error", err)
	}
	if slices.Contains(failing.calls, "CreateRun") {
		t.Errorf("CreateRun was called after a failed check: %v", failing.calls)
	}
	passing := &callRecorder{}
	if _, err := setupRun(context.Background(), passing, mustNames(t)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(passing.calls, []string{"CheckIdentity", "CreateRun"}) {
		t.Errorf("calls = %v, want CheckIdentity then CreateRun", passing.calls)
	}
}

func TestMain_RefusesTooManyExtraOwners(t *testing.T) {
	if err := (Options{ExtraOwners: 100}).validate(); err == nil {
		t.Error("ExtraOwners 100 accepted")
	}
	if err := (Options{ExtraOwners: 99}).validate(); err != nil {
		t.Error(err)
	}
	if err := (Options{ExtraOwners: -1}).validate(); err == nil {
		t.Error("ExtraOwners -1 accepted")
	}
}

func TestOraAdmin_CheckIdentity(t *testing.T) {
	rc := newRecordingConnector("x")
	a := newOraAdmin(rc)
	defer func() { _ = a.close() }()
	err := a.CheckIdentity(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Task 6") {
		t.Errorf("err = %v, want one naming Task 6", err)
	}
	if rc.dials() != 0 {
		t.Error("the Oracle admin dialed")
	}
	if err := a.CreateRun(context.Background(), mustNames(t)); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun: %v, want ErrNotChecked", err)
	}
}

func TestAdmin_PinnedConnection(t *testing.T) {
	ctx := context.Background()
	rc := newRecordingConnector("agentmesh_test")
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	names := mustNames(t)

	if err := a.CreateRun(ctx, names); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun before the check: %v", err)
	}
	if err := a.DropRun(ctx, names); !errors.Is(err, ErrNotChecked) {
		t.Errorf("DropRun before the check: %v", err)
	}
	if err := a.KillSessions(ctx, names.Runtime.Name); !errors.Is(err, ErrNotChecked) {
		t.Errorf("KillSessions before the check: %v", err)
	}
	for i := 1; i <= rc.dials(); i++ {
		if s := rc.statements(i); len(s) != 0 {
			t.Fatalf("session %d saw statements before the check: %d", i, len(s))
		}
	}

	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(rc.statements(1))
	if err := a.CreateRun(ctx, names); err != nil {
		t.Fatal(err)
	}
	if rc.dials() != 1 {
		t.Fatalf("CreateRun dialed %d sessions, want 1", rc.dials())
	}
	if got := len(rc.statements(1)) - before; got < 4 {
		t.Errorf("session 1 saw %d CreateRun statements, want them all", got)
	}

	rc.breakSession(1)
	fresh := mustNames(t)
	if err := a.CreateRun(ctx, fresh); err == nil {
		t.Fatal("CreateRun on a lost session succeeded")
	}
	if rc.dials() >= 2 && len(rc.statements(2)) != 0 {
		t.Fatal("a statement reached session 2 without a check")
	}
	for _, call := range []func() error{
		func() error { return a.CreateRun(ctx, fresh) },
		func() error { return a.DropRun(ctx, fresh) },
		func() error { return a.KillSessions(ctx, fresh.Runtime.Name) },
	} {
		if err := call(); !errors.Is(err, ErrNotChecked) {
			t.Errorf("after the loss: %v, want ErrNotChecked", err)
		}
	}
	if rc.dials() >= 2 && len(rc.statements(2)) != 0 {
		t.Fatal("a statement reached session 2 without a check")
	}
	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := rc.statements(2)
	if len(s2) < 1 || !strings.Contains(s2[0], "current_database()") {
		t.Errorf("session 2's first statements are not the identity queries: %q", s2)
	}
}

func TestDropRun_DoneCodes(t *testing.T) {
	done := []error{
		&network.OracleError{ErrCode: 1918},
		&network.OracleError{ErrCode: 1919},
		&network.OracleError{ErrCode: 30},
		&pgconn.PgError{Code: "3F000"},
		&pgconn.PgError{Code: "42704"},
		fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "42704"}),
	}
	notDone := []error{
		&network.OracleError{ErrCode: 1940},
		&network.OracleError{ErrCode: 942},
		&network.OracleError{ErrCode: 1031},
		&pgconn.PgError{Code: "42P01"},
		&pgconn.PgError{Code: "2BP01"},
		&pgconn.PgError{Code: "42501"},
		errors.New("ORA-01918: plain text is not a code"),
		nil,
	}
	for _, err := range done {
		if !alreadyGone(err) {
			t.Errorf("%v does not count as done", err)
		}
	}
	for _, err := range notDone {
		if alreadyGone(err) {
			t.Errorf("%v counts as done", err)
		}
	}
}
