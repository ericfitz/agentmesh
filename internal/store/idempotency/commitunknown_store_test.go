//go:build store

package idempotency_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// cutter makes sockets whose COMMIT goes out and whose answer never comes
// back: once armed, the next write of a wrapped socket (the test arms it
// while the request is held just before its COMMIT, so that write is the
// COMMIT) is the last, and every later read and write on that socket fails
// as if the peer had reset it. With dropCommit the COMMIT is swallowed
// instead, so the server never sees it. storetest.Freezer cannot do this:
// it swallows every write after the freeze, so a commit could never land.
type cutter struct {
	armed      atomic.Bool
	dropCommit bool
}

func (k *cutter) wrap(c net.Conn) net.Conn { return &cutConn{Conn: c, k: k} }

type cutConn struct {
	net.Conn
	k   *cutter
	cut atomic.Bool
}

func reset(op string) error {
	return &net.OpError{Op: op, Net: "tcp", Err: syscall.ECONNRESET}
}

func (c *cutConn) Write(b []byte) (int, error) {
	if c.cut.Load() {
		return 0, reset("write")
	}
	if c.k.armed.CompareAndSwap(true, false) {
		c.cut.Store(true)
		if c.k.dropCommit {
			return len(b), nil
		}
	}
	return c.Conn.Write(b)
}

func (c *cutConn) Read(b []byte) (int, error) {
	if c.cut.Load() {
		return 0, reset("read")
	}
	return c.Conn.Read(b)
}

// TestIdempotency_CommitUnknown is issue 82: the commit that completes a
// receipt (a result at mutate's step 8, a stored problem at storeProblem)
// goes out and its answer is lost. The receipt must be left as the database
// has it: when the commit landed a retry replays the stored answer and nothing
// runs twice; when it did not land the receipt stays in progress and the key
// is in use, so nothing runs twice either.
func TestIdempotency_CommitUnknown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, tc := range []struct {
			name    string
			problem bool // storeProblem's commit, else mutate's
			lands   bool
		}{
			{"result commit landed", false, true},
			{"result commit lost", false, false},
			{"problem commit landed", true, true},
			{"problem commit lost", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t, env)
				k := &cutter{dropCommit: !tc.lands}
				cfg := env.Config
				cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
				db, err := store.OpenForTest(t.Context(), cfg, k.wrap)
				if err != nil {
					t.Fatal(env.DB.Describe("open", err))
				}
				t.Cleanup(func() { _ = db.Close() })
				cutStore := idempotency.NewStore(db, 24*time.Hour)

				var ran atomic.Int32
				conflict := problem.New(problem.Conflict, "the name is taken")
				body := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
					ran.Add(1)
					if tc.problem {
						return ports.IdemResult{Problem: conflict}, nil
					}
					return r.ins()(ctx, tx)
				}
				point := "idempotency.before_commit"
				if tc.problem {
					point = "idempotency.before_problem_commit"
				}
				req := r.req("create_thing", "k", "body")
				h := hold(t, point)
				type out struct {
					res ports.IdemResult
					err error
				}
				done := make(chan out, 1)
				go func() {
					res, _, err := cutStore.Run(t.Context(), req, allow, body)
					done <- out{res, err}
				}()
				h.await(t, point)
				k.armed.Store(true)
				h.Release()
				var got out
				select {
				case got = <-done:
				case <-time.After(60 * time.Second):
					t.Fatal("the request did not finish")
				}
				if !errors.Is(got.err, store.ErrCommitUnknown) {
					t.Fatalf("Run = %+v, %v; want ErrCommitUnknown", got.res, got.err)
				}
				if got.res != (ports.IdemResult{}) {
					t.Fatalf("an unknown commit returned a result: %+v", got.res)
				}
				if n := r.receipts("k"); n != 1 {
					t.Fatalf("the receipt was deleted: %d receipts", n)
				}

				retried := make(chan struct{}, 1)
				retry := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
					retried <- struct{}{}
					return r.ins()(ctx, tx)
				}
				if !tc.lands {
					// The server never saw the COMMIT: the receipt is still in
					// progress and the key is in use; nothing ran twice.
					if w := r.row("k"); w.completed {
						t.Fatal("the receipt completed though its commit never arrived")
					}
					if _, _, err := r.run(req, retry); !errors.Is(err, ports.ErrKeyInUse) {
						t.Fatalf("retry = %v, want ErrKeyInUse", err)
					}
					if len(retried) != 0 || r.runs() != 0 {
						t.Fatal("a retry ran while the first request's receipt was in progress")
					}
					return
				}
				// The server got the COMMIT: wait for it to land.
				deadline := time.Now().Add(30 * time.Second)
				for !r.row("k").completed {
					if time.Now().After(deadline) {
						t.Fatal("the commit never landed")
					}
					time.Sleep(50 * time.Millisecond)
				}
				res, replayed, err := r.run(req, retry)
				if len(retried) != 0 {
					t.Fatal("the mutation ran again though the completed receipt exists")
				}
				if tc.problem {
					pe, ok := errors.AsType[*problem.Error](err)
					if err == nil {
						pe, ok = res.Problem, res.Problem != nil
					}
					if !replayed || !ok || pe.Code != problem.Conflict {
						t.Fatalf("retry = %+v, replayed %v, %v; want the stored conflict replayed", res, replayed, err)
					}
					return
				}
				if err != nil || !replayed || res != want {
					t.Fatalf("retry = %+v, replayed %v, %v; want %+v replayed", res, replayed, err, want)
				}
				if n := r.runs(); n != 1 {
					t.Fatalf("the mutation committed %d times, want 1", n)
				}
			})
		}
	})
}

// TestIdempotency_FirstAnswerTimeMatchesReplay: the first answer carries the
// time the database keeps (UTC, to the millisecond), so a replay returns the
// same value.
func TestIdempotency_FirstAnswerTimeMatchesReplay(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		fine := time.Date(2026, 1, 2, 3, 4, 5, 678_901_234, time.FixedZone("x", 3600))
		first, replayed := r.mustRun(req, func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			return ports.IdemResult{Status: 200, Time: fine}, nil
		})
		if replayed {
			t.Fatal("the first call replayed")
		}
		again, replayed := r.mustRun(req, r.ins())
		if !replayed {
			t.Fatal("the second call did not replay")
		}
		if !first.Time.Equal(again.Time) || first.Time.Location() != again.Time.Location() {
			t.Fatalf("first answer time %v, replay %v", first.Time, again.Time)
		}
		if w := fine.UTC().Truncate(time.Millisecond); !first.Time.Equal(w) {
			t.Fatalf("first answer time %v, want %v", first.Time, w)
		}
	})
}
