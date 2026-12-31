//go:build store

package idempotency_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func sameResult(t *testing.T, got, w ports.IdemResult) {
	t.Helper()
	if got.Status != w.Status || got.ID != w.ID || got.Seq != w.Seq || got.Ref != w.Ref || !got.Time.Equal(w.Time) {
		t.Fatalf("result %+v, want %+v", got, w)
	}
}

func TestRule_api_51_ReplaySameRequest(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k1", "body")
		res, replayed := r.mustRun(req, r.ins())
		if replayed {
			t.Fatal("the first run is not a replay")
		}
		sameResult(t, res, want)
		res, replayed = r.mustRun(req, r.ins())
		if !replayed {
			t.Fatal("the second run must be a replay")
		}
		sameResult(t, res, want)
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
	})
}

func TestRule_api_51_Mismatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		// A completed receipt.
		r.mustRun(r.req("create_thing", "done", "body"), r.ins())
		// An in-progress receipt of a request that died after its claim.
		r.seed("busy", "create_thing", "body")
		for _, key := range []string{"done", "busy"} {
			for name, req := range map[string]ports.IdemRequest{
				"operation": r.req("other_thing", key, "body"),
				"body":      r.req("create_thing", key, "other body"),
			} {
				if _, _, err := r.run(req, r.ins()); !errors.Is(err, ports.ErrKeyMismatch) {
					t.Fatalf("%s receipt, another %s: %v, want ErrKeyMismatch", key, name, err)
				}
			}
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want only the first", n)
		}
	})
}

func TestRule_api_51_ScopedPerIdentity(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := newRig(t, env), newRig(t, env)
		// One table for both so the runs can be counted together.
		b.table = a.table
		for _, r := range []*rig{a, b} {
			if _, replayed := r.mustRun(r.req("create_thing", "same-key", "body"), a.ins()); replayed {
				t.Fatal("another identity's key is not this identity's replay")
			}
		}
		if n := a.runs(); n != 2 {
			t.Fatalf("do ran %d times, want 2", n)
		}
	})
}

func TestRule_api_51_ConcurrentSameKey(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		other := idempotency.NewStore(env.SecondPool(t), 24*time.Hour)

		// The first request is held inside do until the second has answered.
		h := hold(t, inDo)
		req := r.req("create_thing", "held", "body")
		first := r.async(r.st, req, pausing(r.ins()))
		h.await(t, "the first request inside do")
		_, _, err := other.Run(t.Context(), req, allow, r.ins())
		if !errors.Is(err, ports.ErrKeyInUse) {
			t.Fatalf("the second request: %v, want ErrKeyInUse", err)
		}
		h.Release()
		if o := r.wait(first, "the first request"); o.err != nil || o.replayed {
			t.Fatalf("the first request: %+v", o)
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
		h.Drop()

		// Unsynchronized rounds: do ran once per round; the other call is a
		// conflict or a replay.
		for i := range 50 {
			key := fmt.Sprintf("round-%d", i)
			rq := r.req("create_thing", key, "body")
			a := r.async(r.st, rq, r.ins())
			b := r.async(other, rq, r.ins())
			oa, ob := r.wait(a, "round call a"), r.wait(b, "round call b")
			fresh := 0
			for _, o := range []outcome{oa, ob} {
				switch {
				case o.err == nil && !o.replayed:
					fresh++
				case o.err == nil && o.replayed:
				case errors.Is(o.err, ports.ErrKeyInUse):
				default:
					t.Fatalf("round %d: %v", i, env.DB.Describe("round", o.err))
				}
			}
			if fresh != 1 {
				t.Fatalf("round %d: %d fresh runs (%+v, %+v), want 1", i, fresh, oa, ob)
			}
		}
		if n := r.runs(); n != 51 {
			t.Fatalf("do ran %d times, want 51", n)
		}
	})
}

