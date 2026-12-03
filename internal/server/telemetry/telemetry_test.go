package telemetry

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestEnabled(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"nothing set", nil, false},
		{"shared endpoint", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318"}, true},
		{"one signal endpoint", map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://c:4318/v1/traces"}, true},
		{"blank endpoint", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "  "}, false},
		{"sdk disabled wins", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c", "OTEL_SDK_DISABLED": "true"}, false},
		{"sdk disabled false", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c", "OTEL_SDK_DISABLED": "false"}, true},
		{"all exporters none", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c", "OTEL_TRACES_EXPORTER": "none", "OTEL_METRICS_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "none"}, false},
		{"one exporter left", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c", "OTEL_TRACES_EXPORTER": "none", "OTEL_METRICS_EXPORTER": "none"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Enabled(env(c.env)); got != c.want {
				t.Errorf("Enabled = %v, want %v", got, c.want)
			}
		})
	}
}

// An unrecognized value is refused, never read as off (Definition of Done B).
func TestValidateRefuses(t *testing.T) {
	for k, v := range map[string]string{
		"OTEL_SDK_DISABLED":                   "maybe",
		"OTEL_TRACES_EXPORTER":                "jaeger",
		"OTEL_METRICS_EXPORTER":               "prometheus",
		"OTEL_LOGS_EXPORTER":                  "console",
		"OTEL_EXPORTER_OTLP_PROTOCOL":         "grpc",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL":  "http/json",
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL": "grpc",
		"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL":    "x",
	} {
		err := Validate(env(map[string]string{k: v}))
		if err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%q: err = %v, want one naming the variable", k, v, err)
		}
		if _, err := Setup(context.Background(), env(map[string]string{k: v, "OTEL_EXPORTER_OTLP_ENDPOINT": "http://c"}), "x"); err == nil {
			t.Errorf("Setup accepted %s=%q", k, v)
		}
	}
	for _, ok := range []map[string]string{nil, {"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf", "OTEL_TRACES_EXPORTER": "OTLP", "OTEL_SDK_DISABLED": "FALSE"}} {
		if err := Validate(env(ok)); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
}

// Off: nothing is wrapped, nothing is replaced, and shutdown is safe.
func TestOffPassesThrough(t *testing.T) {
	tel, err := Setup(context.Background(), env(nil), "v")
	if err != nil || tel != nil {
		t.Fatalf("Setup off = %v, %v", tel, err)
	}
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	w := tel.WrapHandler(h)
	if _, ok := w.(http.HandlerFunc); !ok {
		t.Errorf("off WrapHandler returned %T, want the handler itself", w)
	}
	p := slog.NewJSONHandler(io.Discard, nil)
	if tel.LogHandler(p) != slog.Handler(p) {
		t.Error("off LogHandler replaced the primary handler")
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Error(err)
	}
	if tel.Traces() || tel.Metrics() || tel.Logs() {
		t.Error("an off Telemetry reports a signal on")
	}
}

type collector struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{hits: map[string]int{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		c.mu.Lock()
		c.hits[r.URL.Path]++
		c.mu.Unlock()
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *collector) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[path]
}

func start(t *testing.T, extra map[string]string) (*Telemetry, *collector) {
	t.Helper()
	c := newCollector(t)
	m := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": c.URL}
	for k, v := range extra {
		m[k] = v
	}
	for k, v := range m {
		t.Setenv(k, v) // the exporters read the process environment
	}
	tel, err := Setup(context.Background(), env(m), "test")
	if err != nil {
		t.Fatal(err)
	}
	if tel == nil {
		t.Fatal("Setup returned an off Telemetry")
	}
	return tel, c
}

func TestExportsTracesMetricsAndLogs(t *testing.T) {
	tel, c := start(t, nil)
	if !tel.Traces() || !tel.Metrics() || !tel.Logs() {
		t.Fatal("not every signal is on")
	}
	var primary bytes.Buffer
	log := slog.New(tel.LogHandler(slog.NewJSONHandler(&primary, nil)))
	h := tel.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.InfoContext(r.Context(), "handled", "path", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	if resp, err := http.Get(srv.URL + "/v1/channels"); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(primary.String(), `"msg":"handled"`) {
		t.Errorf("the primary handler lost the record: %s", primary.String())
	}
	for _, p := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		if c.count(p) == 0 {
			t.Errorf("the collector received nothing on %s (hits %v)", p, c.hits)
		}
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
}

// Probe paths make no span (a probe every few seconds would drown the rest).
func TestProbePathsMakeNoSpan(t *testing.T) {
	tel, c := start(t, map[string]string{"OTEL_METRICS_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "none"})
	if tel.Metrics() || tel.Logs() {
		t.Fatal("none was not honored")
	}
	srv := httptest.NewServer(tel.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	defer srv.Close()
	for _, p := range []string{"/v1/health", "/v1/discover"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := c.count("/v1/traces"); n != 0 {
		t.Errorf("probe requests exported %d trace batches, want 0", n)
	}
}

// An unreachable collector never fails the start or the request path.
func TestUnreachableCollectorIsNotFatal(t *testing.T) {
	m := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1"}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", m["OTEL_EXPORTER_OTLP_ENDPOINT"])
	tel, err := Setup(context.Background(), env(m), "test")
	if err != nil {
		t.Fatal(err)
	}
	var primary bytes.Buffer
	log := slog.New(tel.LogHandler(slog.NewJSONHandler(&primary, nil)))
	log.Info("still written")
	if !strings.Contains(primary.String(), "still written") {
		t.Error("the primary log path failed with the collector down")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ShutdownBound)
	defer cancel()
	_ = tel.Shutdown(ctx) // an export error is allowed; it must return
}
