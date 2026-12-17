package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store"
)

type ctxRejectHandler struct{ slog.Handler }

func (h ctxRejectHandler) Handle(ctx context.Context, r slog.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.Handler.Handle(ctx, r)
}

func TestOAuth_StoreError_CommitUnknown(t *testing.T) {
	const reqID = "0194b7d2-8a3f-7c10-9e42-000000000123"
	const driverText = "UNIQUE_DRIVER_FAILURE_SENTINEL_123"

	ctxWithReqID := func(t *testing.T) context.Context {
		t.Helper()
		var got context.Context
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", nil)
		req.Header.Set(middleware.HeaderRequestID, reqID)
		middleware.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = r.Context()
		})).ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	t.Run("ErrCommitUnknown with class Other answers 503 and logs error_class without driver text", func(t *testing.T) {
		for _, op := range []string{"issue_token", "register_client", "update_client", "revoke_token"} {
			t.Run(op, func(t *testing.T) {
				var buf bytes.Buffer
				log := slog.New(slog.NewJSONHandler(&buf, nil))
				err := fmt.Errorf("%w: %s", store.ErrCommitUnknown, driverText)

				oerr := StoreError(ctxWithReqID(t), nil, log, op, err)
				if oerr == nil || oerr.Status != http.StatusServiceUnavailable || oerr.Code != "temporarily_unavailable" {
					t.Fatalf("StoreError = %+v, want 503 temporarily_unavailable", oerr)
				}

				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", nil)
				Write(rec, req, oerr)
				if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), driverText) {
					t.Fatalf("written response status=%d leakedDriver=%v", rec.Code, strings.Contains(rec.Body.String(), driverText))
				}

				if strings.Contains(buf.String(), driverText) {
					t.Fatal("log line leaked raw driver text")
				}
				lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
				if len(lines) != 1 {
					t.Fatalf("got %d log lines, want 1", len(lines))
				}
				var entry map[string]any
				if uerr := json.Unmarshal([]byte(lines[0]), &entry); uerr != nil {
					t.Fatalf("unmarshal log line: %v", uerr)
				}
				if entry["level"] != "ERROR" || entry["request_id"] != reqID || entry["operation"] != op || entry["error_class"] != "Other" {
					t.Fatalf("unexpected log entry: %v", entry)
				}
			})
		}
	})

	t.Run("ErrCommitUnknown with canceled context still writes ERROR log with lost_connection class", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(ctxRejectHandler{slog.NewJSONHandler(&buf, nil)})
		ctx, cancel := context.WithCancel(ctxWithReqID(t))
		cancel()

		oerr := StoreError(ctx, nil, log, "update_client", fmt.Errorf("%w: %w", store.ErrCommitUnknown, context.Canceled))
		if oerr == nil || oerr.Status != http.StatusServiceUnavailable || oerr.Code != "temporarily_unavailable" {
			t.Fatalf("StoreError = %+v, want 503 temporarily_unavailable", oerr)
		}
		var entry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
			t.Fatalf("unmarshal canceled-ctx log line: %v", err)
		}
		if entry["level"] != "ERROR" || entry["request_id"] != reqID || entry["operation"] != "update_client" || entry["error_class"] != "LostConnection" {
			t.Fatalf("unexpected canceled-ctx log entry: %v", entry)
		}
	})
}
