//go:build apitest

package identity_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// tryRawReq sends one HTTP request and returns any build, transport, or read
// failure as an error so worker goroutines never call t.Fatal off the test's
// own goroutine.
func tryRawReq(ctx context.Context, in *apitest.Instance, method, path, contentType, body string, headers ...string) (int, http.Header, []byte, error) {
	if len(headers)%2 != 0 {
		return 0, nil, nil, fmt.Errorf("tryRawReq: odd number of header arguments (%d)", len(headers))
	}
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, in.URL+path, rdr)
	if err != nil {
		return 0, nil, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if strings.EqualFold(headers[i], "Host") {
			req.Host = headers[i+1]
			continue
		}
		req.Header.Add(headers[i], headers[i+1])
	}
	resp, err := in.Client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

func rawReq(t *testing.T, in *apitest.Instance, method, path, contentType, body string, headers ...string) (int, http.Header, []byte) {
	t.Helper()
	st, hdr, raw, err := tryRawReq(t.Context(), in, method, path, contentType, body, headers...)
	if err != nil {
		t.Fatal(err)
	}
	return st, hdr, raw
}

// safeErrCode extracts only known non-secret OAuth/problem error codes from raw
// response bytes so test failure messages never print issued credentials or
// arbitrary response content.
func safeErrCode(raw []byte) string {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(raw, &body); err == nil {
		switch body.Error {
		case "invalid_request",
			"unsupported_grant_type",
			"invalid_client",
			"invalid_client_metadata",
			"temporarily_unavailable":
			return body.Error
		}
		if body.Code != "" && slices.Contains(problem.Codes(), problem.Code(body.Code)) {
			return body.Code
		}
		if body.Error != "" || body.Code != "" {
			return fmt.Sprintf("<unknown> len=%d", len(raw))
		}
	}
	return fmt.Sprintf("len=%d", len(raw))
}

// decodeJSON unmarshals raw into out without printing raw bytes or decoder
// error text (which can include overflowing JSON literals) on failure.
func decodeJSON(t testing.TB, raw []byte, out any, what string) {
	t.Helper()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("unmarshal %s: invalid JSON (%d bytes)", what, len(raw))
	}
}

type helperFailure struct {
	testing.TB
	message string
}

func (f *helperFailure) Fatalf(format string, args ...any) {
	f.message += fmt.Sprintf(format, args...)
}

func TestSafeErrCodeAndDecodeJSONOmitsBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"oauth error", `{"error":"invalid_client","detail":"private-marker"}`, "invalid_client"},
		{"problem code", `{"code":"forbidden","detail":"private-marker"}`, "forbidden"},
		{"unknown oauth error", `{"error":"private-marker"}`, fmt.Sprintf("<unknown> len=%d", len(`{"error":"private-marker"}`))},
		{"unknown problem code", `{"code":"private-marker"}`, fmt.Sprintf("<unknown> len=%d", len(`{"code":"private-marker"}`))},
		{"unexpected token 200", `{"access_token":"amtok_private-marker","token_type":"Bearer"}`, fmt.Sprintf("len=%d", len(`{"access_token":"amtok_private-marker","token_type":"Bearer"}`))},
		{"invalid JSON", `{"client_secret":"amsec_private-marker"`, fmt.Sprintf("len=%d", len(`{"client_secret":"amsec_private-marker"`))},
		{"overflowing number", `{"code":"forbidden","n":123456789e9999}`, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := safeErrCode([]byte(tc.body))
			if strings.Contains(got, "private-marker") || strings.Contains(got, "123456789") {
				t.Fatalf("safeErrCode leaked body content: %q", got)
			}
			if got != tc.want {
				t.Fatalf("safeErrCode = %q, want %q", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"invalid JSON", `{"access_token":"amtok_private-marker"`},
		{"overflowing number", `{"n":123456789e9999}`},
	} {
		t.Run("decodeJSON/"+tc.name, func(t *testing.T) {
			f := &helperFailure{TB: t}
			var dst map[string]any
			decodeJSON(f, []byte(tc.body), &dst, "token")
			want := fmt.Sprintf("unmarshal token: invalid JSON (%d bytes)", len(tc.body))
			if f.message != want {
				t.Fatalf("decodeJSON diagnostic = %q, want %q", f.message, want)
			}
		})
	}

	if _, _, _, err := tryRawReq(t.Context(), &apitest.Instance{}, http.MethodGet, "/v1/info", "", "", "Authorization"); err == nil {
		t.Fatal("tryRawReq accepted odd header count")
	}
}

