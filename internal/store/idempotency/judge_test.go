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

// TestStorable classifies every code of internal/problem as stored or never
// stored; a code in neither list fails, so a new code is decided here.
func TestStorable(t *testing.T) {
	stored := []problem.Code{problem.ValidationFailed, problem.Conflict, problem.Replaced,
		problem.PayloadTooLarge, problem.InspectionRejected}
	never := []problem.Code{problem.Unauthenticated, problem.Forbidden, problem.NotFound, problem.SessionLapsed,
		problem.RateLimited, problem.Internal, problem.NotImplemented, problem.Unavailable}
	want := map[problem.Code]bool{}
	for _, c := range stored {
		want[c] = true
	}
	for _, c := range never {
		if want[c] {
			t.Fatalf("%s is in both lists", c)
		}
		want[c] = false
	}
	for _, c := range problem.Codes() {
		w, ok := want[c]
		if !ok {
			t.Errorf("code %s is in neither list: decide whether api-52 stores it", c)
			continue
		}
		if got := storable(&problem.Error{Code: c, Detail: "x"}); got != w {
			t.Errorf("storable(%s) = %v, want %v", c, got, w)
		}
		if storable(&problem.Error{Code: c, Detail: "x", Retryable: true}) {
			t.Errorf("a retryable %s must not be stored", c)
		}
	}
	if len(want) != len(problem.Codes()) {
		t.Errorf("the lists name %d codes, problem declares %d", len(want), len(problem.Codes()))
	}
	if storable(&problem.Error{Code: problem.Code("bogus")}) {
		t.Error("an unknown code must not be stored")
	}
	if len(storedCodes) != len(stored) {
		t.Errorf("storedCodes has %d codes, the test lists %d", len(storedCodes), len(stored))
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

func TestStoredTime(t *testing.T) {
	in := time.Date(2026, 1, 2, 3, 4, 5, 678_901_234, time.FixedZone("x", 3600))
	want := time.Date(2026, 1, 2, 2, 4, 5, 678_000_000, time.UTC)
	if got := storedTime(in); !got.Equal(want) || got.Location() != time.UTC {
		t.Errorf("storedTime = %v, want %v", got, want)
	}
	if got := storedTime(time.Time{}); !got.IsZero() {
		t.Errorf("storedTime(zero) = %v", got)
	}
}
