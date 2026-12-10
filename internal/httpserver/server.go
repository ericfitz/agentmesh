// Package httpserver assembles the HTTP chain around the generated router.
package httpserver

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Deps are the server's dependencies.
type Deps struct {
	Log             *slog.Logger
	Impl            api.StrictServerInterface
	Implemented     map[string]bool // exact operationIds the implementation serves
	Unsupported     []opmeta.Input  // inputs of implemented operations refused with not_implemented (api-13)
	MaxRequestBytes int64
	BodyReadTimeout time.Duration // zero: middleware.DefaultBodyReadTimeout
	Now             func() time.Time
}

// New builds the handler: the body guard (the unread-body rule for every
// answer), recover, request id, access log, the operation
// lookup, the declared-length check, the 501 check, the body read,
// request validation and normalization (with the 501 check for inputs),
// then the generated router. Every error answer is a problem.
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

	// Wrapped inside out: each line runs before the one above it.
	var h http.Handler = mux
	h = middleware.Validate(doc, table, unsupported)(h)
	h = middleware.BodyRead(d.MaxRequestBytes, timeout)(h)
	h = middleware.NotImplemented(d.Implemented)(h)
	// Tasks 18 and 19 add the header-only checks (bearer, rate limits) here,
	// after NotImplemented's line, so that they run before it.
	h = middleware.DeclaredLength(d.MaxRequestBytes)(h)
	h = middleware.Operation(mux, routes)(h)
	h = middleware.AccessLog(log)(h)
	h = middleware.RequestID(h)
	h = middleware.Recover(log)(h)
	h = middleware.BodyGuard(h)
	return h, nil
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
			problem.Write(w, r, problem.New(problem.ValidationFailed, "The request body is not valid JSON for the operation."))
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			if _, ok := errors.AsType[*problem.Error](err); !ok {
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
