// Package telemetry is the server's OpenTelemetry integration (ADR 0023
// recommendation 1, issue #82): request spans and RED metrics through the
// otelhttp handler wrapper, and the server's slog records through the otelslog
// bridge as a second handler. It is off unless an OTLP endpoint variable is set
// (the standard OTEL_EXPORTER_OTLP_* variables, which the exporters read
// themselves). Only this package and internal/server/cmd import OpenTelemetry
// (scripts/m7-exit-checks.sh, rule otel-confined); the client binaries never do.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
)

// DefaultServiceName is the service.name when OTEL_SERVICE_NAME is unset.
const DefaultServiceName = "agentmesh-server"

// ShutdownBound bounds the final flush at exit.
const ShutdownBound = 5 * time.Second

var signals = []string{"TRACES", "METRICS", "LOGS"}

// Telemetry holds the providers of the signals that are on. The zero value and
// a nil *Telemetry are off: every method then passes its argument through.
type Telemetry struct {
	once sync.Once
	err  error
	tp   *sdktrace.TracerProvider
	mp   *sdkmetric.MeterProvider
	lp   *sdklog.LoggerProvider
}

// Enabled reports whether any signal is on for this environment. getenv is
// os.Getenv (or a test's map). It never errors: Setup validates.
func Enabled(getenv func(string) string) bool {
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	for _, s := range signals {
		if signalOn(getenv, s) {
			return true
		}
	}
	return false
}

// signalOn: an endpoint (shared or per signal) is set and the signal's
// exporter variable is not "none".
func signalOn(getenv func(string) string, sig string) bool {
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_"+sig+"_EXPORTER")), "none") {
		return false
	}
	return strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != "" ||
		strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_"+sig+"_ENDPOINT")) != ""
}

// Validate refuses the OTEL_* values this build does not support, so a typo
// never silently turns telemetry off or sends it somewhere unintended: the
// SDK-disabled flag must be true or false; an exporter must be otlp or none;
// a protocol must be http/protobuf (gRPC and JSON are not in this build).
func Validate(getenv func(string) string) error {
	var errs []error
	if v := strings.ToLower(strings.TrimSpace(getenv("OTEL_SDK_DISABLED"))); v != "" && v != "true" && v != "false" {
		errs = append(errs, fmt.Errorf("OTEL_SDK_DISABLED %q is not true or false", getenv("OTEL_SDK_DISABLED")))
	}
	for _, s := range signals {
		if v := strings.ToLower(strings.TrimSpace(getenv("OTEL_" + s + "_EXPORTER"))); v != "" && v != "otlp" && v != "none" {
			errs = append(errs, fmt.Errorf("OTEL_%s_EXPORTER %q is not otlp or none (this build exports OTLP over HTTP only)", s, getenv("OTEL_"+s+"_EXPORTER")))
		}
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"} {
		if v := strings.TrimSpace(getenv(name)); v != "" && v != "http/protobuf" {
			errs = append(errs, fmt.Errorf("%s %q is not http/protobuf (this build exports OTLP over HTTP only)", name, v))
		}
	}
	return errors.Join(errs...)
}

// Setup starts the exporters of the signals that are on and returns the
// Telemetry; when none is on it returns an off (nil) Telemetry and no error.
// A refused OTEL_* value is an error (the command exits 2). Exporter start
// does not dial: an unreachable collector costs dropped data, never a start
// failure.
func Setup(ctx context.Context, getenv func(string) string, version string) (*Telemetry, error) {
	if err := Validate(getenv); err != nil {
		return nil, err
	}
	if !Enabled(getenv) {
		return nil, nil
	}
	name := strings.TrimSpace(getenv("OTEL_SERVICE_NAME"))
	if name == "" {
		name = DefaultServiceName
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(semconv.ServiceName(name), semconv.ServiceVersion(version)))
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}
	t := &Telemetry{}
	fail := func(err error) (*Telemetry, error) {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), ShutdownBound)
		defer cancel()
		_ = t.Shutdown(shutdownCtx)
		return nil, err
	}
	if signalOn(getenv, "TRACES") {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: traces exporter: %w", err))
		}
		t.tp = sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	}
	if signalOn(getenv, "METRICS") {
		exp, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: metrics exporter: %w", err))
		}
		t.mp = sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)), sdkmetric.WithResource(res))
	}
	if signalOn(getenv, "LOGS") {
		exp, err := otlploghttp.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: logs exporter: %w", err))
		}
		t.lp = sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)), sdklog.WithResource(res))
	}
	return t, nil
}

