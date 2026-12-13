package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// TestJudge pins the four cases and their order: a released key is free
// whatever its operation and hash; then another operation or hash; then a
// completed receipt; then one still in progress.
func TestJudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  receipt
		op   string
		hash string
		want verdict
	}{
		{"released in progress, other body", receipt{operation: "a", hash: "h", released: true}, "b", "x", released},
		{"released completed, other op", receipt{operation: "a", hash: "h", completed: true, released: true}, "b", "h", released},
		{"released, same", receipt{operation: "a", hash: "h", released: true}, "a", "h", released},
		{"mismatch in progress (operation)", receipt{operation: "a", hash: "h"}, "b", "h", mismatch},
		{"mismatch in progress (hash)", receipt{operation: "a", hash: "h"}, "a", "x", mismatch},
		{"mismatch completed (hash)", receipt{operation: "a", hash: "h", completed: true}, "a", "x", mismatch},
		{"completed same", receipt{operation: "a", hash: "h", completed: true}, "a", "h", replay},
		{"in progress same", receipt{operation: "a", hash: "h"}, "a", "h", inUse},
	} {
		if got := judge(tc.rec, tc.op, tc.hash); got != tc.want {
			t.Errorf("%s: judge = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestAnswer: the verdicts other than released map to the seam's answers, and
// released is refused (the caller reclaims it first).
func TestAnswer(t *testing.T) {
	rec := receipt{result: ports.IdemResult{Status: 201, ID: 7}}
	if _, _, err := answer(mismatch, rec); !errors.Is(err, ports.ErrKeyMismatch) {
		t.Errorf("mismatch: %v", err)
	}
	if _, _, err := answer(inUse, rec); !errors.Is(err, ports.ErrKeyInUse) {
		t.Errorf("in use: %v", err)
	}
	if _, res, err := answer(replay, rec); err != nil || res == nil || res.ID != 7 {
		t.Errorf("replay: %+v %v", res, err)
	}
	if _, _, err := answer(released, rec); err == nil {
		t.Error("released must not be answered")
	}
}

func TestStorable(t *testing.T) {
	for code, want := range map[problem.Code]bool{
		problem.Conflict: true, problem.ValidationFailed: true,
		problem.Forbidden: false, problem.Unauthenticated: false, problem.NotFound: false, problem.Unavailable: false,
		problem.RateLimited: false, problem.Internal: false,
	} {
		if got := storable(problem.New(code, "x")); got != want {
			t.Errorf("storable(%s) = %v, want %v", code, got, want)
		}
	}
	retry := problem.New(problem.Conflict, "x")
	retry.Retryable = true
	if storable(retry) {
		t.Error("a retryable problem must not be stored")
	}
}

func TestStoredProblem(t *testing.T) {
	pe, err := storedProblem("validation", `[{"member":"name","reason":"too_long"}]`)
	if err != nil || pe.Code != problem.ValidationFailed || pe.Retryable || len(pe.Errors) != 1 || pe.Errors[0].Member != "name" {
		t.Fatalf("storedProblem = %+v, %v", pe, err)
	}
	if _, err := storedProblem("no_such_code", ""); err == nil {
		t.Error("an unknown code must be refused")
	}
	if _, err := storedProblem("conflict", "{not json"); err == nil {
		t.Error("damaged errors must be refused")
	}
	if pe, err := storedProblem("conflict", ""); err != nil || len(pe.Errors) != 0 {
		t.Errorf("no errors: %+v %v", pe, err)
	}
}

func TestNewAttempt(t *testing.T) {
	a, err := newAttempt()
	b, _ := newAttempt()
	if err != nil || len(a) != 32 || a == b {
		t.Errorf("attempts %q %q (%v)", a, b, err)
	}
}

func TestNewStore_NilDBAnswersErrNoStore(t *testing.T) {
	st := NewStore(nil, 0)
	ran := false
	do := func(context.Context, *sql.Tx) (ports.IdemResult, error) { ran = true; return ports.IdemResult{}, nil }
	for _, key := range []string{"", "k"} {
		if _, _, err := st.Run(t.Context(), ports.IdemRequest{IdentityID: 1, Operation: "x", Key: key}, func(context.Context) error { return nil }, do); !errors.Is(err, ports.ErrNoStore) {
			t.Errorf("key %q: %v, want ErrNoStore", key, err)
		}
	}
	if ran {
		t.Error("do ran with no store")
	}
}

func TestNewStore_NonPositiveRetentionPanics(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Hour} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("retention %s did not panic", d)
				}
			}()
			NewStore(new(store.DB), d)
		}()
	}
}
