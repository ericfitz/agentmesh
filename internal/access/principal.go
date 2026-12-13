// Package access holds the authenticated caller and the access rules.
//
// The types here are sealed (ADR 0005 Decision 30): their fields are
// unexported, the accessors return values (never a pointer or a slice that
// shares internal state), and only the exported constructors, which the guard
// bans from handler packages, build them. The zero value of every sealed type
// denies.
package access

import "time"

// Kind is an identity's kind.
type Kind string

// The identity kinds.
const (
	Agent  Kind = "agent"
	Human  Kind = "human"
	Server Kind = "server"
)

// Principal is the identity a request was authenticated as. NewPrincipal
// builds one; the zero value is no principal and Decide refuses it.
type Principal struct {
	identityID     int64
	name           string
	kind           Kind
	admin          bool
	scopeID        *int64
	tokenExpiresAt time.Time
}

// NewPrincipal builds the principal of an authenticated caller. Only the
// authentication path and kit's lock step call it (the module-wide test names
// the packages); scopeID is copied.
func NewPrincipal(identityID int64, name string, kind Kind, admin bool, scopeID *int64, tokenExpiresAt time.Time) Principal {
	return Principal{identityID: identityID, name: name, kind: kind, admin: admin, scopeID: copyInt(scopeID), tokenExpiresAt: tokenExpiresAt}
}

// IdentityID is the caller's identity id.
func (p Principal) IdentityID() int64 { return p.identityID }

// Name is the caller's name.
func (p Principal) Name() string { return p.name }

// Kind is the caller's kind.
func (p Principal) Kind() Kind { return p.kind }

// Admin reports an administrator. Handlers never read it: the decision does.
func (p Principal) Admin() bool { return p.admin }

// ScopeID is the caller's scope and whether it has one. Handlers never read
// it: the decision does.
func (p Principal) ScopeID() (id int64, ok bool) { return fromInt(p.scopeID) }

// TokenExpiresAt is when the caller's token ends.
func (p Principal) TokenExpiresAt() time.Time { return p.tokenExpiresAt }

// copyInt copies the pointee, so a sealed value never aliases its caller's.
func copyInt(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func fromInt(p *int64) (int64, bool) {
	if p == nil {
		return 0, false
	}
	return *p, true
}
