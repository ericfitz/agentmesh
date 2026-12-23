package kit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func wantProblem(t *testing.T, err error, code problem.Code) *problem.Error {
	t.Helper()
	pe, ok := errors.AsType[*problem.Error](err)
	if !ok || pe.Code != code {
		t.Fatalf("err = %v, want a %s problem", err, code)
	}
	return pe
}

func TestPrincipal(t *testing.T) {
	_, err := kit.Principal(t.Context())
	_ = wantProblem(t, err, problem.Unauthenticated)
	want := access.NewPrincipal(7, "a", access.Agent, false, nil, time.Time{})
	got, err := kit.Principal(access.WithPrincipal(t.Context(), want))
	if err != nil || got.IdentityID() != 7 {
		t.Errorf("got %+v, %v", got, err)
	}
}

type resolver struct {
	ports.SessionResolver
	id    int64
	value string
	view  access.SessionView
	err   error
}

func (r *resolver) ResolveSession(_ context.Context, id int64, v string) (access.SessionView, error) {
	r.id, r.value = id, v
	return r.view, r.err
}

func TestSession(t *testing.T) {
	p := access.NewPrincipal(7, "", access.Agent, false, nil, time.Time{})
	r := &resolver{view: access.NewSessionView(3, 7, "", access.SessionLive)}
	d := kit.Deps{Sessions: r}
	if v, err := kit.Session(t.Context(), d, p, nil); v != nil || err != nil || r.value != "" {
		t.Errorf("no header: %v, %v, resolver called with %q", v, err, r.value)
	}
	h := "s1"
	v, err := kit.Session(t.Context(), d, p, &h)
	if err != nil || v == nil || v.ID() != 3 || r.id != 7 || r.value != "s1" {
		t.Errorf("live: %+v, %v (resolver %d %q)", v, err, r.id, r.value)
	}
	for _, tc := range []struct {
		err  error
		code problem.Code
	}{
		{ports.ErrSessionNotFound, problem.NotFound},
		{ports.ErrSessionLapsed, problem.SessionLapsed},
		{fmt.Errorf("wrapped: %w", ports.ErrSessionLapsed), problem.SessionLapsed},
		{ports.ErrRetired, problem.Unauthenticated},
		{errors.New("driver text with a host db.internal"), problem.Internal},
	} {
		r.err = tc.err
		v, err := kit.Session(t.Context(), d, p, &h)
		if v != nil {
			t.Errorf("%v: a session came with an error", tc.err)
		}
		pe := wantProblem(t, err, tc.code)
		if tc.code == problem.Internal && pe.Detail != problem.DetailInternal {
			t.Errorf("internal detail %q echoes the cause", pe.Detail)
		}
	}
}

func TestProblem(t *testing.T) {
	d := kit.Deps{}
	own := problem.New(problem.Forbidden, "no")
	for _, tc := range []struct {
		name string
		err  error
		code problem.Code
	}{
		{"problem", own, problem.Forbidden},
		{"wrapped problem", fmt.Errorf("x: %w", own), problem.Forbidden},
		{"not found", ports.ErrNotFound, problem.NotFound},
		{"session not found", ports.ErrSessionNotFound, problem.NotFound},
		{"lapsed", ports.ErrSessionLapsed, problem.SessionLapsed},
		{"retired", ports.ErrRetired, problem.Unauthenticated},
		{"key in use", ports.ErrKeyInUse, problem.Conflict},
		{"key mismatch", ports.ErrKeyMismatch, problem.Conflict},
		{"commit unknown", fmt.Errorf("a: %w", store.ErrCommitUnknown), problem.Unavailable},
		{"lost connection", fmt.Errorf("a: %w", driverBad{}), problem.Unavailable},
		{"nil is internal", nil, problem.Internal},
		{"unknown", errors.New("password=hunter2 at db.internal"), problem.Internal},
	} {
		pe := wantProblem(t, kit.Problem(d, tc.err), tc.code)
		if pe.Detail == "" || bytes.Contains([]byte(pe.Detail), []byte("hunter2")) {
			t.Errorf("%s: detail %q", tc.name, pe.Detail)
		}
	}
	if pe := wantProblem(t, kit.Problem(d, fmt.Errorf("a: %w", store.ErrCommitUnknown)), problem.Unavailable); pe.Retryable || pe.Detail != problem.DetailCommitUnknown {
		t.Errorf("commit unknown: %+v", pe)
	}
	if pe := wantProblem(t, kit.Problem(d, fmt.Errorf("a: %w", driverBad{})), problem.Unavailable); !pe.Retryable {
		t.Errorf("lost connection is retryable: %+v", pe)
	}
}

