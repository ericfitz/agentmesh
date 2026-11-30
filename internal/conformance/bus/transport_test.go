package bus

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/bus/local"
	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/server"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

const transportEnv = "AGENTMESH_BUS_TRANSPORT"

// transport is "local" or "inproc", set in TestMain before dbtest.Run.
var transport string

// countingHandler counts the requests that reach a harness's server.
type countingHandler struct {
	http.Handler
	n atomic.Int64
}

func (c *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.n.Add(1)
	c.Handler.ServeHTTP(w, r)
}

var (
	handlersMu sync.Mutex
	handlers   = map[*harness]*countingHandler{}
)

// countingFor returns the harness's counting handler: one server.New over
// h.core per harness (a sibling is another *harness), created on first use
// and dropped in h.t.Cleanup so the map never outgrows the live harnesses.
func countingFor(h *harness) *countingHandler {
	handlersMu.Lock()
	defer handlersMu.Unlock()
	if c, ok := handlers[h]; ok {
		return c
	}
	c := &countingHandler{Handler: server.New(h.core, server.Options{Auth: claimAuth{h}})}
	handlers[h] = c
	h.t.Cleanup(func() {
		handlersMu.Lock()
		defer handlersMu.Unlock()
		delete(handlers, h)
	})
	return c
}

// claimAuth is the suite's test-only authenticator: it wraps server.InProcess
// and states the caller a bearer would, human for an identity whose row says
// human (its email is the identity name) and agent otherwise (Plan ruling 14).
// The local run has no signer, so the claim does nothing there.
type claimAuth struct{ h *harness }

func (a claimAuth) Authenticate(r *http.Request) (server.Authenticated, error) {
	au, err := server.InProcess{}.Authenticate(r)
	if err != nil || au.Identity == "" {
		return au, err
	}
	var kind ab2store.IdentityKind
	rerr := a.h.raw.Read(r.Context(), func(ctx context.Context, tx ab2store.Tx) error {
		id, err := tx.Identity(ctx, au.Identity)
		kind = id.Kind
		return err
	})
	switch {
	case rerr != nil: // unknown identity: no claim, the handler answers it
	case kind == ab2store.IdentityHuman:
		au.Caller = core.Caller{Kind: "human", Email: au.Identity}
	default:
		au.Caller = core.Caller{Kind: "agent"}
	}
	return au, nil
}

func handlerFor(h *harness) http.Handler { return countingFor(h) }

func TestTransportInUse(t *testing.T) {
	if transport != "local" && transport != "inproc" {
		t.Fatalf("transport = %q, want local or inproc", transport)
	}
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		h := newHarness(t, e, harnessOptions{})
		b := h.as("pat")
		switch transport {
		case "local":
			if _, ok := b.(*local.Bus); !ok {
				t.Fatalf("newBus returned %T, want *local.Bus", b)
			}
			if _, err := b.ListChannels(context.Background()); err != nil {
				t.Fatalf("ListChannels: %v", err)
			}
			if n := countingFor(h).n.Load(); n != 0 {
				t.Fatalf("request counter = %d after a local ListChannels, want 0 (no wire)", n)
			}
		case "inproc":
			// newBus puts the client trust layer over the remote Bus (section 7).
			if _, ok := b.(*remote.Bus); ok {
				t.Fatalf("newBus returned a bare %T, want the remote Bus under the client trust layer", b)
			}
			if _, ok := newUnlayeredBus(h, "pat").(*remote.Bus); !ok {
				t.Fatalf("newUnlayeredBus returned %T, want *remote.Bus", newUnlayeredBus(h, "pat"))
			}
			// A call through newBus must reach the harness's server: the
			// counter is what separates "inproc" from a local Bus in disguise.
			if _, err := b.ListChannels(context.Background()); err != nil {
				t.Fatalf("ListChannels: %v", err)
			}
			if n := countingFor(h).n.Load(); n != 1 {
				t.Fatalf("request counter = %d after one ListChannels through newBus, want 1", n)
			}
			c, err := gen.NewClientWithResponses("http://inproc", gen.WithHTTPClient(&http.Client{Transport: inprocTransport(h, "pat")}))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.DiscoverWithResponse(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode() != http.StatusOK {
				t.Fatalf("discover status = %d, want 200", resp.StatusCode())
			}
			if n := countingFor(h).n.Load(); n != 2 {
				t.Fatalf("request counter = %d, want 2", n)
			}
		}
	})
}

// TestInprocResponseCheckWired proves a call made through newBus crosses the
// response validator: the checker's count rises. Reverting newBus (or the
// inprocTransport helper) to the raw in-process transport fails it. Under the
// local transport there is no wire to check, so it asserts only that the
// checker's count does not rise (nothing crosses it).
func TestInprocResponseCheckWired(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		h := newHarness(t, e, harnessOptions{})
		before := check.Checked()
		if _, err := h.as("pat").ListChannels(context.Background()); err != nil {
			t.Fatalf("ListChannels: %v", err)
		}
		got := check.Checked() - before
		if transport != "inproc" {
			if got != 0 {
				t.Fatalf("the local transport was checked %d times, want 0", got)
			}
			return
		}
		if got < 1 {
			t.Fatalf("a ListChannels through newBus was checked %d times, want at least 1: newBus bypasses the response validator", got)
		}
	})
}

// TestInprocCarriesTrust: a session opened in the inproc run carries the server's
// trust number and, for a client that holds none, the bundle (the inproc
// transport's responses are validated against the document by respcheck); in the
// local run there is no trust source and neither member (section 7).
func TestInprocCarriesTrust(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		h := newHarness(t, e, harnessOptions{})
		h.ensureIdentity("pat")
		s, err := newUnlayeredBus(h, "pat").Open(context.Background(), ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if transport == "local" {
			if s.TrustNumber != nil || s.Trust != nil {
				t.Fatalf("a local session carries trust: %+v", s)
			}
			return
		}
		if s.TrustNumber == nil || *s.TrustNumber <= 0 || s.Trust == nil || s.Trust.TrustNumber != *s.TrustNumber ||
			len(s.Trust.Intermediates) == 0 || s.Trust.Root != nil || s.Trust.Installation != "" {
			t.Fatalf("an inproc session = number %v, bundle %+v", s.TrustNumber, s.Trust)
		}
		again, err := newUnlayeredBus(h, "pat").Open(context.Background(), ab2bus.OpenSessionInput{TrustNumber: s.TrustNumber})
		if err != nil {
			t.Fatalf("Open with the number: %v", err)
		}
		if again.TrustNumber == nil || *again.TrustNumber != *s.TrustNumber || again.Trust != nil {
			t.Fatalf("an open with the current number = number %v, bundle %+v", again.TrustNumber, again.Trust)
		}

		// The wrapper: the layer sends the number its trust store holds (pinned
		// from the harness's bundle), so the server attaches none and the
		// session still carries the server's number.
		wrapped, err := h.as("pat").Open(context.Background(), ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatalf("Open through the layer: %v", err)
		}
		if wrapped.TrustNumber == nil || *wrapped.TrustNumber != *s.TrustNumber || wrapped.Trust != nil {
			t.Fatalf("a layered session = number %v, bundle %+v; want the server's number and no bundle", wrapped.TrustNumber, wrapped.Trust)
		}

	})
}
