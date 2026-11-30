package bus

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/bus/local"
	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/messaging"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/server"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

// bearerBuses serves h.core over a loopback TCP listener behind the real
// bearer authenticator and returns a builder of Buses that dial it with a real
// bearer minted for identity with the claimed kind (and, for a human, email).
// The harness needs a manager (inproc, or harnessOptions.signing).
func (h *harness) bearerBuses() func(identity, kind, email string) ab2bus.Bus {
	h.t.Helper()
	url, mint := h.bearerSource()
	return func(identity, kind, email string) ab2bus.Bus { return h.dial(url, mint(identity, kind, email)) }
}

// bearerSource serves h.core as bearerBuses does and returns the server's URL
// and a minter of bearers for it, for a test that hands one server's bearer to
// another.
func (h *harness) bearerSource() (url string, mint func(identity, kind, email string) string) {
	h.t.Helper()
	if h.mgr == nil {
		h.t.Fatal("bearerBuses needs a harness with a leaf manager")
	}
	life := h.bearerLife
	if life == 0 {
		life = time.Hour
	}
	iss, err := token.NewIssuer(context.Background(), "http://bearers", h.mgr, life, h.clock.Now)
	if err != nil {
		h.t.Fatalf("token.NewIssuer: %v", err)
	}
	srv := httptest.NewServer(server.New(h.core, server.Options{
		Auth:        server.Bearer{Verifier: token.Verifier{Own: iss}, Now: h.clock.Now},
		SigningKeys: h.mgr,
	}))
	h.t.Cleanup(srv.Close)
	return srv.URL, func(identity, kind, email string) string {
		h.t.Helper()
		raw, _, err := iss.Mint(context.Background(), token.MintInput{Identity: identity, Kind: kind, Email: email})
		if err != nil {
			h.t.Fatalf("Mint %s: %v", identity, err)
		}
		return raw
	}
}

// dial is a Bus over the server at url carrying bearer.
func (h *harness) dial(url, bearer string) ab2bus.Bus {
	h.t.Helper()
	c, err := gen.NewClientWithResponses(url, gen.WithHTTPClient(&http.Client{Transport: seen{h, tcpClient(h.t).Transport}}), gen.WithRequestEditorFn(remote.WithBearer(bearer)))
	if err != nil {
		h.t.Fatalf("gen.NewClientWithResponses: %v", err)
	}
	return remote.New(c)
}

// seen hands each response to the harness's onResponse hook.
type seen struct {
	h    *harness
	next http.RoundTripper
}

func (s seen) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(r)
	if err == nil && s.h.onResponse != nil {
		s.h.onResponse(resp)
	}
	return resp, err
}

// rowOf is the stored row at seq, tombstoned rows included.
func (h *harness) rowOf(seq int64) ab2store.Message {
	h.t.Helper()
	var m ab2store.Message
	h.tx(func(ctx context.Context, tx ab2store.Tx) (err error) { m, err = tx.Message(ctx, seq); return })
	return m
}

// verifyRow checks that m's blob verifies against the fixture's root, the
// leaf row m names and m's own seq and channel, and returns the payload.
func (h *harness) verifyRow(m ab2store.Message) provenance.Payload {
	h.t.Helper()
	if m.Signed == "" || m.LeafID == nil {
		h.t.Fatalf("seq %d: no blob (signed %q, leaf %v)", m.Seq, m.Signed, m.LeafID)
	}
	var leaves []ab2store.TrustCertificate
	h.tx(func(ctx context.Context, tx ab2store.Tx) (err error) {
		leaves, err = tx.TrustCertificates(ctx, ab2store.TrustLeaf)
		return
	})
	var der []byte
	for _, l := range leaves {
		if l.ID == *m.LeafID {
			der = l.DER
		}
	}
	if der == nil {
		h.t.Fatalf("seq %d: leaf id %d is not a leaf row", m.Seq, *m.LeafID)
	}
	tr := provenance.Trust{Root: h.fx.Root, Installation: h.fx.Installation, Intermediates: []*x509.Certificate{h.fx.Intermediate}}
	v, reason := provenance.Verify(provenance.Delivered{Signed: m.Signed, Seq: m.Seq, ChannelID: m.ChannelID}, [][]byte{der}, tr)
	if reason != "" {
		h.t.Fatalf("seq %d: Verify: %s", m.Seq, reason)
	}
	return v.Payload
}