// driverBad is a net.Error: the store classifies it as a lost connection.
type driverBad struct{}

func (driverBad) Error() string   { return "connection reset by peer db.internal:5432" }
func (driverBad) Timeout() bool   { return false }
func (driverBad) Temporary() bool { return false }

func TestAudit(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	ctx := access.WithPrincipal(t.Context(), access.NewPrincipal(9, "root", access.Human, true, nil, time.Time{}))
	kit.Audit(ctx, log, "create_identity", "identity 12", "ok", slog.String("extra", "x"))
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["level"] != "INFO" || rec["audit"] != true || rec["operation"] != "create_identity" ||
		rec["target"] != "identity 12" || rec["outcome"] != "ok" || rec["extra"] != "x" || rec["identity_id"] != float64(9) || rec["actor"] != "root" {
		t.Errorf("record %v", rec)
	}
	// A caller's attributes cannot repeat or override the fixed keys.
	buf.Reset()
	kit.Audit(ctx, log, "op", "t", "ok", slog.Bool("audit", false), slog.String("outcome", "forged"), slog.String("actor", "evil"), slog.String("operation", "x"), slog.String("kept", "y"))
	if n := strings.Count(buf.String(), `"audit":`) + strings.Count(buf.String(), `"outcome":`) + strings.Count(buf.String(), `"actor":`) + strings.Count(buf.String(), `"operation":`); n != 4 {
		t.Errorf("a fixed key repeats: %s", buf.String())
	}
	rec = nil
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil || rec["outcome"] != "ok" || rec["audit"] != true || rec["actor"] != "root" || rec["kept"] != "y" {
		t.Errorf("record %v %v", rec, err)
	}
	// The level is info at least: an error-level logger drops it, a nil logger is safe.
	kit.Audit(ctx, nil, "x", "y", "z")
}

func TestIdem_ChainStep(t *testing.T) {
	// Outside the chain no key is present.
	if k, fp := kit.Idem(t.Context()); k != "" || fp != [32]byte{} {
		t.Errorf("Idem outside the chain = %q, %x", k, fp)
	}
	// The chain's own step is proved in internal/middleware; here the context carries what it stores.
	ctx := middleware.WithIdem(t.Context(), "k1", [32]byte{1})
	if k, fp := kit.Idem(ctx); k != "k1" || fp != [32]byte{1} {
		t.Errorf("Idem = %q, %x", k, fp)
	}
}

// TestRule_api_73_ConflictRetryable: a conflict is not retryable except
// api-51's concurrent request with the same new key (ErrKeyInUse); another
// operation or body (ErrKeyMismatch) never succeeds on a retry.
func TestRule_api_73_ConflictRetryable(t *testing.T) {
	d := kit.Deps{}
	inUse := wantProblem(t, kit.Problem(d, fmt.Errorf("run: %w", ports.ErrKeyInUse)), problem.Conflict)
	if !inUse.Retryable {
		t.Errorf("key in use must be retryable: %+v", inUse)
	}
	mismatch := wantProblem(t, kit.Problem(d, fmt.Errorf("run: %w", ports.ErrKeyMismatch)), problem.Conflict)
	if mismatch.Retryable {
		t.Errorf("key mismatch must not be retryable: %+v", mismatch)
	}
	if inUse.Detail == mismatch.Detail || inUse.Detail == "" || mismatch.Detail == "" {
		t.Errorf("the two details must differ and be set: %q, %q", inUse.Detail, mismatch.Detail)
	}
}

// attemptLines runs finish against a fresh attempt and returns the audit
// records it wrote.
func attemptLines(t *testing.T, finish func(a *kit.Attempt, errp *error)) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	ctx := access.WithPrincipal(t.Context(), access.NewPrincipal(9, "root", access.Human, true, nil, time.Time{}))
	a := kit.BeginAttempt(ctx, log, "reset_credential")
	var err error
	finish(a, &err)
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		out = append(out, rec)
	}
	return out
}

