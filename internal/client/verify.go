package client

import (
	"context"
	"encoding/base64"
	"maps"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

// dropped is the one place a failed human message becomes a drop: the entry
// that stands in for it carries the delivered channel name, the seq and the
// reason, and nothing else the server said.
func dropped(m bus.Message, reason provenance.Reason) bus.Message {
	return bus.Message{Seq: m.Seq, Channel: m.Channel, Dropped: string(reason)}
}

// messageOf is the one mapper on the client side: a verified message is its
// signed payload, plus the three notes the delivery adds (matched_tags,
// memory_id, revision) and the rename mark. Nothing else of the delivery
// survives; in particular neither signed nor certificate.
func messageOf(v provenance.Verified, delivered bus.Message) bus.Message {
	p := v.Payload
	m := bus.Message{
		Seq:        p.Seq,
		Channel:    p.Channel,
		Sender:     p.Sender,
		SenderKind: bus.IdentityHuman,
		Session:    p.Session,
		Display:    p.Display,
		CreatedAt:  p.TS,
		Type:       p.Type,
		Subject:    p.Subject,
		Content:    p.Content,
		Tags:       slices.Clone(p.Tags),
		ChannelID:  p.ChannelID,
		Origin: &bus.Origin{
			Source: p.Origin.Source, Email: p.Origin.Email, SlackUser: p.Origin.SlackUser, SlackTS: p.Origin.SlackTS,
		},
		MatchedTags: delivered.MatchedTags,
		MemoryID:    delivered.MemoryID,
		Revision:    delivered.Revision,
		Renamed:     delivered.Channel != p.Channel,

		DeliveredChannel: delivered.Channel,
	}
	if p.ReplyTo != nil {
		r := *p.ReplyTo
		m.ReplyTo = &r
	}
	if p.Metadata != nil {
		m.Metadata = maps.Clone(p.Metadata)
	}
	return m
}

func joinWarnings(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// verify checks every human message of one answer (Decisions 33, 40, 44, 45)
// and returns the answer's messages in order, each verified message replaced by
// messageOf and each failure by its drop entry. warn is the line of a CRL a
// lag-clearing discover call had refused. A sender kind other than agent or
// human is a drop as malformed. The trust store is read once, and again only
// after the one discover call a lagging failure causes. verified holds the
// accepted human messages by index. An error is a trust
// directory that cannot be read: nothing is delivered then, so the batch comes
// again.
func (b *trustBus) verify(ctx context.Context, ms []bus.Message) (out []bus.Message, verified map[int]provenance.Verified, warn string, err error) {
	out = slices.Clone(ms)
	reasons := map[int]provenance.Reason{}
	var pending []int
	for i, m := range ms {
		switch m.SenderKind {
		case bus.IdentityAgent:
			// An agent's message carries no blob to a consumer (Plan ruling 7).
			out[i].Signed, out[i].Certificate = "", ""
		case bus.IdentityHuman:
			pending = append(pending, i)
		default:
			reasons[i] = provenance.Malformed
		}
	}
	if len(pending) == 0 && len(reasons) == 0 {
		return out, nil, "", nil
	}
	verified = map[int]provenance.Verified{}
	if len(pending) > 0 {
		verified, warn, err = b.verifyHumans(ctx, ms, pending, reasons)
		if err != nil {
			return nil, nil, "", err
		}
	}
	for i := range ms {
		if v, ok := verified[i]; ok {
			out[i] = messageOf(v, ms[i])
		} else if r, ok := reasons[i]; ok {
			out[i] = dropped(ms[i], r)
			b.logDrop(ms[i], r)
		}
	}
	b.keepLeaves(verified)
	return out, verified, warn, nil
}

// verifyHumans runs provenance.Verify for the messages at pending, filling
// reasons for the failures and returning the accepted ones.
func (b *trustBus) verifyHumans(ctx context.Context, ms []bus.Message, pending []int, reasons map[int]provenance.Reason) (map[int]provenance.Verified, string, error) {
	mat, pinned, err := b.store.Material()
	if err != nil {
		return nil, "", err
	}
	if !pinned {
		for _, i := range pending {
			reasons[i] = provenance.UntrustedChain
		}
		return nil, "", nil
	}
	var supplied [][]byte
	for _, m := range ms {
		if m.Certificate == "" {
			continue
		}
		if der, err := base64.StdEncoding.DecodeString(m.Certificate); err == nil {
			supplied = append(supplied, der)
		}
	}
	verified := map[int]provenance.Verified{}
	run := func(indexes []int) (lagging []int) {
		t := provenance.Trust{
			Root: mat.Pin.Root, Installation: mat.Pin.Installation,
			Intermediates: mat.Intermediates, Revoked: mat.Revoked, Leaf: mat.Leaf,
		}
		for _, i := range indexes {
			d := provenance.Delivered{Signed: ms[i].Signed, Seq: ms[i].Seq, ChannelID: ms[i].ChannelID}
			v, reason := provenance.Verify(d, supplied, t)
			if reason == "" {
				verified[i] = v
				delete(reasons, i)
				continue
			}
			reasons[i] = reason
			if provenance.Lag(reason) {
				lagging = append(lagging, i)
			}
		}
		return lagging
	}
	lagging := run(pending)
	var warn string
	if len(lagging) > 0 && b.discover != nil {
		_, w, err := b.discoverAndStore(ctx)
		if err != nil {
			b.logTrustFailure(err)
			return verified, "", nil
		}
		warn = w
		if mat, pinned, err = b.store.Material(); err != nil {
			return nil, "", err
		} else if !pinned {
			return verified, warn, nil
		}
		run(lagging)
	}
	return verified, warn, nil
}

// logTrustFailure records a discover call a lagging message caused that failed.
func (b *trustBus) logTrustFailure(err error) {
	line := "profile " + b.profile + ": a message needed newer trust and the discover call failed: " + strings.TrimSpace(err.Error())
	appendTrustLog(b.dataDir, line)
}

// keepLeaves adds each leaf that verified to the store's cache. It runs only
// for messages Verify accepted; a write failure is a log line, not a drop.
func (b *trustBus) keepLeaves(verified map[int]provenance.Verified) {
	seen := map[string]bool{}
	for _, v := range verified {
		if seen[v.Thumbprint] {
			continue
		}
		seen[v.Thumbprint] = true
		if err := b.store.KeepLeaf(v.Leaf); err != nil {
			appendTrustLog(b.dataDir, "profile "+b.profile+": keeping leaf "+v.Thumbprint+" failed: "+err.Error())
		}
	}
}

func (b *trustBus) History(ctx context.Context, in bus.HistoryInput) ([]bus.Message, error) {
	ms, err := b.Bus.History(ctx, in)
	if err != nil || len(ms) == 0 {
		return ms, err
	}
	out, _, _, err := b.verify(ctx, ms)
	return out, err
}

func (b *trustBus) Search(ctx context.Context, in bus.SearchInput) (bus.SearchResult, error) {
	r, err := b.Bus.Search(ctx, in)
	if err != nil || len(r.Hits) == 0 {
		return r, err
	}
	ms := make([]bus.Message, len(r.Hits))
	for i, h := range r.Hits {
		ms[i] = h.Message
	}
	out, _, _, err := b.verify(ctx, ms)
	if err != nil {
		return bus.SearchResult{}, err
	}
	hits := make([]bus.SearchHit, len(r.Hits))
	for i, h := range r.Hits {
		hits[i] = bus.SearchHit{Message: out[i], Score: h.Score}
		if out[i].Dropped != "" {
			hits[i].Score = 0
		}
	}
	r.Hits = hits
	return r, nil
}
