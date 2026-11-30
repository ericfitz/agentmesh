package provenance

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPayloadJSON(t *testing.T) {
	b, err := json.Marshal(apiPayload())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"seq":7,"channel_id":3,"channel":"dev","sender":"dana@example.com","sender_kind":"human","ts":1794096000000,"content":"hi","origin":{"source":"api","email":"dana@example.com"}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}

	reply := int64(5)
	full := slackPayload()
	full.Session, full.Display, full.Type, full.Subject = "s1", "Dana", "note", "sub"
	full.ReplyTo, full.Metadata, full.Tags = &reply, map[string]string{"k": "v"}, []string{"a"}
	b, err = json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"v":1,"seq":7,"channel_id":3,"channel":"dev","sender":"dana@example.com","sender_kind":"human","session":"s1","display":"Dana","ts":1794096000000,"type":"note","subject":"sub","content":"hi","reply_to":5,"metadata":{"k":"v"},"tags":["a"],"origin":{"source":"slack","email":"dana@example.com","slack_user":"U123","slack_ts":"1794096000.123456"}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestCheck(t *testing.T) {
	mod := func(base Payload, f func(*Payload)) Payload { f(&base); return base }
	refused := map[string]Payload{
		"v is 2":              mod(apiPayload(), func(p *Payload) { p.V = 2 }),
		"v is 0":              mod(apiPayload(), func(p *Payload) { p.V = 0 }),
		"sender_kind agent":   mod(apiPayload(), func(p *Payload) { p.SenderKind = "agent" }),
		"unknown source":      mod(apiPayload(), func(p *Payload) { p.Origin.Source = "mail" }),
		"empty source":        mod(apiPayload(), func(p *Payload) { p.Origin.Source = "" }),
		"api with slack user": mod(apiPayload(), func(p *Payload) { p.Origin.SlackUser = "U1" }),
		"api with slack ts":   mod(apiPayload(), func(p *Payload) { p.Origin.SlackTS = "1794096000.123456" }),
		"api without email":   mod(apiPayload(), func(p *Payload) { p.Origin.Email = "" }),
		"slack without user":  mod(slackPayload(), func(p *Payload) { p.Origin.SlackUser = "" }),
		"slack without email": mod(slackPayload(), func(p *Payload) { p.Origin.Email = "" }),
		"slack without ts":    mod(slackPayload(), func(p *Payload) { p.Origin.SlackTS = "" }),
		"slack bad ts":        mod(slackPayload(), func(p *Payload) { p.Origin.SlackTS = "1794096000,123456" }),
	}
	for name, p := range refused {
		for fn, check := range map[string]func() error{"Check": p.Check, "CheckShape": p.CheckShape} {
			err := check()
			if err == nil {
				t.Errorf("%s: %s accepted", name, fn)
			} else if errors.Is(err, ErrOriginTime) {
				t.Errorf("%s: %s: shape refusal is ErrOriginTime", name, fn)
			}
		}
	}
	if err := apiPayload().Check(); err != nil {
		t.Errorf("api: %v", err)
	}
	if err := slackPayload().Check(); err != nil {
		t.Errorf("slack: %v", err)
	}

	// slack_ts is 1794096000.123 s; ts is moved relative to it.
	const slackMS = 1794096000123
	at := func(ts int64) Payload { return mod(slackPayload(), func(p *Payload) { p.TS = ts }) }
	for name, tc := range map[string]struct {
		ts   int64
		want error
	}{
		"61 s after":    {slackMS - 61000, ErrOriginTime},
		"60 s after":    {slackMS - 60000, nil},
		"59 s after":    {slackMS - 59000, nil},
		"one day prior": {slackMS + 86400000, nil},
	} {
		p := at(tc.ts)
		if err := p.Check(); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: Check = %v, want %v", name, err, tc.want)
		}
		if err := p.CheckOriginTime(); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: CheckOriginTime = %v, want %v", name, err, tc.want)
		}
		if err := p.CheckShape(); err != nil {
			t.Errorf("%s: CheckShape = %v", name, err)
		}
	}
	if err := apiPayload().CheckOriginTime(); err != nil {
		t.Errorf("api origin time: %v", err)
	}
}

func TestSlackTime(t *testing.T) {
	ms, ok := SlackTime("1794096000.123456")
	if !ok || ms != 1794096000123 {
		t.Fatalf("got %d %v", ms, ok)
	}
	for _, bad := range []string{"179409600.123456", "1794096000,123456", "1794096000.1234567", "", "1794096000.12345a", "1794096000123456"} {
		if ValidSlackTS(bad) {
			t.Errorf("ValidSlackTS(%q)", bad)
		}
		if _, ok := SlackTime(bad); ok {
			t.Errorf("SlackTime(%q) ok", bad)
		}
	}
	if !strings.Contains(ErrOriginTime.Error(), "60 seconds") {
		t.Error("error text")
	}
}
