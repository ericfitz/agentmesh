package provenance

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

const (
	Type        = "agentmesh-msg+jws" // the protected header's typ
	Version     = 1
	Leeway      = 60 * time.Second // Ruling 37: the same value as token.Leeway
	SourceAPI   = "api"
	SourceSlack = "slack"
	Human       = "human" // the only sender_kind a payload may carry
)

// Origin says where a human's message came from.
type Origin struct {
	Source    string `json:"source"`
	Email     string `json:"email"`
	SlackUser string `json:"slack_user,omitempty"`
	SlackTS   string `json:"slack_ts,omitempty"`
}

// Payload is section 4.4, in this member order. Empty members are left out except
// v, seq, channel_id, channel, sender, sender_kind, ts, content and origin.
type Payload struct {
	V          int               `json:"v"`
	Seq        int64             `json:"seq"`
	ChannelID  int64             `json:"channel_id"`
	Channel    string            `json:"channel"`
	Sender     string            `json:"sender"`
	SenderKind string            `json:"sender_kind"`
	Session    string            `json:"session,omitempty"`
	Display    string            `json:"display,omitempty"`
	TS         int64             `json:"ts"`
	Type       string            `json:"type,omitempty"`
	Subject    string            `json:"subject,omitempty"`
	Content    string            `json:"content"`
	ReplyTo    *int64            `json:"reply_to,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Tags       []string          `json:"tags,omitempty"`
	Origin     Origin            `json:"origin"`
}

// ErrOriginTime is what CheckOriginTime returns for a Slack time that is too late.
var ErrOriginTime = errors.New("provenance: the Slack timestamp is later than ts plus 60 seconds")

// ValidSlackTS reports whether ts is ten digits, a dot and six digits.
func ValidSlackTS(ts string) bool {
	if len(ts) != 17 || ts[10] != '.' {
		return false
	}
	for i := 0; i < len(ts); i++ {
		if i != 10 && (ts[i] < '0' || ts[i] > '9') {
			return false
		}
	}
	return true
}

// SlackTime is a Slack timestamp as Unix milliseconds: seconds and
// microseconds, the microseconds cut to milliseconds.
func SlackTime(ts string) (ms int64, ok bool) {
	if !ValidSlackTS(ts) {
		return 0, false
	}
	sec, err := strconv.ParseInt(ts[:10], 10, 64)
	if err != nil {
		return 0, false
	}
	frac, err := strconv.ParseInt(ts[11:14], 10, 64)
	if err != nil {
		return 0, false
	}
	return sec*1000 + frac, true
}

// CheckShape refuses a payload whose version, sender kind or origin is wrong.
// It does not apply the origin-time rule (CheckOriginTime).
func (p Payload) CheckShape() error {
	if p.V != Version {
		return fmt.Errorf("provenance: payload version %d, want %d", p.V, Version)
	}
	if p.SenderKind != Human {
		return fmt.Errorf("provenance: sender_kind %q, want %q", p.SenderKind, Human)
	}
	o := p.Origin
	switch o.Source {
	case SourceAPI:
		if o.SlackUser != "" || o.SlackTS != "" {
			return errors.New("provenance: an api origin carries no Slack member")
		}
		if o.Email == "" {
			return errors.New("provenance: an api origin needs an email")
		}
	case SourceSlack:
		if o.SlackUser == "" {
			return errors.New("provenance: a slack origin needs a user id")
		}
		if o.Email == "" {
			return errors.New("provenance: a slack origin needs an email")
		}
		if !ValidSlackTS(o.SlackTS) {
			return fmt.Errorf("provenance: slack_ts %q is not ten digits, a dot and six digits", o.SlackTS)
		}
	default:
		return fmt.Errorf("provenance: origin source %q, want %q or %q", o.Source, SourceAPI, SourceSlack)
	}
	return nil
}

// CheckOriginTime returns ErrOriginTime when a slack origin's time is more than
// Leeway after ts; any other origin passes, and a malformed slack_ts is
// CheckShape's to refuse.
func (p Payload) CheckOriginTime() error {
	if p.Origin.Source != SourceSlack {
		return nil
	}
	ms, ok := SlackTime(p.Origin.SlackTS)
	if !ok {
		return nil
	}
	if ms > p.TS+Leeway.Milliseconds() {
		return ErrOriginTime
	}
	return nil
}

// Check is CheckShape and then CheckOriginTime.
func (p Payload) Check() error {
	if err := p.CheckShape(); err != nil {
		return err
	}
	return p.CheckOriginTime()
}
