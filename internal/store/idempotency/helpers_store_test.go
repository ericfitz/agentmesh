//go:build store

package idempotency_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// do is a mutation's body.
type do = func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error)

// rig is one test's store, identity and scratch table; every run of a body
// inserts one row into the table, so the runs can be counted.
type rig struct {
	t     *testing.T
	env   *storetest.Env
	st    *idempotency.Store
	id    int64
	table string
}

func newRig(t *testing.T, env *storetest.Env) *rig {
	t.Helper()
	r := &rig{t: t, env: env, st: idempotency.NewStore(env.DB, 24*time.Hour), table: env.Unique("idem_s")}
	r.id = storetest.SeedIdentity(t, env, env.Unique("idem"), access.Agent, false)
	r.scratch(r.table)
	return r
}

// scratch creates a table of the test's own as the owner, with the runtime
// role's four DML rights, and drops it at cleanup. n is its only column.
func (r *rig) scratch(name string) {
	r.t.Helper()
	env := r.env
	create := "CREATE TABLE " + name + " (n bigint)"
	grant := `GRANT SELECT, INSERT, UPDATE, DELETE ON ` + name + ` TO "` + env.RuntimeRole + `"`
	if env.Engine == dialect.Oracle {
		create = "CREATE TABLE " + name + " (n NUMBER(19))"
		grant = `GRANT SELECT, INSERT, UPDATE, DELETE ON ` + name + ` TO "` + strings.ToUpper(env.RuntimeRole) + `"`
	}
	for _, st := range []string{create, grant} {
		if _, err := env.Owner.ExecContext(r.t.Context(), st); err != nil {
			r.t.Fatalf("scratch table %s: %s", name, env.DB.Describe("scratch", err))
		}
	}
	r.t.Cleanup(func() {
		drop := "DROP TABLE " + name //nolint:gosec // a test-chosen table name
		if env.Engine == dialect.Oracle {
			drop += " PURGE"
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.t.Context()), 30*time.Second)
		defer cancel()
		if _, err := env.Owner.ExecContext(ctx, drop); err != nil {
			r.t.Errorf("drop scratch table %s: %s", name, env.DB.Describe("drop", err))
		}
	})
}

// req builds a request of the rig's identity; the fingerprint is the hash of body.
func (r *rig) req(operation, key, body string) ports.IdemRequest {
	return ports.IdemRequest{IdentityID: r.id, Operation: operation, Key: key, Fingerprint: sha256.Sum256([]byte(body))}
}

func allow(context.Context) error { return nil }

// ins is a body that inserts one row into the rig's table and answers with a result.
func (r *rig) ins() do {
	return func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+r.table+" (n) VALUES (1)"); err != nil { //nolint:gosec // a test-chosen table name
			return ports.IdemResult{}, err
		}
		return want, nil
	}
}

// want is the result every body of the tests answers with.
var want = ports.IdemResult{Status: 201, ID: 42, Seq: 5, Ref: 6, Time: time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)}

// run is Run on the rig's store.
func (r *rig) run(req ports.IdemRequest, body do) (ports.IdemResult, bool, error) {
	return r.st.Run(r.t.Context(), req, allow, body)
}

// mustRun runs and fails the test on an error.
func (r *rig) mustRun(req ports.IdemRequest, body do) (ports.IdemResult, bool) {
	r.t.Helper()
	res, replayed, err := r.run(req, body)
	if err != nil {
		r.t.Fatalf("Run: %s", r.env.DB.Describe("run", err))
	}
	return res, replayed
}

// runs is how many bodies have committed an insert.
func (r *rig) runs() int { return r.count(r.table, "") }

// count counts the rows of table (a test's own name) with an optional WHERE.
func (r *rig) count(table, where string) int {
	r.t.Helper()
	var n int
	q := "SELECT count(*) FROM " + table + where //nolint:gosec // test-chosen names
	if err := r.env.Owner.QueryRowContext(r.t.Context(), q).Scan(&n); err != nil {
		r.t.Fatalf("count %s: %s", table, r.env.DB.Describe("count", err))
	}
	return n
}

