package httpserver

// Task 17 fix round 2.

import (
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
		recProblem(t, ts.send("POST", pathMessages, body, "application/json"), 400, "validation")
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	if rec := ts.send("POST", pathMessages, `{"content":"😀"}`, "application/json"); rec.Code != 201 {
		t.Errorf("a paired surrogate: %d %s", rec.Code, rec.Body)
	}
}

func TestValidate_EchoedFormat(t *testing.T) {
	ts := newTestServer(t)
	for _, name := range []string{`a\u200bb`, `\ufeffa`} {
		wantValidation(t, ts.send("POST", pathChannels, `{"name":"a","kind":"chat","`+name+`":1}`, "application/json"), "(invalid name)")
	}
}
