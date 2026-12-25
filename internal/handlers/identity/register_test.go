package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

type ctxCheckingHandler struct{ slog.Handler }

func (h ctxCheckingHandler) Handle(ctx context.Context, r slog.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.Handler.Handle(ctx, r)
}

type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) { return 0, errors.New("audit sink failed") }

func decodeAuditLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range decodeJSONLogLines(t, buf) {
		if rec["audit"] == true {
			out = append(out, rec)
		}
	}
	return out
}

func TestRegisterTxError_CommitUnknownAudited(t *testing.T) {
	t.Run("transient 503 emits commit_unknown audit line without driver text", func(t *testing.T) {
		var buf bytes.Buffer
		h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}
		txErr := fmt.Errorf("%w: %w: DRIVER_RAW_LEAK", store.ErrCommitUnknown, context.DeadlineExceeded)

		resp, err := h.registerTxError(t.Context(), "127.0.0.1", authMethodSecret, 42, "reg-ag", false, txErr)
		if err != nil {
			t.Fatalf("err = %v, want oauth 503 response", err)
		}
		rec := httptest.NewRecorder()
		if werr := resp.VisitRegisterClientResponse(rec); werr != nil {
			t.Fatalf("visit response: %v", werr)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}

		if strings.Contains(buf.String(), "DRIVER_RAW_LEAK") {
			t.Error("audit line leaked raw driver text")
		}
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 {
			t.Fatalf("got %d audit lines, want 1", len(lines))
		}
		got := lines[0]
		if got["level"] != "INFO" || got["audit"] != true || got["operation"] != "register_client" ||
			got["target"] != "42" || got["target_name"] != "reg-ag" || got["outcome"] != "temporarily_unavailable" ||
			got["commit_unknown"] != true ||
			got["auth_method"] != authMethodSecret || got["replaced"] != false {
			t.Errorf("unexpected audit record: %v", got)
		}
	})

	t.Run("non-transient class Other ErrCommitUnknown answers 503 and emits commit_unknown audit line", func(t *testing.T) {
		var buf bytes.Buffer
		h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}
		txErr := fmt.Errorf("%w: DRIVER_RAW_LEAK", store.ErrCommitUnknown)

		resp, err := h.registerTxError(t.Context(), "127.0.0.1", authMethodJWT, 42, "reg-ag", true, txErr)
		if err != nil || resp == nil {
			t.Fatalf("resp=%v err=%v, want 503 oauth response", resp, err)
		}
		rec := httptest.NewRecorder()
		if werr := resp.VisitRegisterClientResponse(rec); werr != nil {
			t.Fatalf("visit response: %v", werr)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if strings.Contains(buf.String(), "DRIVER_RAW_LEAK") {
			t.Error("logs leaked raw driver text")
		}
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 || lines[0]["outcome"] != "temporarily_unavailable" || lines[0]["commit_unknown"] != true ||
			lines[0]["target"] != "42" || lines[0]["target_name"] != "reg-ag" || lines[0]["auth_method"] != authMethodJWT || lines[0]["replaced"] != true {
			t.Fatalf("unexpected audit lines: %v", lines)
		}
		// Verify the unified oauth.StoreError ERROR line also recorded operation and error_class.
		var errLines []map[string]any
		for _, rec := range decodeJSONLogLines(t, &buf) {
			if rec["level"] == "ERROR" {
				errLines = append(errLines, rec)
			}
		}
		if len(errLines) != 1 || errLines[0]["operation"] != "register_client" || errLines[0]["error_class"] != "Other" {
			t.Fatalf("unexpected error log lines: %v", errLines)
		}
	})

	t.Run("canceled request context still writes audit line", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(ctxCheckingHandler{slog.NewJSONHandler(&buf, nil)})
		h := Handlers{d: kit.Deps{Log: log}}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		txErr := fmt.Errorf("%w: %w", store.ErrCommitUnknown, context.Canceled)

		resp, err := h.registerTxError(ctx, "127.0.0.1", authMethodSecret, 42, "reg-ag", false, txErr)
		if err != nil || resp == nil {
			t.Fatalf("resp=%v err=%v, want 503 response", resp, err)
		}
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 || lines[0]["commit_unknown"] != true || lines[0]["operation"] != "register_client" {
			t.Fatalf("canceled-context audit lines = %v, want 1 commit_unknown line", lines)
		}
	})

	t.Run("failing log writer does not alter response", func(t *testing.T) {
		h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(failingLogWriter{}, nil))}}
		txErr := fmt.Errorf("%w: %w", store.ErrCommitUnknown, context.DeadlineExceeded)

		resp, err := h.registerTxError(t.Context(), "127.0.0.1", authMethodSecret, 42, "reg-ag", false, txErr)
		if err != nil || resp == nil {
			t.Fatalf("resp=%v err=%v, want 503 response", resp, err)
		}
		rec := httptest.NewRecorder()
		if werr := resp.VisitRegisterClientResponse(rec); werr != nil {
			t.Fatalf("visit response: %v", werr)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})
}

