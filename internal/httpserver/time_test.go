package httpserver

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
)

// allImplemented serves every operation through the stub: a request that
// passes validation reaches the stub and answers 501, so a 400 validation
// proves the handler did not run.
func allImplemented(t *testing.T) *testServer {
	t.Helper()
	all := map[string]bool{}
	for _, op := range operations(t) {
		all[op.ID] = true
	}
	return newTestServer(t, func(d *Deps) { d.Implemented = all })
}

func patchTask(ts *testServer, v string) *httptest.ResponseRecorder {
	return ts.send("PATCH", pathTask, `{"leased_until":"`+v+`"}`, "application/merge-patch+json")
}

// TestWireTimeRefused: api-03 request times through the real chain. The
// kin-openapi date-time check is the one syntax check; api.Time refuses what
// Go cannot represent. Each answers 400 validation; the handler never runs.
func TestWireTimeRefused(t *testing.T) {
	ts := newTestServer(t)
	for _, v := range []string{
		"2026-12-06T14:03:07,123Z",
		"2026-12-06T4:03:07Z",
		"2026-12-06T14:03:07+24:00",
		"2026-12-06t14:03:07Z",
		"2026-12-06T14:03:07z",
		"2026-12-06",
		"2026-12-06T14:03:60Z",
		"9999-12-31T23:00:00-05:00",
		"0001-01-01T00:00:00+05:00",
	} {
		recProblem(t, patchTask(ts, v), 400, "validation")
	}
	if n := len(ts.Stub.CallsOf("updateTask")); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

// TestWireTimeAccepted: any offset and any fraction length are accepted and
// reach the handler as the same instant.
func TestWireTimeAccepted(t *testing.T) {
	ts := newTestServer(t)
	for _, v := range []string{
		"2026-12-06T14:03:07-05:00",
		"2026-12-06T14:03:07.123" + strings.Repeat("9", 17) + "Z",
	} {
		if rec := patchTask(ts, v); rec.Code != 200 {
			t.Errorf("%s: %d %s", v, rec.Code, rec.Body)
		}
	}
	calls := ts.Stub.CallsOf("updateTask")
	want := []string{"2026-12-06T19:03:07.000Z", "2026-12-06T14:03:07.123Z"}
	if len(calls) != len(want) {
		t.Fatalf("handler calls %d, want %d", len(calls), len(want))
	}
	for i, c := range calls {
		req := c.(api.UpdateTaskRequestObject)
		if got := time.Time(*req.ApplicationMergePatchPlusJSONBody.LeasedUntil); got.Location() != time.UTC || got.Nanosecond()%1e6 != 0 {
			t.Errorf("call %d decoded %v: not UTC milliseconds", i, got)
		}
		b, err := json.Marshal(req.ApplicationMergePatchPlusJSONBody.LeasedUntil)
		if err != nil || string(b) != `"`+want[i]+`"` {
			t.Errorf("call %d rendered %s (%v), want %s", i, b, err, want[i])
		}
	}
}

// TestWireTimeQueryRefused: since and until on getHistory (filters; the
// runtime binds them, kin-openapi checks the syntax).
func TestWireTimeQueryRefused(t *testing.T) {
	ts := allImplemented(t)
	for _, name := range []string{"since", "until"} {
		for _, v := range []string{"2026-12-06", "2026-12-06T14:03:07,123Z", "2026-12-06T14:03:07+24:00", "2026-12-06T14:03:60Z"} {
			recProblem(t, ts.send("GET", pathMessages+"?"+name+"="+url.QueryEscape(v), "", ""), 400, "validation")
		}
		recProblem(t, ts.send("GET", pathMessages+"?"+name+"="+url.QueryEscape("2026-12-06T14:03:07-05:00"), "", ""), 501, "not_implemented")
	}
}

// TestWireTimeEveryOperationValidated is the guard that no operation with a
// JSON date-time member or query parameter reaches its handler unchecked:
// a malformed value answers 400 validation naming the member (with every
// operation implemented, a skipped check would answer 501).
func TestWireTimeEveryOperationValidated(t *testing.T) {
	const bad = "2026-12-06"
	swept := 0
	for _, op := range operations(t) {
		path := concretePath(op)
		for _, p := range op.Spec.Parameters {
			if p.Value.In != "query" || p.Value.Schema == nil || p.Value.Schema.Value.Format != "date-time" {
				continue
			}
			ts := allImplemented(t)
			rec := ts.send(op.Method, path+"?"+p.Value.Name+"="+bad, "", "")
			p2 := recProblem(t, rec, 400, "validation")
			if !slices.Contains(errorsOf(p2), [2]string{p.Value.Name, "bad_format"}) {
				t.Errorf("%s query %s: %v", op.ID, p.Value.Name, errorsOf(p2))
			}
			swept++
		}
		if op.Spec.RequestBody == nil || op.Spec.RequestBody.Value == nil {
			continue
		}
		for ct, mt := range op.Spec.RequestBody.Value.Content {
			if ct != "application/json" && ct != "application/merge-patch+json" || mt.Schema == nil || mt.Schema.Value == nil {
				continue
			}
			for name, prop := range mt.Schema.Value.Properties {
				if prop.Value != nil && nestedDateTime(prop.Value, map[*openapi3.Schema]bool{}) {
					t.Errorf("%s body %s: nested date-time escapes this sweep; extend it", op.ID, name)
				}
				if prop.Value == nil || prop.Value.Format != "date-time" {
					continue
				}
				ts := allImplemented(t)
				b, _ := json.Marshal(map[string]string{name: bad})
				p2 := recProblem(t, ts.send(op.Method, path, string(b), ct), 400, "validation")
				if !slices.Contains(errorsOf(p2), [2]string{name, "bad_format"}) {
					t.Errorf("%s body %s: %v", op.ID, name, errorsOf(p2))
				}
				swept++
			}
		}
	}
	if swept < 4 {
		t.Errorf("swept %d date-time inputs; the sweep found too few", swept)
	}
}

// nestedDateTime reports a date-time below s's own level: in its properties,
// array items or additional properties, at any depth. The sweep above covers
// top-level members only, so any nested time must fail it (fail closed).
func nestedDateTime(s *openapi3.Schema, seen map[*openapi3.Schema]bool) bool {
	if seen[s] {
		return false
	}
	seen[s] = true
	var kids []*openapi3.SchemaRef
	for _, p := range s.Properties {
		kids = append(kids, p)
	}
	kids = append(kids, s.Items)
	if s.AdditionalProperties.Schema != nil {
		kids = append(kids, s.AdditionalProperties.Schema)
	}
	for _, group := range [][]*openapi3.SchemaRef{s.AllOf, s.AnyOf, s.OneOf} {
		kids = append(kids, group...)
	}
	for _, k := range kids {
		if k == nil || k.Value == nil {
			continue
		}
		if k.Value.Format == "date-time" || nestedDateTime(k.Value, seen) {
			return true
		}
	}
	return false
}

func TestNestedDateTime(t *testing.T) {
	dt := openapi3.NewDateTimeSchema()
	cases := map[string]struct {
		s    *openapi3.Schema
		want bool
	}{
		"flat string":         {openapi3.NewStringSchema(), false},
		"top-level time only": {dt, false},
		"object member":       {openapi3.NewObjectSchema().WithProperty("at", dt), true},
		"array item":          {openapi3.NewArraySchema().WithItems(dt), true},
		"map value":           {openapi3.NewObjectSchema().WithAdditionalProperties(dt), true},
	}
	for name, c := range cases {
		if got := nestedDateTime(c.s, map[*openapi3.Schema]bool{}); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}
