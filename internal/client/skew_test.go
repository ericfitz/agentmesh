package client

import (
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/provenance"
)

var skewT0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func TestClockSkewMidpoint(t *testing.T) {
	// A 400 ms round trip: the server answered at the midpoint plus 90 s.
	sent, received := skewT0, skewT0.Add(400*time.Millisecond)
	server := skewT0.Add(200*time.Millisecond + 90*time.Second).UnixMilli()
	if got := ClockSkew(sent, received, server); got != 90*time.Second {
		t.Errorf("skew = %v, want 90s (the round trip allowed for)", got)
	}
	// A server behind the client gives a negative skew.
	if got := ClockSkew(sent, sent, skewT0.Add(-5*time.Second).UnixMilli()); got != -5*time.Second {
		t.Errorf("skew = %v, want -5s", got)
	}
}

func TestSkewWarning(t *testing.T) {
	L := provenance.Leeway
	for _, c := range []struct {
		name    string
		skew    time.Duration
		warn    bool
		effects string
	}{
		{"in sync", 0, false, ""},
		{"within bounds, client behind", 59 * time.Second, false, ""},
		{"within bounds, client ahead", -59 * time.Second, false, ""},
		{"boundary behind: exactly the leeway is no warning", L, false, ""},
		{"boundary ahead: exactly the leeway is no warning", -L, false, ""},
		{"one millisecond past the leeway, behind", L + time.Millisecond, true, "postdated"},
		{"one millisecond past the leeway, ahead", -L - time.Millisecond, true, "before_session"},
		{"client behind by 5 minutes", 5 * time.Minute, true, "postdated"},
		{"client ahead by 5 minutes", -5 * time.Minute, true, "before_session"},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := skewT0.Add(c.skew).UnixMilli()
			w := SkewWarning(c.skew, server, skewT0.UnixMilli())
			if (w != "") != c.warn {
				t.Fatalf("warning = %q, want warning %v", w, c.warn)
			}
			if !c.warn {
				return
			}
			for _, want := range []string{c.effects, skewT0.UTC().Format(time.RFC3339), skewT0.Add(c.skew).UTC().Format(time.RFC3339), "server's clock", "yours"} {
				if !strings.Contains(w, want) {
					t.Errorf("warning %q lacks %q", w, want)
				}
			}
		})
	}
}
