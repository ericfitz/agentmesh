package httpserver

// Task 17 fix round 1.

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// errorsOf returns the errors of a problem as member/reason pairs.
func errorsOf(p map[string]any) [][2]string {
	var out [][2]string
	errs, _ := p["errors"].([]any)
	for _, e := range errs {
		m, _ := e.(map[string]any)
		a, _ := m["member"].(string)
		b, _ := m["reason"].(string)
		out = append(out, [2]string{a, b})
	}
	return out
}

func TestValidate_Cost(t *testing.T) {
	big := func(prefix, item string, n int, suffix string) string {
		return prefix + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + suffix
	}
	unknown := func() string {
		var b strings.Builder
		b.WriteString(`{"name":"a","kind":"chat"`)
		for i := range 150000 {
			fmt.Fprintf(&b, `,"%x":0`, i)
		}
		b.WriteString("}")
		return b.String()
	}
	for _, tc := range []struct {
		name, target, body string
	}{
		{"tags of empty strings", pathMessages, big(`{"content":"x","tags":[`, `""`, 340000, `]}`)},
		{"deep metadata", pathMessages, `{"content":"x","metadata":{"a":` + strings.Repeat("[", 9990) + strings.Repeat("]", 9990) + `}}`},
		{"long acl", pathChannels, big(`{"name":"a","kind":"chat","acl":[`, `0`, 500000, `]}`)},
		{"long acl of objects", pathChannels, big(`{"name":"a","kind":"chat","acl":[`, `{}`, 340000, `]}`)},
		{"long permissions", pathChannels, big(`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":[`, `0`, 500000, `]}]}`)},
		{"150k unknown members", pathChannels, unknown()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 2 << 20 })
			start := time.Now()
			rec := ts.send("POST", tc.target, tc.body, "application/json")
			// A hang guard, not a latency target (ADR 0007): a quadratic validator
			// on a hostile 2 MiB body would take far longer.
			if elapsed := time.Since(start); elapsed > 30*time.Second {
				t.Errorf("took %v", elapsed)
			}
			p := recProblem(t, rec, 400, "validation")
			if n := len(errorsOf(p)); n == 0 || n > 32 {
				t.Errorf("%d errors", n)
			}
			if rec.Body.Len() > 8<<10 {
				t.Errorf("answer of %d bytes", rec.Body.Len())
			}
			if n := ts.calls(); n != 0 {
				t.Errorf("the handler ran %d times", n)
			}
		})
	}
}

func TestValidate_EchoedNames(t *testing.T) {
	ts := newTestServer(t)
	const marker = "(invalid name)"
	for body, want := range map[string]string{
		`{"name":"a","kind":"chat","` + strings.Repeat("n", 129) + `":1}`: marker,
		`{"name":"a","kind":"chat","` + strings.Repeat("n", 128) + `":1}`: strings.Repeat("n", 128),
		`{"name":"a","kind":"chat","a\u202eb":1}`:                         marker,
		`{"name":"a","kind":"chat","a\u0007b":1}`:                         marker,
	} {
		wantValidation(t, ts.send("POST", pathChannels, body, "application/json"), want)
	}
	wantValidation(t, ts.send("GET", pathChannels+"?=1", "", ""), marker)
}