func TestAttempt_Outcomes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string // "" means no line
	}{
		{"ok", nil, "ok"},
		{"conflict", problem.New(problem.Conflict, "x"), "conflict"},
		{"validation", problem.Validation(problem.MemberError{Member: "m", Reason: "r"}), "validation"},
		{"not_found", fmt.Errorf("w: %w", problem.New(problem.NotFound, "x")), "not_found"},
		{"unavailable", problem.New(problem.Unavailable, problem.DetailStoreUnreachable), "unavailable"},
		{"a non-problem error is internal", errors.New("password=hunter2"), "internal"},
		{"forbidden is not audited", problem.New(problem.Forbidden, "x"), ""},
		{"unauthenticated is not audited", problem.New(problem.Unauthenticated, "x"), ""},
	} {
		got := attemptLines(t, func(a *kit.Attempt, errp *error) {
			a.Target("t1")
			*errp = tc.err
			a.Finish(errp)
		})
		if tc.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: wrote %v, want no line", tc.name, got)
			}
			continue
		}
		if len(got) != 1 || got[0]["outcome"] != tc.want || got[0]["audit"] != true || got[0]["operation"] != "reset_credential" ||
			got[0]["target"] != "t1" || got[0]["actor"] != "root" || got[0]["level"] != "INFO" {
			t.Errorf("%s: lines %v, want one with outcome %q", tc.name, got, tc.want)
		}
		if _, has := got[0]["commit_unknown"]; has {
			t.Errorf("%s: unexpected commit_unknown attribute on %v", tc.name, got[0])
		}
	}
}

func TestAttempt_SkipAndPanic(t *testing.T) {
	if got := attemptLines(t, func(a *kit.Attempt, errp *error) { a.Skip(); a.Finish(errp) }); len(got) != 0 {
		t.Errorf("a skipped attempt wrote %v", got)
	}
	// A panic still writes the line (outcome internal) and the panic continues.
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recovered %v, want the original panic", r)
			}
		}()
		a := kit.BeginAttempt(t.Context(), log, "x")
		var err error
		defer a.Finish(&err)
		panic("boom")
	}()
	if n := strings.Count(buf.String(), `"outcome":"internal"`); n != 1 {
		t.Errorf("panic lines: %s", buf.String())
	}
	// A nil logger is safe.
	a := kit.BeginAttempt(t.Context(), nil, "x")
	var err error
	a.Finish(&err)
}

// ctxCheckingHandler rejects records when ctx is already canceled, proving
// kit.Audit detaches cancellation so unknown-commit audit lines survive a
// canceled or expired request context (#132).
type ctxCheckingHandler struct{ slog.Handler }

func (h ctxCheckingHandler) Handle(ctx context.Context, r slog.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.Handler.Handle(ctx, r)
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("sink failed") }

