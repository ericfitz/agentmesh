package middleware_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware"
)

// accessLine runs one request through AccessLog around h and returns the line.
func accessLine(t *testing.T, h http.HandlerFunc) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	srv := middleware.AccessLog(middleware.NewLogger(&buf, slog.LevelInfo))(h)
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	return line
}

func TestAccessLog_SessionAndChannel(t *testing.T) {
	line := accessLine(t, func(w http.ResponseWriter, r *http.Request) {
		middleware.NoteSession(r.Context(), "42")
		middleware.NoteChannel(r.Context(), "team-a")
		w.WriteHeader(http.StatusNoContent)
	})
	if line["session"] != "42" || line["channel"] != "team-a" {
		t.Errorf("session=%v channel=%v, want 42 and team-a", line["session"], line["channel"])
	}
}

func TestAccessLog_NothingNotedLogsNeither(t *testing.T) {
	line := accessLine(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, k := range []string{"session", "channel"} {
		if _, ok := line[k]; ok {
			t.Errorf("%s is logged though nothing was noted", k)
		}
	}
}

func TestNote_WithoutAccessLogIsNoOp(t *testing.T) {
	middleware.NoteSession(t.Context(), "1")
	middleware.NoteChannel(t.Context(), "c")
}
