package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
)

func TestAddressLimit_SourceAddressFrom(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	trusted := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

	cases := []struct {
		name         string
		authEndpoint bool
		remoteAddr   string
		xff          string
		wantAddr     string
	}{
		{
			name:         "direct ipv4",
			authEndpoint: true,
			remoteAddr:   "198.51.100.7:4321",
			wantAddr:     "198.51.100.7",
		},
		{
			name:         "trusted proxy xff",
			authEndpoint: true,
			remoteAddr:   "127.0.0.1:4321",
			xff:          "203.0.113.9",
			wantAddr:     "203.0.113.9",
		},
		{
			name:         "untrusted proxy ignores xff",
			authEndpoint: true,
			remoteAddr:   "198.51.100.8:4321",
			xff:          "203.0.113.9",
			wantAddr:     "198.51.100.8",
		},
		{
			name:         "ipv6 bucketed to /64",
			authEndpoint: true,
			remoteAddr:   "[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:4321",
			wantAddr:     "2001:db8:1:2::/64",
		},
		{
			name:         "non-auth endpoint leaves empty",
			authEndpoint: false,
			remoteAddr:   "198.51.100.7:4321",
			wantAddr:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lim := ratelimit.New(1, 16, func() time.Time { return now })
			var got string
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = SourceAddressFrom(r.Context())
				w.WriteHeader(http.StatusOK)
			})
			op := &opmeta.Op{ID: "registerClient", AuthEndpoint: tc.authEndpoint}
			h := AddressLimit(lim, trusted)(next)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/register", nil)
			req = req.WithContext(context.WithValue(req.Context(), opKey{}, op))
			req.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("first request status = %d, want 200", rec.Code)
			}
			if got != tc.wantAddr {
				t.Fatalf("SourceAddressFrom = %q, want %q", got, tc.wantAddr)
			}
			if !tc.authEndpoint {
				return
			}
			if want := ratelimit.SourceAddress(req, trusted); got != want {
				t.Fatalf("SourceAddressFrom = %q, ratelimit.SourceAddress = %q", got, want)
			}

			// Confirm AddressLimit actually charged that exact resolved key: a second
			// request at PerMinute=1 from the same resolved address is 429.
			rec2 := httptest.NewRecorder()
			h.ServeHTTP(rec2, req)
			if rec2.Code != http.StatusTooManyRequests {
				t.Fatalf("second request from %q status = %d, want 429", got, rec2.Code)
			}
		})
	}
}

// A panic after the body read and before the charge check still charges the
// bytes consumed (the charge is deferred).
func TestWriteBytes_PanicCharges(t *testing.T) {
	lim := ratelimit.New(100, 16, func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) })
	around, _ := WriteBytes(lim)
	h := BodyGuard(around(BodyRead(1<<10, time.Second)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("after the read")
	}))))
	op := &opmeta.Op{ID: "sendMessage", ContentWrite: true, Spec: &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{}}}
	p := access.Principal{}
	ctx := access.WithPrincipal(context.WithValue(t.Context(), opKey{}, op), p)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 60)))
	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if ok, _ := lim.Allow(identityKey(p), 41); ok {
		t.Error("41 of 100 allowed: the 60 bytes read were not charged")
	}
}
