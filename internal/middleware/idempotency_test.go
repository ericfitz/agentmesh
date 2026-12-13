package middleware_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// idemRig is the real operation table behind middleware.Operation and
// middleware.Idempotency, with a recording next handler.
type idemRig struct {
	t     *testing.T
	table *opmeta.Table
	h     http.Handler
	calls int
	key   string
	fp    [32]byte
	body  []byte
}

func newIdemRig(t *testing.T) *idemRig {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	rig := &idemRig{t: t, table: table}
	mux := http.NewServeMux()
	routes := map[string]*opmeta.Op{}
	for _, op := range table.All() {
		mux.HandleFunc(op.Method+" "+op.Path, func(http.ResponseWriter, *http.Request) {})
		routes[op.Method+" "+op.Path] = op
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.calls++
		rig.key, rig.fp = kit.Idem(r.Context())
		rig.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	rig.h = middleware.BodyGuard(middleware.Operation(mux, routes)(middleware.Idempotency(table)(next)))
	return rig
}

func (g *idemRig) do(op *opmeta.Op, body string, hdr ...string) *httptest.ResponseRecorder {
	g.t.Helper()
	g.calls, g.key, g.fp, g.body = 0, "", [32]byte{}, nil
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequestWithContext(g.t.Context(), op.Method, pathParam.ReplaceAllString(op.Path, "1"), rd)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header[http.CanonicalHeaderKey(hdr[i])] = append(r.Header[http.CanonicalHeaderKey(hdr[i])], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, r)
	return rec
}

func declaresKey(op *opmeta.Op) bool {
	for _, p := range op.Spec.Parameters {
		if p.Value != nil && p.Value.In == "header" && p.Value.Name == "Idempotency-Key" {
			return true
		}
	}
	return false
}

// secretOps derives the operations whose request or response bodies reach a
// member marked x-secret: true.
func secretOps(t *testing.T, table *opmeta.Table) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, op := range table.All() {
		var roots []*openapi3.Schema
		if rb := op.Spec.RequestBody; rb != nil && rb.Value != nil {
			for _, mt := range rb.Value.Content {
				if mt.Schema != nil && mt.Schema.Value != nil {
					roots = append(roots, mt.Schema.Value)
				}
			}
		}
		if op.Spec.Responses != nil {
			for _, r := range op.Spec.Responses.Map() {
				if r.Value == nil {
					continue
				}
				for _, mt := range r.Value.Content {
					if mt.Schema != nil && mt.Schema.Value != nil {
						roots = append(roots, mt.Schema.Value)
					}
				}
			}
		}
		seen := map[*openapi3.Schema]bool{}
		for _, s := range roots {
			if hasSecret(s, seen) {
				out[op.ID] = true
			}
		}
	}
	return out
}

func hasSecret(s *openapi3.Schema, seen map[*openapi3.Schema]bool) bool {
	if s == nil || seen[s] {
		return false
	}
	seen[s] = true
	if v, ok := s.Extensions["x-secret"]; ok && v == true {
		return true
	}
	var kids []*openapi3.SchemaRef
	for _, r := range s.Properties {
		kids = append(kids, r)
	}
	kids = append(kids, s.AllOf...)
	kids = append(kids, s.OneOf...)
	kids = append(kids, s.AnyOf...)
	kids = append(kids, s.Items, s.Not, s.AdditionalProperties.Schema)
	for _, r := range kids {
		if r != nil && hasSecret(r.Value, seen) {
			return true
		}
	}
	return false
}