// receipts is how many receipts exist for key.
func (r *rig) receipts(key string) int {
	r.t.Helper()
	var n int
	p := r.env.DB.Dialect().Placeholder
	if err := r.env.Owner.QueryRowContext(r.t.Context(),
		"SELECT count(*) FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2), r.id, key).Scan(&n); err != nil {
		r.t.Fatalf("count receipts: %s", r.env.DB.Describe("count", err))
	}
	return n
}

// row is a receipt as the owner connection reads it.
type row struct {
	operation, hash, attempt string
	completed                bool
	status, resultID         sql.NullInt64
	problemCode              sql.NullString
}

func (r *rig) row(key string) row {
	r.t.Helper()
	var w row
	var completed sql.NullTime
	p := r.env.DB.Dialect().Placeholder
	if err := r.env.Owner.QueryRowContext(r.t.Context(),
		"SELECT operation, request_hash, attempt, completed_at, http_status, result_id, problem_code FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2),
		r.id, key).Scan(&w.operation, &w.hash, &w.attempt, &completed, &w.status, &w.resultID, &w.problemCode); err != nil {
		r.t.Fatalf("read receipt: %s", r.env.DB.Describe("read", err))
	}
	w.completed = completed.Valid
	return w
}

// age moves a receipt's column (started_at or completed_at) secs seconds into the past.
func (r *rig) age(key, column string, secs int) {
	r.t.Helper()
	by := fmt.Sprintf("interval '%d seconds'", secs)
	if r.env.Engine == dialect.Oracle {
		by = fmt.Sprintf("NUMTODSINTERVAL(%d, 'SECOND')", secs)
	}
	p := r.env.DB.Dialect().Placeholder
	q := "UPDATE idem_receipts SET " + column + " = " + column + " - " + by + " WHERE identity_id = " + p(1) + " AND idem_key = " + p(2) //nolint:gosec // test-chosen column and interval; values are bound
	if res, err := r.env.Owner.ExecContext(r.t.Context(), q, r.id, key); err != nil {
		r.t.Fatalf("age receipt: %s", r.env.DB.Describe("age", err))
	} else if n, _ := res.RowsAffected(); n != 1 {
		r.t.Fatalf("age receipt changed %d rows", n)
	}
}

// seed inserts an in-progress receipt as a request that died after its claim leaves it.
func (r *rig) seed(key, operation, body string) {
	r.t.Helper()
	d := r.env.DB.Dialect()
	p := d.Placeholder
	fp := sha256.Sum256([]byte(body))
	if _, err := r.env.Owner.ExecContext(r.t.Context(),
		"INSERT INTO idem_receipts (identity_id, idem_key, operation, request_hash, attempt, started_at) VALUES ("+ //nolint:gosec // dialect placeholders only; values are bound
			p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+d.Now()+")",
		r.id, key, operation, fmt.Sprintf("%x", fp), "seeded-"+key); err != nil {
		r.t.Fatalf("seed receipt: %s", r.env.DB.Describe("seed", err))
	}
}

// deleteReceipt deletes the receipt as an owner that has finished would.
func (r *rig) deleteReceipt(key string) {
	r.t.Helper()
	p := r.env.DB.Dialect().Placeholder
	if _, err := r.env.Owner.ExecContext(r.t.Context(),
		"DELETE FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2), r.id, key); err != nil { //nolint:gosec // dialect placeholders only; values are bound
		r.t.Fatalf("delete receipt: %s", r.env.DB.Describe("delete", err))
	}
}

// outcome is what a Run returned.
type outcome struct {
	res      ports.IdemResult
	replayed bool
	err      error
}

// call is a request running in a goroutine: out receives its outcome once,
// and done its error once (the channel storetest's WaitForLockWaiter watches
// to fail a test whose request finished before the overlap).
type call struct {
	out  chan outcome
	done chan error
}

// async runs the request on st in a goroutine.
func (r *rig) async(st *idempotency.Store, req ports.IdemRequest, body do) *call {
	c := &call{out: make(chan outcome, 1), done: make(chan error, 1)}
	ctx := r.t.Context()
	go func() {
		res, replayed, err := st.Run(ctx, req, allow, body)
		c.done <- err
		c.out <- outcome{res, replayed, err}
	}()
	return c
}

