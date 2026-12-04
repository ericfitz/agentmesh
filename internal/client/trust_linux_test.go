package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
)

func TestFirstContactPinsAndSaysSo(t *testing.T) {
	base := startServer(t)
	e := trustEnv(t, base, nil)
	registerServerProfile(t, e, base, "pat")
	var n notices
	lg, recs := newRecs()
	mustOpen(t, e, &n, func(o *Options) { o.Logger = lg })
	pin, ok, err := trustStore(e).Pinned()
	if err != nil || !ok {
		t.Fatalf("no pin after first contact: %v %v", ok, err)
	}
	if r := recs.find(t, "root pinned"); len(r) != 1 || r[0]["level"] != "INFO" || r[0]["root"] != pin.Thumbprint || r[0]["profile"] != "lab" {
		t.Fatalf("records %q", recs.raw())
	}
	want := fmt.Sprintf("pinned root %s, installation %s, for profile lab (%s)", pin.Thumbprint, pin.Installation, base)
	if got := n.all(); len(got) != 1 || got[0] != want {
		t.Fatalf("notices %q, want [%q]", got, want)
	}
	if _, ok, _ := trustStore(e).TrustNumber(); !ok {
		t.Fatal("the discover bundle was not applied")
	}
	n2 := &notices{}
	mustOpen(t, e, n2, nil)
	if got := n2.all(); len(got) != 0 {
		t.Fatalf("second Open said %q", got)
	}
}

func TestInBandNumbers(t *testing.T) {
	ctx := context.Background()
	base := startServer(t)
	e := trustEnv(t, base, nil)
	registerServerProfile(t, e, base, "pat")
	rt := &capturingRT{}
	var n notices
	c := mustOpen(t, e, &n, func(o *Options) { o.HTTP = &http.Client{Transport: rt} })
	held, ok, err := trustStore(e).TrustNumber()
	if err != nil || !ok {
		t.Fatalf("no held number after Open: %v %v", ok, err)
	}
	s, err := c.Bus.Open(ctx, bus.OpenSessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Bus.Receive(ctx, bus.ReceiveInput{Session: s.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Bus.Watch(ctx, bus.WatchInput{Session: s.ID, Timeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`"trust_number":%d`, held)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.open) != 1 || !strings.Contains(rt.open[0], want) {
		t.Fatalf("open bodies %q, want %s", rt.open, want)
	}
	if len(rt.recv) != 1 || !strings.Contains(rt.recv[0], want) {
		t.Fatalf("receive bodies %q, want %s", rt.recv, want)
	}
	if len(rt.wtch) != 1 || !strings.Contains(rt.wtch[0], fmt.Sprintf("trust_number=%d", held)) {
		t.Fatalf("watch queries %q, want trust_number=%d", rt.wtch, held)
	}
	if s.Trust != nil {
		t.Fatalf("the server sent a bundle for a number it holds: %+v", s.Trust)
	}
}

// capturingRT records the body or query of the trust-carrying requests.
type capturingRT struct {
	mu   sync.Mutex
	open []string
	recv []string
	wtch []string
}

func (c *capturingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	c.mu.Lock()
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
		c.open = append(c.open, string(body))
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/receive"):
		c.recv = append(c.recv, string(body))
	case strings.HasSuffix(r.URL.Path, "/watch"):
		c.wtch = append(c.wtch, r.URL.RawQuery)
	}
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}