func TestRule_identity_29_Metadata(t *testing.T) {
	in := apitest.StartReal(t)
	status, _, raw := rawReq(t, in, http.MethodGet, "/.well-known/oauth-authorization-server", "", "")
	if status != http.StatusOK {
		t.Fatalf("metadata status = %d (%s), want 200", status, safeErrCode(raw))
	}
	var doc struct {
		Issuer             string   `json:"issuer"`
		TokenEndpoint      string   `json:"token_endpoint"`
		RegistrationEP     string   `json:"registration_endpoint"`
		RevocationEndpoint string   `json:"revocation_endpoint"`
		GrantTypes         []string `json:"grant_types_supported"`
		AuthMethods        []string `json:"token_endpoint_auth_methods_supported"`
		AuthSigningAlgVals []string `json:"token_endpoint_auth_signing_alg_values_supported"`
	}
	decodeJSON(t, raw, &doc, "metadata")
	wantIssuer := strings.TrimRight(in.Issuer, "/")
	if doc.Issuer != wantIssuer {
		t.Errorf("issuer = %q, want %q", doc.Issuer, wantIssuer)
	}
	if doc.TokenEndpoint != wantIssuer+"/oauth/token" {
		t.Errorf("token_endpoint = %q, want %q", doc.TokenEndpoint, wantIssuer+"/oauth/token")
	}
	if doc.RegistrationEP != wantIssuer+"/oauth/register" {
		t.Errorf("registration_endpoint = %q, want %q", doc.RegistrationEP, wantIssuer+"/oauth/register")
	}
	if doc.RevocationEndpoint != wantIssuer+"/oauth/revoke" {
		t.Errorf("revocation_endpoint = %q, want %q", doc.RevocationEndpoint, wantIssuer+"/oauth/revoke")
	}
	if !slices.Equal(doc.GrantTypes, []string{"client_credentials"}) {
		t.Errorf("grant_types_supported = %v, want [client_credentials]", doc.GrantTypes)
	}
	if !slices.Equal(doc.AuthMethods, []string{"client_secret_basic", "private_key_jwt"}) {
		t.Errorf("token_endpoint_auth_methods_supported = %v", doc.AuthMethods)
	}
	if !slices.Equal(doc.AuthSigningAlgVals, []string{"EdDSA", "ES256"}) {
		t.Errorf("token_endpoint_auth_signing_alg_values_supported = %v", doc.AuthSigningAlgVals)
	}
}

func TestRule_identity_29_IssuerNeverFromHost(t *testing.T) {
	const configured = "https://mesh.example"
	in := apitest.StartReal(t, func(c *config.Config) {
		c.PublicBaseURL = configured
	})
	// Use Hosts allowed by HostCheck (api-35) that differ from configured's host
	// ("mesh.example"): the listener's own loopback address and localhost:9999.
	// Any Host-derived issuer would answer http://127.0.0.1:<port> or http://localhost:9999.
	for _, host := range []string{"", "localhost:9999"} {
		var hdrs []string
		if host != "" {
			hdrs = []string{"Host", host}
		}
		status, _, raw := rawReq(t, in, http.MethodGet, "/.well-known/oauth-authorization-server", "", "", hdrs...)
		if status != http.StatusOK {
			t.Fatalf("Host=%q metadata status = %d (%s), want 200", host, status, safeErrCode(raw))
		}
		var m map[string]any
		decodeJSON(t, raw, &m, "metadata")
		if m["issuer"] != configured {
			t.Errorf("Host=%q issuer = %v, want %q", host, m["issuer"], configured)
		}
		for k, suffix := range map[string]string{ //nolint:gosec // OAuth 2.0 endpoint paths, not credentials
			"token_endpoint":        "/oauth/token",
			"registration_endpoint": "/oauth/register",
			"revocation_endpoint":   "/oauth/revoke",
		} {
			if m[k] != configured+suffix {
				t.Errorf("Host=%q %s = %v, want %q", host, k, m[k], configured+suffix)
			}
		}
	}
}