func (r *rig) wait(c *call, what string) outcome {
	r.t.Helper()
	select {
	case o := <-c.out:
		return o
	case <-time.After(60 * time.Second):
		r.t.Fatalf("%s did not finish", what)
	}
	return outcome{}
}

// held is a point that a test has paused, scoped so the test can register the
// same point again later (hook.Pause holds the first arrival once per
// registration).
type held struct {
	tb      *scopedTB
	Reached <-chan struct{}
	release func()
}

// scopedTB collects the cleanups hook.Pause registers, so a test can run them
// before the test ends.
type scopedTB struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (s *scopedTB) Cleanup(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, f)
}

func (s *scopedTB) run() {
	s.mu.Lock()
	cs := s.cleanups
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(cs) - 1; i >= 0; i-- {
		cs[i]()
	}
}

// hold pauses point until Release; Drop unregisters it (and releases). The
// test's own cleanup drops it too.
func hold(t *testing.T, point string) *held {
	t.Helper()
	tb := &scopedTB{TB: t}
	reached, release := hook.Pause(tb, point)
	h := &held{tb: tb, Reached: reached, release: release}
	t.Cleanup(h.Drop)
	return h
}

// Release lets the held goroutine go on.
func (h *held) Release() { h.release() }

// Drop releases the point and removes it, so it can be registered again.
func (h *held) Drop() { h.tb.run() }

// await waits for the point to be reached.
func (h *held) await(t *testing.T, what string) {
	t.Helper()
	select {
	case <-h.Reached:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s was not reached", what)
	}
}

// inDo is the point the tests' bodies reach after their first statement, so a
// test can hold a request inside its mutation transaction.
const inDo = "idempotency_test.in_do"

// pausing wraps a body so it reaches inDo after its own statements.
func pausing(body do) do {
	return func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		res, err := body(ctx, tx)
		if err != nil {
			return res, err
		}
		hook.Reach(ctx, inDo)
		return res, nil
	}
}

// within runs f and fails the test when it takes longer than d; it returns how long f took.
func within(t *testing.T, d time.Duration, f func()) time.Duration {
	t.Helper()
	start := time.Now()
	f()
	took := time.Since(start)
	if took > d {
		t.Fatalf("took %s, want at most %s", took, d)
	}
	return took
}

// gate watches the reclaim's locking statement: the second request is held
// immediately before it, released, and the time the statement returns is
// recorded, so a test can prove the statement waited for the owner's lock.
type gate struct {
	before, after *held
	arrived       chan time.Time
}

// newGate registers both points; call it after every request that must pass
// them unobserved has done so (hook.Pause holds the first arrival).
func newGate(t *testing.T) *gate {
	t.Helper()
	g := &gate{
		before:  hold(t, "idempotency.before_reclaim_lock"),
		after:   hold(t, "idempotency.after_reclaim_lock"),
		arrived: make(chan time.Time, 1),
	}
	ctx := t.Context()
	go func() {
		select {
		case <-g.after.Reached:
			g.arrived <- time.Now()
		case <-ctx.Done():
		}
	}()
	return g
}

// open waits until the request is about to run its locking statement, lets it
// run, and returns the time it was let go.
func (g *gate) open(t *testing.T) time.Time {
	t.Helper()
	g.before.await(t, "the reclaim's locking statement")
	t0 := time.Now()
	g.before.Release()
	return t0
}

// finish waits for the locking statement to return, lets the request go on
// (the request stays held at the point until then, so call it before waiting
// for the request), and fails the test unless the statement returned more than
// atLeast after t0 and, when released is set, after the owner's lock was
// released at that time.
func (g *gate) finish(t *testing.T, t0, released time.Time, atLeast time.Duration) {
	t.Helper()
	select {
	case at := <-g.arrived:
		g.after.Release()
		if took := at.Sub(t0); took <= atLeast {
			t.Fatalf("the locking statement returned %s after it was let go, want more than %s (it did not wait)", took, atLeast)
		}
		if !released.IsZero() && !at.After(released) {
			t.Fatalf("the locking statement returned %s before the owner released its lock (it did not wait)", released.Sub(at))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the locking statement did not return")
	}
}

// ownerHold is how long the tests keep the owner's lock after the second
// request's locking statement started: well inside store.LockWait.
const ownerHold = 500 * time.Millisecond