func TestRule_api_51_TakeoverAfter60s(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		h := hold(t, "idempotency.before_mutation")
		first := r.async(r.st, req, r.ins())
		h.await(t, "the first request after its claim")
		r.age("k", "started_at", 61)

		// The second request takes the key over and runs.
		if _, replayed := r.mustRun(req, r.ins()); replayed {
			t.Fatal("the takeover is a fresh run")
		}
		// The first, released, finds no row under its attempt and never runs do.
		h.Release()
		o := r.wait(first, "the first request")
		if !errors.Is(o.err, ports.ErrKeyInUse) {
			t.Fatalf("the first request: %+v, want ErrKeyInUse", o)
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
	})
}

// holdInsideDo starts a request that holds its receipt's row lock inside do
// with started_at aged 61 seconds, and returns the point it is held at.
func holdInsideDo(t *testing.T, r *rig, req ports.IdemRequest) (first *call, inside *held) {
	t.Helper()
	before := hold(t, "idempotency.before_mutation")
	inside = hold(t, inDo)
	first = r.async(r.st, req, pausing(r.ins()))
	before.await(t, "the first request after its claim")
	r.age(req.Key, "started_at", 61) // no lock is held yet
	before.Release()
	inside.await(t, "the first request inside do")
	return first, inside
}

func TestRule_api_51_OwnerStillRunning(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		lockWait := 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			lockWait = time.Second
		}
		defer store.SetLockWaitForTest(lockWait)()
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		first, inside := holdInsideDo(t, r, req)

		var err error
		within(t, lockWait+2*time.Second, func() { _, _, err = r.run(req, r.ins()) })
		if !errors.Is(err, ports.ErrKeyInUse) {
			t.Fatalf("the second request: %v, want ErrKeyInUse", err)
		}
		inside.Release()
		if o := r.wait(first, "the first request"); o.err != nil || o.replayed {
			t.Fatalf("the first request: %+v", o)
		}
		res, replayed := r.mustRun(req, r.ins())
		if !replayed {
			t.Fatal("a third request replays the first's result")
		}
		sameResult(t, res, want)
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
	})
}

// TestRule_api_51_OwnerFinishesDuringReclaimWait: the second request judged the
// row released before the first committed, waits for its lock, and must judge the
// row again under the lock: it replays the first's result (or is a mismatch for
// another body) and does not run again.
func TestRule_api_51_OwnerFinishesDuringReclaimWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		err  error
	}{
		{"same body", "body", nil},
		{"other body", "other body", ports.ErrKeyMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
				r := newRig(t, env)
				req := r.req("create_thing", "k", "body")
				first, inside := holdInsideDo(t, r, req)
				attempt := r.row("k").attempt

				rec := hold(t, "idempotency.before_reclaim")
				g := newGate(t)
				second := r.async(r.st, r.req("create_thing", "k", tc.body), r.ins())
				rec.await(t, "the second request's reclaim (it judged the row released)")
				rec.Release()
				t0 := g.open(t) // the second's locking statement starts and blocks on the first's row lock
				time.Sleep(ownerHold)
				released := time.Now()
				inside.Release()

				if o := r.wait(first, "the first request"); o.err != nil || o.replayed {
					t.Fatalf("the first request: %+v", o)
				}
				g.finish(t, t0, released, ownerHold)
				o := r.wait(second, "the second request")
				if tc.err != nil {
					if !errors.Is(o.err, tc.err) {
						t.Fatalf("the second request: %+v, want %v", o, tc.err)
					}
				} else {
					if o.err != nil || !o.replayed {
						t.Fatalf("the second request: %+v, want a replay", o)
					}
					sameResult(t, o.res, want)
				}
				if n := r.runs(); n != 1 {
					t.Fatalf("do ran %d times, want 1", n)
				}
				got := r.row("k")
				if got.attempt != attempt || !got.completed || got.resultID.Int64 != want.ID {
					t.Fatalf("the receipt changed: %+v, want attempt %s completed with result %d", got, attempt, want.ID)
				}
			})
		})
	}
}

