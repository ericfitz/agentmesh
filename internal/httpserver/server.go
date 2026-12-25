// Package httpserver assembles the HTTP chain around the generated router.
package httpserver

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The default limits (api-30, api-32), used for a zero field of Limits.
const (
	DefaultRequestsPerMinute   = 600
	DefaultWriteBytesPerMinute = 8 << 20
	DefaultAuthPerMinute       = 30
)

// Limits are the rate limits (api-30, api-32), each per minute; zero is the
// default and a negative value is refused.
type Limits struct {
	RequestsPerMinute, WriteBytesPerMinute, AuthPerMinute int
}

// Deps are the server's dependencies.
type Deps struct {
	Log            *slog.Logger
	Impl           api.StrictServerInterface
	Implemented    map[string]bool // exact operationIds the implementation serves
	Unsupported    []opmeta.Input  // inputs of implemented operations refused with not_implemented (api-13)
	Auth           middleware.Authenticator
	StoreClass     func(error) dialect.Class // the store's error classifier
	AuthLookups    int                       // token lookups at once (api-34); at least 1
	AuthLookupWait time.Duration             // zero: middleware.DefaultAuthLookupWait
	// AuthLookupTimeout bounds one lookup; zero: middleware.DefaultAuthLookupTimeout.
	AuthLookupTimeout time.Duration
	Limits            Limits
	TrustedProxies    []netip.Prefix // api-32's trusted_proxies
	MaxRequestBytes   int64
	BodyReadTimeout   time.Duration // zero: middleware.DefaultBodyReadTimeout
	Now               func() time.Time
	// IssuerHost is the host of the issuer (identity-29), without a port: the
	// one name besides loopback literals and localhost that a plain-HTTP
	// loopback listener accepts in Host (api-35). Empty allows none.
	IssuerHost string
}

// New builds the handler: the body guard (the unread-body rule for every
// answer), Cache-Control: no-store (api-74), recover, request id, access log,
// the operation lookup, the Host check (api-35), the declared-length check,
// bearer authentication, the request limit per
// identity, the limit per address on the authentication endpoints, the 501
// check, the body read, the byte charge, the Idempotency-Key check (api-50),
// request validation and normalization (with the 501 check for inputs), then
// the generated router. Every error answer is a problem, except the OAuth
// endpoints' 429.
func New(d Deps) (http.Handler, error) {
	var missing []string
	if d.Log == nil {
		missing = append(missing, "Log")
	}
	if d.Impl == nil {
		missing = append(missing, "Impl")
	}
	if d.MaxRequestBytes <= 0 {
		missing = append(missing, "MaxRequestBytes")
	}
	if d.Now == nil {
		missing = append(missing, "Now")
	}
	if d.BodyReadTimeout < 0 {
		missing = append(missing, "BodyReadTimeout")
	}
	if d.StoreClass == nil {
		missing = append(missing, "StoreClass")
	}
	if d.AuthLookups < 1 {
		missing = append(missing, "AuthLookups")
	}
	if d.AuthLookupWait < 0 {
		missing = append(missing, "AuthLookupWait")
	}
	if d.AuthLookupTimeout < 0 {
		missing = append(missing, "AuthLookupTimeout")
	}
	if d.Limits.RequestsPerMinute < 0 {
		missing = append(missing, "Limits.RequestsPerMinute")
	}
	if d.Limits.WriteBytesPerMinute < 0 {
		missing = append(missing, "Limits.WriteBytesPerMinute")
	}
	if d.MaxRequestBytes > 0 && int64(orDefault(d.Limits.WriteBytesPerMinute, DefaultWriteBytesPerMinute)) < d.MaxRequestBytes {
		missing = append(missing, "Limits.WriteBytesPerMinute (below MaxRequestBytes)")
	}
	if d.Limits.AuthPerMinute < 0 {
		missing = append(missing, "Limits.AuthPerMinute")
	}
	for _, p := range d.TrustedProxies {
		if !p.IsValid() {
			missing = append(missing, "TrustedProxies")
			break
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("httpserver: missing or invalid Deps: %s", strings.Join(missing, ", "))
	}
	timeout := d.BodyReadTimeout
	if timeout == 0 {
		timeout = middleware.DefaultBodyReadTimeout
	}
	doc, err := api.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("httpserver: load the embedded document: %w", err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		return nil, fmt.Errorf("httpserver: %w", err)
	}
	var unknown []string
	for name := range d.Implemented {
		if _, ok := table.ByID(name); !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, fmt.Errorf("httpserver: Implemented names no operationId: %s", strings.Join(unknown, ", "))
	}

	if isNil(d.Auth) {
		for _, op := range table.All() {
			if op.Bearer != opmeta.BearerNone {
				return nil, errors.New("httpserver: missing Deps: Auth (an operation takes a bearer)")
			}
		}
	}

	unsupported, err := middleware.NewUnsupported(d.Unsupported, d.Implemented, table)
	if err != nil {
		return nil, fmt.Errorf("httpserver: %w", err)
	}

	log := d.Log
	mux := newMux(d.Impl, log)

	routes := map[string]*opmeta.Op{}
	for _, op := range table.All() {
		routes[op.Method+" "+op.Path] = op
	}

	requests := ratelimit.New(orDefault(d.Limits.RequestsPerMinute, DefaultRequestsPerMinute), ratelimit.DefaultMaxKeys, d.Now)
	writeBytes := ratelimit.New(orDefault(d.Limits.WriteBytesPerMinute, DefaultWriteBytesPerMinute), ratelimit.DefaultMaxKeys, d.Now)
	addresses := ratelimit.New(orDefault(d.Limits.AuthPerMinute, DefaultAuthPerMinute), ratelimit.DefaultMaxKeys, d.Now)
	chargeAround, chargeCheck := middleware.WriteBytes(writeBytes)
	trusted := slices.Clone(d.TrustedProxies)

	// Wrapped inside out: each line runs before the one above it.
	var h http.Handler = mux
	h = middleware.InFlight(d.AuthLookups)(h)
	h = middleware.Validate(doc, table, unsupported)(h)
	h = middleware.Idempotency(table)(h)
	h = chargeCheck(h)
	h = oauth.Decode(h)
	h = middleware.BodyRead(d.MaxRequestBytes, timeout)(h)
	h = chargeAround(h)
	h = middleware.NotImplemented(d.Implemented)(h)
	h = oauth.Credentials(h)
	h = middleware.AddressLimit(addresses, trusted)(h)
	h = middleware.RequestLimit(requests)(h)
	h = middleware.Bearer(d.Auth, middleware.LookupBound{
		Slots:   d.AuthLookups,
		Wait:    orDefaultDuration(d.AuthLookupWait, middleware.DefaultAuthLookupWait),
		Timeout: orDefaultDuration(d.AuthLookupTimeout, middleware.DefaultAuthLookupTimeout),
		Class:   d.StoreClass,
		Log:     log,
	})(h)
	h = middleware.DeclaredLength(d.MaxRequestBytes)(h)
	h = middleware.HostCheck(d.IssuerHost)(h)
	h = middleware.Operation(mux, routes)(h)
	h = middleware.AccessLog(log)(h)
	h = middleware.RequestID(h)
	h = middleware.Recover(log)(h)
	h = middleware.NoStore(h)
	h = middleware.BodyGuard(h)
	return h, nil
}

func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func orDefaultDuration(v, def time.Duration) time.Duration {
	if v == 0 {
		return def
	}
	return v
}

// isNil reports whether a is nil or holds a nil pointer, map, slice,
// channel or function: a typed nil would panic at its first Lookup.
func isNil(a middleware.Authenticator) bool {
	if a == nil {
		return true
	}
	v := reflect.ValueOf(a)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return v.IsNil()
	}
	return false
}

