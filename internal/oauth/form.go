package oauth

import (
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/ericfitz/agentmesh/internal/name"
)

// ParseForm strictly decodes an application/x-www-form-urlencoded body against
// allowed parameter names and their maximum byte lengths (glossary-07, api-08).
// Unknown parameters, duplicate parameters, malformed percent-escapes, missing
// '=', empty pairs, values exceeding their byte bound, invalid UTF-8, NULs, and
// control/bidi characters are refused with 400 invalid_request. Decode adds the
// per-parameter shape check of client_assertion (its [A-Za-z0-9._-] alphabet,
// ADR 0005 Decision 36) on the result.
func ParseForm(body []byte, allowed map[string]int) (map[string]string, *Error) {
	out := make(map[string]string, len(allowed))
	if len(body) == 0 {
		return out, nil
	}
	raw := string(body)
	if !utf8.ValidString(raw) {
		return nil, InvalidRequest()
	}
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			return nil, InvalidRequest()
		}
		kRaw, vRaw, ok := strings.Cut(part, "=")
		if !ok || kRaw == "" {
			return nil, InvalidRequest()
		}
		k, err := url.QueryUnescape(kRaw)
		if err != nil {
			return nil, InvalidRequest()
		}
		maxBytes, ok := allowed[k]
		if !ok {
			return nil, InvalidRequest()
		}
		if _, dup := out[k]; dup {
			return nil, InvalidRequest()
		}
		v, err := url.QueryUnescape(vRaw)
		if err != nil {
			return nil, InvalidRequest()
		}
		if len(v) > maxBytes || !name.ValidLine(v) {
			return nil, InvalidRequest()
		}
		out[k] = v
	}
	return out, nil
}
