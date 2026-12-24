package oauth

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"

	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
)

const (
	maxAuthHeaderBytes = 2048
	maxAuthSecretBytes = 512
)

// Presented holds the credentials parsed once from the Authorization header of
// an OAuth endpoint request. Secret values are wrapped in secret.String so they
// cannot accidentally reach logs or formatted errors.
type Presented struct {
	Basic    bool
	ClientID string
	Secret   secret.String // the HTTP Basic password
	Bearer   secret.String // a registration access token or enrollment token
}

type presentedKey struct{}

// From returns the Authorization credentials parsed by Credentials for ctx, or
// the zero Presented value when none were presented.
func From(ctx context.Context) Presented {
	p, _ := ctx.Value(presentedKey{}).(Presented)
	return p
}

// Credentials is the pre-handler chain step for the four OAuth endpoints. It
// refuses Idempotency-Key (api-50, invalid_request) and parses Authorization
// once (Basic per RFC 6749 section 2.3.1, or Bearer), storing Presented in the
// request context. Non-OAuth requests pass through untouched.
func Credentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := middleware.OpFrom(r.Context())
		if op == nil || !op.AuthEndpoint {
			next.ServeHTTP(w, r)
			return
		}
		if len(r.Header.Values(middleware.HeaderIdempotencyKey)) > 0 {
			Write(w, r, InvalidRequest())
			return
		}
		p, oerr := parseAuthorization(r.Header.Values("Authorization"))
		if oerr != nil {
			Write(w, r, oerr)
			return
		}
		ctx := context.WithValue(r.Context(), presentedKey{}, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func parseAuthorization(vals []string) (Presented, *Error) {
	if len(vals) == 0 {
		return Presented{}, nil
	}
	if len(vals) > 1 {
		return Presented{}, InvalidClient()
	}
	hdr := vals[0]
	if len(hdr) > maxAuthHeaderBytes {
		return Presented{}, InvalidClient()
	}
	scheme, rest, ok := strings.Cut(hdr, " ")
	if !ok || rest == "" {
		return Presented{}, InvalidClient()
	}
	switch {
	case strings.EqualFold(scheme, "Basic"):
		return parseBasic(rest)
	case strings.EqualFold(scheme, "Bearer"):
		if len(rest) > maxAuthSecretBytes || strings.ContainsAny(rest, " \t\r\n") || !name.ValidLine(rest) {
			return Presented{}, InvalidClient()
		}
		return Presented{Bearer: secret.New(rest)}, nil
	default:
		return Presented{}, InvalidClient()
	}
}

func parseBasic(encoded string) (Presented, *Error) {
	if strings.ContainsAny(encoded, " \t\r\n") {
		return Presented{}, InvalidClient()
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return Presented{}, InvalidClient()
	}
	rawID, rawSec, ok := strings.Cut(string(raw), ":")
	if !ok || rawID == "" || rawSec == "" {
		return Presented{}, InvalidClient()
	}
	clientID, err := url.QueryUnescape(rawID)
	if err != nil {
		return Presented{}, InvalidClient()
	}
	// Bounded name grammar check before clientID can become a limiter key or reach logs.
	if !name.ValidComponent(clientID) {
		return Presented{}, InvalidClient()
	}
	sec, err := url.QueryUnescape(rawSec)
	if err != nil || sec == "" || len(sec) > maxAuthSecretBytes || !name.ValidLine(sec) {
		return Presented{}, InvalidClient()
	}
	return Presented{
		Basic:    true,
		ClientID: clientID,
		Secret:   secret.New(sec),
	}, nil
}
