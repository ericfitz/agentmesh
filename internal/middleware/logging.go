package middleware

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// NewLogger returns the server's logger (log-01, log-02): one JSON object
// per line, time in RFC 3339 UTC with milliseconds and the Z designator,
// level in lower case.
func NewLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.TimeKey:
				if t, ok := a.Value.Any().(time.Time); ok {
					return slog.String(slog.TimeKey, t.UTC().Format("2006-01-02T15:04:05.000Z"))
				}
			case slog.LevelKey:
				if l, ok := a.Value.Any().(slog.Level); ok {
					return slog.String(slog.LevelKey, levelName(l))
				}
			}
			return a
		},
	}))
}

// levelName maps a level to the nearest of log-02's four names, rounding down.
func levelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warn"
	}
	return "error"
}

// methods are logged as sent; any other method is logged as "other".
var methods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
	http.MethodConnect: true, http.MethodTrace: true,
}

// statusWriter records the status written.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// reqInfo is filled by the inner middleware for the access log.
type reqInfo struct {
	op       *opmeta.Op
	identity string // the authenticated identity's name (log-02)
	session  string // the validated session's opaque id (log-02)
	channel  string // the resolved channel's name, after an allowed decision (log-02)
}

type reqInfoKey struct{}

func infoFrom(ctx context.Context) *reqInfo {
	i, _ := ctx.Value(reqInfoKey{}).(*reqInfo)
	return i
}

// NoteSession records the request's session id for the access log (log-02).
// Call it only after the session is resolved as the caller's own. It does
// nothing when ctx carries no access log.
func NoteSession(ctx context.Context, id string) {
	if i := infoFrom(ctx); i != nil {
		i.session = id
	}
}

// NoteChannel records the request's channel name for the access log (log-02).
// Call it only with the stored name, after the access decision allowed the
// operation. It does nothing when ctx carries no access log.
func NoteChannel(ctx context.Context, name string) {
	if i := infoFrom(ctx); i != nil {
		i.channel = name
	}
}

// AccessLog writes one line per request (log-02): method, the route
// template (never the raw path or the query string), status, duration, request_id, the operation's name and a
// problem's code, the identity's name once authenticated, and the session and
// channel once a handler notes them (NoteSession, NoteChannel). No header value, query value or body byte is logged
// (log-03). A request whose handler panicked is logged as the 500 internal
// that Recover answers, or, when the answer had started, with the status sent
// and the code internal, at level error.
func AccessLog(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w}
			info := &reqInfo{}
			ctx := problem.TrackCode(context.WithValue(r.Context(), reqInfoKey{}, info))
			completed := false
			defer func() {
				status, code := sw.status, problem.WrittenCode(ctx)
				// A panic after the answer started keeps the status that was
				// sent, but is not a success.
				if !completed {
					code = problem.Internal
					if status == 0 {
						status = http.StatusInternalServerError
					}
				}
				if status == 0 {
					status = http.StatusOK
				}
				// Never the raw path: a segment can hold a token or an email
				// (log-03). The route template, or a fixed label.
				method, route := "other", "unmatched"
				if methods[r.Method] {
					method = r.Method
				}
				if info.op != nil {
					route = info.op.Path
				}
				level := slog.LevelInfo
				if status >= 500 || code == problem.Internal {
					level = slog.LevelError
				}
				attrs := []slog.Attr{
					slog.String("request_id", RequestIDFrom(ctx)),
					slog.String("method", method),
					slog.String("path", route),
					slog.Int("status", status),
					slog.Int64("duration_ms", time.Since(start).Milliseconds()),
				}
				if info.op != nil {
					attrs = append(attrs, slog.String("operation", info.op.Name))
				}
				if info.identity != "" {
					attrs = append(attrs, slog.String("identity", info.identity))
				}
				if info.session != "" {
					attrs = append(attrs, slog.String("session", info.session))
				}
				if info.channel != "" {
					attrs = append(attrs, slog.String("channel", info.channel))
				}
				if code != "" {
					attrs = append(attrs, slog.String("code", string(code)))
				}
				log.LogAttrs(ctx, level, "request", attrs...)
			}()
			next.ServeHTTP(sw, r.WithContext(ctx))
			completed = true
		})
	}
}
