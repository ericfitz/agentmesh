package problem

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestRule_api_11: each code has one HTTP status, in the contract's table order.
func TestRule_api_11(t *testing.T) {
	want := []struct {
		code   Code
		status int
	}{
		{ValidationFailed, 400}, {Unauthenticated, 401}, {Forbidden, 403}, {NotFound, 404},
		{Conflict, 409}, {SessionLapsed, 409}, {Replaced, 409}, {PayloadTooLarge, 413},
		{InspectionRejected, 422}, {RateLimited, 429}, {Internal, 500}, {Unavailable, 503},
		{NotImplemented, 501},
	}
	if len(want) != len(Codes()) {
		t.Fatalf("Codes() has %d codes, want %d", len(Codes()), len(want))
	}
	for _, w := range want {
		if got := Status(w.code); got != w.status {
			t.Errorf("Status(%s) = %d, want %d", w.code, got, w.status)
		}
	}
	if got := Status(Code("bogus")); got != 500 {
		t.Errorf("Status(bogus) = %d, want 500", got)
	}
	for _, c := range Codes() {
		wantRetry := c == RateLimited || c == Internal
		if got := New(c, "x").Retryable; got != wantRetry {
			t.Errorf("New(%s).Retryable = %v, want %v", c, got, wantRetry)
		}
	}
}

// TestCodes_ListsEveryDeclaredCode: Codes() holds exactly the constants of type
// Code declared in problem.go, so a code added there cannot be left out.
func TestCodes_ListsEveryDeclaredCode(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "problem.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Code" {
				continue
			}
			for _, v := range vs.Values {
				declared = append(declared, mustUnquote(t, v))
			}
		}
	}
	var listed []string
	for _, c := range Codes() {
		listed = append(listed, string(c))
	}
	sort.Strings(declared)
	sort.Strings(listed)
	if fmt.Sprint(declared) != fmt.Sprint(listed) {
		t.Errorf("declared codes %v, Codes() lists %v", declared, listed)
	}
	if len(declared) == 0 {
		t.Error("no declared codes found")
	}
}

func mustUnquote(t *testing.T, e ast.Expr) string {
	t.Helper()
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		t.Fatalf("a Code constant is not a string literal: %T", e)
	}
	return lit.Value[1 : len(lit.Value)-1]
}

func TestFrom(t *testing.T) {
	e := New(Conflict, "taken")
	if From(e) != e {
		t.Error("From(*Error) does not pass it through")
	}
	if got := From(fmt.Errorf("wrapped: %w", e)); got != e {
		t.Error("From(wrapped *Error) does not unwrap it")
	}
	got := From(errors.New("dial tcp 10.1.2.3:5432: password=hunter2"))
	if got.Code != Internal || got.Detail != "An internal error occurred." {
		t.Errorf("From(other) = %+v, want internal with the fixed detail", got)
	}
	if got := From(nil); got.Code != Internal {
		t.Errorf("From(nil) = %+v, want internal", got)
	}
}

func TestConstructors(t *testing.T) {
	if e := NotImplementedOperation("get_history"); e.Code != NotImplemented || e.Detail != "The operation get_history is not implemented." {
		t.Errorf("NotImplementedOperation = %+v", e)
	}
	if e := NotImplementedInput("send_message", "tags", ""); e.Code != NotImplemented || e.Detail != "The member tags of send_message is not implemented." {
		t.Errorf("NotImplementedInput member = %+v", e)
	}
	if e := NotImplementedInput("create_channel", "kind", "tasks"); e.Code != NotImplemented || e.Detail != "The value tasks of kind is not implemented." {
		t.Errorf("NotImplementedInput value = %+v", e)
	}
	v := Validation(MemberError{Member: "limit", Reason: "must be at most 200"})
	if v.Code != ValidationFailed || len(v.Errors) != 1 || v.Detail == "" {
		t.Errorf("Validation = %+v", v)
	}
	if e := StoreUnavailable(); e.Code != Unavailable || e.Detail != "store unreachable" || !e.Retryable {
		t.Errorf("store outage = %+v", e)
	}
}

func TestWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Request-Id", "3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c")
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/info", nil)
	e := New(RateLimited, "slow down")
	e.RetryAfter = 1500 * time.Millisecond
	Write(rec, r, e)
	if rec.Code != 429 {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type %q", ct)
	}
	if ra := rec.Header().Get("Retry-After"); ra != "2" {
		t.Errorf("Retry-After %q, want 2 (rounded up)", ra)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["type"] != "urn:agentmesh:problem:rate_limited" || body["request_id"] != "3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c" ||
		body["status"] != float64(429) || body["retryable"] != true || body["detail"] != "slow down" {
		t.Errorf("body %v", body)
	}
	if _, ok := body["errors"]; ok {
		t.Error("errors present on a non-validation problem")
	}
	if got := WrittenCode(r.Context()); got != "" {
		t.Errorf("WrittenCode without tracking = %q", got)
	}
}

func TestWriteTracksCode(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r = r.WithContext(TrackCode(r.Context()))
	Write(httptest.NewRecorder(), r, New(NotFound, "no"))
	if got := WrittenCode(r.Context()); got != NotFound {
		t.Errorf("WrittenCode = %q, want not_found", got)
	}
}

func TestWriteOAuth(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", nil)
	WriteOAuth(rec, r, 503, "temporarily_unavailable", 2*time.Second)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "2" ||
		rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("WriteOAuth headers %v status %d", rec.Header(), rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] != "temporarily_unavailable" || len(body) != 1 {
		t.Errorf("WriteOAuth body %s", rec.Body.String())
	}
}

// The member list belongs to validation: internal and unavailable never carry
// one, whatever the typed error holds.
func TestWrite_NoErrorsOnInternalOrUnavailable(t *testing.T) {
	for _, c := range []Code{Internal, Unavailable} {
		e := New(c, "")
		e.Errors = []MemberError{{Member: "SECRET", Reason: "x"}}
		rec := httptest.NewRecorder()
		Write(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), e)
		if strings.Contains(rec.Body.String(), "errors") {
			t.Errorf("%s: %s", c, rec.Body)
		}
	}
}
