package httpserver

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
)

// withOAuth makes the stub's four OAuth operations implemented.
func withOAuth(d *Deps) { d.Implemented = handlerstest.WithOAuth() }

// oauthEndpoint is one of the four OAuth endpoints that take a body, with a
// request body builder of an exact size.
type oauthEndpoint struct {
	id, method, path, contentType string
	isForm                        bool
	body                          func(n int) []byte
}

// jsonObject is `{}` padded with spaces to n bytes.
func jsonObject(n int) []byte {
	return append([]byte("{"), append(bytes.Repeat([]byte(" "), n-2), '}')...)
}

// formBody is `client_assertion=aaa...` of n bytes (valid up to 8192+17 bytes;
// at 65536 bytes it passes BodyRead and reaches oauth.Decode's per-field bound).
func formBody(n int) []byte {
	const key = "client_assertion="
	return append([]byte(key), bytes.Repeat([]byte("a"), n-len(key))...)
}

var oauthEndpoints = []oauthEndpoint{
	{"registerClient", "POST", "/oauth/register", "application/json", false, jsonObject},
	{"updateClient", "PUT", "/oauth/register/pai", "application/json", false, jsonObject},
	{"revokeToken", "POST", "/oauth/revoke", "application/x-www-form-urlencoded", true, formBody},
	{"issueToken", "POST", "/oauth/token", "application/x-www-form-urlencoded", true, formBody},
}

// serveOAuth serves a request of the endpoint through the whole chain. The
// body is a reader that counts the bytes taken from it; length is the declared
// Content-Length (-1: unknown, as a chunked body's is).
func (ts *testServer) serveOAuth(e oauthEndpoint, body io.Reader, length int64) *httptest.ResponseRecorder {
	ts.t.Helper()
	r := httptest.NewRequestWithContext(ts.t.Context(), e.method, e.path, body)
	r.Host = "127.0.0.1:8420" // api-35: a loopback Host passes HostCheck
	r.Header.Set("Content-Type", e.contentType)
	r.ContentLength = length
	return ts.ServeDirect(r)
}

