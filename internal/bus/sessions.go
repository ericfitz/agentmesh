package bus

import (
	"context"
	"time"
)

// OpenSessionInput opens a session, or resumes one when ResumeToken is set
// (Decisions 18, 79). Cursors are positions offered by a client that kept
// them (Decision 44).
type OpenSessionInput struct {
	Hint        string
	ResumeToken string
	Cursors     []OfferedCursor
	// TrustNumber is the trust number the client holds (ADR 0019 section
	// 4.9); nil when it holds none. The core refuses a value outside 0 to
	// rules.MaxTrustNumber. A local Bus ignores it.
	TrustNumber *int64
}

// OfferedCursor is a position a client offers on open.
type OfferedCursor struct {
	Channel string
	Seq     int64
}

// RejectedCursor says why an offered cursor was not adopted. Reason is
// "before_retention", "ahead", "unreadable" or "unsubscribed" (Decision 44).
type RejectedCursor struct{ Channel, Reason string }

// PendingChannel counts the messages waiting on one subscribed channel.
type PendingChannel struct {
	Channel string
	Pending int64
}

// Session is the result of Open (Decisions 15, 39, 40, 44): the session id,
// the display name, the resume token (returned by every resume while the row
// is retained), whether an existing session was resumed, the offered cursors
// that were rejected and the pending counts. Sessions are scoped by id, so
// one identity may drive several.
type Session struct {
	ID              string
	Identity        string
	DisplayName     string
	ResumeToken     string
	Resumed         bool
	RejectedCursors []RejectedCursor
	Pending         []PendingChannel
	// ServerTime is the server's clock when it answered, Unix milliseconds
	// (issue #38; diagnostic only). 0 means not reported.
	ServerTime int64
	// TrustNumber is the server's trust number, and Trust the bundle when the
	// client's number was absent or differed (ADR 0019 section 4.9). Both are
	// nil from a local Bus.
	TrustNumber *int64
	Trust       *TrustBundle
}

// CloseSessionInput closes a session, freeing its display name.
type CloseSessionInput struct{ Session, IdempotencyKey string }

// ReceiveInput reads the next batch for a session. Ack acknowledges the
// previous batch token.
type ReceiveInput struct {
	Session    string
	Ack        string
	Count      int
	Channels   []string
	IncludeOwn bool
	// TrustNumber is as OpenSessionInput.TrustNumber.
	TrustNumber *int64
}

// ReceiveResult is one delivery batch (Decision 16): the messages, the batch
// token to ack, whether the batch was redelivered, whether the Ack was
// ignored, retention gaps, a server notice and an instruction.
type ReceiveResult struct {
	Messages    []Message
	Batch       string
	Redelivered bool
	AckIgnored  bool
	Gaps        []Gap
	Notice      string
	Instruction string
	// TrustNumber and Trust are as Session's.
	TrustNumber *int64
	Trust       *TrustBundle
	// Dropped lists every drop of this answer but a repeat; made by the client.
	Dropped []Dropped
	// TrustWarning is a refused CRL, for the agent to pass on; made by the client.
	TrustWarning string
}

// MaxWatchTimeout is the longest timeout one Watch call accepts; the server
// refuses a longer one with validation. A caller that waits longer re-arms
// the watch in a loop. core.WatchSecondsCeiling is this value in seconds.
const MaxWatchTimeout = 240 * time.Second

// WatchInput arms the wake primitive for a session. A Timeout above
// MaxWatchTimeout is refused with validation, a negative one likewise; one
// above the configured watch_max_seconds and within MaxWatchTimeout is
// clamped to the configured value.
type WatchInput struct {
	Session    string
	After      int64
	Timeout    time.Duration
	IncludeOwn bool
	// TrustNumber is as OpenSessionInput.TrustNumber: the watch wakes at once
	// when the server's number differs from it (ADR 0019 section 4.9).
	TrustNumber *int64
}

// WatchResult is the outcome of a watch (Decision 42). Woke false means the
// wait timed out.
type WatchResult struct {
	Woke     bool
	Seq      int64
	Count    int
	Channels []string
	// TrustNumber is the server's trust number; nil from a local Bus.
	TrustNumber *int64
}

// PeekInput asks for a session's pending counts without reading them.
// IncludeOwn is as WatchInput.IncludeOwn (default false).
type PeekInput struct {
	Session    string
	IncludeOwn bool
}

// PeekChannel is the pending count of one channel.
type PeekChannel struct {
	Channel string
	Count   int
}

// PeekResult is the read-only pending count above the watch floor: Count is
// the sum, Channels the non-zero counts sorted by channel name.
type PeekResult struct {
	Count    int
	Channels []PeekChannel
}

// SessionInfo describes one live session.
type SessionInfo struct {
	ID          string
	Identity    string
	DisplayName string
	OpenedAt    int64
}

// IdentityInfo describes an identity and its live sessions.
type IdentityInfo struct {
	Name     string
	Kind     IdentityKind
	Admin    bool
	Sessions []SessionInfo
	// Status is the identity's latest status, nil when it has none. It sits on
	// the identity, not on each session: the status is keyed per identity
	// (open note: agent-status 15).
	Status *AgentStatus
}

// Sessions is the session, delivery and discovery seam.
type Sessions interface {
	Open(ctx context.Context, in OpenSessionInput) (Session, error)
	Close(ctx context.Context, in CloseSessionInput) error
	Receive(ctx context.Context, in ReceiveInput) (ReceiveResult, error)
	Watch(ctx context.Context, in WatchInput) (WatchResult, error)
	// Peek counts what a Watch with After 0 would wake on, per channel,
	// writing nothing (no lease renewal). It answers session_lapsed,
	// session_closed and not_found as Receive does, not_found also for a
	// session that is not the caller's.
	Peek(ctx context.Context, in PeekInput) (PeekResult, error)
	// Identities lists identities with a live session (v1 discover).
	Identities(ctx context.Context) ([]IdentityInfo, error)
	// SetAgentStatus sets the caller's status from one of its live sessions
	// (issue #10). Only an agent sets a status, and only its own.
	SetAgentStatus(ctx context.Context, in SetAgentStatusInput) (AgentStatus, error)
	// AgentStatuses lists every visible identity with a stored status, by
	// identity.
	AgentStatuses(ctx context.Context) ([]AgentStatusEntry, error)
	// AgentStatusHistory lists one identity's stored statuses, oldest first,
	// at most the configured history count.
	AgentStatusHistory(ctx context.Context, identity string) ([]AgentStatus, error)
}
