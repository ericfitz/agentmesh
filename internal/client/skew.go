package client

import (
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/provenance"
)

// Clock skew (issue #38, plan ruling, not Eric's). The server reports its
// clock in the session open answer (`server_time`, Unix milliseconds). The
// client compares it with its own clock to tell the agent why human messages
// may be dropped as postdated or before_session (ADR 0019 Decisions 24 and
// 40). The skew is diagnostic only: nothing here, or anywhere else, shifts a
// time comparison by it, because whoever answers registration could then move
// the client's time checks.

// ClockSkew is the server's clock minus the client's, measured at the midpoint
// of the request: sent is when the client sent the open, received when it got
// the answer, so half the round trip is allowed for. Positive: the client is
// behind the server.
func ClockSkew(sent, received time.Time, serverMs int64) time.Duration {
	mid := sent.UnixMilli() + received.Sub(sent).Milliseconds()/2
	return time.Duration(serverMs-mid) * time.Millisecond
}

// SkewExceedsLeeway reports whether skew is beyond the leeway of the
// signed-message checks. The boundary is strict, as the checks are (a drop
// needs a time more than provenance.Leeway ahead): a skew of exactly 60 s is
// no warning.
func SkewExceedsLeeway(skew time.Duration) bool {
	return skew > provenance.Leeway || skew < -provenance.Leeway
}

// SkewWarning is the warning for a skew above the leeway, naming both clocks
// and the effect, or "" within it.
func SkewWarning(skew time.Duration, serverMs int64, clientMs int64) string {
	if !SkewExceedsLeeway(skew) {
		return ""
	}
	at := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }
	var effect string
	if skew > 0 {
		effect = "your clock is behind the server's, so every human message is dropped as postdated"
	} else {
		effect = "your clock is ahead of the server's, so human messages sent shortly after this session opened are dropped as before_session"
	}
	return fmt.Sprintf("clock skew of %s exceeds the %s leeway: the server's clock reads %s, yours reads %s; %s. Tell your operator to correct the clock; agentmesh never adjusts for it.",
		skew.Round(time.Second), provenance.Leeway, at(serverMs), at(clientMs), effect)
}
