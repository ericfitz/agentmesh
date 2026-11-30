package bus

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/slackbridge"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

// aheadTS is 61.5 seconds after the harness clock (fixedNowMs), one and a half
// seconds past the 60 second allowance of the origin-time rule.
const aheadTS = "1700000061.500000"

// signedFix is an inbound fixture with the signer in the local run too.
func signedFix(t *testing.T, e dbtest.Engine) *inFix {
	t.Helper()
	f := newInFixOpts(t, e, harnessOptions{signing: true}, nil)
	if f.h.gate == nil {
		t.Fatal("the harness has no signer")
	}
	return f
}

// TestSlackOriginSigned: an ingested post is a human row whose verified payload
// has origin slack, the Slack user id, the email Slack reported and the post's
// timestamp; the display name is in the signed metadata (section 4.17).
func TestSlackOriginSigned(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		f := signedFix(t, e)
		m := f.fake.Say(f.sl, "U1", "hi", "")
		f.want(m, slackbridge.OutcomeSent)
		got := f.human()
		if len(got) != 1 {
			t.Fatalf("human rows = %+v", got)
		}
		p := f.h.verifyRow(got[0])
		o := p.Origin
		if o.Source != "slack" || o.SlackUser != "U1" || o.Email != slAlice || o.SlackTS != m.TS {
			t.Errorf("origin = %+v, want slack U1 %s %s", o, slAlice, m.TS)
		}
		if p.SenderKind != "human" || p.Sender != slAlice || p.Content != "hi" {
			t.Errorf("payload = %+v", p)
		}
		if p.Metadata["slack_display_name"] != "Alice" {
			t.Errorf("signed metadata = %v, want slack_display_name Alice", p.Metadata)
		}
		f.h.checkEveryRow()
	})
}

// TestSlackTimestampAhead: a post stamped more than 60 seconds ahead of the bus
// clock is retried, leaves no trace, holds the catch-up cursor and is ingested,
// signed, once the clock has passed it.
func TestSlackTimestampAhead(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		f := signedFix(t, e)
		before := f.bridge().CursorTS
		m := f.fake.SayAt(f.sl, "U1", "from the future", aheadTS)
		f.want(m, slackbridge.OutcomeRetry)
		assertNothing := func(when string) {
			t.Helper()
			if n := len(f.human()); n != 0 {
				t.Errorf("%s: %d human rows", when, n)
			}
			if _, ok := f.mapRow(m.TS); ok {
				t.Errorf("%s: a bridge_messages row exists", when)
			}
			if f.dropped(m.TS) {
				t.Errorf("%s: a drop row exists", when)
			}
		}
		assertNothing("after the event")
		if err := f.svc.CatchUp(ctx); err != nil {
			t.Fatalf("CatchUp: %v", err)
		}
		assertNothing("after catch-up")
		if cur := f.bridge().CursorTS; cur >= m.TS || cur < before {
			t.Errorf("cursor = %q: must stay below the held post %q and not move back from %q", cur, m.TS, before)
		}
		f.h.clock.Advance(2 * time.Minute)
		if err := f.svc.CatchUp(ctx); err != nil {
			t.Fatalf("CatchUp after the clock moved: %v", err)
		}
		got := f.human()
		if len(got) != 1 || got[0].Content != "from the future" {
			t.Fatalf("human rows = %+v", got)
		}
		if p := f.h.verifyRow(got[0]); p.Origin.SlackTS != m.TS {
			t.Errorf("signed slack_ts = %q, want %q", p.Origin.SlackTS, m.TS)
		}
		if cur := f.bridge().CursorTS; cur != m.TS {
			t.Errorf("cursor = %q, want %q", cur, m.TS)
		}
	})
}

// TestSlackTimestampAtLeeway: a post stamped exactly 60 seconds ahead of the
// bus clock is inside the allowance (the rule refuses only more than 60
// seconds) and is ingested at once.
func TestSlackTimestampAtLeeway(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		f := signedFix(t, e)
		m := f.fake.SayAt(f.sl, "U1", "on the edge", "1700000060.000000")
		f.want(m, slackbridge.OutcomeSent)
		got := f.human()
		if len(got) != 1 || got[0].Content != "on the edge" {
			t.Fatalf("human rows = %+v", got)
		}
		f.h.verifyRow(got[0])
	})
}

