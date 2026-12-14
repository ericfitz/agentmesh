package oauth

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/ericfitz/agentmesh/internal/middleware"
)

const (
	mediaTypeForm = "application/x-www-form-urlencoded"
	mediaTypeJSON = "application/json"
)

var (
	tokenFormAllowed = map[string]int{
		"grant_type":            128,
		"client_id":             63,
		"client_assertion_type": 128,
		"client_assertion":      8192,
		"subject_token":         16384,
		"subject_token_type":    128,
	}
	revokeFormAllowed = map[string]int{
		"token":                 512,
		"token_type_hint":       64,
		"client_id":             63,
		"client_assertion_type": 128,
		"client_assertion":      8192,
	}
)

type (
	formKey struct{}
	bodyKey struct{}
)

// Form returns the form parameters decoded by Decode for issueToken and
// revokeToken, never merged with the URL query string.
func Form(ctx context.Context) map[string]string {
	m, _ := ctx.Value(formKey{}).(map[string]string)
	return m
}

// Body returns the JSON request body bytes validated by Decode for
// registerClient and updateClient.
func Body(ctx context.Context) []byte {
	b, _ := ctx.Value(bodyKey{}).([]byte)
	return b
}

func hasSingleMediaType(h http.Header, want string) bool {
	vals := h.Values("Content-Type")
	if len(vals) != 1 {
		return false
	}
	return hasExactMediaType(vals[0], want)
}

func hasExactMediaType(hdr, want string) bool {
	if hdr == "" {
		return false
	}
	mt, params, err := mime.ParseMediaType(hdr)
	if err != nil || !strings.EqualFold(mt, want) {
		return false
	}
	for k, v := range params {
		if strings.EqualFold(k, "charset") && strings.EqualFold(v, "utf-8") {
			continue
		}
		return false
	}
	return true
}

// Decode is the pre-decode chain step for the four OAuth endpoints, standing
// directly inside BodyRead and before Validate and the generated router:
//   - sets Cache-Control: no-store on every response (success and error);
//   - enforces the exact Content-Type (form for token/revoke, JSON for register/update);
//   - strictly parses forms (ignoring query parameters) or checks JSON object shape/duplicates;
//   - stores the parsed form or body bytes in context and restores r.Body for the generated wrapper.
func Decode(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := middleware.OpFrom(r.Context())
		if op == nil || !op.AuthEndpoint {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" {
			Write(w, r, InvalidRequest())
			return
		}

		var raw []byte
		if r.Body != nil && r.Body != http.NoBody {
			var err error
			raw, err = io.ReadAll(r.Body)
			if err != nil {
				Write(w, r, InvalidRequest())
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}

		switch op.ID {
		case "issueToken", "revokeToken":
			if !hasSingleMediaType(r.Header, mediaTypeForm) {
				Write(w, r, InvalidRequest())
				return
			}
			allowed := tokenFormAllowed
			if op.ID == "revokeToken" {
				allowed = revokeFormAllowed
			}
			form, oerr := ParseForm(raw, allowed)
			if oerr != nil {
				Write(w, r, oerr)
				return
			}
			ctx := context.WithValue(r.Context(), formKey{}, form)
			next.ServeHTTP(w, r.WithContext(ctx))

		case "registerClient", "updateClient":
			if !hasSingleMediaType(r.Header, mediaTypeJSON) {
				Write(w, r, InvalidRequest())
				return
			}
			schema := registerJSONSchema
			if op.ID == "updateClient" {
				schema = updateJSONSchema
			}
			if _, oerr := checkJSONObject(raw, schema); oerr != nil {
				Write(w, r, oerr)
				return
			}
			ctx := context.WithValue(r.Context(), bodyKey{}, raw)
			next.ServeHTTP(w, r.WithContext(ctx))

		default:
			Write(w, r, InvalidRequest())
		}
	})
}
