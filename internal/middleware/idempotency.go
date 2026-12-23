package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// HeaderIdempotencyKey and HeaderSession are the headers the step reads.
const (
	HeaderIdempotencyKey = "Idempotency-Key"
	HeaderSession        = "Agentmesh-Session"
)

type idemCtxKey struct{}

type idemValue struct {
	key         string
	fingerprint [32]byte
}

// WithIdem returns ctx carrying key and fingerprint, as the chain's step
// stores them. IdemFrom reads them back.
func WithIdem(ctx context.Context, key string, fingerprint [32]byte) context.Context {
	return context.WithValue(ctx, idemCtxKey{}, idemValue{key: key, fingerprint: fingerprint})
}

// IdemFrom returns the request's Idempotency-Key and fingerprint; ok is
// false outside an operation that declares the key.
func IdemFrom(ctx context.Context) (key string, fingerprint [32]byte, ok bool) {
	v, ok := ctx.Value(idemCtxKey{}).(idemValue)
	return v.key, v.fingerprint, ok
}

// IdemFingerprint is the SHA-256 of the length-prefixed operation name, path,
// raw query, Agentmesh-Session value and body (api-50): each part is preceded
// by its length in eight bytes, so two parts cannot trade bytes.
func IdemFingerprint(operation, path, rawQuery, session string, body []byte) [32]byte {
	h := sha256.New()
	part := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	part([]byte(operation))
	part([]byte(path))
	part([]byte(rawQuery))
	part([]byte(session))
	part(body)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Idempotency is the chain's api-50 step, directly outside Validate.
//
// On an operation that declares no Idempotency-Key, is not an OAuth endpoint
// and is not a GET (watch is the one GET it covers), a request carrying the
// header, with any value, is validation naming the header and goes no
// further. On an operation that declares the header it stores the key ("" when
// absent) and the request's fingerprint in the context for kit.Idem. Every
// other request passes untouched: the OAuth layer answers the OAuth endpoints'
// own errors.
func Idempotency(table *opmeta.Table) func(http.Handler) http.Handler {
	const (
		pass = iota
		refuse
		record
	)
	mode := map[string]int{}
	for _, op := range table.All() {
		switch {
		case op.OAuth:
			mode[op.ID] = pass
		case declaresIdempotencyKey(op):
			mode[op.ID] = record
		case op.Method != http.MethodGet || op.ID == "watch":
			mode[op.ID] = refuse
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			if op == nil {
				next.ServeHTTP(w, r)
				return
			}
			switch mode[op.ID] {
			case refuse:
				if _, present := r.Header[HeaderIdempotencyKey]; present {
					problem.Write(w, r, problem.Validation(problem.MemberError{Member: HeaderIdempotencyKey, Reason: reqjson.ReasonUnknown}))
					return
				}
			case record:
				// BodyRead has buffered the body, bounded; read it and put it back.
				var body []byte
				if takesBody(r.Context()) && hasBody(r) {
					body, _ = io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				fp := IdemFingerprint(op.Name, r.URL.Path, r.URL.RawQuery, r.Header.Get(HeaderSession), body)
				r = r.WithContext(WithIdem(r.Context(), r.Header.Get(HeaderIdempotencyKey), fp))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// declaresIdempotencyKey reports whether the operation lists the header among
// its own parameters.
func declaresIdempotencyKey(op *opmeta.Op) bool {
	for _, p := range op.Spec.Parameters {
		if p.Value != nil && p.Value.In == "header" && p.Value.Name == HeaderIdempotencyKey {
			return true
		}
	}
	return false
}