func TestRule_api_50_HeaderRefused(t *testing.T) {
	g := newIdemRig(t)
	refused := []string{"openSession", "receive", "watch", "touchSession", "createIdentity", "resetCredential", "createEnrollmentToken"}
	for _, id := range refused {
		op, ok := g.table.ByID(id)
		if !ok {
			t.Fatalf("no operation %s", id)
		}
		if declaresKey(op) {
			t.Errorf("%s declares Idempotency-Key", id)
		}
		for _, v := range []string{"k-1", ""} {
			rec := g.do(op, "", "Idempotency-Key", v)
			if rec.Code != 400 || g.calls != 0 {
				t.Errorf("%s with %q: %d, next called %d times", id, v, rec.Code, g.calls)
				continue
			}
			var p struct {
				Code   string `json:"code"`
				Errors []struct{ Member string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code != "validation" || len(p.Errors) != 1 || p.Errors[0].Member != "Idempotency-Key" {
				t.Errorf("%s: body %s", id, rec.Body)
			}
		}
		if rec := g.do(op, ""); rec.Code != 204 || g.calls != 1 || g.key != "" {
			t.Errorf("%s without the header: %d, calls %d, key %q", id, rec.Code, g.calls, g.key)
		}
	}
	accepting := 0
	for _, op := range g.table.All() {
		switch {
		case op.OAuth:
			// The OAuth layer answers these (Task A.4): the step passes the request through untouched.
			if rec := g.do(op, "", "Idempotency-Key", "k-1"); g.calls != 1 || rec.Code != 204 || g.key != "" {
				t.Errorf("%s (OAuth): %d, calls %d, key %q", op.ID, rec.Code, g.calls, g.key)
			}
		case declaresKey(op):
			accepting++
			if rec := g.do(op, "", "Idempotency-Key", "k-1"); g.calls != 1 || rec.Code != 204 || g.key != "k-1" || g.fp == ([32]byte{}) {
				t.Errorf("%s (declares): %d, calls %d, key %q", op.ID, rec.Code, g.calls, g.key)
			}
			if g.do(op, ""); g.calls != 1 || g.key != "" {
				t.Errorf("%s (declares) without the header: calls %d, key %q", op.ID, g.calls, g.key)
			}
		case op.Method == http.MethodGet && op.ID != "watch":
			if rec := g.do(op, "", "Idempotency-Key", "k-1"); g.calls != 1 || rec.Code != 204 || g.key != "" {
				t.Errorf("%s (GET): %d, calls %d, key %q", op.ID, rec.Code, g.calls, g.key)
			}
		default:
			if rec := g.do(op, "", "Idempotency-Key", "k-1"); rec.Code != 400 || g.calls != 0 {
				t.Errorf("%s (no key declared): %d, calls %d", op.ID, rec.Code, g.calls)
			}
		}
	}
	if accepting < 7 {
		t.Errorf("only %d operations declare Idempotency-Key", accepting)
	}
	for _, id := range []string{"sendMessage", "createChannel", "subscribe", "unsubscribe", "deleteChannel", "retireIdentity", "addAdmin"} {
		op, _ := g.table.ByID(id)
		if op == nil || !declaresKey(op) {
			t.Errorf("%s no longer declares Idempotency-Key", id)
		}
	}
}

// A receipt holds a hash of the request body, so an operation whose request
// or response carries a secret never takes a key. The set is derived from
// x-secret markers, and must hold the known secret-carrying operations.
func TestRule_api_50_NoSecretOperationTakesKey(t *testing.T) {
	g := newIdemRig(t)
	secret := secretOps(t, g.table)
	for _, id := range []string{"registerClient", "updateClient", "issueToken", "revokeToken", "createIdentity", "resetCredential", "createEnrollmentToken", "openSession"} {
		if !secret[id] {
			t.Errorf("the derived secret set lacks %s (a marker was dropped, or the walk misses a path)", id)
		}
	}
	for id := range secret {
		op, _ := g.table.ByID(id)
		if declaresKey(op) {
			t.Errorf("%s carries a secret and declares Idempotency-Key", id)
		}
	}
	if len(secret) == 0 {
		t.Fatal("no operation derived")
	}
}

func TestIdempotency_Fingerprint(t *testing.T) {
	g := newIdemRig(t)
	send, _ := g.table.ByID("sendMessage")
	base := func(path, query, session, body string) [32]byte {
		t.Helper()
		g.calls, g.fp = 0, [32]byte{}
		r := httptest.NewRequestWithContext(t.Context(), send.Method, path+query, strings.NewReader(body))
		r.Header.Set("Idempotency-Key", "k")
		if session != "" {
			r.Header.Set("Agentmesh-Session", session)
		}
		g.h.ServeHTTP(httptest.NewRecorder(), r)
		if g.calls != 1 {
			t.Fatalf("next called %d times for %s%s", g.calls, path, query)
		}
		if !bytes.Equal(g.body, []byte(body)) {
			t.Errorf("the body reached next as %q, want %q", g.body, body)
		}
		return g.fp
	}
	ref := base("/v1/channels/1/messages", "", "s1", `{"content":"a"}`)
	if ref != base("/v1/channels/1/messages", "", "s1", `{"content":"a"}`) {
		t.Error("the same request has two fingerprints")
	}
	for name, fp := range map[string][32]byte{
		"path":    base("/v1/channels/2/messages", "", "s1", `{"content":"a"}`),
		"query":   base("/v1/channels/1/messages", "?x=1", "s1", `{"content":"a"}`),
		"session": base("/v1/channels/1/messages", "", "s2", `{"content":"a"}`),
		"no sess": base("/v1/channels/1/messages", "", "", `{"content":"a"}`),
		"body":    base("/v1/channels/1/messages", "", "s1", `{"content":"b"}`),
	} {
		if fp == ref {
			t.Errorf("changing the %s left the fingerprint unchanged", name)
		}
	}
	// The operation is a part too.
	other, _ := g.table.ByID("createChannel")
	if middleware.IdemFingerprint(send.Name, "/p", "", "", nil) == middleware.IdemFingerprint(other.Name, "/p", "", "", nil) {
		t.Error("two operations share a fingerprint")
	}
	// Length prefixes: a|bc and ab|c across two parts differ.
	if middleware.IdemFingerprint("op", "a", "bc", "", nil) == middleware.IdemFingerprint("op", "ab", "c", "", nil) {
		t.Error("a|bc equals ab|c")
	}
	if middleware.IdemFingerprint("op", "/p", "", "", []byte("ab")) == middleware.IdemFingerprint("op", "/p", "", "a", []byte("b")) {
		t.Error("session and body parts run together")
	}
	if slices.Equal(ref[:], make([]byte, 32)) {
		t.Error("zero fingerprint")
	}
}
