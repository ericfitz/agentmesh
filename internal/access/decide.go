package access

import (
	"errors"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// Permissions is a set of channel permissions (access-10).
type Permissions uint8

// The channel permissions.
const (
	Read Permissions = 1 << iota
	Write
	Admin
	Relay
)

// Entry is one ACL entry: an identity or a group, and its permissions.
type Entry struct {
	IdentityID  int64
	Group       string
	Permissions Permissions
}

// Facts are what the caller's store lookups found about the target.
type Facts struct {
	OutsideScope, Visible, OwnSession, HasSubscription, ChannelCreationAdminsOnly bool
	Held                                                                          Permissions
}

// Decision is the outcome of Decide.
type Decision struct {
	Allowed bool
	Code    problem.Code
	Missing string
}

// ErrNoRow is returned for an operation the access table has no row for.
var ErrNoRow = errors.New("access: no access table row")

// allPermissions is every defined permission bit.
const allPermissions = Read | Write | Admin | Relay

// ErrBadPrincipal is returned for a principal Decide must never see: the
// server identity (identity-08) or an unknown kind.
var ErrBadPrincipal = errors.New("access: principal of a kind that never authenticates")

// ErrBadPermissions is returned for held permissions with an undefined bit.
var ErrBadPermissions = errors.New("access: undefined permission bit")

// ordinary reports whether p is of a kind that may act as a caller.
func ordinary(k Kind) bool { return k == Agent || k == Human }

// Effective is p's permissions on a channel with acl: the union of the
// entries naming p, everyone, admins for an administrator and humans for a
// human (access-02, access-03), plus admin for an administrator
// (access-11). Relay comes only from an entry naming p, and only to an
// agent (access-50). A malformed entry (an undefined bit, both or neither
// of an identity and a group, an unknown group) confers nothing.
func Effective(p Principal, acl []Entry) Permissions {
	if !ordinary(p.Kind) {
		return 0
	}
	var held Permissions
	for _, e := range acl {
		if e.Permissions&^allPermissions != 0 || (e.IdentityID != 0) == (e.Group != "") {
			continue
		}
		grant := e.Permissions
		var applies bool
		switch e.Group {
		case "":
			applies = e.IdentityID == p.IdentityID
			if p.Kind != Agent {
				grant &^= Relay
			}
		case "everyone":
			applies = true
		case "admins":
			applies = p.Admin
		case "humans":
			applies = p.Kind == Human
		}
		if e.Group != "" {
			grant &^= Relay
		}
		if applies {
			held |= grant
		}
	}
	if p.Admin {
		held |= Admin
	}
	return held
}

// CanSeeIdentity reports whether p may see an identity of targetKind
// (access-30): p is unscoped, or the target is a human, an administrator
// or in p's scope. The server identity is never visible (identity-08).
func CanSeeIdentity(p Principal, targetKind Kind, targetAdmin bool, targetScope *int64) bool {
	if !ordinary(p.Kind) || !ordinary(targetKind) {
		return false
	}
	switch {
	case p.ScopeID == nil, targetKind == Human, targetAdmin:
		return true
	}
	return targetScope != nil && *targetScope == *p.ScopeID
}

// OutsideScope is access-01's scope gate for a channel of channelScope (nil:
// outside every scope, access-35): true for a scoped agent and a channel of
// another scope, except op send_message to the inbox of an identity p may
// see (access-22). The server identity and unknown kinds are always outside.
func OutsideScope(p Principal, op string, channelScope *int64, inboxOfVisibleIdentity bool) bool {
	if !ordinary(p.Kind) {
		return true
	}
	if p.ScopeID == nil || (channelScope != nil && *channelScope == *p.ScopeID) {
		return false
	}
	return op != "send_message" || !inboxOfVisibleIdentity
}

// Decide runs access-01 for op: authentication, the scope gate, visibility,
// then the row's permission. Held is validated only at the permission step. An operation with no row is ErrNoRow; a server
// or unknown-kind principal is ErrBadPrincipal; held permissions with an
// undefined bit are ErrBadPermissions. Errors never allow.
func Decide(p *Principal, op string, f Facts) (Decision, error) {
	req, ok := table[op]
	if !ok {
		return Decision{}, ErrNoRow
	}
	if p != nil && !ordinary(p.Kind) {
		return Decision{}, ErrBadPrincipal
	}
	if req == reqOpen {
		return Decision{Allowed: true}, nil
	}
	if p == nil {
		return deny(problem.Unauthenticated, ""), nil
	}
	if f.OutsideScope {
		return deny(problem.NotFound, ""), nil
	}
	switch req {
	case reqAuthenticated:
		return Decision{Allowed: true}, nil
	case reqAdministrator:
		return requireAdmin(p.Admin), nil
	case reqCreation:
		return requireAdmin(p.Admin || !f.ChannelCreationAdminsOnly), nil
	case reqOwnSession:
		return visible(f.OwnSession), nil
	case reqUnsubscribe:
		return visible(f.Visible || f.HasSubscription), nil
	case reqSee:
		return visible(f.Visible), nil
	case reqRead:
		return permission(f, Read, "read")
	case reqWrite:
		return permission(f, Write, "write")
	}
	return Decision{}, ErrNoRow
}

func deny(c problem.Code, missing string) Decision { return Decision{Code: c, Missing: missing} }

func requireAdmin(ok bool) Decision {
	if !ok {
		return deny(problem.Forbidden, "administrator")
	}
	return Decision{Allowed: true}
}

func visible(ok bool) Decision {
	if !ok {
		return deny(problem.NotFound, "")
	}
	return Decision{Allowed: true}
}

func permission(f Facts, need Permissions, name string) (Decision, error) {
	if !f.Visible {
		return deny(problem.NotFound, ""), nil
	}
	if f.Held&^allPermissions != 0 {
		return Decision{}, ErrBadPermissions
	}
	if f.Held&need == 0 {
		return deny(problem.Forbidden, name), nil
	}
	return Decision{Allowed: true}, nil
}
