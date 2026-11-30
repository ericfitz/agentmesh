package client

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

// errNoSessionState aborts the update of a state file that is not this
// layer's: nothing is written.
var errNoSessionState = errors.New("no session state")

func seen(set []sessionstate.Seen, id sessionstate.Seen) bool { return slices.Contains(set, id) }

// idOf is the message's ID for the seen set (Decisions 40, 46): the sequence
// number and signed ts for origin api, the signed channel id and Slack
// timestamp for origin slack. The two kinds never compare equal.
func idOf(p provenance.Payload) sessionstate.Seen {
	if p.Origin.Source == provenance.SourceSlack {
		return sessionstate.Seen{Kind: provenance.SourceSlack, Channel: p.ChannelID, SlackTS: p.Origin.SlackTS}
	}
	return sessionstate.Seen{Kind: provenance.SourceAPI, Seq: p.Seq, TS: p.TS}
}

// timeOf is the message's time for the before-session rule: the Slack time for
// origin slack, ts otherwise. ok is false for a Slack timestamp that does not
// parse, which Verify already refused.
func timeOf(p provenance.Payload) (ms int64, ok bool) {
	switch p.Origin.Source {
	case provenance.SourceSlack:
		return provenance.SlackTime(p.Origin.SlackTS)
	default:
		return p.TS, true
	}
}

type sessionDrop struct {
	i      int
	reason provenance.Reason
}

// applySession is the session rules of section 4.13 for one receive: out is
// the verified answer (verify's result), delivered the answer as the server
// sent it, verified the accepted human messages by index. It returns the
// batch to deliver; an error means nothing may be delivered.
func (b *trustBus) applySession(session, token string, delivered, out []bus.Message, verified map[int]provenance.Verified) ([]bus.Message, error) {
	var result []bus.Message
	var drops []sessionDrop
	nowMs := b.now().UnixMilli()

	// noState: every verified human message is dropped, the rest is delivered.
	noState := func() []bus.Message {
		res := slices.Clone(out)
		// The state file can vanish (fs.ErrNotExist) after rules ran in the update
		// callback and set drops; without this reset the same drops would be
		// appended twice and logged twice in provenance.log.
		drops = nil
		for i := range out {
			if _, ok := verified[i]; ok {
				res[i] = dropped(delivered[i], provenance.NoSessionState)
				drops = append(drops, sessionDrop{i, provenance.NoSessionState})
			}
		}
		return res
	}
	if session == "" {
		result = noState()
	} else {
		_, err := sessionstate.UpdateDelivery(b.dataDir, session, func(f sessionstate.File, d *sessionstate.Delivery) error {
			if f.Profile != b.profile || f.Identity != b.identity || f.OpenedAt <= 0 {
				return errNoSessionState
			}
			result, drops = b.rules(f, d, token, delivered, out, verified, nowMs)
			return nil
		})
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNoSessionState):
			result = noState()
		default:
			return nil, bus.Errorf(bus.CodeUnavailable, true, "the session state file %s could not be updated: %v",
				filepath.Join(sessionstate.Dir(b.dataDir), session+".json"), err)
		}
	}
	for _, d := range drops {
		b.logDrop(delivered[d.i], d.reason)
	}
	return result, nil
}

// rules runs steps 2 to 4 of section 4.13 on d, in place, and returns the
// batch and the drops that are to be reported.
func (b *trustBus) rules(f sessionstate.File, d *sessionstate.Delivery, token string, delivered, out []bus.Message, verified map[int]provenance.Verified, nowMs int64) ([]bus.Message, []sessionDrop) {
	// The batch the session has moved on from is seen (an answer without a
	// token moves nothing).
	if token != "" && d.Pending != nil && d.Pending.Token != token {
		for _, id := range d.Pending.Human {
			if !seen(d.HumanSeen, id) {
				d.HumanSeen = append(d.HumanSeen, id)
			}
		}
		d.Pending = nil
	}
	known := make(map[int64]bool, len(d.Known))
	for _, s := range d.Known {
		known[s] = true
	}
	inBatch := map[sessionstate.Seen]bool{}
	var result []bus.Message
	var drops []sessionDrop
	var humanIDs []sessionstate.Seen
	var taken []int64
	for i, m := range out {
		if m.Dropped != "" {
			result = append(result, m)
			continue
		}
		v, human := verified[i]
		if !human {
			result = append(result, m)
			taken = append(taken, m.Seq)
			known[m.Seq] = true
			continue
		}
		p := v.Payload
		t, ok := timeOf(p)
		reason := provenance.Reason("")
		switch {
		case !ok:
			reason = provenance.Malformed
		case p.TS > nowMs+provenance.Leeway.Milliseconds():
			reason = provenance.Postdated
		}
		if reason == "" {
			if t < f.OpenedAt {
				reason = provenance.BeforeSession
			}
		}
		if reason != "" {
			result = append(result, dropped(delivered[i], reason))
			drops = append(drops, sessionDrop{i, reason})
			continue
		}
		id := idOf(p)
		if seen(d.HumanSeen, id) || inBatch[id] {
			continue // a repeat: no entry, no log line
		}
		inBatch[id] = true
		humanIDs = append(humanIDs, id)
		inCtx := p.ReplyTo == nil || known[*p.ReplyTo]
		m.InContext = &inCtx
		result = append(result, m)
		taken = append(taken, m.Seq)
		known[m.Seq] = true
	}
	if token != "" {
		var human []sessionstate.Seen
		if d.Pending != nil && d.Pending.Token == token {
			human = d.Pending.Human
		}
		for _, id := range humanIDs {
			if !seen(human, id) {
				human = append(human, id)
			}
		}
		d.Pending = &sessionstate.Batch{Token: token, Human: human}
	}
	d.Known = appendKnown(d.Known, taken...)
	return result, drops
}

// appendKnown adds seqs as the newest entries of known, each once; the cap is
// UpdateDelivery's.
func appendKnown(known []int64, seqs ...int64) []int64 {
	if len(seqs) == 0 {
		return known
	}
	add := make(map[int64]bool, len(seqs))
	for _, s := range seqs {
		add[s] = true
	}
	out := make([]int64, 0, len(known)+len(seqs))
	for _, s := range known {
		if !add[s] {
			out = append(out, s)
		}
	}
	for _, s := range seqs {
		if add[s] {
			delete(add, s)
			out = append(out, s)
		}
	}
	return out
}

// Send records the answered seq in the known set of the session it names
// (section 3 item 6); a missing or foreign state file, or a failure to write,
// never fails the send.
func (b *trustBus) Send(ctx context.Context, in bus.SendInput) (bus.SendResult, error) {
	r, err := b.Bus.Send(ctx, in)
	if err != nil || !b.sessionRules || in.Session == "" {
		return r, err
	}
	_, uerr := sessionstate.UpdateDelivery(b.dataDir, in.Session, func(f sessionstate.File, d *sessionstate.Delivery) error {
		if f.Profile != b.profile || f.Identity != b.identity {
			return errNoSessionState
		}
		d.Known = appendKnown(d.Known, r.Seq)
		return nil
	})
	if uerr != nil && !errors.Is(uerr, fs.ErrNotExist) && !errors.Is(uerr, errNoSessionState) {
		appendLog(b.dataDir, "provenance.log", "profile "+b.profile+": recording sent message "+strconv.FormatInt(r.Seq, 10)+" in session "+in.Session+" failed: "+uerr.Error())
	}
	return r, err
}
