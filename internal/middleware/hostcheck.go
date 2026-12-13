package middleware

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// ListenerKind is the kind of listener a connection was accepted on (api-35).
// The zero value, and a context that carries none, is Unknown, which is
// checked like PlainLoopback: a connection whose listener was not classified
// fails closed.
type ListenerKind int

const (
	// Unknown is a connection whose listener was not classified.
	Unknown ListenerKind = iota
	// PlainLoopback is a TCP listener without TLS on a loopback IP address.
	PlainLoopback
	// Other is a listener classified as not plain HTTP on a loopback address:
	// TLS, a Unix socket or a non-loopback address. It is never checked.
	Other
)

type listenerKindKey struct{}

// WithListenerKind returns ctx carrying the kind of the listener a
// connection came in on; http.Server.ConnContext sets it.
func WithListenerKind(ctx context.Context, k ListenerKind) context.Context {
	return context.WithValue(ctx, listenerKindKey{}, k)
}

func listenerKindFrom(ctx context.Context) ListenerKind {
	k, _ := ctx.Value(listenerKindKey{}).(ListenerKind)
	return k
}

// detailHostNotAllowed is the refusal's fixed detail. The refused Host is
// never put in an answer or a log (api-35, ADR 0005 Decision 15).
const detailHostNotAllowed = "host not allowed"

// HostCheck refuses, on a PlainLoopback connection, a request whose Host is
// not allowed (api-35): validation (400) with a fixed detail, and on an OAuth
// endpoint the OAuth error invalid_request. It runs after Operation and
// before Bearer, so a refused request looks up no token. A connection of
// kind Other is never checked; Unknown is. r.Host is the Host header, or the host of the
// target of a request in absolute form.
func HostCheck(issuerHost string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if listenerKindFrom(r.Context()) != Other && !AllowedHost(r.Host, issuerHost) {
				if op := OpFrom(r.Context()); op != nil && op.OAuth {
					problem.WriteOAuth(w, r, http.StatusBadRequest, "invalid_request", 0)
					return
				}
				problem.Write(w, r, problem.New(problem.ValidationFailed, detailHostNotAllowed))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AllowedHost reports whether host, with or without a port, is a loopback IP
// literal as netip parses it (an IPv6 literal in brackets, without a zone),
// "localhost" in any case, or issuerHost (a host without a port) in any case.
// Anything else is refused: an empty value, a trailing dot, userinfo, an
// unbracketed IPv6 literal, an empty or non-numeric port, and every
// non-canonical spelling of an IPv4 address.
func AllowedHost(host, issuerHost string) bool {
	h, ok := hostOnly(host)
	if !ok || h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if issuerHost != "" && strings.EqualFold(h, issuerHost) {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Zone() == "" && a.IsLoopback()
}

// hostOnly splits the port off host and reports whether host was well formed.
func hostOnly(host string) (string, bool) {
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return "", false
		}
		if end+1 < len(host) && !validPort(host[end+1:]) {
			return "", false
		}
		inner := host[1:end]
		if !strings.Contains(inner, ":") { // brackets hold an IPv6 literal only
			return "", false
		}
		return inner, true
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		if !validPort(host[i:]) {
			return "", false
		}
		host = host[:i]
	}
	if strings.ContainsAny(host, "[]") {
		return "", false
	}
	return host, true
}

// validPort reports whether s is ":" and one to five digits.
func validPort(s string) bool {
	if len(s) < 2 || len(s) > 6 || s[0] != ':' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IssuerHost returns the host of an issuer identifier (identity-29), without
// its port, for HostCheck; "" when issuer does not parse as a URL.
func IssuerHost(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
