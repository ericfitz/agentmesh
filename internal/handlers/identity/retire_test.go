package identity

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func deadPast() time.Time { return time.Now().Add(-time.Second) }

func TestRetireError_SyntheticMapping(t *testing.T) {
	t.Run("synthetic_commit_unknown_preserved_even_after_tx_deadline", func(t *testing.T) {
		reqCtx := t.Context()
		txCtx, cancel := context.WithDeadline(reqCtx, deadPast())
		defer cancel()

		raw := errors.Join(store.ErrCommitUnknown, &network.OracleError{ErrCode: 1013})
		got := retireError(reqCtx, txCtx, kit.Deps{}, raw)
		if !errors.Is(got, store.ErrCommitUnknown) {
			t.Fatalf("lost store.ErrCommitUnknown wrapper: %v", got)
		}
		pe := problem.From(got)
		if pe.Code != problem.Unavailable || problem.Status(pe.Code) != http.StatusServiceUnavailable || pe.Retryable || pe.Detail != problem.DetailCommitUnknown {
			t.Fatalf("got %+v, want non-retryable 503 unavailable with DetailCommitUnknown", pe)
		}
	})

	t.Run("synthetic_inner_OnRetire_10s_deadline_with_Oracle_ORA-01013_and_ErrNotRetried_while_outer_15s_txCtx_is_live", func(t *testing.T) {
		reqCtx := t.Context()
		txCtx := t.Context() // outer 15s deadline has NOT expired

		// Mimics store.DB.InTx attemptError joining OnRetire's DeadlineExceeded,
		// Oracle's ORA-01013 rollback/cancel error, and store.ErrNotRetried.
		ora1013 := &network.OracleError{ErrCode: 1013, ErrMsg: "ORA-01013: user requested cancel of current operation"}
		raw := errors.Join(context.DeadlineExceeded, ora1013, store.ErrNotRetried)
		got := retireError(reqCtx, txCtx, kit.Deps{}, raw)
		if errors.Is(got, store.ErrCommitUnknown) {
			t.Fatalf("must not mark clean rollback as commit_unknown: %v", got)
		}
		pe := problem.From(got)
		if pe.Code != problem.Unavailable || problem.Status(pe.Code) != http.StatusServiceUnavailable || !pe.Retryable {
			t.Fatalf("got %+v, want retryable 503 unavailable", pe)
		}
	})

	t.Run("synthetic_outer_15s_txCtx_expired_with_bare_unclassified_ORA-01013", func(t *testing.T) {
		reqCtx := t.Context()
		txCtx, cancel := context.WithDeadline(reqCtx, deadPast())
		defer cancel()

		ora1013 := &network.OracleError{ErrCode: 1013, ErrMsg: "ORA-01013: user requested cancel of current operation"}
		got := retireError(reqCtx, txCtx, kit.Deps{}, ora1013)
		pe := problem.From(got)
		if pe.Code != problem.Unavailable || problem.Status(pe.Code) != http.StatusServiceUnavailable || !pe.Retryable {
			t.Fatalf("got %+v, want retryable 503 unavailable", pe)
		}
	})

	t.Run("synthetic_client_canceled_request_with_bare_unclassified_error_stays_internal", func(t *testing.T) {
		reqCtx, reqCancel := context.WithCancel(t.Context())
		reqCancel()
		txCtx, txCancel := context.WithDeadline(reqCtx, deadPast())
		defer txCancel()

		got := retireError(reqCtx, txCtx, kit.Deps{}, errors.New("unclassified"))
		pe := problem.From(got)
		if pe.Code != problem.Internal || problem.Status(pe.Code) != http.StatusInternalServerError {
			t.Fatalf("got %+v, want 500 internal", pe)
		}
	})

	t.Run("synthetic_domain_problems_pass_through_unchanged_even_if_txCtx_expired", func(t *testing.T) {
		reqCtx := t.Context()
		txCtx, cancel := context.WithDeadline(reqCtx, deadPast())
		defer cancel()

		for _, tc := range []struct {
			name string
			err  error
			code problem.Code
		}{
			{"forbidden", problem.New(problem.Forbidden, "Administrator access is required."), problem.Forbidden},
			{"conflict", problem.New(problem.Conflict, "Cannot retire the last live administrator."), problem.Conflict},
			{"not_found", ports.ErrNotFound, problem.NotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := retireError(reqCtx, txCtx, kit.Deps{}, tc.err)
				pe := problem.From(got)
				if pe.Code != tc.code {
					t.Fatalf("got %+v, want %s", pe, tc.code)
				}
			})
		}
	})
}
