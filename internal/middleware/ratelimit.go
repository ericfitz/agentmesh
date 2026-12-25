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

// charge is a request's write-bytes charging so far.
type charge struct {
	l   *ratelimit.Limiter
	key string
	// done is set when no charge for the body is due: it was made, or the
	// operation is not a content write.
	done  bool
	bytes int64 // charged for this request
}

// WriteBytes is api-30's limit on the bytes written per identity. It returns
// two middlewares. around puts the request's charge record, which ChargeStored
// uses, in the context of every request with a principal; it stands outside
// the body read and charges a content write's read that ended early (an
// overflow, the read deadline) with a draining charge, after the read's own
// answer. check stands after the body read and before validation, and charges
// a content write's body with the bytes actually read (BodyBytes), answering
// rate_limited when it is over the limit.
func WriteBytes(l *ratelimit.Limiter) (around, check func(http.Handler) http.Handler) {
	around = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			p, ok := access.PrincipalFrom(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			c := &charge{l: l, key: identityKey(p), done: op == nil || !op.ContentWrite}
			// Deferred, so that a panic before the check still charges.
			defer func() {
				if n := BodyBytes(r.Context()); !c.done && n > 0 {
					// The read ended early: its bytes are consumed, so the charge
					// drains whatever is left (never below zero); the read's own
					// answer stands.
					l.Charge(c.key, clampCost(n))
				}
			}()
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), chargeKey{}, c)))
		})
	}
	check = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, _ := r.Context().Value(chargeKey{}).(*charge)
			if c == nil || c.done {
				next.ServeHTTP(w, r)
				return
			}
			c.done = true
			if n := BodyBytes(r.Context()); n > 0 {
				if allowed, ra := c.l.Allow(c.key, clampCost(n)); !allowed {
					problem.Write(w, r, rateLimited(ra))
					return
				}
				c.bytes = n
			}
			next.ServeHTTP(w, r)
		})
	}
	return around, check
}

// ChargeStored charges the caller's write-bytes bucket (api-30) for n stored
// bytes, less the bytes this request has already been charged. n is the total
// of every revision the request writes, not an increment, so a retried
// transaction is not charged twice. Call it on the request's goroutine. Over the limit
// it returns the rate_limited problem with Retry-After and charges nothing.
// Nothing is refunded.
func ChargeStored(ctx context.Context, n int64) error {
	c, _ := ctx.Value(chargeKey{}).(*charge)
	if c == nil {
		return problem.New(problem.Internal, problem.DetailInternal)
	}
	excess := n - c.bytes
	if excess <= 0 {
		return nil
	}
	if allowed, ra := c.l.Allow(c.key, clampCost(excess)); !allowed {
		return rateLimited(ra)
	}
	c.bytes = n
	return nil
}

// clampCost fits a byte count into Allow's int cost.
func clampCost(n int64) int {
	const maxInt = int64(^uint(0) >> 1)
	if n > maxInt {
		return int(maxInt)
	}
	return int(n)
}
