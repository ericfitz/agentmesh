package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// OAuthBodyBytes is the most the token, revocation, registration and
// client-update endpoints read (api-20, ADR 0005 Decision 1).
const OAuthBodyBytes = 64 << 10

// BodyLimit is the bound of op's request body: the lower of OAuthBodyBytes
// and maxRequestBytes for an OAuth endpoint that takes a body, and
// maxRequestBytes for every other operation.
func BodyLimit(op *opmeta.Op, maxRequestBytes int64) int64 {
	if op != nil && op.AuthEndpoint {
		return min(OAuthBodyBytes, maxRequestBytes)
	}
	return maxRequestBytes
}

// DefaultBodyReadTimeout bounds the time to read a request body.
const DefaultBodyReadTimeout = 30 * time.Second

// DetailBodyUnreadable is the fixed detail of a body that could not be read.
const DetailBodyUnreadable = "request body could not be read"

// bodyState is the request body's progress, created by BodyGuard (which
// owns the Connection rule) and advanced by the body read.
type bodyState struct {
	present bool         // the request has a body
	done    bool         // the body was read in full
	n       atomic.Int64 // bytes taken from the connection, counted before the bound
}

// countingBody counts the bytes read from the request's own body.
type countingBody struct {
	io.ReadCloser
	st *bodyState
}

func (c countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.st.n.Add(int64(n))
	return n, err
}

type bodyStateKey struct{}

func stateFrom(ctx context.Context) *bodyState {
	s, _ := ctx.Value(bodyStateKey{}).(*bodyState)
	return s
}

// BodyBytes returns the number of body bytes taken from the connection for
// the request: on success the body's size, on an overflow the bound plus
// one, on a read cut short the bytes received, and zero when no body was read.
func BodyBytes(ctx context.Context) int64 {
	if s := stateFrom(ctx); s != nil {
		return s.n.Load()
	}
	return 0
}

func hasBody(r *http.Request) bool {
	return r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
}

func takesBody(ctx context.Context) bool {
	op := OpFrom(ctx)
	return op != nil && op.Spec != nil && op.Spec.RequestBody != nil
}

// boundWriter adds Connection: close on HTTP/1.x to an answer written while
// the request's body is unread or partly read, and expires the connection's
// read deadline, so the server answers and closes instead of reading on.
// HTTP/2 needs neither: the stream is reset (and the header would shut the
// whole connection down).
type boundWriter struct {
	http.ResponseWriter
	r       *http.Request
	st      *bodyState
	written bool
}

func (b *boundWriter) mark() {
	if b.written {
		return
	}
	b.written = true
	if b.r.ProtoMajor == 1 && b.st.present && !b.st.done {
		b.Header().Set("Connection", "close")
		// Expire the read deadline too: after the answer, net/http would
		// otherwise read up to 256 KiB of the unread body before closing.
		_ = http.NewResponseController(b.ResponseWriter).SetReadDeadline(time.Now())
	}
}

func (b *boundWriter) WriteHeader(code int) {
	b.mark()
	b.ResponseWriter.WriteHeader(code)
}

func (b *boundWriter) Write(p []byte) (int, error) {
	b.mark()
	return b.ResponseWriter.Write(p)
}

func (b *boundWriter) Unwrap() http.ResponseWriter { return b.ResponseWriter }

func tooLarge() *problem.Error {
	return problem.New(problem.PayloadTooLarge, "The request body is larger than the server accepts.")
}

// BodyGuard is the one owner of the unread-body rule. It stands outermost,
// so every answer of the chain, a 404 and a recovered panic included, is
// written through the bound's writer; it also carries the body's progress
// (BodyBytes) in the request's context.
func BodyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := &bodyState{present: hasBody(r)}
		r = r.WithContext(context.WithValue(r.Context(), bodyStateKey{}, st))
		next.ServeHTTP(&boundWriter{ResponseWriter: w, r: r, st: st}, r)
	})
}

// DeclaredLength answers a declared Content-Length over the operation's
// bound (BodyLimit of maxBytes) with payload_too_large at once, the body
// unread, for an operation that takes a request body (api-20).
func DeclaredLength(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if takesBody(r.Context()) && r.ContentLength > BodyLimit(OpFrom(r.Context()), maxBytes) {
				problem.Write(w, r, tooLarge())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// BodyRead reads the body of an operation that takes one, once, through
// http.MaxBytesReader at the operation's bound (BodyLimit of maxBytes;
// overflow: payload_too_large) and under a read deadline of timeout, cleared
// afterwards so a response held open is not cut. The bytes read become the
// request body. A request with no body, and every operation that takes none,
// passes untouched with no deadline.
func BodyRead(maxBytes int64, timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := stateFrom(r.Context())
			if st == nil || !st.present || !takesBody(r.Context()) {
				next.ServeHTTP(w, r)
				return
			}
			buf, perr := readBounded(w, r, st, BodyLimit(OpFrom(r.Context()), maxBytes), timeout)
			if perr != nil {
				problem.Write(w, r, perr)
				return
			}
			st.done = true
			r.Body = io.NopCloser(bytes.NewReader(buf))
			r.ContentLength = int64(len(buf))
			next.ServeHTTP(w, r)
		})
	}
}

func readBounded(w http.ResponseWriter, r *http.Request, st *bodyState, maxBytes int64, timeout time.Duration) ([]byte, *problem.Error) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(timeout)); err == nil {
		defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	} else if !errors.Is(err, http.ErrNotSupported) {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}
	r.Body = http.MaxBytesReader(w, countingBody{ReadCloser: r.Body, st: st}, maxBytes)
	buf, err := readBody(r)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, tooLarge()
		}
		return nil, problem.New(problem.ValidationFailed, DetailBodyUnreadable)
	}
	return buf, nil
}

// readBody reads r.Body to its end. The buffer grows with the bytes
// received; it is never sized from the declared length.
func readBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(r.Body)
}
