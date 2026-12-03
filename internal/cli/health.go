package cli

import (
	"context"
	"errors"
	"io"
)

// RunHealth implements `agentmesh health`: the server's health document as
// the caller's tier sees it, one JSON document on stdout (the wire member
// names; members above the tier are omitted). Exit 0 for ok and degraded; a
// bus.Error (unavailable among them) is exit 1. On a server profile the
// document also carries clock_skew_ms (the server's clock minus this
// client's, issue #81) and, above the 60 s leeway, clock_warning.
func RunHealth(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	_ = stdin
	cmd := newOpCmd("health", stderr)
	if _, code, ok := cmd.parse(args, 0, 0); !ok {
		return code
	}
	c, code := cmd.connect(ctx, environ)
	if c == nil {
		return code
	}
	defer func() { _ = c.Close() }()

	sent := cmd.now()
	h, err := c.Bus.Health(ctx)
	received := cmd.now()
	if err != nil {
		return fail(stderr, err)
	}
	if err := printJSON(stdout, healthDocument(c, h, sent, received)); err != nil {
		return fail(stderr, errors.New("write: "+err.Error()))
	}
	return 0
}