// newMux registers every operation of the generated router on a new
// ServeMux, with every error hook ending in problem.Write.
func newMux(impl api.StrictServerInterface, log *slog.Logger) *http.ServeMux {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	strict := api.NewStrictHandlerWithOptions(impl, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, _ error) {
			if op := middleware.OpFrom(r.Context()); op != nil && op.AuthEndpoint {
				oauth.Write(w, r, oauth.InvalidRequest())
				return
			}
			problem.Write(w, r, problem.New(problem.ValidationFailed, "The request body is not valid JSON for the operation."))
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			if oauth.IsRevokeNoop(err) {
				w.WriteHeader(http.StatusOK)
				return
			}
			if oerr, ok := errors.AsType[*oauth.Error](err); ok {
				oauth.Write(w, r, oerr)
				return
			}
			// A client that left is why its call failed. An unknown commit
			// outcome stays on record whoever is there.
			lost := problem.From(err).Code == problem.Unavailable && !errors.Is(err, store.ErrCommitUnknown)
			if (lost || errors.Is(err, middleware.ErrCallCanceled)) && middleware.ClientGone(w, r) {
				return
			}
			if f, ok := errors.AsType[middleware.StoreFailure](err); ok {
				level := slog.LevelWarn
				if f.Problem.Code == problem.Internal {
					level = slog.LevelError
				}
				log.LogAttrs(r.Context(), level, "store call failed",
					slog.String("request_id", middleware.RequestIDFrom(r.Context())),
					slog.String("error_class", f.Class.String()))
			} else if _, ok := errors.AsType[*problem.Error](err); !ok {
				// The cause's text may hold a host or a secret (api-12, log-03): only its type is logged.
				log.LogAttrs(r.Context(), slog.LevelError, "handler error",
					slog.String("request_id", middleware.RequestIDFrom(r.Context())),
					slog.String("error_type", fmt.Sprintf("%T", err)))
			}
			problem.Write(w, r, problem.From(err))
		},
	})
	api.HandlerWithOptions(strict, api.StdHTTPServerOptions{BaseRouter: mux, ErrorHandlerFunc: paramError})
	return mux
}

// paramError answers the generated code's parameter errors with validation,
// naming the parameter and echoing no value.
func paramError(w http.ResponseWriter, r *http.Request, err error) {
	if op := middleware.OpFrom(r.Context()); op != nil && op.AuthEndpoint {
		oauth.Write(w, r, oauth.InvalidRequest())
		return
	}
	name := ""
	if e, ok := errors.AsType[*api.InvalidParamFormatError](err); ok {
		name = e.ParamName
	} else if e, ok := errors.AsType[*api.RequiredParamError](err); ok {
		name = e.ParamName
	} else if e, ok := errors.AsType[*api.RequiredHeaderError](err); ok {
		name = e.ParamName
	} else if e, ok := errors.AsType[*api.TooManyValuesForParamError](err); ok {
		name = e.ParamName
	} else if e, ok := errors.AsType[*api.UnmarshalingParamError](err); ok {
		name = e.ParamName
	} else if e, ok := errors.AsType[*api.UnescapedCookieParamError](err); ok {
		name = e.ParamName
	}
	if name == "" {
		problem.Write(w, r, problem.New(problem.ValidationFailed, "A parameter of the request is invalid."))
		return
	}
	problem.Write(w, r, problem.Validation(problem.MemberError{Member: name, Reason: "invalid"}))
}
