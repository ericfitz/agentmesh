package bus

// Origin is where a human message came from, read from its verified
// payload (ADR 0019 spec 2 section 4.12). It is made by the client under the
// Bus and never crosses the wire.
type Origin struct {
	Source    string `json:"source"` // "api" or "slack"
	Email     string `json:"email"`
	SlackUser string `json:"slack_user,omitempty"`
	SlackTS   string `json:"slack_ts,omitempty"`
}

// Dropped is one human message a client did not deliver (Decision 45).
type Dropped struct {
	Channel string `json:"channel"`
	Seq     int64  `json:"seq"`
	Reason  string `json:"reason"`
}

// SplitDropped separates the entries that stand in for dropped messages
// (Message.Dropped != "") from the rest, keeping the order of both. Both
// results are non-nil.
func SplitDropped(ms []Message) (kept []Message, dropped []Dropped) {
	kept, dropped = []Message{}, []Dropped{}
	for _, m := range ms {
		if m.Dropped != "" {
			dropped = append(dropped, Dropped{Channel: m.Channel, Seq: m.Seq, Reason: m.Dropped})
			continue
		}
		kept = append(kept, m)
	}
	return kept, dropped
}
