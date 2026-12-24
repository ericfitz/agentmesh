package httpserver

// Task 17 fix round 2.

import (
	"maps"
	"runtime"
	"strings"
	"testing"
)

func TestValidate_DeepSiblingsAlloc(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 2 << 20 })
	d := strings.Repeat("[", 9990) + strings.Repeat("]", 9990)
	body := `{"content":"x","metadata":{"a":[` + strings.TrimSuffix(strings.Repeat(d+",", 52), ",") + `]}}`
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	rec := ts.send("POST", pathMessages, body, "application/json")
	runtime.ReadMemStats(&b)
	recProblem(t, rec, 400, "validation")
	if n := b.TotalAlloc - a.TotalAlloc; n > 256<<20 {
		t.Errorf("one request allocated %d MB", n>>20)
	}
}

func TestValidate_Surrogates(t *testing.T) {
	ts := newTestServer(t)
	for _, body := range []string{`{"content":"a\ud800b"}`, `{"content":"a\udc00b"}`} {
		rec := ts.send("POST", pathMessages, body, "application/json")
		recProblem(t, rec, 400, "validation")
		if !strings.Contains(rec.Body.String(), "not valid UTF-8") {
			t.Errorf("%s: %s, want the UTF-8 detail", body, rec.Body)
		}
	}
	// A \u escape that is not hex is malformed JSON, not bad text.
	rec := ts.send("POST", pathMessages, `{"content":"a\uZZZZ"}`, "application/json")
	recProblem(t, rec, 400, "validation")
	if !strings.Contains(rec.Body.String(), "not a JSON object") {
		t.Errorf("bad hex: %s, want the malformed-body detail", rec.Body)
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	if rec := ts.send("POST", pathMessages, `{"content":"😀"}`, "application/json"); rec.Code != 201 {
		t.Errorf("a paired surrogate: %d %s", rec.Code, rec.Body)
	}
}

// The metadata GET takes no body: only the authentication endpoints skip
// these checks.
func TestValidate_MetadataRefusesABody(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) {
		d.Implemented = maps.Clone(d.Implemented)
		d.Implemented["getAuthorizationServerMetadata"] = true
	})
	rec := ts.send("GET", "/.well-known/oauth-authorization-server", `{}`, "application/json")
	recProblem(t, rec, 400, "validation")
}

func TestValidate_EchoedFormat(t *testing.T) {
	ts := newTestServer(t)
	for _, name := range []string{`a\u200bb`, `\ufeffa`} {
		wantValidation(t, ts.send("POST", pathChannels, `{"name":"a","kind":"chat","`+name+`":1}`, "application/json"), "(invalid name)")
	}
}
