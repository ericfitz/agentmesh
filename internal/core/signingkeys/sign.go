package signingkeys

import (
	"context"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

var _ core.Signer = (*Manager)(nil)

// payloadOf is the one mapper from a core.HumanMessage to the signed payload.
// The kind is the provenance constant, never a store constant (a store kind
// would be a new site of TestAccessRuleSites).
func payloadOf(hm core.HumanMessage) provenance.Payload {
	return provenance.Payload{
		V: provenance.Version, Seq: hm.Seq, ChannelID: hm.ChannelID, Channel: hm.Channel,
		Sender: hm.Sender, SenderKind: provenance.Human, Session: hm.Session, Display: hm.Display,
		TS: hm.TS, Type: hm.Type, Subject: hm.Subject, Content: hm.Content, ReplyTo: hm.ReplyTo,
		Metadata: hm.Metadata, Tags: hm.Tags,
		Origin: provenance.Origin{
			Source: hm.Origin.Source, Email: hm.Origin.Email,
			SlackUser: hm.Origin.SlackUser, SlackTS: hm.Origin.SlackTS,
		},
	}
}

func unavailable(msg string, retryable bool) error {
	return &bus.Error{Code: bus.CodeUnavailable, Message: msg, Retryable: retryable}
}

// Sign signs a human message with the current leaf and returns the compact JWS
// and the trust_material row id of that leaf (section 4.6). It holds mu only to
// copy the current leaf. A stopped manager answers a non-retryable unavailable
// (an operator must act); every other refusal is a retryable unavailable, except
// a payload provenance.Sign refuses for a reason other than the Slack time, which
// is a programming error (internal); a malformed Slack timestamp is validation.
func (m *Manager) Sign(_ context.Context, hm core.HumanMessage) (string, int64, error) {
	now := m.trust.Now()
	m.mu.Lock()
	stopped := m.stopped
	cur := m.cur
	// canSign allows no leeway: a signature is made only inside the leaf's period
	// (spec 1 ruling 13).
	ok := m.canSign(cur, now)
	m.mu.Unlock()
	if stopped != "" {
		return "", 0, unavailable("the server cannot sign: the signing intermediate is stopped ("+stopped+")", false)
	}
	if !ok {
		return "", 0, unavailable("no signing certificate is usable", true)
	}
	if !cur.verified.ValidAt(time.UnixMilli(hm.TS), 0) {
		return "", 0, unavailable("the message time is outside the signing certificate's validity period", true)
	}
	// provenance.Sign is authoritative for every payload rule (Check, CheckOriginTime);
	// the one pre-check here only gives a malformed slack_ts, which comes from
	// outside the process, its proper status instead of internal.
	if hm.Origin.Source == provenance.SourceSlack && !provenance.ValidSlackTS(hm.Origin.SlackTS) {
		return "", 0, core.E(bus.CodeValidation, "the Slack timestamp %q is not ten digits, a dot and six digits", hm.Origin.SlackTS)
	}
	signed, err := provenance.Sign(payloadOf(hm), cur.verified.Leaf, cur.signer)
	if err != nil {
		if errors.Is(err, provenance.ErrOriginTime) {
			return "", 0, unavailable("the Slack timestamp is ahead of this server's clock", true)
		}
		return "", 0, bus.Internal(err)
	}
	return signed, cur.rowID, nil
}

// Behind says the stored trust number is above the one this process holds: the
// next Step reloads before anything else, and Run is woken. It never blocks.
func (m *Manager) Behind() {
	m.mu.Lock()
	m.behind = true
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
