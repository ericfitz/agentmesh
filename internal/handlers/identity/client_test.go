package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

func decodeJSONLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line: %v", err)
		}
		out = append(out, rec)
	}
	return out
}

func TestUpdateTxError_CommitUnknownAndStoreDown(t *testing.T) {
	t.Run("ErrCommitUnknown after RotateCredential marks commit_unknown and reg_token_source and logs class", func(t *testing.T) {
		for _, src := range []identities.RegTokenSource{identities.RegTokenCurrent, identities.RegTokenGrace} {
			t.Run(string(src), func(t *testing.T) {
				var buf bytes.Buffer
				h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}
				// Wrap an Other-class error with distinctive driver text to prove:
				// (1) Decision 46 answers 503 temporarily_unavailable even for class Other,
				// (2) error_class is logged at ERROR without leaking driver text, and
				// (3) the audit outcome carries commit_unknown=true and reg_token_source.
				txErr := fmt.Errorf("%w: DRIVER_COMMIT_SECRET_TEXT", store.ErrCommitUnknown)

				outcome, attrs, resp, err := h.updateTxError(t.Context(), "upd-ag", "127.0.0.1", src, txErr)
				if err != nil || resp == nil {
					t.Fatalf("resp=%v err=%v, want 503 oauth response", resp, err)
				}
				rec := httptest.NewRecorder()
				if werr := resp.VisitUpdateClientResponse(rec); werr != nil {
					t.Fatalf("visit response: %v", werr)
				}
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503", rec.Code)
				}
				if outcome != "temporarily_unavailable" {
					t.Fatalf("outcome = %q, want temporarily_unavailable", outcome)
				}

				kit.Audit(t.Context(), h.d.Log, "update_client", "upd-ag", outcome, attrs...)

				if strings.Contains(buf.String(), "DRIVER_COMMIT_SECRET_TEXT") {
					t.Fatal("logs leaked raw driver error text")
				}
				lines := decodeJSONLogLines(t, &buf)
				var errLines, auditLines []map[string]any
				for _, l := range lines {
					if l["audit"] == true {
						auditLines = append(auditLines, l)
					} else if l["level"] == "ERROR" {
						errLines = append(errLines, l)
					}
				}
				if len(errLines) != 1 || errLines[0]["operation"] != "update_client" || errLines[0]["error_class"] != "Other" {
					t.Fatalf("error log lines = %v, want 1 ERROR line with operation=update_client error_class=Other", errLines)
				}
				if len(auditLines) != 1 || auditLines[0]["outcome"] != "temporarily_unavailable" ||
					auditLines[0]["commit_unknown"] != true || auditLines[0]["reg_token_source"] != string(src) {
					t.Fatalf("audit lines = %v, want 1 temporarily_unavailable with commit_unknown=true reg_token_source=%s", auditLines, src)
				}
			})
		}
	})

	t.Run("store down without ErrCommitUnknown has outcome temporarily_unavailable and neither marker nor reg_token_source", func(t *testing.T) {
		var buf bytes.Buffer
		h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}

		outcome, attrs, resp, err := h.updateTxError(t.Context(), "upd-ag", "127.0.0.1", "", context.DeadlineExceeded)
		if err != nil || resp == nil {
			t.Fatalf("resp=%v err=%v, want 503 oauth response", resp, err)
		}
		if outcome != "temporarily_unavailable" {
			t.Fatalf("outcome = %q, want temporarily_unavailable", outcome)
		}
		kit.Audit(t.Context(), h.d.Log, "update_client", "upd-ag", outcome, attrs...)

		lines := slices.DeleteFunc(decodeJSONLogLines(t, &buf), func(l map[string]any) bool { return l["audit"] != true })
		if len(lines) != 1 || lines[0]["outcome"] != "temporarily_unavailable" {
			t.Fatalf("audit lines = %v, want 1 with outcome=temporarily_unavailable", lines)
		}
		if _, ok := lines[0]["commit_unknown"]; ok {
			t.Errorf("store-down audit line unexpectedly set commit_unknown: %v", lines[0])
		}
		if _, ok := lines[0]["reg_token_source"]; ok {
			t.Errorf("store-down audit line unexpectedly set reg_token_source: %v", lines[0])
		}
	})

	t.Run("ErrCommitUnknown before RotateCredential omits reg_token_source but marks commit_unknown", func(t *testing.T) {
		var buf bytes.Buffer
		h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}
		txErr := fmt.Errorf("%w: %w", store.ErrCommitUnknown, context.Canceled)

		outcome, attrs, resp, err := h.updateTxError(t.Context(), "upd-ag", "127.0.0.1", "", txErr)
		if err != nil || resp == nil || outcome != "temporarily_unavailable" {
			t.Fatalf("got (outcome=%q resp=%v err=%v), want temporarily_unavailable 503", outcome, resp, err)
		}
		kit.Audit(t.Context(), h.d.Log, "update_client", "upd-ag", outcome, attrs...)

		auditLines := decodeAuditLines(t, &buf)
		if len(auditLines) != 1 || auditLines[0]["commit_unknown"] != true {
			t.Fatalf("audit lines = %v, want 1 with commit_unknown=true", auditLines)
		}
		if _, ok := auditLines[0]["reg_token_source"]; ok {
			t.Errorf("pre-RotateCredential audit line unexpectedly set reg_token_source: %v", auditLines[0])
		}
	})

	t.Run("ErrTokenInvalid suppresses audit line and returns 401 invalid_client", func(t *testing.T) {
		h := Handlers{}
		outcome, attrs, resp, err := h.updateTxError(t.Context(), "upd-ag", "127.0.0.1", "", identities.ErrTokenInvalid)
		if err != nil || resp == nil || outcome != "" || len(attrs) != 0 {
			t.Fatalf("got (outcome=%q attrs=%v resp=%v err=%v), want empty outcome and 401", outcome, attrs, resp, err)
		}
		rec := httptest.NewRecorder()
		if werr := resp.VisitUpdateClientResponse(rec); werr != nil {
			t.Fatalf("visit response: %v", werr)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("non-retryable store error returns error and leaves audit attrs empty", func(t *testing.T) {
		h := Handlers{}
		boom := errors.New("unexpected store bug")
		outcome, attrs, resp, err := h.updateTxError(t.Context(), "upd-ag", "127.0.0.1", "", boom)
		if resp != nil || !errors.Is(err, boom) || outcome != "internal" || len(attrs) != 0 {
			t.Fatalf("got (outcome=%q attrs=%v resp=%v err=%v), want internal error", outcome, attrs, resp, err)
		}
	})
}
