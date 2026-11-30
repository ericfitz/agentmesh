package core

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// HumanMessage is what a human append signs: the members of the payload (section 4.4).
type HumanMessage struct {
	Seq, ChannelID                    int64
	Channel, Sender, Session, Display string
	TS                                int64
	Type, Subject, Content            string
	ReplyTo                           *int64
	Metadata                          map[string]string
	Tags                              []string
	Origin                            bus.Origin
}

// Signer signs human messages (section 4.6); nil in local mode. The port keeps
// internal/provenance and internal/pki out of this package: the adapter owns them.
type Signer interface {
	// Sign returns the compact JWS over m and the trust_material row id of the
	// leaf that made it. Its errors are *bus.Error: unavailable and retryable
	// when the process has no usable leaf, when m.TS is outside the leaf's
	// period, or when a Slack timestamp is more than 60 seconds after m.TS; a
	// malformed Slack timestamp is validation (not retryable).
	Sign(ctx context.Context, m HumanMessage) (signed string, leafID int64, err error)
	// Behind says the stored trust number is above the one this process holds.
	// It never blocks; the signer reloads soon.
	Behind()
}

// Signer is the process's signer, nil in local mode.
func (c *Core) Signer() Signer { return c.signer }

// checkOrigin reports whether o is a well-formed origin (the shape of section
// 4.4; the signer's adapter applies the full payload rules).
func checkOrigin(o *bus.Origin) bool {
	if o == nil || o.Email == "" {
		return false
	}
	switch o.Source {
	case "api":
		return o.SlackUser == "" && o.SlackTS == ""
	case "slack":
		return o.SlackUser != "" && o.SlackTS != ""
	}
	return false
}
