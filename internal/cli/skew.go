package cli

import (
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/mcpserver"
	"github.com/ericfitz/agentmesh/internal/profile"
)

// now is the command's clock: client.Options.Now (tests only) or time.Now.
func (c *opCmd) now() time.Time {
	if c.o.Now != nil {
		return c.o.Now()
	}
	return time.Now()
}

// measureSkew is the clock skew (server minus client, issue #81) from the
// health document's `now`, measured around the request that fetched it. Only
// a server profile has two clocks, and a document without a time (an older
// server) has nothing to measure: ok is false for both. Diagnostic only.
func measureSkew(c *client.Conn, h bus.Health, sent, received time.Time) (time.Duration, bool) {
	if c.Resolved.Profile.Mode != profile.ModeServer || h.Now <= 0 {
		return 0, false
	}
	return client.ClockSkew(sent, received, h.Now), true
}

// healthDocument is the document `agentmesh health` prints: the tool shape
// plus clock_skew_ms and clock_warning where a skew can be measured.
func healthDocument(c *client.Conn, h bus.Health, sent, received time.Time) any {
	sk, ok := measureSkew(c, h, sent, received)
	if !ok {
		return mcpserver.HealthJSON(h)
	}
	return mcpserver.HealthJSONWithSkew(h, sk.Milliseconds(), client.SkewWarning(sk, h.Now, h.Now-sk.Milliseconds()))
}

// skewLines is the clock skew part of `agentmesh status`: nothing where no
// skew can be measured, else the skew and, above the leeway, the warning.
func skewLines(c *client.Conn, h bus.Health, sent, received time.Time) string {
	sk, ok := measureSkew(c, h, sent, received)
	if !ok {
		return ""
	}
	out := fmt.Sprintf("clock skew: %s (server minus this machine)\n", sk.Round(time.Millisecond))
	if w := client.SkewWarning(sk, h.Now, h.Now-sk.Milliseconds()); w != "" {
		out += "warning: " + w + "\n"
	}
	return out
}
