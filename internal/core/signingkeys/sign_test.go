package signingkeys_test

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/signingkeys"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

var _ core.Signer = (*signingkeys.Manager)(nil)

func humanMsg(ts int64) core.HumanMessage {
	return core.HumanMessage{
		Seq: 7, ChannelID: 3, Channel: "general", Sender: "alice", TS: ts, Content: "hello",
		Origin: bus.Origin{Source: "api", Email: "alice@example.com"},
	}
}

// verifyBlob checks a signed blob against the fixture and returns its payload.
func verifyBlob(t *testing.T, e *env, signed string, hm core.HumanMessage) provenance.Verified {
	t.Helper()
	var ders [][]byte
	for _, r := range e.leafRows(t) {
		ders = append(ders, r.DER)
	}
	tr := provenance.Trust{Root: e.f.Root, Installation: e.f.Installation, Intermediates: []*x509.Certificate{e.f.Intermediate}}
	v, reason := provenance.Verify(provenance.Delivered{Signed: signed, Seq: hm.Seq, ChannelID: hm.ChannelID}, ders, tr)
	if reason != "" {
		t.Fatalf("Verify: %s", reason)
	}
	return v
}

// rowIDOf is the id of the leaf row with the thumbprint.
func rowIDOf(t *testing.T, e *env, thumb string) int64 {
	t.Helper()
	for _, r := range e.leafRows(t) {
		if r.Thumbprint == thumb {
			return r.ID
		}
	}
	t.Fatalf("no leaf row %s", thumb)
	return 0
}

func wantSignUnavailable(t *testing.T, err error, retryable bool) {
	t.Helper()
	var be *bus.Error
	if !asBus(err, &be) || be.Code != bus.CodeUnavailable || be.Retryable != retryable {
		t.Fatalf("error = %v, want unavailable retryable=%v", err, retryable)
	}
}

func asBus(err error, be **bus.Error) bool {
	return errors.As(err, be)
}

func TestManagerSign(t *testing.T) {
	e, m := rotEnv(t)
	hm := humanMsg(e.nowMs())
	signed, id, err := m.Sign(context.Background(), hm)
	if err != nil {
		t.Fatal(err)
	}
	v := verifyBlob(t, e, signed, hm)
	thumb, _ := m.Current()
	if v.Thumbprint != thumb {
		t.Fatalf("signed with %s, current is %s", v.Thumbprint, thumb)
	}
	if want := rowIDOf(t, e, thumb); id != want || id < 1 {
		t.Fatalf("leaf id %d, want %d", id, want)
	}
	if v.Payload.SenderKind != provenance.Human || v.Payload.Content != "hello" {
		t.Fatalf("payload %+v", v.Payload)
	}
}

func TestSignAfterRenewal(t *testing.T) {
	ctx := context.Background()
	e, m := rotEnv(t)
	first, _ := m.Current()
	e.clk.advance(84 * time.Hour)
	m.Step(ctx)
	thumb, _ := m.Current()
	if thumb == first {
		t.Fatal("no renewal")
	}
	_, id, err := m.Sign(ctx, humanMsg(e.nowMs()))
	if err != nil {
		t.Fatal(err)
	}
	if want := rowIDOf(t, e, thumb); id != want {
		t.Fatalf("leaf id %d, want the new row's %d", id, want)
	}
}

func TestSignAfterForcedRenewal(t *testing.T) {
	ctx := context.Background()
	e, m := rotEnv(t)
	first, _ := m.Current()
	if _, err := rotate(ctx, m, "k1"); err != nil {
		t.Fatal(err)
	}
	thumb, _ := m.Current()
	if thumb == first {
		t.Fatal("no new leaf")
	}
	_, id, err := m.Sign(ctx, humanMsg(e.nowMs()))
	if err != nil {
		t.Fatal(err)
	}
	if want := rowIDOf(t, e, thumb); id != want {
		t.Fatalf("leaf id %d, want %d", id, want)
	}
}

func TestSignLeafExpired(t *testing.T) {
	e, m := rotEnv(t)
	e.clk.advance(week + 2*token.Leeway)
	_, _, err := m.Sign(context.Background(), humanMsg(e.nowMs()))
	wantSignUnavailable(t, err, true)
}

func TestSignMessageTimeOutside(t *testing.T) {
	e, m := rotEnv(t)
	thumb, _ := m.Current()
	var nb time.Time
	for _, r := range e.leafRows(t) {
		if r.Thumbprint == thumb {
			c, err := x509.ParseCertificate(r.DER)
			if err != nil {
				t.Fatal(err)
			}
			nb = c.NotBefore
		}
	}
	ctx := context.Background()
	_, _, err := m.Sign(ctx, humanMsg(nb.UnixMilli()-1))
	wantSignUnavailable(t, err, true)
	if _, _, err := m.Sign(ctx, humanMsg(nb.UnixMilli())); err != nil {
		t.Fatalf("at not-before: %v", err)
	}
}

func slackMsg(ts int64, slackMs int64) core.HumanMessage {
	hm := humanMsg(ts)
	hm.Origin = bus.Origin{Source: "slack", Email: "alice@example.com", SlackUser: "U1", SlackTS: fmt.Sprintf("%010d.%03d000", slackMs/1000, slackMs%1000)}
	return hm
}

func TestSignSlackTime(t *testing.T) {
	e, m := rotEnv(t)
	ctx := context.Background()
	ts := e.nowMs()
	_, _, err := m.Sign(ctx, slackMsg(ts, ts+61_000))
	wantSignUnavailable(t, err, true)
	if _, _, err := m.Sign(ctx, slackMsg(ts, ts+59_000)); err != nil {
		t.Fatalf("59 s ahead: %v", err)
	}
}