func TestRule_api_51_ClaimFindsNoRow(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		t.Run("deleted before the read", func(t *testing.T) {
			r := newRig(t, env)
			req := r.req("create_thing", "k", "body")
			r.seed("k", "create_thing", "body")
			h := hold(t, "idempotency.after_conflict")
			ch := r.async(r.st, req, r.ins())
			h.await(t, "the unique violation")
			r.deleteReceipt("k")
			h.Release()
			o := r.wait(ch, "the request")
			if o.err != nil || o.replayed {
				t.Fatalf("the request: %+v, want one fresh run", o)
			}
			if n := r.runs(); n != 1 || !r.row("k").completed {
				t.Fatalf("do ran %d times, receipt %+v", n, r.row("k"))
			}
		})

		t.Run("deleted twice", func(t *testing.T) {
			r := newRig(t, env)
			req := r.req("create_thing", "k", "body")
			r.seed("k", "create_thing", "body")
			h1 := hold(t, "idempotency.after_conflict")
			ch := r.async(r.st, req, r.ins())
			h1.await(t, "the first unique violation")
			r.deleteReceipt("k")
			h2 := hold(t, "idempotency.before_claim")
			h1.Release()
			h1.Drop()
			h2.await(t, "the second claim")
			r.seed("k", "create_thing", "body") // put back before the second insert
			h3 := hold(t, "idempotency.after_conflict")
			h2.Release()
			h3.await(t, "the second unique violation")
			r.deleteReceipt("k") // and deleted again before the second read
			h3.Release()
			o := r.wait(ch, "the request")
			if !errors.Is(o.err, ports.ErrKeyInUse) {
				t.Fatalf("the request: %+v, want ErrKeyInUse", o)
			}
			if n, rc := r.runs(), r.receipts("k"); n != 0 || rc != 0 {
				t.Fatalf("do ran %d times and %d receipts exist; want neither (no third insert)", n, rc)
			}
		})

		t.Run("deleted while the reclaim waits", func(t *testing.T) {
			r := newRig(t, env)
			req := r.req("create_thing", "k", "body")
			r.seed("k", "create_thing", "body")
			r.age("k", "started_at", 61)
			// The owner connection holds the row, as an owner inside its transaction does.
			otx, err := env.Owner.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = otx.Rollback() }()
			p := env.DB.Dialect().Placeholder
			var id int64
			if err := otx.QueryRowContext(t.Context(),
				"SELECT id FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2)+" FOR UPDATE", r.id, "k").Scan(&id); err != nil {
				t.Fatal(err)
			}
			g := newGate(t)
			ch := r.async(r.st, req, r.ins())
			t0 := g.open(t)
			time.Sleep(ownerHold)
			if _, err := otx.ExecContext(t.Context(), "DELETE FROM idem_receipts WHERE id = "+p(1), id); err != nil { //nolint:gosec // dialect placeholder only; the id is bound
				t.Fatal(err)
			}
			released := time.Now()
			if err := otx.Commit(); err != nil {
				t.Fatal(err)
			}
			g.finish(t, t0, released, ownerHold)
			o := r.wait(ch, "the request")
			if o.err != nil || o.replayed {
				t.Fatalf("the request: %+v, want one fresh run", o)
			}
			if n := r.runs(); n != 1 {
				t.Fatalf("do ran %d times, want 1", n)
			}
		})
	})
}

func TestRule_api_51_StaleInFlightOtherBody(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		r.seed("stale", "create_thing", "body")
		r.age("stale", "started_at", 61)
		req := r.req("other_thing", "stale", "other body")
		if _, replayed := r.mustRun(req, r.ins()); replayed {
			t.Fatal("a released key runs fresh")
		}
		got := r.row("stale")
		if got.operation != "other_thing" || !got.completed {
			t.Fatalf("the row after the reuse: %+v", got)
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}

		r.seed("recent", "create_thing", "body")
		r.age("recent", "started_at", 59)
		if _, _, err := r.run(r.req("other_thing", "recent", "other body"), r.ins()); !errors.Is(err, ports.ErrKeyMismatch) {
			t.Fatalf("at 59 seconds: %v, want ErrKeyMismatch", err)
		}
	})
}