func TestRule_api_20_OAuthBodyBound(t *testing.T) {
	const oauthBound = 64 << 10
	// oauthBound pins the contract's 64 KiB (api-20) apart from middleware.OAuthBodyBytes.
	for _, e := range oauthEndpoints {
		t.Run(e.id, func(t *testing.T) {
			// Under the default max_request_bytes (1 MiB) the bound is 65536.
			// JSON endpoints accept 65536 bytes all the way to the stub; form
			// endpoints accept 65536 bytes past BodyRead into oauth.Decode
			// (which then enforces per-field api-08 bounds with 400 invalid_request,
			// never 413 payload_too_large).
			ts := newTestServer(t, withOAuth)
			ok := e.body(oauthBound)
			wantStubCalls := 2
			if e.isForm {
				wantStubCalls = 0
				for _, length := range []int64{int64(len(ok)), -1} {
					var rdr io.Reader = bytes.NewReader(ok)
					if length < 0 {
						rdr = io.MultiReader(rdr)
					}
					rec := ts.serveOAuth(e, rdr, length)
					if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"invalid_request"`) {
						t.Fatalf("65536 form bytes (declared %d): %d %s, want 400 invalid_request (past BodyRead)", length, rec.Code, rec.Body)
					}
				}
			} else {
				if rec := ts.serveOAuth(e, bytes.NewReader(ok), int64(len(ok))); rec.Code >= 400 {
					t.Fatalf("65536 bytes declared: %d %s", rec.Code, rec.Body)
				}
				if rec := ts.serveOAuth(e, io.MultiReader(bytes.NewReader(ok)), -1); rec.Code >= 400 {
					t.Fatalf("65536 bytes undeclared: %d %s", rec.Code, rec.Body)
				}
			}
			if n := len(ts.Stub.CallsOf(e.id)); n != wantStubCalls {
				t.Fatalf("65536-byte bodies reached the stub %d times, want %d", n, wantStubCalls)
			}

			// A declared 65537 is refused before any byte is read.
			declared := &countingReader{n: oauthBound + 1}
			recProblem(t, ts.serveOAuth(e, declared, oauthBound+1), 413, "payload_too_large")
			if declared.Count() != 0 {
				t.Errorf("declared 65537 read %d bytes, want 0", declared.Count())
			}
			// An undeclared 65537, as a chunked body is, and an endless one.
			for _, n := range []int64{oauthBound + 1, 10 << 20} {
				undeclared := &countingReader{n: n}
				recProblem(t, ts.serveOAuth(e, undeclared, -1), 413, "payload_too_large")
				if undeclared.Count() > oauthBound+1 {
					t.Errorf("undeclared %d read %d bytes, want at most %d", n, undeclared.Count(), oauthBound+1)
				}
			}
			if n := len(ts.Stub.CallsOf(e.id)); n != wantStubCalls {
				t.Errorf("an oversized body reached the stub: %d calls, want %d", n, wantStubCalls)
			}
		})

		t.Run(e.id+"/chunked_on_the_wire", func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			srv, _ := ts.Serve(h1)
			head := e.method + " " + e.path + " HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: " + e.contentType + "\r\nTransfer-Encoding: chunked"
			resp, b, _ := rawH1(t, srv, head, chunked(bytes.NewReader(e.body(oauthBound+1))))
			checkProblem(t, resp, b, 413, "payload_too_large")
			resp, b, _ = rawH1(t, srv, head, chunked(bytes.NewReader(e.body(oauthBound))))
			if e.isForm {
				if resp.StatusCode != 400 || !strings.Contains(string(b), `"invalid_request"`) {
					t.Errorf("chunked 65536 form: %d %s, want 400 invalid_request", resp.StatusCode, b)
				}
			} else if resp.StatusCode >= 400 {
				t.Errorf("chunked 65536: %d %s", resp.StatusCode, b)
			}
			resp, b, _ = rawH1(t, srv, e.method+" "+e.path+" HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: "+e.contentType+"\r\nContent-Length: "+strconv.Itoa(oauthBound+1), nil)
			checkProblem(t, resp, b, 413, "payload_too_large")
		})

		t.Run(e.id+"/lower_max_request_bytes", func(t *testing.T) {
			ts := newTestServer(t, withOAuth, func(d *Deps) { d.MaxRequestBytes = 1024 })
			ok, over := e.body(1024), e.body(1025)
			if rec := ts.serveOAuth(e, bytes.NewReader(ok), 1024); rec.Code >= 400 {
				t.Errorf("1024 declared: %d %s", rec.Code, rec.Body)
			}
			if rec := ts.serveOAuth(e, io.MultiReader(bytes.NewReader(ok)), -1); rec.Code >= 400 {
				t.Errorf("1024 undeclared: %d %s", rec.Code, rec.Body)
			}
			recProblem(t, ts.serveOAuth(e, bytes.NewReader(over), 1025), 413, "payload_too_large")
			recProblem(t, ts.serveOAuth(e, io.MultiReader(bytes.NewReader(over)), -1), 413, "payload_too_large")
			if n := len(ts.Stub.CallsOf(e.id)); n != 2 {
				t.Errorf("stub calls %d, want 2", n)
			}
		})
	}

	t.Run("sendMessage_keeps_max_request_bytes", func(t *testing.T) {
		ts := newTestServer(t, withOAuth)
		pad := bytes.Repeat([]byte(" "), oauthBound+1000)
		body := append([]byte(`{"content":"hi"}`), pad...)
		for _, length := range []int64{int64(len(body)), -1} {
			r := ts.NewRequest("", http.MethodPost, pathMessages, strings.NewReader(string(body)))
			r.ContentLength = length
			if rec := ts.ServeDirect(r); rec.Code != 201 {
				t.Errorf("sendMessage with %d bytes (declared %d): %d %s", len(body), length, rec.Code, rec.Body)
			}
		}
	})
}
