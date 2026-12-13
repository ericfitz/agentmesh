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

// ChannelView is a channel as the access layer sees it.
type ChannelView struct {
	ID      int64
	Name    string
	Kind    ChannelKind
	ScopeID *int64
	Owner   *IdentityView // set exactly for an inbox
	Deleted bool
}

// Settings holds the server settings that affect access decisions.
type Settings struct {
	Inboxes             bool
	ChannelCreationOpen bool
}

// RegTokenView is a registration access token as looked up; the zero value
// matches nothing.
type RegTokenView struct {
	IdentityID int64
	Valid      bool
}

// ServerTokenView is a server token as looked up; the zero value matches
// nothing.
type ServerTokenView struct {
	IdentityID int64
	Found      bool
}