func TestRule_api_51_NoTakeoverBefore60s(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		r.seed("k", "create_thing", "body")
		r.age("k", "started_at", 59)
		if _, _, err := r.run(r.req("create_thing", "k", "body"), r.ins()); !errors.Is(err, ports.ErrKeyInUse) {
			t.Fatalf("at 59 seconds: %v, want ErrKeyInUse", err)
		}
		if n := r.runs(); n != 0 {
			t.Fatalf("do ran %d times, want 0", n)
		}
	})
}

func TestRule_api_51_AuthorizeFirst(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		// A failing authorize on a fresh run leaves no receipt and never calls do.
		refused := errors.New("refused")
		ran := false
		if _, _, err := r.st.Run(t.Context(), r.req("create_thing", "fresh", "body"), func(context.Context) error { return refused },
			func(context.Context, *sql.Tx) (ports.IdemResult, error) { ran = true; return ports.IdemResult{}, nil }); !errors.Is(err, refused) {
			t.Fatalf("refused fresh run: %v", err)
		}
		if rc := r.receipts("fresh"); ran || rc != 0 {
			t.Fatalf("do ran %v and %d receipts exist after a refused fresh run", ran, rc)
		}

		authorized := 0
		auth := func(context.Context) error { authorized++; return nil }
		body := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			if authorized != 1 {
				t.Errorf("do ran after %d authorizations, want 1", authorized)
			}
			return r.ins()(ctx, tx)
		}
		if _, _, err := r.st.Run(t.Context(), req, auth, body); err != nil {
			t.Fatal(err)
		}

		// A replay that is no longer authorized returns no result.
		denied := errors.New("denied")
		res, replayed, err := r.st.Run(t.Context(), req, func(context.Context) error { return denied }, r.ins())
		if !errors.Is(err, denied) || replayed || res != (ports.IdemResult{}) {
			t.Fatalf("denied replay: %+v %v %v", res, replayed, err)
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
	})
}

func TestRule_api_51_ExpiredReceiptReclaimed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		t.Run("another body runs fresh", func(t *testing.T) {
			r := newRig(t, env)
			r.mustRun(r.req("create_thing", "k", "body"), r.ins())
			r.age("k", "completed_at", 25*3600)
			if _, replayed := r.mustRun(r.req("other_thing", "k", "other body"), r.ins()); replayed {
				t.Fatal("an expired receipt is free")
			}
			if n, rc := r.runs(), r.receipts("k"); n != 2 || rc != 1 {
				t.Fatalf("do ran %d times (want 2), %d receipts for the key (want 1)", n, rc)
			}
		})

		// Two requests with one body that reclaim one expired receipt run do once.
		expired := func(t *testing.T) (*rig, ports.IdemRequest) {
			r := newRig(t, env)
			req := r.req("create_thing", "k", "body")
			r.mustRun(req, r.ins())
			r.age("k", "completed_at", 25*3600)
			return r, req
		}

		t.Run("first holds its lock until the second has answered", func(t *testing.T) {
			lockWait, atLeast := 500*time.Millisecond, 250*time.Millisecond
			if env.Engine == dialect.Oracle {
				lockWait, atLeast = 2*time.Second, 500*time.Millisecond
			}
			defer store.SetLockWaitForTest(lockWait)()
			r, req := expired(t)
			rec := hold(t, "idempotency.before_reclaim")
			second := r.async(r.st, req, r.ins())
			rec.await(t, "the second request after reading the row released")
			inside := hold(t, inDo)
			first := r.async(r.st, req, pausing(r.ins()))
			inside.await(t, "the first request inside do")
			g := newGate(t)
			rec.Release()
			t0 := g.open(t)
			// The second's lock wait times out while the first still holds the row; the
			// statement's return (an error) is held at the point until finish releases it.
			g.finish(t, t0, time.Time{}, atLeast) // Oracle may give up up to a second early
			o := r.wait(second, "the second request")
			if !errors.Is(o.err, ports.ErrKeyInUse) {
				t.Fatalf("the second request: %+v, want ErrKeyInUse when its lock wait ends", o)
			}
			inside.Release()
			if o := r.wait(first, "the first request"); o.err != nil || o.replayed {
				t.Fatalf("the first request: %+v", o)
			}
			if n := r.runs(); n != 2 { // the original run and the first's
				t.Fatalf("do ran %d times, want 2", n)
			}
		})

		t.Run("first released while the second waits", func(t *testing.T) {
			r, req := expired(t)
			rec := hold(t, "idempotency.before_reclaim")
			second := r.async(r.st, req, r.ins())
			rec.await(t, "the second request after reading the row released")
			before := hold(t, "idempotency.before_mutation")
			first := r.async(r.st, req, r.ins())
			before.await(t, "the first request after resetting the row")

			// The owner connection holds the row while the second waits for it.
			otx, err := env.Owner.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = otx.Rollback() }()
			p := env.DB.Dialect().Placeholder
			var id int64
			if err := otx.QueryRowContext(t.Context(),
				"SELECT id FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2)+" FOR UPDATE", r.id, "k").Scan(&id); err != nil {
				t.Fatal(err)
			}
			g := newGate(t)
			rec.Release()
			t0 := g.open(t)
			time.Sleep(ownerHold)
			released := time.Now()
			if err := otx.Commit(); err != nil {
				t.Fatal(err)
			}
			g.finish(t, t0, released, ownerHold)
			o := r.wait(second, "the second request")
			if !errors.Is(o.err, ports.ErrKeyInUse) {
				t.Fatalf("the second request: %+v, want ErrKeyInUse (the row is in progress under the lock)", o)
			}
			before.Release()
			if o := r.wait(first, "the first request"); o.err != nil || o.replayed {
				t.Fatalf("the first request: %+v", o)
			}
			if n := r.runs(); n != 2 {
				t.Fatalf("do ran %d times, want 2", n)
			}
		})
	})
}