// TestHumanClaim: the stored kind follows the bearer's claim, never the
// identity's row (section 4.5), over TCP with real bearers.
func TestHumanClaim(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		bearer := h.bearerBuses()
		everyone := []ab2store.ACLEntry{{Identity: "everyone", Permissions: []ab2store.Permission{ab2store.PermRead, ab2store.PermWrite, ab2store.PermAdmin}}}
		h.channel("dev", ab2store.KindOrdinary, "pat", everyone)
		h.ensureIdentity("pat") // an agent row
		h.human("eric@corp.example")

		send := func(b ab2bus.Bus, content string) ab2store.Message {
			t.Helper()
			res, err := b.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: content})
			if err != nil {
				t.Fatalf("Send %q: %v", content, err)
			}
			return h.rowOf(res.Seq)
		}

		// A human bearer for a human row: human, origin api and the bearer's email, signed.
		m := send(bearer("eric@corp.example", token.KindHuman, "eric@corp.example"), "human on human")
		if m.SenderKind != ab2store.IdentityHuman || m.Sender != "eric@corp.example" {
			t.Fatalf("human on human: kind %q sender %q", m.SenderKind, m.Sender)
		}
		if p := h.verifyRow(m); p.Origin != (provenance.Origin{Source: "api", Email: "eric@corp.example"}) || p.Content != "human on human" {
			t.Errorf("human on human: payload %+v", p)
		}

		// An agent bearer for an identity whose row says human: agent, no blob.
		m = send(bearer("eric@corp.example", token.KindAgent, ""), "agent on human row")
		if m.SenderKind != ab2store.IdentityAgent || m.Signed != "" || m.LeafID != nil {
			t.Errorf("agent on human row: kind %q signed %q leaf %v", m.SenderKind, m.Signed, m.LeafID)
		}

		// A human bearer for an identity whose row says agent: human, signed.
		m = send(bearer("pat", token.KindHuman, "pat@corp.example"), "human on agent row")
		if m.SenderKind != ab2store.IdentityHuman {
			t.Fatalf("human on agent row: kind %q", m.SenderKind)
		}
		if p := h.verifyRow(m); p.Origin != (provenance.Origin{Source: "api", Email: "pat@corp.example"}) || p.Sender != "pat" {
			t.Errorf("human on agent row: payload %+v", p)
		}

		// An agent bearer for an agent row: agent, no blob.
		m = send(bearer("pat", token.KindAgent, ""), "agent on agent row")
		if m.SenderKind != ab2store.IdentityAgent || m.Signed != "" {
			t.Errorf("agent on agent row: kind %q signed %q", m.SenderKind, m.Signed)
		}
	})
}

// TestHumanRowInLocalMode: with no signer (the local run) the row's kind is
// what is stored, and nothing is signed. A core with a signer (the inproc run)
// and a request with no bearer (the in-process local Bus) stores agent: the
// row's kind is not a claim.
func TestHumanRowInLocalMode(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		h := newHarness(t, e, harnessOptions{})
		everyone := []ab2store.ACLEntry{{Identity: "everyone", Permissions: []ab2store.Permission{ab2store.PermRead, ab2store.PermWrite}}}
		h.channel("dev", ab2store.KindOrdinary, "pat", everyone)
		h.human("eric@corp.example")
		res, err := local.New(h.core, "eric@corp.example").Send(context.Background(), ab2bus.SendInput{Channel: "dev", Content: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		want := ab2store.IdentityHuman
		if h.core.Signer() != nil {
			want = ab2store.IdentityAgent
		}
		if m := h.rowOf(res.Seq); m.SenderKind != want || m.Signed != "" || m.LeafID != nil {
			t.Errorf("human row, no bearer (signer %v): kind %q signed %q leaf %v; want %q unsigned", h.core.Signer() != nil, m.SenderKind, m.Signed, m.LeafID, want)
		}
	})
}

// TestSlackSendNeedsOrigin: a send from Slack without an origin, and an origin
// on any other send, are internal errors and write nothing.
func TestSlackSendNeedsOrigin(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		everyone := []ab2store.ACLEntry{{Identity: "everyone", Permissions: []ab2store.Permission{ab2store.PermRead, ab2store.PermWrite}}}
		h.channel("dev", ab2store.KindOrdinary, "pat", everyone)
		h.human("eric@corp.example")
		svc := messaging.Service{Core: h.core}
		before := inspectMaxSeq(h)
		in := ab2bus.SendInput{Channel: "dev", Content: "x"}
		slackOrigin := &ab2bus.Origin{Source: "slack", SlackUser: "U1", SlackTS: "1.000001", Email: "eric@corp.example"}
		for name, o := range map[string]messaging.SendOptions{
			"slack without an origin": {Source: core.SourceSlack},
			"api with an origin":      {Source: core.SourceAPI, Origin: slackOrigin},
			"default with an origin":  {Origin: slackOrigin},
		} {
			_, err := svc.SendWith(ctx, "eric@corp.example", in, o)
			if err == nil || ab2bus.CodeOf(err) != ab2bus.CodeInternal {
				t.Errorf("%s: err = %v, want internal", name, err)
			}
			if got := inspectMaxSeq(h); got != before {
				t.Errorf("%s: wrote seq %d", name, got)
			}
		}
	})
}
