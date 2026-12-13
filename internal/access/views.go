package access

// IdentityView is an identity as the access layer sees it (Foundation 2 owns
// this type definition; Foundation 3 adds its constructors and logic).
type IdentityView struct {
	ID      int64
	Name    string
	Kind    Kind
	Admin   bool
	ScopeID *int64
	Retired bool
}

// ChannelKind is a channel's kind.
type ChannelKind string

// The channel kinds.
const (
	ChannelChat   ChannelKind = "chat"
	ChannelTasks  ChannelKind = "tasks"
	ChannelMemory ChannelKind = "memory"
	ChannelInbox  ChannelKind = "inbox"
)

// SessionState is a session's state: gone, live or lapsed.
type SessionState int

// The session states. The zero value is SessionGone, so an unset state fails closed.
const (
	SessionGone SessionState = iota
	SessionLive
	SessionLapsed
)

// SessionView is a session as the access layer sees it.
type SessionView struct {
	ID          int64
	IdentityID  int64
	DisplayName string
	State       SessionState
}