func TestRule_api_52_RetryableStoresNothing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		boom := errors.New("a retryable failure")
		_, _, err := r.run(req, func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			if _, err := r.ins()(ctx, tx); err != nil {
				return ports.IdemResult{}, err
			}
			return ports.IdemResult{}, boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Run: %v, want the body's error", err)
		}
		if n, rc := r.runs(), r.receipts("k"); n != 0 || rc != 0 {
			t.Fatalf("%d rows and %d receipts remain, want none", n, rc)
		}
		if _, replayed := r.mustRun(req, r.ins()); replayed {
			t.Fatal("the next call runs")
		}
	})
}

func TestRule_api_52_NonRetryableStored(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		calls := 0
		prob := problem.Validation(problem.MemberError{Member: "name", Reason: "taken"}, problem.MemberError{Member: "kind", Reason: "unknown"})
		body := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			calls++
			if _, err := r.ins()(ctx, tx); err != nil {
				return ports.IdemResult{}, err
			}
			return ports.IdemResult{Problem: prob}, nil
		}
		res, replayed := r.mustRun(req, body)
		if replayed || res.Problem == nil || res.Problem.Code != problem.ValidationFailed {
			t.Fatalf("first run: %+v replayed %v", res, replayed)
		}
		if n := r.runs(); n != 0 {
			t.Fatalf("the row do wrote before returning the Problem remains (%d rows)", n)
		}
		if w := r.row("k"); !w.completed || w.problemCode.String != string(problem.ValidationFailed) {
			t.Fatalf("receipt: %+v, want completed with the problem's code", w)
		}
		res, replayed = r.mustRun(req, body)
		if !replayed || res.Problem == nil || res.Problem.Code != problem.ValidationFailed || res.Problem.Retryable {
			t.Fatalf("replay: %+v replayed %v", res, replayed)
		}
		if len(res.Problem.Errors) != 2 || res.Problem.Errors[0] != prob.Errors[0] || res.Problem.Errors[1] != prob.Errors[1] {
			t.Fatalf("replayed errors %+v, want %+v", res.Problem.Errors, prob.Errors)
		}
		if calls != 1 {
			t.Fatalf("do ran %d times, want 1", calls)
		}
	})
}

