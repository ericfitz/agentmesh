package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// ADR 0023, issue #82: telemetry is off by default (no wrapper reaches Serve),
// on when an OTLP endpoint is set, and an unsupported OTEL_* value is a
// configuration error (exit 2) naming the variable.
func TestStartTelemetry(t *testing.T) {
	e := newStartEnv(t)
	run1 := func(t *testing.T) (code int, stderr string, wrapped bool) {
		t.Helper()
		var o, eb bytes.Buffer
		code = run(context.Background(), e.args(e.trustSets()...), nil, &o, &eb, func(_ context.Context, c Config) error {
			wrapped = c.WrapHandler != nil
			return nil
		})
		return code, eb.String(), wrapped
	}

	t.Run("off by default", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		code, errs, wrapped := run1(t)
		if code != 0 || wrapped {
			t.Fatalf("exit %d wrapped=%v stderr=%q", code, wrapped, errs)
		}
	})
	t.Run("on with an endpoint", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		code, errs, wrapped := run1(t)
		if code != 0 || !wrapped {
			t.Fatalf("exit %d wrapped=%v stderr=%q", code, wrapped, errs)
		}
	})
	t.Run("refused value", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		code, errs, _ := run1(t)
		if code != 2 || !strings.Contains(errs, "OTEL_EXPORTER_OTLP_PROTOCOL") {
			t.Fatalf("exit %d stderr=%q, want 2 naming the variable", code, errs)
		}
	})
}
