//go:build apitest

package delivery

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
)

type problemFailure struct {
	testing.TB
	message string
}

func (f *problemFailure) Fatalf(format string, args ...any) {
	f.message += fmt.Sprintf(format, args...)
}

func TestProblemFailureOmitsBody(t *testing.T) {
	in := new(apitest.Instance)
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		diagnostic string
	}{
		{"unexpected success", 201, `{"resume_token":"private-marker"}`, "missing problem code"},
		{"invalid JSON", 401, `{"detail":"private-marker"`, "invalid problem response"},
		{"wrong code", 403, `{"code":"forbidden","detail":"private-marker"}`, "forbidden"},
		{"unknown code", 401, `{"code":"private-marker"}`, "401"},
		{"retryable", 401, `{"code":"unauthenticated","retryable":true,"detail":"private-marker"}`, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &problemFailure{TB: t}
			expectSubProblem(f, in, tc.status, []byte(tc.body), 401, "unauthenticated")
			if strings.Contains(f.message, "private-marker") {
				t.Fatal("failure printed part of the body")
			}
			for _, want := range []string{tc.diagnostic, fmt.Sprint(tc.status), "401", "unauthenticated", fmt.Sprintf("%d bytes", len(tc.body))} {
				if !strings.Contains(f.message, want) {
					t.Errorf("diagnostic missing %q", want)
				}
			}
		})
	}
	f := &problemFailure{TB: t}
	expectSubProblem(f, in, 401, []byte(`{"code":"unauthenticated"}`), 401, "unauthenticated")
	if f.message != "" {
		t.Error("valid problem failed")
	}
}

// Problem prints TryProblem's error directly. An overflowing number in an
// interface field makes encoding/json include the literal in its own error.
func TestProblemDecoderOmitsBody(t *testing.T) {
	in := new(apitest.Instance)
	for _, tc := range []struct{ body, reason string }{
		{`{"resume_token":"private-marker"}`, "missing problem code"},
		{`{"code":"forbidden","errors":[{"field":123456789e9999}]}`, "invalid problem response"},
	} {
		_, _, _, err := in.TryProblem([]byte(tc.body))
		if err == nil {
			t.Fatal("malformed problem accepted")
		}
		want := fmt.Sprintf("apitest: %s (%d bytes)", tc.reason, len(tc.body))
		if err.Error() != want {
			t.Error("problem diagnostic must contain only the reason and body size")
		}
	}
}
