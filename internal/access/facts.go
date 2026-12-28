package access

import (
	"errors"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// ErrFactsOperation is returned when Facts were built for another operation.
var ErrFactsOperation = errors.New("access: facts were built for another operation")

// ServerFacts builds facts for a server-scoped operation (open, authenticated,
// or administrator rows). It never satisfies channel, session, creation, or
// OAuth-credential rows.
func ServerFacts(op string) Facts {
	return Facts{constructed: true, op: op, server: true}
}

// ChannelFacts builds facts for a channel operation in access-01 order:
// existence (not deleted; inboxes enabled for an inbox; recognized channel
// kind), the scope gate with access-22's inbox exception, visibility
// (access-13), and held permissions (Effective for stored ACLs; channel-07's
// computed ACL for an inbox). ChannelFacts records ch.id so Decide refuses a
// zero object ID, but Decide takes no channel argument to compare against;
// handlers should call DecideChannel instead.
func ChannelFacts(p Principal, op string, ch ChannelView, acl []Entry, subscribed bool, s Settings) Facts {
	denied := Facts{constructed: true, op: op, hasPrincipal: true, principal: stampOf(p), channelID: ch.id}
	if !validPrincipal(p) || ch.id <= 0 || ch.deleted {
		return denied
	}

	var channelScope *int64
	var inboxOfVisible bool
	var isInbox bool

	switch ch.kind {
	case ChannelChat, ChannelTasks, ChannelMemory:
		if ch.owner != nil {
			return denied
		}
		channelScope = ch.scopeID
	case ChannelInbox:
		if !s.inboxes || ch.owner == nil || ch.owner.id <= 0 || ch.owner.retired || !ordinary(ch.owner.kind) {
			return denied
		}
		// access-04: administrators and humans are never scoped.
		if ch.owner.scopeID != nil && (ch.owner.admin || ch.owner.kind == Human) {
			return denied
		}
		// channel-19: an inbox belongs to its owner's scope. Refuse an
		// inconsistent channel scope if one was supplied.
		if ch.scopeID != nil && (ch.owner.scopeID == nil || *ch.scopeID != *ch.owner.scopeID) {
			return denied
		}
		isInbox = true
		channelScope = ch.owner.scopeID
		inboxOfVisible = CanSeeIdentity(p, ch.owner.kind, ch.owner.admin, ch.owner.scopeID)
	default:
		// Refuse unrecognized channel kinds by default.
		return denied
	}

	if OutsideScope(p, op, channelScope, inboxOfVisible) {
		return denied
	}

	var held Permissions
	var vis bool
	if isInbox {
		// channel-07: computed inbox ACL (stored acl argument is ignored).
		if p.identityID == ch.owner.id {
			held |= Read
			vis = true
		}
		if inboxOfVisible {
			held |= Write
			vis = true
		}
		if p.admin {
			held |= Admin
			vis = true
		}
	} else {
		held = Effective(p, acl)
		vis = held != 0
	}

	return Facts{
		constructed:     true,
		op:              op,
		hasPrincipal:    true,
		principal:       stampOf(p),
		channelID:       ch.id,
		inScope:         true,
		visible:         vis,
		hasSubscription: subscribed,
		held:            held,
	}
}

// SessionFacts builds facts for an own-session operation (access-40,
// delivery-06, delivery-07). A live or lapsed session owned by p is allowed so
// the handler checks ownership before session_lapsed; a gone session is allowed
// only for close_session (delivery-07). Unknown states and zero views deny.
//
// For SessionGone, callers must pass a SessionView backed by a stored session
// tombstone row (never a synthetic view fabricated from the request's session
// ID); otherwise close_session would succeed for IDs that never existed while
// answering not_found for another identity's session, leaking session
// existence (access-40). SessionFacts records sess.id so Decide refuses a
// zero object ID, but Decide takes no session argument to compare against;
// handlers should call DecideSession instead.
func SessionFacts(p Principal, op string, sess SessionView) Facts {
	f := Facts{constructed: true, op: op, hasPrincipal: true, principal: stampOf(p), sessionID: sess.id}
	if !validPrincipal(p) || sess.id <= 0 || sess.identityID != p.identityID {
		return f
	}
	switch sess.state {
	case SessionLive, SessionLapsed:
		f.ownSession = true
	case SessionGone:
		if op == "close_session" {
			f.ownSession = true
		}
	default:
		// Refuse unrecognized session states by default.
	}
	return f
}

// CreationFacts builds facts for create_channel (access-16).
func CreationFacts(p Principal, op string, s Settings) Facts {
	if !validPrincipal(p) {
		return Facts{constructed: true, op: op, hasPrincipal: true, principal: stampOf(p)}
	}
	return Facts{
		constructed:     true,
		op:              op,
		hasPrincipal:    true,
		principal:       stampOf(p),
		creationChecked: true,
		creationOpen:    s.channelCreationOpen,
	}
}

// ClientUpdateFacts builds facts for update_client (RFC 7592): allows exactly
// when tok is valid, names target, and target is a live agent.
func ClientUpdateFacts(op string, target IdentityView, tok RegTokenView) Facts {
	ok := tok.valid &&
		tok.identityID > 0 &&
		target.id > 0 &&
		tok.identityID == target.id &&
		target.kind == Agent &&
		!target.retired
	return Facts{constructed: true, op: op, regTokenValid: ok}
}

// RevocationFacts builds facts for revoke_token (identity-26; ADR 0005
// Decision 2): allows exactly when tok was found with a positive identity ID.
// A denial carries no renderable problem.Code; the handler answers 200 and
// changes nothing.
func RevocationFacts(op string, tok ServerTokenView) Facts {
	return Facts{constructed: true, op: op, tokenFound: tok.found && tok.identityID > 0}
}

// DecideChannel runs Decide for a channel operation (get_channel, get_history,
// subscribe, send_message, unsubscribe) in a single call. Passing an unknown
// operation returns ErrNoRow; passing a non-channel operation returns
// ErrFactsOperation.
func DecideChannel(p *Principal, op string, ch ChannelView, acl []Entry, subscribed bool, s Settings) (Decision, error) {
	req, ok := table[op]
	if !ok {
		return Decision{}, ErrNoRow
	}
	switch req {
	case reqSee, reqRead, reqWrite, reqUnsubscribe, reqHumanWrite:
	default:
		return Decision{}, ErrFactsOperation
	}
	if p == nil {
		return Decide(nil, op, Facts{constructed: true, op: op})
	}
	return Decide(p, op, ChannelFacts(*p, op, ch, acl, subscribed, s))
}

// DecideSession runs Decide for an own-session operation (receive, watch,
// touch_session, close_session) in a single call. Passing an unknown operation
// returns ErrNoRow; passing a non-session operation returns ErrFactsOperation.
func DecideSession(p *Principal, op string, sess SessionView) (Decision, error) {
	req, ok := table[op]
	if !ok {
		return Decision{}, ErrNoRow
	}
	if req != reqOwnSession {
		return Decision{}, ErrFactsOperation
	}
	if p == nil {
		return Decide(nil, op, Facts{constructed: true, op: op})
	}
	return Decide(p, op, SessionFacts(*p, op, sess))
}

// FilterChannel decides whether p may name ch in a receive or watch channel
// filter (access-15, delivery-26): the scope gate, then visible or subscribed,
// else not_found.
func FilterChannel(p Principal, ch ChannelView, acl []Entry, subscribed bool, s Settings) Decision {
	d, err := DecideChannel(&p, "unsubscribe", ch, acl, subscribed, s)
	if err != nil {
		return deny(problem.NotFound, "")
	}
	return d
}

// TaskTarget decides whether p may name a task of ch, a list other than the
// request's own, in a task write (task-21, task-22): as a reference target,
// which needs read (the get_task row), or, when blocks is set, as a blocks
// target, which needs write (the update_task row). A channel that is not a
// task list is not_found, and so is every error.
func TaskTarget(p Principal, blocks bool, ch ChannelView, acl []Entry, subscribed bool, s Settings) Decision {
	op := "get_task"
	if blocks {
		op = "update_task"
	}
	d, err := DecideChannel(&p, op, ch, acl, subscribed, s)
	if err != nil || ch.kind != ChannelTasks {
		return deny(problem.NotFound, "")
	}
	return d
}

// MayRead reports whether p may read ch now (access-01, channel-06,
// channel-07, delivery-24): the channel exists, passes the scope gate, is
// visible, and p holds read.
func MayRead(p Principal, ch ChannelView, acl []Entry, s Settings) bool {
	d, err := DecideChannel(&p, "get_history", ch, acl, false, s)
	return err == nil && d.allowed
}
