//go:build apitest

package cross

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

const foreignHost = "evil-marker.example:4242"

// doHost sends method target with Host set to host (the client's own
// Host handling is bypassed by setting Request.Host).
func doHost(t *testing.T, in *apitest.Instance, method, target, host, token, body string) (status int, raw []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, in.URL+target, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func countIdentities(t *testing.T, in *apitest.Instance) int {
	t.Helper()
	var n int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM identities").Scan(&n); err != nil {
		t.Fatal(in.Store.Describe("count identities", err))
	}
	return n
}

func TestRule_api_35_HostCheck(t *testing.T) {
	in := apitest.StartReal(t)
	ag := fixture.NewAgent(t, in.Env)
	u, err := url.Parse(in.URL)
	if err != nil {
		t.Fatal(err)
	}

	refused := func(name string, status int, raw []byte, oauth bool) {
		t.Helper()
		body := string(raw)
		if status != 400 {
			t.Errorf("%s: status %d %s, want 400", name, status, apitest.Redact(raw))
		}
		if strings.Contains(body, "evil-marker") || strings.Contains(body, "4242") {
			t.Errorf("%s: the refused Host is in the answer: %s", name, apitest.Redact(raw))
		}
		if oauth {
			if strings.TrimSpace(body) != `{"error":"invalid_request"}` {
				t.Errorf("%s: body %s, want the OAuth error invalid_request", name, apitest.Redact(raw))
			}
			return
		}
		if code, _, _ := in.Problem(t, raw); code != "validation" || !strings.Contains(body, "host not allowed") {
			t.Errorf("%s: %s, want validation with the fixed detail", name, apitest.Redact(raw))
		}
	}

	status, raw := doHost(t, in, "GET", "/livez", foreignHost, "", "")
	refused("/livez", status, raw, false)
	status, raw = doHost(t, in, "GET", "/v1/whoami", foreignHost, ag.Token, "")
	refused("bearer operation with a valid token", status, raw, false)

	before := countIdentities(t, in)
	status, raw = doHost(t, in, "POST", "/oauth/register", foreignHost, "", "{}")
	refused("/oauth/register", status, raw, true)
	status, raw = doHost(t, in, "POST", "/oauth/token", foreignHost, "", "grant_type=client_credentials")
	refused("/oauth/token", status, raw, true)
	if after := countIdentities(t, in); after != before {
		t.Errorf("a refused registration changed the identities: %d before, %d after", before, after)
	}

	// An allowed Host is served: the instance's own, localhost, the loopback
	// literal and the issuer's host with another port.
	for _, host := range []string{u.Host, "localhost:" + u.Port(), "LOCALHOST", "127.0.0.1:1", u.Hostname() + ":9"} {
		if status, raw := doHost(t, in, "GET", "/livez", host, "", ""); status != 200 {
			t.Errorf("Host %q: status %d %s, want 200", host, status, apitest.Redact(raw))
		}
	}
	if status, raw := doHost(t, in, "GET", "/v1/whoami", u.Host, ag.Token, ""); status != 200 {
		t.Errorf("whoami with the instance's own Host: %d %s", status, apitest.Redact(raw))
	}
	// The edge: a path that matches no operation is answered before the check.
	if status, _ := doHost(t, in, "GET", "/v1/no-such-path", foreignHost, ag.Token, ""); status != 404 {
		t.Errorf("unknown path with a foreign Host: %d, want 404", status)
	}
}

// rawAnswer sends head and a blank line over a new connection and returns the
// status line and body of the one answer.
func rawAnswer(t *testing.T, in *apitest.Instance, head string) (status, body string) {
	t.Helper()
	u, err := url.Parse(in.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(head + "\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.Status, string(b)
}

func TestRule_api_35_RequestForms(t *testing.T) {
	in := apitest.StartReal(t)
	u, err := url.Parse(in.URL)
	if err != nil {
		t.Fatal(err)
	}
	mark := in.LogText()

	// HTTP/1.0 with no Host: refused.
	status, body := rawAnswer(t, in, "GET /livez HTTP/1.0")
	if !strings.HasPrefix(status, "400") || !strings.Contains(body, "host not allowed") {
		t.Errorf("HTTP/1.0 without Host: %s %s", status, apitest.Redact([]byte(body)))
	}
	// Absolute form: judged by the host of the target, whatever the Host header says.
	status, body = rawAnswer(t, in, "GET http://evil-marker.example/livez HTTP/1.1\r\nHost: "+u.Host)
	if !strings.HasPrefix(status, "400") || !strings.Contains(body, "host not allowed") {
		t.Errorf("absolute form with a foreign target: %s %s", status, apitest.Redact([]byte(body)))
	}
	if strings.Contains(body, "evil-marker") {
		t.Errorf("the refused value is in the body: %s", apitest.Redact([]byte(body)))
	}
	// The same form with an allowed target is served, even if the Host header is foreign.
	if status, body = rawAnswer(t, in, "GET http://"+u.Host+"/livez HTTP/1.1\r\nHost: evil-marker.example"); !strings.HasPrefix(status, "200") {
		t.Errorf("absolute form with an allowed target: %s %s", status, apitest.Redact([]byte(body)))
	}
	if strings.Contains(strings.TrimPrefix(in.LogText(), mark), "evil-marker") {
		t.Error("the refused value is in the log")
	}
}
