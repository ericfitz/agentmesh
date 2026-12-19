package api

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/oapi-codegen/runtime"
)

func TestTouchSessionRendersMillisecondZ(t *testing.T) {
	in := time.Date(2026, 12, 6, 14, 3, 7, 0, time.FixedZone("x", -5*3600))
	rec := httptest.NewRecorder()
	err := TouchSession200JSONResponse{Body: SessionLease{LeaseExpiresAt: Time(in)}}.VisitTouchSessionResponse(rec)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"lease_expires_at":"2026-12-06T19:03:07.000Z"}`
	if got := rec.Body.String(); got != want+"\n" {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestTimeMarshal(t *testing.T) {
	est := time.FixedZone("x", -5*3600)
	for _, c := range []struct {
		in   time.Time
		want string
	}{
		{time.Date(2026, 12, 6, 14, 3, 7, 0, time.UTC), "2026-12-06T14:03:07.000Z"},
		{time.Date(2026, 12, 6, 14, 3, 7, 100e6, time.UTC), "2026-12-06T14:03:07.100Z"},
		{time.Date(2026, 12, 6, 14, 3, 7, 120e6, time.UTC), "2026-12-06T14:03:07.120Z"},
		{time.Date(2026, 12, 6, 14, 3, 7, 123e6, time.UTC), "2026-12-06T14:03:07.123Z"},
		{time.Date(2026, 12, 6, 14, 3, 7, 123999999, time.UTC), "2026-12-06T14:03:07.123Z"},
		{time.Date(2026, 12, 6, 14, 3, 7, 0, est), "2026-12-06T19:03:07.000Z"},
	} {
		b, err := json.Marshal(Time(c.in))
		if err != nil || string(b) != `"`+c.want+`"` {
			t.Errorf("%v: %s %v, want %s", c.in, b, err, c.want)
		}
	}
	p := Time(time.Date(2026, 12, 6, 14, 3, 7, 0, time.UTC))
	b, err := json.Marshal(struct {
		T *Time `json:"t"`
	}{&p})
	if err != nil || string(b) != `{"t":"2026-12-06T14:03:07.000Z"}` {
		t.Errorf("pointer: %s %v", b, err)
	}
	if _, err := json.Marshal(Time(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))); err == nil {
		t.Error("year 10000 rendered")
	}
}

func TestTimeUnmarshal(t *testing.T) {
	var v Time
	if err := json.Unmarshal([]byte(`"2026-12-06T14:03:07-05:00"`), &v); err != nil {
		t.Fatal(err)
	}
	if !time.Time(v).Equal(time.Date(2026, 12, 6, 19, 3, 7, 0, time.UTC)) {
		t.Errorf("offset value: %v", time.Time(v))
	}
	for _, in := range []string{`5`, `true`, `{}`, `[]`, `"9999-12-31T23:00:00-05:00"`, `"0001-01-01T00:00:00+05:00"`} {
		var w Time
		if err := json.Unmarshal([]byte(in), &w); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	var p *Time
	if err := json.Unmarshal([]byte(`null`), &p); err != nil || p != nil {
		t.Errorf("null into *Time: %v %v", p, err)
	}
	const maxTime = `"9999-12-31T23:59:59.999Z"`
	var m Time
	if err := json.Unmarshal([]byte(maxTime), &m); err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(m); err != nil || string(b) != maxTime {
		t.Errorf("maxTime round trip: %s %v", b, err)
	}
}

func TestTimeQueryBind(t *testing.T) {
	var since *Time
	err := runtime.BindQueryParameterWithOptions("form", true, false, "since",
		url.Values{"since": {"2026-12-06T14:03:07-05:00"}}, &since, runtime.BindQueryParameterOptions{})
	if err != nil || since == nil || !time.Time(*since).Equal(time.Date(2026, 12, 6, 19, 3, 7, 0, time.UTC)) {
		t.Errorf("since: %v %v", since, err)
	}
}