func TestValidate_Query(t *testing.T) {
	ts := newTestServer(t)
	p := recProblem(t, ts.send("GET", pathChannels+"?"+strings.TrimSuffix(strings.Repeat("limit=1&", 10001), "&"), "", ""), 400, "validation")
	if got := errorsOf(p); len(got) != 1 || got[0] != [2]string{"(query)", "malformed"} {
		t.Errorf("10,001 parameters: %v", got)
	}
	for _, q := range []string{
		"?limit=10&a=%zz",
		"?limit=10;kind=chat",
		"?kind=%ff",
		"?%ff=1",
	} {
		p := recProblem(t, ts.send("GET", pathChannels+q, "", ""), 400, "validation")
		for _, e := range errorsOf(p) {
			if e[0] == "" {
				t.Errorf("%.40s: an error with no member: %v", q, p)
			}
		}
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	// api-08 on a query value: 2048 characters of two bytes each.
	p = recProblem(t, ts.send("GET", pathChannels+"?cursor="+strings.Repeat("%C3%A9", 2048), "", ""), 400, "validation")
	found := false
	for _, e := range errorsOf(p) {
		found = found || e == [2]string{"cursor", "too_long"}
	}
	if !found {
		t.Errorf("cursor over its byte bound: %v", p)
	}
}

// TestRule_api_02_OneSpelling: an integer parameter is plain decimal digits.
func TestRule_api_02_OneSpelling(t *testing.T) {
	ts := newTestServer(t)
	for _, v := range []string{"%2B1", "0003", "00", "-0"} {
		wantValidation(t, ts.send("GET", pathChannels+"?limit="+v, "", ""), "limit")
		wantValidation(t, ts.send("PATCH", "/v1/channels/"+v+"/tasks/2", `{"subject":"s"}`, "application/merge-patch+json"), "channel_id")
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	if rec := ts.send("GET", pathChannels+"?limit=10", "", ""); rec.Code != 200 {
		t.Errorf("limit=10: %d %s", rec.Code, rec.Body)
	}
}

func TestValidate_UTF8(t *testing.T) {
	ts := newTestServer(t)
	recProblem(t, ts.send("POST", pathChannels, "{\"name\":\"a\xff\",\"kind\":\"chat\"}", "application/json"), 400, "validation")
	recProblem(t, ts.send("POST", pathChannels, "{\"name\":\"a\",\"kind\":\"chat\",\"\xff\":1}", "application/json"), 400, "validation")
	// content accepts U+FFFD, so only the UTF-8 check refuses this one.
	recProblem(t, ts.send("POST", pathMessages, "{\"content\":\"a\xff\"}", "application/json"), 400, "validation")
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	if rec := ts.send("POST", pathMessages, "{\"content\":\"\xef\xbf\xbd and \\ufffd\"}", "application/json"); rec.Code != 201 {
		t.Errorf("U+FFFD as data: %d %s", rec.Code, rec.Body)
	}
}

func TestValidate_Duplicates(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) {
		d.Unsupported = nil
	})
	for _, body := range []string{
		`{"name":"a","kind":"chat","kind":"tasks"}`,
		`{"name":"a","kind":"tasks","kind":"chat"}`,
		`{"name":"a","kind":"chat","acl":[{"group":"everyone","group":"admins","permissions":[]}]}`,
		`{"name":"a","kind":"chat","acl":[{"group":"admins","permissions":[],"group":"everyone"}]}`,
	} {
		recProblem(t, ts.send("POST", pathChannels, body, "application/json"), 400, "validation")
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

func TestValidate_HeaderParams(t *testing.T) {
	ts := newTestServer(t)
	r := ts.NewRequest("", "POST", pathMessages, strings.NewReader(`{"content":"x"}`), withHeader("Idempotency-Key", strings.Repeat("a", 129)))
	p := recProblem(t, ts.ServeDirect(r), 400, "validation")
	if errs := errorsOf(p); len(errs) == 0 || !slices.Contains(errs, [2]string{"Idempotency-Key", "too_long"}) {
		t.Errorf("errors %v", errs)
	}
	r = ts.NewRequest("", "POST", pathMessages, strings.NewReader(`{"content":"x"}`), withHeader("Idempotency-Key", strings.Repeat("a", 128)))
	if rec := ts.ServeDirect(r); rec.Code != 201 {
		t.Errorf("a 128-byte key: %d %s", rec.Code, rec.Body)
	}
	if n := len(ts.Stub.CallsOf("sendMessage")); n != 1 {
		t.Errorf("sendMessage calls %d", n)
	}
}

func TestValidate_BodylessOperation(t *testing.T) {
	ts := newTestServer(t)
	srv, _ := ts.Serve(h1)
	for name, head := range map[string]string{
		"declared": "GET /livez HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 5",
		"chunked":  "GET /livez HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked",
	} {
		a, b, _ := rawH1(t, srv, head, strings.NewReader("5\r\nhello\r\n0\r\n\r\n"))
		if a.StatusCode != 400 || !a.Close {
			t.Errorf("%s: status %d close %v %s", name, a.StatusCode, a.Close, b)
		}
		if p := decodeProblem(t, b); p["code"] != "validation" {
			t.Errorf("%s: %v", name, p)
		}
	}
	if n := len(ts.Stub.CallsOf("getLiveness")); n != 0 {
		t.Errorf("getLiveness ran %d times", n)
	}
	if rec := ts.send("GET", "/livez", "", ""); rec.Code != 200 {
		t.Errorf("no body: %d", rec.Code)
	}
}

// A refused key of a map is reported on the map, never echoed (#250).
func TestValidate_BadMapKey(t *testing.T) {
	ts := newTestServer(t)
	for _, member := range []string{"metadata", "context"} {
		wantValidation(t, ts.send("PATCH", pathTask, `{"`+member+`":{"a\u0001b":"v"}}`, "application/json"), member)
	}
}

func TestValidate_UpdateNull(t *testing.T) {
	ts := newTestServer(t)
	for _, ct := range []string{"application/merge-patch+json", "application/json"} {
		if rec := ts.send("PATCH", pathTask, `{"metadata":null,"context":null}`, ct); rec.Code != 200 {
			t.Errorf("%s: metadata null: %d %s", ct, rec.Code, rec.Body)
		}
		// blocks, before and after only steer the update: null is accepted, as
		// for every member the create does not require (#3).
		if rec := ts.send("PATCH", pathTask, `{"blocks":[],"before":null,"after":null}`, ct); rec.Code != 200 {
			t.Errorf("%s: blocks empty: %d %s", ct, rec.Code, rec.Body)
		}
		wantValidation(t, ts.send("PATCH", pathTask, `{"subject":null}`, ct), "subject")
	}
	c := newCaptureChain(t, 1<<20)
	r := httptest.NewRequestWithContext(t.Context(), "PATCH", pathTask, strings.NewReader(`{"metadata":null}`))
	r.Header.Set("Content-Type", "application/merge-patch+json")
	_, got := c.serve(t, r)
	if !bytes.Equal(got, []byte(`{"metadata":null}`)) {
		t.Errorf("handler saw %s", got)
	}
}

func TestValidate_Small(t *testing.T) {
	ts := newTestServer(t)
	wantValidation(t, ts.send("POST", pathChannels, `{"name":"a","kind":"chat","acl":[{"group":"everyone"}]}`, "application/json"), "acl[0].permissions")
	c := newCaptureChain(t, 1<<20)
	r := httptest.NewRequestWithContext(t.Context(), "POST", pathChannels, strings.NewReader(`{"name":"a","kind":"chat"}`))
	r.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
	rec, _ := c.serve(t, r)
	if rec.Code != 299 || c.ct[len(c.ct)-1] != "application/json" {
		t.Errorf("Content-Type handed on: %d %q", rec.Code, c.ct)
	}
}