// TestSlackReingest: with the post's bridge_messages row gone, the next pass
// stores a second row with a new seq and ts and the same signed slack_ts; the
// server does not stop it (section 4.17).
func TestSlackReingest(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		f := signedFix(t, e)
		m := f.fake.Say(f.sl, "U1", "once", "")
		f.want(m, slackbridge.OutcomeSent)
		first := f.human()
		if len(first) != 1 {
			t.Fatalf("human rows = %+v", first)
		}
		db, err := sql.Open(f.h.e.Driver, f.h.dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		q := "DELETE FROM bridge_messages WHERE slack_ts = ?"
		if f.h.e.Name == "postgres" {
			q = "DELETE FROM bridge_messages WHERE slack_ts = $1"
		}
		if _, err := db.Exec(q, m.TS); err != nil {
			t.Fatalf("delete the map row: %v", err)
		}
		f.h.clock.Advance(time.Second)
		f.want(m, slackbridge.OutcomeSent)
		got := f.human()
		if len(got) != 2 {
			t.Fatalf("human rows = %d, want 2", len(got))
		}
		a, b := got[0], got[1]
		if b.Seq == a.Seq || b.CreatedAt == a.CreatedAt {
			t.Errorf("second row seq %d ts %d, first seq %d ts %d: want new values", b.Seq, b.CreatedAt, a.Seq, a.CreatedAt)
		}
		pa, pb := f.h.verifyRow(a), f.h.verifyRow(b)
		if pa.Origin.SlackTS != m.TS || pb.Origin.SlackTS != m.TS {
			t.Errorf("slack_ts = %q and %q, want %q twice", pa.Origin.SlackTS, pb.Origin.SlackTS, m.TS)
		}
	})
}

// TestSlackSignerRefusalRetried: with the signer refusing (the harness's gate
// signer answers unavailable, standing in for an expired leaf or a stopped
// intermediate; it does not age a real leaf), the post is retried, never
// dropped, whatever the refusal (sendErrorClass keys on the code unavailable,
// not on Retryable, so a stopped signer's non-retryable refusal is retried too:
// the bridge outlives an operator's repair), and it is ingested once the signer
// works again.
func TestSlackSignerRefusalRetried(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		for _, c := range []struct {
			name      string
			retryable bool
		}{{"no-usable-leaf", true}, {"stopped-signer", false}} {
			t.Run(c.name, func(t *testing.T) {
				ctx := context.Background()
				f := signedFix(t, e)
				f.h.gate.refuse(&ab2bus.Error{Code: ab2bus.CodeUnavailable, Message: "no signing certificate is usable", Retryable: c.retryable})
				m := f.fake.Say(f.sl, "U1", "needs a seal", "")
				f.want(m, slackbridge.OutcomeRetry)
				if err := f.svc.CatchUp(ctx); err != nil {
					t.Fatalf("CatchUp: %v", err)
				}
				if n := len(f.human()); n != 0 || f.dropped(m.TS) || f.droppedLogs() != 0 {
					t.Errorf("human rows %d, dropped %v, drop logs %d: want none", n, f.dropped(m.TS), f.droppedLogs())
				}
				if _, ok := f.mapRow(m.TS); ok {
					t.Error("a bridge_messages row exists")
				}
				if cur := f.bridge().CursorTS; cur >= m.TS {
					t.Errorf("cursor = %q passed the refused post %q", cur, m.TS)
				}
				f.h.gate.refuse(nil)
				if err := f.svc.CatchUp(ctx); err != nil {
					t.Fatalf("CatchUp after repair: %v", err)
				}
				got := f.human()
				if len(got) != 1 {
					t.Fatalf("human rows = %+v", got)
				}
				f.h.verifyRow(got[0])
			})
		}
	})
}

// TestBridgeNoticeUnsigned: the not-invited text is an agent row of the bridge
// with no blob (section 4.2).
func TestBridgeNoticeUnsigned(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		f := signedFix(t, e)
		var notices int
		for _, m := range f.messages(f.ch) {
			if m.Sender == ab2store.SlackBridge && strings.HasPrefix(m.Content, "Not invited") {
				notices++
				if m.SenderKind != ab2store.IdentityAgent || m.Signed != "" || m.LeafID != nil {
					t.Errorf("notice row: kind %q signed %q leaf %v; want an agent row without a blob", m.SenderKind, m.Signed, m.LeafID)
				}
			}
		}
		if notices != 1 {
			t.Errorf("%d notice rows, want 1", notices)
		}
		f.h.checkEveryRow()
	})
}