func TestRegisterTxError_RefusedAndStoreDownNotAudited(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"invalid token", identities.ErrTokenInvalid},
		{"token required", identities.ErrTokenRequired},
		{"name taken", identities.ErrNameTaken},
		{"name reserved", identities.ErrNameReserved},
		{"token name mismatch", identities.ErrTokenName},
		{"method fixed", identities.ErrMethodFixed},
		{"bad input", identities.ErrBadInput},
		{"scope not open", identities.ErrScopeNotOpen},
		{"bad keys", credential.ErrBadKeys},
		{"store down without ErrCommitUnknown", context.DeadlineExceeded},
		{"internal without ErrCommitUnknown", errors.New("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}
			_, _ = h.registerTxError(t.Context(), "127.0.0.1", authMethodSecret, 42, "reg-ag", false, tc.err)
			if strings.Contains(buf.String(), `"audit"`) {
				t.Errorf("%s: wrote unexpected audit output: %q", tc.name, buf.String())
			}
		})
	}
}

func TestRegisterClient_PreStoreRefusalsWriteNoAudit(t *testing.T) {
	var buf bytes.Buffer
	h := Handlers{d: kit.Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil))}}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/register", func(http.ResponseWriter, *http.Request) {})
	routes := map[string]*opmeta.Op{
		"POST /oauth/register": {ID: "registerClient", Method: http.MethodPost, AuthEndpoint: true},
	}
	mw := middleware.Operation(mux, routes)(oauth.Credentials(oauth.Decode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := h.RegisterClient(r.Context(), api.RegisterClientRequestObject{})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
			return
		}
		if werr := resp.VisitRegisterClientResponse(w); werr != nil {
			t.Errorf("visit response: %v", werr)
		}
	}))))

	run := func(authHeader, body string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/register", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec.Code
	}

	if st := run("", `{not-json`); st != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", st)
	}
	if st := run("", `{"client_name":"a","token_endpoint_auth_method":"none"}`); st != http.StatusBadRequest {
		t.Fatalf("bad method status = %d, want 400", st)
	}
	if st := run("Basic YTpzZWNyZXQ=", `{"client_name":"a"}`); st != http.StatusUnauthorized {
		t.Fatalf("basic auth status = %d, want 401", st)
	}
	if buf.Len() != 0 {
		t.Errorf("pre-store refusals wrote unexpected audit lines: %q", buf.String())
	}
}

func TestEnrollTxError_CommitUnknownTarget(t *testing.T) {
	t.Run("ErrCommitUnknown with allocated id sets target and commit_unknown", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		var err error
		a := kit.BeginAttempt(t.Context(), log, "create_enrollment_token")
		func() {
			defer a.Finish(&err)
			err = createTxError(kit.Deps{}, a, 77, fmt.Errorf("commit: %w", store.ErrCommitUnknown))
		}()
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 || lines[0]["target"] != "77" || lines[0]["outcome"] != "unavailable" || lines[0]["commit_unknown"] != true {
			t.Fatalf("got %v, want target=77 outcome=unavailable commit_unknown=true", lines)
		}
	})

	t.Run("ErrCommitUnknown with zero id leaves target empty and sets commit_unknown", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		var err error
		a := kit.BeginAttempt(t.Context(), log, "create_enrollment_token")
		func() {
			defer a.Finish(&err)
			err = createTxError(kit.Deps{}, a, 0, fmt.Errorf("commit: %w", store.ErrCommitUnknown))
		}()
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 || lines[0]["target"] != "" || lines[0]["outcome"] != "unavailable" || lines[0]["commit_unknown"] != true {
			t.Fatalf("got %v, want target=\"\" outcome=unavailable commit_unknown=true", lines)
		}
	})

	t.Run("non-commit-unknown error leaves target empty and omits commit_unknown", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		var err error
		a := kit.BeginAttempt(t.Context(), log, "create_enrollment_token")
		func() {
			defer a.Finish(&err)
			err = createTxError(kit.Deps{}, a, 77, context.DeadlineExceeded)
		}()
		lines := decodeAuditLines(t, &buf)
		if len(lines) != 1 || lines[0]["target"] != "" || lines[0]["outcome"] != "unavailable" {
			t.Fatalf("got %v, want target=\"\" outcome=unavailable", lines)
		}
		if _, has := lines[0]["commit_unknown"]; has {
			t.Errorf("unexpected commit_unknown on non-commit error: %v", lines[0])
		}
	})
}

// An unexpected store error reaches the response error handler as it is, which
// logs its type with the request id before answering 500.
func TestRegisterTxError_UnexpectedReturnedAsIs(t *testing.T) {
	h := Handlers{d: kit.Deps{Log: slog.New(slog.DiscardHandler)}}
	txErr := errors.New("boom")
	resp, err := h.registerTxError(t.Context(), "127.0.0.1", authMethodSecret, 0, "", false, txErr)
	if resp != nil || err != txErr { //nolint:errorlint // the identical error, unwrapped
		t.Fatalf("resp=%v err=%v, want the store error itself", resp, err)
	}
}

// With the attempt limiter wired and no source address, registration and client
// update fail instead of running unlimited.
func TestRegisterClient_NoSourceAddressFails(t *testing.T) {
	h := Handlers{s: Stores{Attempts: oauth.NewAttempts(1, time.Now)}}
	resp, err := h.RegisterClient(t.Context(), api.RegisterClientRequestObject{})
	if resp != nil || err == nil {
		t.Fatalf("resp=%v err=%v, want an error", resp, err)
	}
	upd, err := h.UpdateClient(t.Context(), api.UpdateClientRequestObject{ClientId: "a"})
	if upd != nil || err == nil || !strings.Contains(err.Error(), "no source address") {
		t.Fatalf("update resp=%v err=%v, want the missing-address error", upd, err)
	}
}