func TestSignMalformedSlackTimeIsValidation(t *testing.T) {
	e, m := rotEnv(t)
	hm := humanMsg(e.nowMs())
	hm.Origin = bus.Origin{Source: "slack", Email: "a@example.com", SlackUser: "U1", SlackTS: "bad"}
	_, _, err := m.Sign(context.Background(), hm)
	if got := bus.CodeOf(err); got != bus.CodeValidation {
		t.Fatalf("code %q (%v), want validation (never internal: No-500 rule)", got, err)
	}
}

func TestSignRevokedLeaf(t *testing.T) {
	ctx := context.Background()
	e, m1 := rotEnv(t)
	m2 := e.managerOn(t, e.coreOver(t, e.st))
	if _, err := rotate(ctx, m2, "k1"); err != nil {
		t.Fatal(err)
	}
	if err := m1.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, err := m1.Sign(ctx, humanMsg(e.nowMs()))
	wantSignUnavailable(t, err, true)
	m1.Step(ctx)
	if _, _, err := m1.Sign(ctx, humanMsg(e.nowMs())); err != nil {
		t.Fatalf("after the Step that issues: %v", err)
	}
}

func TestSignStopped(t *testing.T) {
	ctx := context.Background()
	e, m := rotEnv(t)
	if _, err := e.tr.InstallRootCRL(ctx, e.f.RevokeIntermediate(t, e.clk.now())); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if m.Stopped() == "" {
		t.Fatal("the manager did not stop")
	}
	_, _, err := m.Sign(ctx, humanMsg(e.nowMs()))
	wantSignUnavailable(t, err, false)
}

func TestBehindReloadsAtNextStep(t *testing.T) {
	ctx := context.Background()
	e, m1 := rotEnv(t)
	m2 := e.managerOn(t, e.coreOver(t, e.st))
	m1.Step(ctx) // sets the last reload time
	before := m1.Bundle().TrustNumber
	if _, err := rotate(ctx, m2, "k1"); err != nil {
		t.Fatal(err)
	}
	want := e.trustNumber(t)
	if want == before {
		t.Fatal("rotation did not raise the number")
	}
	m1.Step(ctx)
	if got := m1.Bundle().TrustNumber; got != before {
		t.Fatalf("a Step without Behind reloaded: %d", got)
	}
	m1.Behind()
	m1.Step(ctx)
	if got := m1.Bundle().TrustNumber; got != want {
		t.Fatalf("after Behind and a Step: %d, want %d", got, want)
	}
}

func TestPayloadOf(t *testing.T) {
	rt := int64(5)
	hm := core.HumanMessage{
		Seq: 1, ChannelID: 2, Channel: "c", Sender: "s", Session: "sess", Display: "d", TS: 3,
		Type: "t", Subject: "su", Content: "x", ReplyTo: &rt,
		Metadata: map[string]string{"k": "v"}, Tags: []string{"a"},
		Origin: bus.Origin{Source: "slack", Email: "e@x", SlackUser: "U", SlackTS: "1700000000.000000"},
	}
	p := signingkeys.PayloadOf(hm)
	rv := reflect.ValueOf(p)
	for i := 0; i < rv.NumField(); i++ {
		if rv.Field(i).IsZero() {
			t.Errorf("payload member %s is zero", rv.Type().Field(i).Name)
		}
	}
	o := reflect.ValueOf(p.Origin)
	for i := 0; i < o.NumField(); i++ {
		if o.Field(i).IsZero() {
			t.Errorf("origin member %s is zero", o.Type().Field(i).Name)
		}
	}
	if p.V != 1 || p.SenderKind != "human" {
		t.Fatalf("V %d kind %q", p.V, p.SenderKind)
	}
}

// TestSignClockPastNotAfter: the signer does not sign while its own clock is
// past the leaf's not-after, even inside the 60 s leeway usable allows, and
// even when the message time is inside the period.
func TestSignClockPastNotAfter(t *testing.T) {
	e, m := rotEnv(t)
	_, notAfter := m.Current()
	e.clk.advance(notAfter.Sub(e.clk.now()) + 30*time.Second)
	if now := time.UnixMilli(e.nowMs()); now.Sub(notAfter) != 30*time.Second {
		t.Fatalf("clock %v is not 30 s past %v", now, notAfter)
	}
	_, _, err := m.Sign(context.Background(), humanMsg(notAfter.Add(-time.Second).UnixMilli()))
	wantSignUnavailable(t, err, true)
}

// TestLoadKeysNoSignerPastNotAfter: inside the 60 s bearer leeway past the
// leaf's not-after the leaf still verifies (it is listed) but it neither signs
// a bearer (no Signer, no Active) nor counts as the current leaf.
func TestLoadKeysNoSignerPastNotAfter(t *testing.T) {
	e, m := rotEnv(t)
	tp, notAfter := m.Current()
	e.clk.advance(notAfter.Sub(e.clk.now()) + 30*time.Second)
	set, err := m.LoadKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if set.Signer != nil || set.Active.KID != "" {
		t.Fatalf("a bearer signer past not-after: Active %q", set.Active.KID)
	}
	if !hasKey(set, tp) {
		t.Fatal("the leaf must still verify inside the leeway")
	}
	if cur, _ := m.Current(); cur != "" {
		t.Fatalf("Current = %q past not-after", cur)
	}
}