// TestRule_api_52_ProblemAfterFailedStatement (regression for the database
// review's first blocking finding): a body whose INSERT fails with a unique
// violation and which returns a Problem gets its receipt stored. With the
// receipt completed inside the mutation transaction this fails on Postgres
// with SQLSTATE 25P02.
func TestRule_api_52_ProblemAfterFailedStatement(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		uniq := env.Unique("idem_u")
		pgDef, oraDef := "(n bigint PRIMARY KEY)", "(n NUMBER(19) PRIMARY KEY)"
		create, grant := "CREATE TABLE "+uniq+" "+pgDef, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+uniq+` TO "`+env.RuntimeRole+`"`
		drop := "DROP TABLE " + uniq //nolint:gosec // a test-chosen name
		if env.Engine == dialect.Oracle {
			create, grant = "CREATE TABLE "+uniq+" "+oraDef, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+uniq+` TO "`+strings.ToUpper(env.RuntimeRole)+`"`
			drop += " PURGE"
		}
		for _, st := range []string{create, grant} {
			if _, err := env.Owner.ExecContext(t.Context(), st); err != nil {
				t.Fatal(env.DB.Describe("create", err))
			}
		}
		t.Cleanup(func() { _, _ = env.Owner.ExecContext(context.WithoutCancel(t.Context()), drop) })
		if _, err := env.Owner.ExecContext(t.Context(), "INSERT INTO "+uniq+" (n) VALUES (1)"); err != nil { //nolint:gosec // a test-chosen name
			t.Fatal(err)
		}

		calls := 0
		prob := problem.New(problem.Conflict, "the name is taken")
		body := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			calls++
			_, err := tx.ExecContext(ctx, "INSERT INTO "+uniq+" (n) VALUES (1)") //nolint:gosec // a test-chosen name
			if env.DB.Class(err) != dialect.UniqueViolation {
				return ports.IdemResult{}, fmt.Errorf("the statement did not fail as a unique violation: %w", err)
			}
			return ports.IdemResult{Problem: prob}, nil
		}
		req := r.req("create_thing", "k", "body")
		res, replayed := r.mustRun(req, body)
		if replayed || res.Problem == nil || res.Problem.Code != problem.Conflict {
			t.Fatalf("first run: %+v replayed %v", res, replayed)
		}
		res, replayed = r.mustRun(req, body)
		if !replayed || res.Problem == nil || res.Problem.Code != problem.Conflict {
			t.Fatalf("second run: %+v replayed %v", res, replayed)
		}
		if calls != 1 {
			t.Fatalf("do ran %d times, want 1", calls)
		}
	})
}

// TestRule_api_52_NotFoundNotStored (ADR 0005 Decision 32): a body that returns
// a not_found Problem leaves no receipt, and a retry with the key runs it again.
func TestRule_api_52_NotFoundNotStored(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		calls := 0
		body := func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			calls++
			return ports.IdemResult{Problem: problem.New(problem.NotFound, "no such object")}, nil
		}
		for i := 1; i <= 2; i++ {
			_, replayed, err := r.run(req, body)
			if pe, ok := errors.AsType[*problem.Error](err); !ok || pe.Code != problem.NotFound || replayed {
				t.Fatalf("call %d: %v replayed %v, want a not_found problem", i, err, replayed)
			}
			if rc := r.receipts("k"); rc != 0 {
				t.Fatalf("call %d left %d receipts", i, rc)
			}
			if calls != i {
				t.Fatalf("after call %d do ran %d times, want %d", i, calls, i)
			}
		}
	})
}

func TestRule_api_52_DenialNotStored(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "k", "body")
		for _, code := range []problem.Code{problem.Forbidden, problem.Unauthenticated, problem.NotFound} {
			denial := problem.New(code, "no")
			// As an error, and as a result's Problem (which Run refuses to store).
			for name, body := range map[string]do{
				"error": func(context.Context, *sql.Tx) (ports.IdemResult, error) { return ports.IdemResult{}, denial },
				"result": func(context.Context, *sql.Tx) (ports.IdemResult, error) {
					return ports.IdemResult{Problem: denial}, nil
				},
			} {
				_, _, err := r.run(req, body)
				if pe, ok := errors.AsType[*problem.Error](err); !ok || pe.Code != code {
					t.Fatalf("%s as %s: %v, want the %s problem", code, name, err, code)
				}
				if rc := r.receipts("k"); rc != 0 {
					t.Fatalf("%s as %s left %d receipts", code, name, rc)
				}
			}
		}
		if _, replayed := r.mustRun(req, r.ins()); replayed {
			t.Fatal("the next call with the key runs")
		}
		if n := r.runs(); n != 1 {
			t.Fatalf("do ran %d times, want 1", n)
		}
	})
}

