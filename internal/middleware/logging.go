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
}

type reqInfoKey struct{}

func infoFrom(ctx context.Context) *reqInfo {
	i, _ := ctx.Value(reqInfoKey{}).(*reqInfo)
	return i
}

// AccessLog writes one line per request (log-02): method, the route
// template (never the raw path or the query string), status, duration, request_id, the operation's name and a
// problem's code, and the identity's name once authenticated. No header value, query value or body byte is logged
// (log-03). A request whose handler panicked is logged as the 500 internal
// that Recover answers.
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
				if !completed && status == 0 {
					status, code = http.StatusInternalServerError, problem.Internal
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
				if status >= 500 {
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
