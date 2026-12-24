package middleware

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
)

func rateLimited(retryAfter time.Duration) *problem.Error {
	e := problem.New(problem.RateLimited, "The request is over a rate limit.")
	e.RetryAfter = retryAfter
	return e
}

// identityKey is a principal's limiter key: its id, bounded.
func identityKey(p access.Principal) string { return strconv.FormatInt(p.IdentityID(), 10) }

// RequestLimit is api-30's limit on requests per identity, judged on headers
// after authentication: an authenticated request to an operation that is
// not rate-exempt costs 1, and over the limit answers rate_limited with
// Retry-After (api-31). An unauthenticated request is not counted here.
func RequestLimit(l *ratelimit.Limiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			p, ok := access.PrincipalFrom(r.Context())
			if ok && op != nil && !op.RateExempt {
				if allowed, ra := l.Allow(identityKey(p), 1); !allowed {
					problem.Write(w, r, rateLimited(ra))
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

type sourceAddrKey struct{}

// SourceAddressFrom returns the api-32 source address resolved by AddressLimit
// for ctx (including trusted_proxies X-Forwarded-For resolution, IPv6 /64
// bucketing, and "unix" for Unix-socket peers), or "" when none was recorded.
func SourceAddressFrom(ctx context.Context) string {
	s, _ := ctx.Value(sourceAddrKey{}).(string)
	return s
}

// AddressLimit is api-32's limit on every attempt per source address at the
// four authentication endpoints, judged on headers. A refusal is HTTP 429
// with the OAuth error temporarily_unavailable and Retry-After.
func AddressLimit(l *ratelimit.Limiter, trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if op := OpFrom(r.Context()); op != nil && op.AuthEndpoint {
				addr := ratelimit.SourceAddress(r, trusted)
				if allowed, ra := l.Allow(addr, 1); !allowed {
					problem.WriteOAuth(w, r, http.StatusTooManyRequests, "temporarily_unavailable", ra)
					return
				}
				r = r.WithContext(context.WithValue(r.Context(), sourceAddrKey{}, addr))
			}
			next.ServeHTTP(w, r)
		})
	}
}

type chargeKey struct{}

// charge is whether WriteBytes's check charged the request's body.
type charge struct{ done bool }

// WriteBytes is api-30's limit on the body bytes of content writes per
// identity, charged with the bytes actually read (BodyBytes). It returns
// two middlewares: around stands outside the body read and charges a read
// that ended early (an overflow, the read deadline) with a draining charge,
// after the read's own answer; check stands after the body read and before validation, and
// charges a read body, answering rate_limited when it is over the limit.
func WriteBytes(l *ratelimit.Limiter) (around, check func(http.Handler) http.Handler) {
	around = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			p, ok := access.PrincipalFrom(r.Context())
			if !ok || op == nil || !op.ContentWrite {
				next.ServeHTTP(w, r)
				return
			}
			c := &charge{}
			// Deferred, so that a panic before the check still charges.
			defer func() {
				if n := BodyBytes(r.Context()); !c.done && n > 0 {
					// The read ended early: its bytes are consumed, so the charge
					// drains whatever is left (never below zero); the read's own
					// answer stands.
					l.Charge(identityKey(p), clampCost(n))
				}
			}()
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), chargeKey{}, c)))
		})
	}
	check = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, _ := r.Context().Value(chargeKey{}).(*charge)
			p, ok := access.PrincipalFrom(r.Context())
			if c == nil || !ok {
				next.ServeHTTP(w, r)
				return
			}
			c.done = true
			if n := BodyBytes(r.Context()); n > 0 {
				if allowed, ra := l.Allow(identityKey(p), clampCost(n)); !allowed {
					problem.Write(w, r, rateLimited(ra))
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	return around, check
}

// clampCost fits a byte count into Allow's int cost.
func clampCost(n int64) int {
	const maxInt = int64(^uint(0) >> 1)
	if n > maxInt {
		return int(maxInt)
	}
	return int(n)
}
