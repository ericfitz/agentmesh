// Package middleware holds the HTTP chain around the generated router.
package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
)

// HeaderRequestID is the request id header (api-60).
const HeaderRequestID = "X-Request-Id"

type requestIDKey struct{}

// RequestIDFrom returns the request's id, or "" outside the chain.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID reports whether id is a UUID in the RFC 9562 canonical form:
// 36 bytes, lowercase hexadecimal with hyphens after 8, 12, 16 and 20
// characters, any version. Lowercase is agentmesh's stricter profile of the
// RFC, which permits either case; an uppercase id is malformed, not folded.
// The shape keeps the prefixed credentials (amtok_, amsec_, amreg_, amenr_)
// out of the logs. It claims nothing about a caller's UUID being secret-free
// or unique.
func validRequestID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// newRequestID returns a version 4 UUID (RFC 9562) from crypto/rand.
func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24 and later)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}

// RequestID keeps the caller's X-Request-Id when it is one header line holding
// a lowercase canonical UUID and otherwise assigns a version 4 UUID (api-60).
// The request header is replaced by the id before anything after it, the
// generated code included, sees it; the response header is set at once, so
// every answer carries it.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values(HeaderRequestID)
		id := ""
		if len(vals) == 1 && validRequestID(vals[0]) {
			id = vals[0]
		} else {
			id = newRequestID()
		}
		r.Header.Set(HeaderRequestID, id)
		w.Header().Set(HeaderRequestID, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}