func TestRule_api_71_Info(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.InboxesEnabled = false
		c.Registration = config.RegistrationEnrollment
	})
	status, _, raw := rawReq(t, in, http.MethodGet, "/v1/info", "", "")
	if status != http.StatusOK {
		t.Fatalf("getInfo status = %d (%s), want 200", status, safeErrCode(raw))
	}
	var top map[string]any
	decodeJSON(t, raw, &top, "info")
	if top["api_version"] != "v1" {
		t.Errorf("api_version = %v, want v1", top["api_version"])
	}
	if _, hasSignIn := top["sign_in_issuers"]; hasSignIn {
		t.Errorf("sign_in_issuers must be absent in part 2, got %v", top["sign_in_issuers"])
	}
	feats, _ := top["features"].(map[string]any)
	if feats["inboxes"] != false || feats["semantic_search"] != false || feats["registration"] != config.RegistrationEnrollment {
		t.Errorf("features = %+v, want inboxes=false semantic_search=false registration=enrollment", feats)
	}
}

func TestRule_api_70_VersionInPath(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	exempt := map[string]bool{
		"getLiveness":                    true,
		"getAuthorizationServerMetadata": true,
		"registerClient":                 true,
		"updateClient":                   true,
		"issueToken":                     true,
		"revokeToken":                    true,
	}
	for id := range impl {
		op, ok := table.ByID(id)
		if !ok {
			t.Fatalf("implemented op %q missing from spec", id)
		}
		if exempt[id] {
			continue
		}
		if !strings.HasPrefix(op.Path, "/v1/") {
			t.Errorf("implemented op %s has path %q, want /v1/ prefix", id, op.Path)
		}
	}
}

func TestOAuth_BasicClientIDBound_API(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.LogLevel = slog.LevelDebug
	})
	longID := strings.Repeat("a", 64)
	ctrlID := "bad\x01id"
	for name, cid := range map[string]string{
		"64_byte_client_id": longID,
		"ctrl_char_id":      ctrlID,
	} {
		t.Run(name, func(t *testing.T) {
			hdr := "Basic " + base64.StdEncoding.EncodeToString([]byte(cid+":amsec_secret"))
			status, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "grant_type=client_credentials", "Authorization", hdr)
			if status != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
				t.Fatalf("%s: status %d (%s), want 401 invalid_client", name, status, safeErrCode(raw))
			}
			if strings.Contains(in.LogText(), cid) {
				t.Errorf("%s: bad client_id leaked into logs", name)
			}
		})
	}
}

func TestRule_api_50_OAuth_API(t *testing.T) {
	in := apitest.StartReal(t)
	for _, tc := range []struct {
		method, path, ct, body string
	}{
		{http.MethodPost, "/oauth/register", "application/json", `{"client_name":"a"}`},
		{http.MethodPut, "/oauth/register/pai", "application/json", `{"client_name":"pai"}`},
		{http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "grant_type=client_credentials"},
		{http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", "token=amtok_abc"},
	} {
		status, _, raw := rawReq(t, in, tc.method, tc.path, tc.ct, tc.body, "Idempotency-Key", "7d2c1f8e-0b1a-4f6c-9a64-2f5e9c1d3b77")
		if status != http.StatusBadRequest || safeErrCode(raw) != "invalid_request" {
			t.Errorf("%s %s: status %d (%s), want 400 invalid_request", tc.method, tc.path, status, safeErrCode(raw))
		}
	}
}

func TestOAuth_CredentialsNeverLogged_API(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.LogLevel = slog.LevelDebug
	})
	const basicSentinel = "SENTINEL_BASIC_SECRET_NEVER_LOG_987654321"
	const bearerSentinel = "SENTINEL_BEARER_TOKEN_NEVER_LOG_123456789"
	basicHdr := "Basic " + base64.StdEncoding.EncodeToString([]byte("agent1:"+basicSentinel))
	bearerHdr := "Bearer " + bearerSentinel

	paths := []struct {
		method, path, ct, body string
	}{
		{http.MethodPost, "/oauth/register", "application/json", `{"client_name":"a"}`},
		{http.MethodPut, "/oauth/register/agent1", "application/json", `{"client_name":"agent1"}`},
		{http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "grant_type=client_credentials"},
		{http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", "token=amtok_x"},
	}
	for _, p := range paths {
		for _, hdr := range []string{basicHdr, bearerHdr} {
			_, _, raw := rawReq(t, in, p.method, p.path, p.ct, p.body, "Authorization", hdr)
			if strings.Contains(string(raw), basicSentinel) || strings.Contains(string(raw), bearerSentinel) {
				t.Fatalf("%s %s: response leaked credential sentinel", p.method, p.path)
			}
		}
	}
	logs := in.LogText()
	if strings.Contains(logs, basicSentinel) || strings.Contains(logs, bearerSentinel) {
		t.Fatal("debug server logs leaked credential sentinel")
	}
}
