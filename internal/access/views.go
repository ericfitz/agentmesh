package access

// IdentityView is an identity as the access layer sees it. The stores build
// it with NewIdentityView; the zero value is no identity.
type IdentityView struct {
	id      int64
	name    string
	kind    Kind
	admin   bool
	scopeID *int64
	retired bool
}

// NewIdentityView builds an identity view; scopeID is copied.
func NewIdentityView(id int64, name string, kind Kind, admin bool, scopeID *int64, retired bool) IdentityView {
	return IdentityView{id: id, name: name, kind: kind, admin: admin, scopeID: copyInt(scopeID), retired: retired}
}

// ID is the identity id.
func (v IdentityView) ID() int64 { return v.id }

// Name is the identity's name.
func (v IdentityView) Name() string { return v.name }

// Kind is the identity's kind.
func (v IdentityView) Kind() Kind { return v.kind }

// Admin reports an administrator.
func (v IdentityView) Admin() bool { return v.admin }

// ScopeID is the identity's scope and whether it has one.
func (v IdentityView) ScopeID() (id int64, ok bool) { return fromInt(v.scopeID) }

// Retired reports a retired identity.
func (v IdentityView) Retired() bool { return v.retired }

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

// SessionView is a session as the access layer sees it. The zero value is no
// session.
type SessionView struct {
	id          int64
	identityID  int64
	displayName string
	state       SessionState
}

// NewSessionView builds a session view.
func NewSessionView(id, identityID int64, displayName string, state SessionState) SessionView {
	return SessionView{id: id, identityID: identityID, displayName: displayName, state: state}
}

// ID is the session id.
func (v SessionView) ID() int64 { return v.id }

// IdentityID is the owning identity's id.
func (v SessionView) IdentityID() int64 { return v.identityID }

// DisplayName is the session's display name.
func (v SessionView) DisplayName() string { return v.displayName }

// State is the session's state.
func (v SessionView) State() SessionState { return v.state }

// ChannelView is a channel as the access layer sees it. The zero value is no
// channel.
type ChannelView struct {
	id      int64
	name    string
	kind    ChannelKind
	scopeID *int64
	owner   *IdentityView // set exactly for an inbox; a private copy
	deleted bool
}

// NewChannelView builds a channel view; scopeID and owner (set exactly for an
// inbox) are copied.
func NewChannelView(id int64, name string, kind ChannelKind, scopeID *int64, owner *IdentityView, deleted bool) ChannelView {
	v := ChannelView{id: id, name: name, kind: kind, scopeID: copyInt(scopeID), deleted: deleted}
	if owner != nil {
		o := NewIdentityView(owner.id, owner.name, owner.kind, owner.admin, owner.scopeID, owner.retired)
		v.owner = &o
	}
	return v
}

// ID is the channel id.
func (v ChannelView) ID() int64 { return v.id }

// Name is the channel's name.
func (v ChannelView) Name() string { return v.name }

// Kind is the channel's kind.
func (v ChannelView) Kind() ChannelKind { return v.kind }

// ScopeID is the channel's scope and whether it has one.
func (v ChannelView) ScopeID() (id int64, ok bool) { return fromInt(v.scopeID) }

// Owner is an inbox's owner, and whether the channel has one.
func (v ChannelView) Owner() (IdentityView, bool) {
	if v.owner == nil {
		return IdentityView{}, false
	}
	return NewIdentityView(v.owner.id, v.owner.name, v.owner.kind, v.owner.admin, v.owner.scopeID, v.owner.retired), true
}

// Deleted reports a deleted channel.
func (v ChannelView) Deleted() bool { return v.deleted }

// Settings holds the server settings that affect access decisions. The zero
// value is the most restrictive: no inboxes, administrators create channels.
type Settings struct {
	inboxes             bool
	channelCreationOpen bool
}

// NewSettings builds the access settings.
func NewSettings(inboxes, channelCreationOpen bool) Settings {
	return Settings{inboxes: inboxes, channelCreationOpen: channelCreationOpen}
}

// Inboxes reports whether inboxes are enabled.
func (s Settings) Inboxes() bool { return s.inboxes }

// ChannelCreationOpen reports whether any caller may create a channel.
func (s Settings) ChannelCreationOpen() bool { return s.channelCreationOpen }

// RegTokenView is a registration access token as looked up; the zero value
// matches nothing.
type RegTokenView struct {
	identityID int64
	valid      bool
}

// NewRegTokenView builds a registration token view.
func NewRegTokenView(identityID int64, valid bool) RegTokenView {
	return RegTokenView{identityID: identityID, valid: valid}
}

// IdentityID is the identity the token names.
func (v RegTokenView) IdentityID() int64 { return v.identityID }

// Valid reports a valid token.
func (v RegTokenView) Valid() bool { return v.valid }

// ServerTokenView is a server token as looked up; the zero value matches
// nothing.
type ServerTokenView struct {
	identityID int64
	found      bool
}

// NewServerTokenView builds a server token view.
func NewServerTokenView(identityID int64, found bool) ServerTokenView {
	return ServerTokenView{identityID: identityID, found: found}
}

// IdentityID is the identity the token belongs to.
func (v ServerTokenView) IdentityID() int64 { return v.identityID }

// Found reports a token that was found.
func (v ServerTokenView) Found() bool { return v.found }
