package cli

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/tui"
)

// TestRunTUIServerProfile: on a server profile the TUI is a human who signs in
// through the profile's corporate provider (Decision 11, spec 5.3). The sign-in
// URL is announced on stderr before the TUI starts and never again; the
// identity is the email the server bound; an agent with a key (sam) sees the
// TUI's message as a human's.
func TestRunTUIServerProfile(t *testing.T) {
	pinTUI(t, 80, 24)
	var pin atomic.Value
	prev := testTUIOptions
	testTUIOptions = func(o *tui.Options) { prev(o); pin.Store(o.RootThumbprint) }
	t.Cleanup(func() { testTUIOptions = prev })
	ctx := context.Background()
	e := newTestEnv(t)
	hs := startHumanServer(t, e, "lab")

	sam, err := client.Open(ctx, client.Options{Environ: e.Environ, Cwd: e.Home, Profile: "lab", Identity: "sam", PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sam.Close() })

	r := startTUI(t, e, "-profile", "lab")
	driveSendAs(t, r, sam, "eric@corp.example", bus.IdentityHuman, func() string { return "agentmesh tui: sign in at " + hs.lastURL() + "\n" })
	if hs.browser.opened.Load() != 1 {
		t.Errorf("%d browser opens, want 1", hs.browser.opened.Load())
	}
	if got, _ := pin.Load().(string); len(got) != 43 {
		t.Errorf("tui.Options.RootThumbprint = %q, want the pinned root's 43-character thumbprint", got)
	}
	cache := filepath.Join(e.DataDir, "tokens", "lab", "human", "session.json")
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("no human session cache: %v", err)
	}
	assertNoTokenOnStderr(t, e, "lab", r.stderr.String())
	// The next TUI reuses the session: no browser, nothing on stderr.
	r2 := startTUI(t, e, "-profile", "lab")
	driveSendAs(t, r2, sam, "eric@corp.example", bus.IdentityHuman, nil)
	if hs.browser.opened.Load() != 1 {
		t.Errorf("%d browser opens after the second TUI, want 1", hs.browser.opened.Load())
	}
}