// TestIdempotency_ReceiptLockedFirst: the receipt row is locked before do
// runs anything (observed from another pool inside do), and the closing
// update follows the counter without waiting: the receipt completes with the
// seq do took. The statement log cannot wrap the transaction Run opens, so the
// order is proved by what a second connection observes and by the result.
func TestIdempotency_ReceiptLockedFirst(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		other := env.SecondPool(t)
		var lockErr error
		var seq int64
		body := func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			// Before anything else of do's: another connection cannot lock the receipt.
			lockErr = other.InTx(ctx, func(tx2 *sql.Tx) error {
				p := other.Dialect().Placeholder
				var id int64
				return tx2.QueryRowContext(ctx, "SELECT id FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2)+" FOR UPDATE NOWAIT", r.id, "k").Scan(&id)
			})
			var err error
			seq, _, err = counters.NextSeq(ctx, tx, env.DB.Dialect(), 1, store.LockWait)
			if err != nil {
				return ports.IdemResult{}, err
			}
			return ports.IdemResult{Status: 201, Seq: seq}, nil
		}
		res := mustOK(t, r, r.req("send", "k", "body"), body)
		if lockErr == nil || env.DB.Class(lockErr) != dialect.LockTimeout {
			t.Fatalf("another connection's lock on the receipt inside do: %v (class %v), want a lock failure", lockErr, env.DB.Class(lockErr))
		}
		if res.Seq != seq || seq == 0 {
			t.Fatalf("result seq %d, counter %d", res.Seq, seq)
		}
		replay, replayed := r.mustRun(r.req("send", "k", "body"), body)
		if !replayed || replay.Seq != seq {
			t.Fatalf("replay %+v replayed %v, want seq %d", replay, replayed, seq)
		}
	})
}

func mustOK(t *testing.T, r *rig, req ports.IdemRequest, body do) ports.IdemResult {
	t.Helper()
	res, replayed := r.mustRun(req, body)
	if replayed {
		t.Fatal("not a replay")
	}
	return res
}

func TestIdempotency_TakeoverApartFromRetention(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		r.st = idempotency.NewStore(env.DB, time.Hour)
		if idempotency.TakeoverAfter != 60*time.Second {
			t.Fatalf("TakeoverAfter = %s", idempotency.TakeoverAfter)
		}
		req := r.req("create_thing", "k", "body")
		r.seed("k", "create_thing", "body")
		r.age("k", "started_at", 59)
		if _, _, err := r.run(req, r.ins()); !errors.Is(err, ports.ErrKeyInUse) {
			t.Fatalf("at 59 seconds with a retention of one hour: %v, want ErrKeyInUse", err)
		}
		r.age("k", "started_at", 2)
		if _, replayed := r.mustRun(req, r.ins()); replayed {
			t.Fatal("at 61 seconds the key is free, whatever the retention")
		}
	})
}

func TestIdempotency_ErrorsOver4000Bytes(t *testing.T) {
	for _, n := range []int{32, 250} { // 250 errors are about 40 KB, past go-ora's 32767-byte plain-string limit
		t.Run(fmt.Sprintf("%d errors", n), func(t *testing.T) { errorsRoundTrip(t, n) })
	}
}