// Traces, Metrics and Logs report which signals are on.
func (t *Telemetry) Traces() bool  { return t != nil && t.tp != nil }
func (t *Telemetry) Metrics() bool { return t != nil && t.mp != nil }
func (t *Telemetry) Logs() bool    { return t != nil && t.lp != nil }

// quiet are the probe paths left out of spans and metrics: a Kubernetes probe
// every few seconds would drown the real requests.
var quiet = map[string]bool{"/v1/health": true, "/v1/discover": true}

// WrapHandler wraps h with request spans and RED metrics when traces or
// metrics are on, and returns h itself otherwise.
func (t *Telemetry) WrapHandler(h http.Handler) http.Handler {
	if !t.Traces() && !t.Metrics() {
		return h
	}
	opts := []otelhttp.Option{
		otelhttp.WithPropagators(propagation.TraceContext{}),
		otelhttp.WithFilter(func(r *http.Request) bool { return !quiet[r.URL.Path] }),
		// The method alone: a path carries identifiers (a channel name, a task
		// id), which make a span name of unbounded variety.
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }),
	}
	if t.tp != nil {
		opts = append(opts, otelhttp.WithTracerProvider(t.tp))
	}
	if t.mp != nil {
		opts = append(opts, otelhttp.WithMeterProvider(t.mp))
	}
	return otelhttp.NewHandler(h, "agentmesh", opts...)
}

// LogHandler returns a handler that writes every record to primary and, when
// logs are on, also to the otelslog bridge. The primary path (JSON on stdout
// or log_file) is never replaced and never fails because of the bridge.
func (t *Telemetry) LogHandler(primary slog.Handler) slog.Handler {
	if !t.Logs() {
		return primary
	}
	return fanout{primary, otelslog.NewHandler("agentmesh", otelslog.WithLoggerProvider(t.lp))}
}

// Shutdown flushes and stops every provider that is on; safe on a nil or off
// Telemetry. A second call does nothing and returns the first call's result.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.once.Do(func() { t.err = t.shutdown(ctx) })
	return t.err
}

func (t *Telemetry) shutdown(ctx context.Context) error {
	var errs []error
	if t.tp != nil {
		errs = append(errs, t.tp.Shutdown(ctx))
	}
	if t.mp != nil {
		errs = append(errs, t.mp.Shutdown(ctx))
	}
	if t.lp != nil {
		errs = append(errs, t.lp.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

// fanout writes a record to the primary handler and the bridge; the bridge's
// outcome never reaches the caller.
type fanout struct{ primary, bridge slog.Handler }

func (f fanout) Enabled(ctx context.Context, l slog.Level) bool {
	return f.primary.Enabled(ctx, l)
}

func (f fanout) Handle(ctx context.Context, r slog.Record) error {
	if f.bridge.Enabled(ctx, r.Level) {
		_ = f.bridge.Handle(ctx, r.Clone())
	}
	return f.primary.Handle(ctx, r)
}

func (f fanout) WithAttrs(a []slog.Attr) slog.Handler {
	return fanout{f.primary.WithAttrs(a), f.bridge.WithAttrs(a)}
}

func (f fanout) WithGroup(n string) slog.Handler {
	return fanout{f.primary.WithGroup(n), f.bridge.WithGroup(n)}
}