func TestAttempt_CommitUnknown(t *testing.T) {
	var d kit.Deps
	commitErr := kit.Problem(d, fmt.Errorf("commit: %w", store.ErrCommitUnknown))
	if !errors.Is(commitErr, store.ErrCommitUnknown) {
		t.Fatalf("kit.Problem(ErrCommitUnknown) lost store.ErrCommitUnknown sentinel: %v", commitErr)
	}
	if pe := wantProblem(t, commitErr, problem.Unavailable); pe.Retryable || pe.Detail != problem.DetailCommitUnknown {
		t.Fatalf("commit unknown problem = %+v", pe)
	}

	got := attemptLines(t, func(a *kit.Attempt, errp *error) {
		a.Target("42")
		*errp = commitErr
		a.Finish(errp)
	})
	if len(got) != 1 || got[0]["outcome"] != "unavailable" || got[0]["commit_unknown"] != true ||
		got[0]["audit"] != true || got[0]["level"] != "INFO" || got[0]["target"] != "42" {
		t.Fatalf("commit unknown audit = %v, want outcome=unavailable commit_unknown=true level=INFO", got)
	}

	// Non-commit-unknown unavailable errors—including a manually constructed
	// DetailCommitUnknown that did not originate from store.ErrCommitUnknown—
	// must NOT carry commit_unknown (single source of truth).
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"store unreachable", kit.Problem(d, fmt.Errorf("a: %w", driverBad{}))},
		{"server busy", problem.New(problem.Unavailable, problem.DetailServerBusy)},
		{"manual detail without ErrCommitUnknown", problem.New(problem.Unavailable, problem.DetailCommitUnknown)},
	} {
		lines := attemptLines(t, func(a *kit.Attempt, errp *error) {
			a.Target("42")
			*errp = tc.err
			a.Finish(errp)
		})
		if len(lines) != 1 || lines[0]["outcome"] != "unavailable" {
			t.Fatalf("%s: lines = %v, want one unavailable line", tc.name, lines)
		}
		if _, has := lines[0]["commit_unknown"]; has {
			t.Errorf("%s: unexpected commit_unknown attribute: %v", tc.name, lines[0])
		}
	}

	// Canceled request context must still write the audit line.
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(access.WithPrincipal(t.Context(),
		access.NewPrincipal(9, "root", access.Human, true, nil, time.Time{})))
	cancel()
	log := slog.New(ctxCheckingHandler{slog.NewJSONHandler(&buf, nil)})
	a := kit.BeginAttempt(ctx, log, "reset_credential")
	a.Target("42")
	err := commitErr
	a.Finish(&err)
	var rec map[string]any
	if uerr := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); uerr != nil {
		t.Fatalf("canceled-context audit not written: %v (buf=%q)", uerr, buf.String())
	}
	if rec["outcome"] != "unavailable" || rec["commit_unknown"] != true || rec["actor"] != "root" {
		t.Errorf("canceled-context audit = %v, want outcome=unavailable commit_unknown=true actor=root", rec)
	}

	// A failing log sink must not panic or alter the returned error.
	badLog := slog.New(slog.NewJSONHandler(errWriter{}, nil))
	a2 := kit.BeginAttempt(ctx, badLog, "reset_credential")
	a2.Target("42")
	err2 := commitErr
	a2.Finish(&err2)
	if !errors.Is(err2, store.ErrCommitUnknown) || wantProblem(t, err2, problem.Unavailable).Detail != problem.DetailCommitUnknown {
		t.Errorf("logging failure altered error: %v", err2)
	}
}

// logged runs fn inside AccessLog and returns the one access-log line.
func logged(t *testing.T, fn func(ctx context.Context)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	h := middleware.AccessLog(middleware.NewLogger(&buf, slog.LevelInfo))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { fn(r.Context()) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	return line
}

// log-02: the session is logged only once it resolves as the caller's own,
// by its id and never the header text.
func TestSession_LogsOnlyAResolvedSession(t *testing.T) {
	p := access.NewPrincipal(7, "", access.Agent, false, nil, time.Time{})
	r := &resolver{view: access.NewSessionView(3, 7, "", access.SessionLive)}
	d := kit.Deps{Sessions: r}
	h := "00003"
	line := logged(t, func(ctx context.Context) { _, _ = kit.Session(ctx, d, p, &h) })
	if line["session"] != "3" {
		t.Errorf("session = %v, want the resolved id 3", line["session"])
	}
	for _, err := range []error{ports.ErrSessionNotFound, ports.ErrSessionLapsed} {
		r.err = err
		line := logged(t, func(ctx context.Context) { _, _ = kit.Session(ctx, d, p, &h) })
		if s, ok := line["session"]; ok {
			t.Errorf("%v: session %v logged", err, s)
		}
	}
	r.err = nil
	line = logged(t, func(ctx context.Context) { _, _ = kit.Session(ctx, d, p, nil) })
	if _, ok := line["session"]; ok {
		t.Error("no header: a session was logged")
	}
}

func TestNoteChannel_LogsTheStoredName(t *testing.T) {
	ch := access.NewChannelView(5, "team-a", access.ChannelChat, nil, nil, false)
	line := logged(t, func(ctx context.Context) { kit.NoteChannel(ctx, ch) })
	if line["channel"] != "team-a" {
		t.Errorf("channel = %v, want team-a", line["channel"])
	}
}
