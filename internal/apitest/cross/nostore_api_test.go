//go:build apitest

package cross

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// cacheControl sends method target with the agent's token (a nil agent sends
// none) and returns the status, the response headers.
func cacheControl(t *testing.T, in *apitest.Instance, method, target string, a *fixture.Agent, body string) (int, http.Header) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, in.URL+target, rd)
	if err != nil {
		t.Fatal(err)
	}
	if a != nil {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header
}

// TestRule_api_74_NoStore: every API response carries Cache-Control: no-store,
// the secret-bearing ones, a plain read, the health endpoints (they are API
// operations), a problem document and the answer for an unknown path.
func TestRule_api_74_NoStore(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	cases := []struct {
		name, method, target, body string
		agent                      *fixture.Agent
		status                     int
	}{
		{"create_enrollment_token (carries a secret once)", "POST", "/v1/enrollment-tokens", `{"uses":1,"expires_in":300}`, &adm, 201},
		{"whoami", "GET", "/v1/whoami", "", &adm, 200},
		{"livez", "GET", "/livez", "", nil, 200},
		{"problem document: unauthenticated", "GET", "/v1/whoami", "", nil, 401},
		{"problem document: validation", "POST", "/v1/enrollment-tokens", `{"uses":0}`, &adm, 400},
		{"unsupported input", "POST", "/v1/identities", `{"name":"probe","kind":"human"}`, &adm, 501},
		{"unsupported operation", "POST", "/v1/scopes", `{"name":"probe"}`, &adm, 501},
		{"unknown path", "GET", "/v1/no-such-path", "", &adm, 404},
	}
	for _, c := range cases {
		status, headers := cacheControl(t, in, c.method, c.target, c.agent, c.body)
		if status != c.status {
			t.Errorf("%s: status %d, want %d", c.name, status, c.status)
		}
		if status == 501 && headers.Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s: expected problem JSON", c.name)
		}
		cc := headers.Values("Cache-Control")
		if len(cc) != 1 || cc[0] != "no-store" {
			t.Errorf("%s: Cache-Control %q, want exactly no-store", c.name, cc)
		}
	}
}
