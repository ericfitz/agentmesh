package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

func connOf(mode profile.Mode) *client.Conn {
	return &client.Conn{Resolved: client.Resolved{Profile: profile.Profile{Mode: mode}}}
}

// Issue #81: health and status report the skew of a server profile and warn
// strictly above the leeway; a local profile and a document with no time
// report nothing; the document keeps its other members.
func TestHealthAndStatusClockSkew(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	L := provenance.Leeway
	for _, c := range []struct {
		name   string
		mode   profile.Mode
		offset time.Duration // server minus client
		now    int64         // 0: derive from offset
		skew   bool
		warn   string
	}{
		{name: "in sync", mode: profile.ModeServer, offset: 0, skew: true},
		{name: "within bounds", mode: profile.ModeServer, offset: 20 * time.Second, skew: true},
		{name: "client behind by more than the leeway", mode: profile.ModeServer, offset: L + time.Second, skew: true, warn: "postdated"},
		{name: "client ahead by more than the leeway", mode: profile.ModeServer, offset: -L - time.Second, skew: true, warn: "before_session"},
		{name: "boundary: exactly the leeway behind", mode: profile.ModeServer, offset: L, skew: true},
		{name: "boundary: exactly the leeway ahead", mode: profile.ModeServer, offset: -L, skew: true},
		{name: "local profile", mode: profile.ModeLocal, offset: 5 * time.Minute},
		{name: "no server time", mode: profile.ModeServer, now: -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := bus.Health{Status: bus.HealthOK, Tier: bus.TierProbe, Version: "v", Now: t0.Add(c.offset).UnixMilli()}
			if c.now != 0 {
				h.Now = 0
			}
			doc, _ := json.Marshal(healthDocument(connOf(c.mode), h, t0, t0))
			var m map[string]any
			if err := json.Unmarshal(doc, &m); err != nil {
				t.Fatal(err)
			}
			if m["status"] != "ok" || m["tier"] != "probe" {
				t.Errorf("document lost its members: %s", doc)
			}
			_, has := m["clock_skew_ms"]
			if has != c.skew {
				t.Fatalf("clock_skew_ms present = %v, want %v: %s", has, c.skew, doc)
			}
			lines := skewLines(connOf(c.mode), h, t0, t0)
			if !c.skew {
				if _, w := m["clock_warning"]; w || lines != "" {
					t.Errorf("unexpected clock output: %s %q", doc, lines)
				}
				return
			}
			if m["clock_skew_ms"] != float64(c.offset.Milliseconds()) {
				t.Errorf("clock_skew_ms = %v, want %d", m["clock_skew_ms"], c.offset.Milliseconds())
			}
			w, _ := m["clock_warning"].(string)
			if (c.warn == "") != (w == "") || !strings.Contains(w, c.warn) {
				t.Errorf("clock_warning = %q, want substring %q", w, c.warn)
			}
			if !strings.HasPrefix(lines, "clock skew: ") || strings.Contains(lines, "warning: ") != (c.warn != "") {
				t.Errorf("status lines = %q, warn %q", lines, c.warn)
			}
		})
	}
}
