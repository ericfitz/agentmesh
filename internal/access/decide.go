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

type principalStamp struct {
	id       int64
	kind     Kind
	admin    bool
	hasScope bool
	scopeID  int64
}

func stampOf(p Principal) principalStamp {
	k := principalStamp{id: p.IdentityID, kind: p.Kind, admin: p.Admin}
	if p.ScopeID != nil {
		k.hasScope = true
		k.scopeID = *p.ScopeID
	}
	return k
}

// Facts are pre-evaluated access facts built by this package's constructors.
// Every field uses allow-polarity ("this check passed"), so Facts{} denies
// every row except open and authenticated rows.
type Facts struct {
	constructed     bool
	op              string
	hasPrincipal    bool
	principal       principalStamp
	channelID       int64
	sessionID       int64
	server          bool
	inScope         bool
	visible         bool
	ownSession      bool
	hasSubscription bool
	creationChecked bool
	creationOpen    bool
	regTokenValid   bool
	tokenFound      bool
	held            Permissions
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
// server identity (identity-08), an unknown kind, a non-positive identity ID,
// or a scoped administrator or human (access-04).
var ErrBadPrincipal = errors.New("access: principal of a kind or shape that never authenticates")

// ErrBadPermissions is returned for held permissions with an undefined bit.
var ErrBadPermissions = errors.New("access: undefined permission bit")

// ordinary reports whether k is a kind that may act as a caller.
func ordinary(k Kind) bool { return k == Agent || k == Human }

// validPrincipal reports whether p is an ordinary caller with a positive ID
// obeying access-04 (administrators and humans are never scoped).
func validPrincipal(p Principal) bool {
	if !ordinary(p.Kind) || p.IdentityID <= 0 {
		return false
	}
	if p.ScopeID != nil && (p.Admin || p.Kind == Human) {
		return false
	}
	return true
}

// Effective is p's permissions on a channel with acl: the union of the
// entries naming p, everyone, admins for an unscoped administrator and humans
// for an unscoped human (access-02, access-03, access-04), plus admin for an
// unscoped administrator (access-11). Relay comes only from an entry naming p,
// and only to an agent (access-50). A malformed entry (an undefined bit, both
// or neither of an identity and a group, an unknown group) confers nothing.
func Effective(p Principal, acl []Entry) Permissions {
	if !validPrincipal(p) {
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
// or in p's scope. The server identity is never visible (identity-08), and
// malformed principals or targets violating access-04 are refused.
func CanSeeIdentity(p Principal, targetKind Kind, targetAdmin bool, targetScope *int64) bool {
	if !validPrincipal(p) || !ordinary(targetKind) {
		return false
	}
	if targetScope != nil && (targetKind == Human || targetAdmin) {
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
// see (access-22). Invalid principals are always outside.
func OutsideScope(p Principal, op string, channelScope *int64, inboxOfVisibleIdentity bool) bool {
	if !validPrincipal(p) {
		return true
	}
	if p.ScopeID == nil || (channelScope != nil && *channelScope == *p.ScopeID) {
		return false
	}
	return op != "send_message" || !inboxOfVisibleIdentity
}

// Decide runs access-01 for op: authentication, the scope gate, visibility,
// then the row's permission. Held is validated only at the permission step.
// An operation with no row is ErrNoRow; an invalid principal (server, unknown
// kind, non-positive ID, or scoped admin/human) is ErrBadPrincipal; facts
// built for another operation are ErrFactsOperation; held permissions with an
// undefined bit are ErrBadPermissions. Errors never allow.
func Decide(p *Principal, op string, f Facts) (Decision, error) {
	req, ok := table[op]
	if !ok {
		return Decision{}, ErrNoRow
	}
	if p != nil && !validPrincipal(*p) {
		return Decision{}, ErrBadPrincipal
	}
	if f.constructed && f.op != op {
		return Decision{}, ErrFactsOperation
	}
	switch req {
	case reqOpen:
		return Decision{Allowed: true}, nil
	case reqRegistrationToken:
		if !f.regTokenValid {
			return deny(problem.Unauthenticated, ""), nil
		}
		return Decision{Allowed: true}, nil
	case reqTokenHolder:
		if !f.tokenFound {
			// identity-26: return no renderable problem.Code so a handler
			// cannot accidentally turn a miss into a 403 or 404 oracle.
			return Decision{}, nil
		}
		return Decision{Allowed: true}, nil
	}
	if p == nil {
		return deny(problem.Unauthenticated, ""), nil
	}
	switch req {
	case reqAuthenticated:
		return Decision{Allowed: true}, nil
	case reqAdministrator:
		return requireAdmin(f.server && p.Admin), nil
	case reqCreation:
		if !f.creationChecked || !f.hasPrincipal || f.principal != stampOf(*p) {
			return deny(problem.Forbidden, "administrator"), nil
		}
		return requireAdmin(f.creationOpen || p.Admin), nil
	case reqOwnSession:
		if !f.hasPrincipal || f.principal != stampOf(*p) || f.sessionID <= 0 {
			return deny(problem.NotFound, ""), nil
		}
		return visible(f.ownSession), nil
	}
	if !f.hasPrincipal || f.principal != stampOf(*p) || f.channelID <= 0 || !f.inScope {
		return deny(problem.NotFound, ""), nil
	}
	switch req {
	case reqUnsubscribe:
		return visible(f.visible || f.hasSubscription), nil
	case reqSee:
		return visible(f.visible), nil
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
	if !f.visible {
		return deny(problem.NotFound, ""), nil
	}
	if f.held&^allPermissions != 0 {
		return Decision{}, ErrBadPermissions
	}
	if f.held&need == 0 {
		return deny(problem.Forbidden, name), nil
	}
	return Decision{Allowed: true}, nil
}