func errorsRoundTrip(t *testing.T, n int) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		var errs []problem.MemberError
		for i := range n {
			errs = append(errs, problem.MemberError{Member: fmt.Sprintf("%03d%s", i, strings.Repeat("m", 125)), Reason: "too_long"})
		}
		prob := problem.Validation(errs...)
		body := func(context.Context, *sql.Tx) (ports.IdemResult, error) { return ports.IdemResult{Problem: prob}, nil }
		req := r.req("create_thing", "k", "body")
		r.mustRun(req, body)
		res, replayed := r.mustRun(req, body)
		if !replayed || res.Problem == nil || len(res.Problem.Errors) != n {
			t.Fatalf("replay: %+v replayed %v", res, replayed)
		}
		for i, e := range res.Problem.Errors {
			if e != errs[i] {
				t.Fatalf("error %d changed: %+v", i, e)
			}
		}
	})
}

// TestIdempotency_NoKey: without a key do runs in one transaction; a Problem
// or an error rolls it back and nothing is stored.
func TestIdempotency_NoKey(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		req := r.req("create_thing", "", "body")
		prob := problem.New(problem.Conflict, "no")
		res, replayed, err := r.run(req, func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			if _, err := r.ins()(ctx, tx); err != nil {
				return ports.IdemResult{}, err
			}
			return ports.IdemResult{Problem: prob}, nil
		})
		if err != nil || replayed || res.Problem != prob {
			t.Fatalf("problem: %+v %v %v", res, replayed, err)
		}
		boom := errors.New("boom")
		if _, _, err := r.run(req, func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			if _, err := r.ins()(ctx, tx); err != nil {
				return ports.IdemResult{}, err
			}
			return ports.IdemResult{}, boom
		}); !errors.Is(err, boom) {
			t.Fatalf("error: %v", err)
		}
		if n := r.runs(); n != 0 {
			t.Fatalf("%d rows remain, want none", n)
		}
		r.mustRun(req, r.ins())
		r.mustRun(req, r.ins())
		if n := r.runs(); n != 2 {
			t.Fatalf("a keyless request runs every time: %d rows, want 2", n)
		}
		var rc int
		if err := env.Owner.QueryRowContext(t.Context(), "SELECT count(*) FROM idem_receipts WHERE identity_id = "+env.DB.Dialect().Placeholder(1), r.id).Scan(&rc); err != nil || rc != 0 {
			t.Fatalf("receipts: %d %v", rc, err)
		}
	})
}

// TestIdempotency_BadRequest: input outside the schema's bounds is refused
// before any statement, not left to a CHECK.
func TestIdempotency_BadRequest(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		for name, req := range map[string]ports.IdemRequest{
			"no identity":    {Operation: "x", Key: "k"},
			"no operation":   {IdentityID: r.id, Key: "k"},
			"long operation": {IdentityID: r.id, Operation: strings.Repeat("o", 41), Key: "k"},
			"long key":       {IdentityID: r.id, Operation: "x", Key: strings.Repeat("k", 129)},
		} {
			if _, _, err := r.run(req, r.ins()); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if n := r.runs(); n != 0 {
			t.Fatalf("do ran %d times", n)
		}
	})
}

// TestIdempotency_RollbackFailureIsNotSwallowed: a body that ends its own
// transaction and then returns a Problem cannot be rolled back, so Run returns
// the not-retried error and not the Problem, keyless and keyed; the keyed
// receipt is deleted so a retry runs.
func TestIdempotency_RollbackFailureIsNotSwallowed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newRig(t, env)
		prob := problem.New(problem.Conflict, "taken")
		ended := func(_ context.Context, tx *sql.Tx) (ports.IdemResult, error) {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			return ports.IdemResult{Problem: prob}, nil
		}
		for _, key := range []string{"", "k"} {
			res, replayed, err := r.run(r.req("create_thing", key, "body"), ended)
			if !errors.Is(err, store.ErrNotRetried) || replayed || res.Problem != nil {
				t.Fatalf("key %q: %+v %v %v, want store.ErrNotRetried and no Problem", key, res, replayed, err)
			}
		}
		if rc := r.receipts("k"); rc != 0 {
			t.Fatalf("%d receipts remain after the failed rollback, want none", rc)
		}
		if _, replayed := r.mustRun(r.req("create_thing", "k", "body"), r.ins()); replayed {
			t.Fatal("the retry runs")
		}
	})
}
