package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// GetChannel returns a visible live channel (channel-18).
func (h Handlers) GetChannel(ctx context.Context, req api.GetChannelRequestObject) (api.GetChannelResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "get_channel", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	return api.GetChannel200JSONResponse{Body: toChannel(ch)}, nil
}

// ListChannels applies current visibility and filters on every page.
func (h Handlers) ListChannels(ctx context.Context, req api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "list_channels", access.ServerFacts("list_channels"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "No valid token was presented.")
	}
	q := req.Params
	f := channels.ListFilter{Caller: p, Settings: h.d.Settings.Access, ScopeID: q.Scope, Subscribed: q.Subscribed, Limit: 50}
	if q.Limit != nil {
		f.Limit = *q.Limit
	}
	if f.Limit < 1 || f.Limit > 200 {
		return nil, invalid("limit", "must be between 1 and 200")
	}
	if q.Kind != nil {
		kind := access.ChannelKind(*q.Kind)
		if kind != access.ChannelChat && kind != access.ChannelInbox && kind != access.ChannelTasks && kind != access.ChannelMemory {
			return nil, invalid("kind", "must be chat, inbox, tasks or memory")
		}
		f.Kind = &kind
	}
	now, err := h.d.DB.Now(ctx)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if q.Cursor != nil && *q.Cursor != "" {
		pos, err := cursor.Decode(*q.Cursor, now)
		if errors.Is(err, cursor.ErrExpired) {
			return nil, invalid("cursor", "cursor_expired")
		}
		if err != nil || pos.Name == "" {
			return nil, invalid("cursor", "invalid")
		}
		f.After = &pos
	}
	items, more, err := h.s.Channels.List(ctx, h.d.DB.SQL(), f)
	if errors.Is(err, cursor.ErrInvalid) {
		return nil, invalid("cursor", "invalid")
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	out := api.ChannelPage{Items: make([]api.ChannelSummary, len(items))}
	for i, it := range items {
		v := it.View
		out.Items[i] = api.ChannelSummary{Id: v.ID(), Name: v.Name(), Kind: api.ChannelSummaryKind(v.Kind()), Scope: channelScope(v), Subscribed: it.Subscribed}
	}
	if more && len(items) > 0 {
		last := items[len(items)-1].View
		next := cursor.Encode(cursor.Position{Name: last.Name(), ID: last.ID()}, now)
		out.NextCursor = &next
	}
	return api.ListChannels200JSONResponse{Body: out}, nil
}

func invalid(member, reason string) *problem.Error {
	return problem.Validation(problem.MemberError{Member: member, Reason: reason})
}

func aclMember(i int) string { return fmt.Sprintf("acl[%d]", i) }

func unknownGrantee(i int) *problem.Error {
	return problem.New(problem.NotFound, "The identity named by "+aclMember(i)+" was not found.")
}

// Prepare the proposed entries without inferring a default for an empty ACL.
func (h Handlers) prepareACL(ctx context.Context, p access.Principal, input *[]api.AclEntryInput) ([]access.Entry, []int64, error) {
	if input == nil {
		return nil, nil, nil
	}
	if len(*input) > 100 {
		return nil, nil, invalid("acl", "at most 100 entries")
	}
	entries := make([]access.Entry, len(*input))
	var ids []int64
	for i, e := range *input {
		var id int64
		var group string
		if (e.Identity == nil) == (e.Group == nil) {
			return nil, nil, invalid(aclMember(i), "name one identity or group")
		}
		if e.Identity != nil {
			id = *e.Identity
		} else {
			group = string(*e.Group)
		}
		names := make([]string, len(e.Permissions))
		for j, name := range e.Permissions {
			names[j] = string(name)
		}
		entry, err := channels.CreationEntry(id, group, names)
		if err != nil {
			return nil, nil, invalid(aclMember(i), "invalid grant")
		}
		if id != 0 {
			v, err := idrow.View(ctx, h.d.DB.SQL(), h.d.DB.Dialect(), id)
			if errors.Is(err, ports.ErrNotFound) {
				return nil, nil, unknownGrantee(i)
			}
			if err != nil {
				return nil, nil, err
			}
			if !channels.GranteeVisible(p, v) {
				return nil, nil, unknownGrantee(i)
			}
			ids = append(ids, id)
		}
		entries[i] = entry
	}
	return entries, ids, nil
}

func (h Handlers) allowCreate(p access.Principal) error {
	dec, err := access.Decide(&p, "create_channel", access.CreationFacts(p, "create_channel", h.d.Settings.Access))
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return problem.New(dec.Code(), "Administrator access is required.")
	}
	return nil
}

func createFailure(err error) (ports.IdemResult, error) {
	var prob *problem.Error
	switch {
	case errors.Is(err, channels.ErrNameTaken):
		prob = problem.New(problem.Conflict, "The channel name is taken.")
	case errors.Is(err, channels.ErrScopeNotOpen):
		prob = problem.New(problem.Conflict, "The scope is not open.")
	case errors.Is(err, channels.ErrScopeName), errors.Is(err, channels.ErrBadName):
		prob = invalid("name", "invalid channel name or scope")
	case errors.Is(err, channels.ErrACLIdentity):
		// An unavailable grantee is not a malformed ACL. Never store this
		// denial, even if the store is the first to notice it.
		return ports.IdemResult{}, problem.New(problem.NotFound, "The identity named in the ACL was not found.")
	case errors.Is(err, channels.ErrACL):
		prob = invalid("acl", "invalid channel grants")
	default:
		return ports.IdemResult{}, err
	}
	return ports.IdemResult{Problem: prob}, nil
}

// CreateChannel checks the caller both before receipt lookup and under lock.
func (h Handlers) CreateChannel(ctx context.Context, req api.CreateChannelRequestObject) (_ api.CreateChannelResponseObject, err error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "create_channel", access.CreationFacts(p, "create_channel", h.d.Settings.Access))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Administrator access is required.")
	}
	// Every attempt by a caller who may create a channel is audited (log-05).
	// The target is the new channel's id, so a failed attempt has none.
	attempt := kit.BeginAttempt(ctx, h.d.Log, "create_channel")
	defer attempt.Finish(&err)
	header := req.Params.AgentmeshSession
	if req.Body == nil || (req.Body.Kind != "chat" && req.Body.Kind != "tasks" && req.Body.Kind != "memory") {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, invalid("kind", "must be chat, tasks or memory"))
	}
	// Reject a bad header before prepareACL can look up individual grantees.
	// Only the later, locked renewal can authorize a receipt lookup or write.
	if header != nil && req.Body.Acl != nil && slices.ContainsFunc(*req.Body.Acl, func(e api.AclEntryInput) bool { return e.Identity != nil }) {
		if h.d.Sessions == nil {
			return nil, problem.New(problem.Internal, problem.DetailInternal)
		}
		if err := h.d.Sessions.CheckSession(ctx, p.IdentityID(), *header); err != nil {
			return nil, kit.Problem(h.d, err)
		}
		hook.Reach(ctx, "chat.create_channel.after_session_check")
	}
	acl, ids, err := h.prepareACL(ctx, p, req.Body.Acl)
	if err != nil {
		return nil, kit.SessionBeforeError(ctx, h.d, p, header, err)
	}
	creator := p.IdentityID()
	c := ports.NewChannel{Name: req.Body.Name, Kind: access.ChannelKind(req.Body.Kind), CreatorID: &creator, DefaultACL: req.Body.Acl == nil, ACL: acl}
	key, fp := kit.Idem(ctx)
	r := ports.IdemRequest{IdentityID: creator, Operation: "create_channel", Key: key, Fingerprint: fp}
	var value any
	res, replayed, err := h.d.Idem.Run(ctx, r, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		if err := h.allowCreate(p); err != nil {
			return err
		}
		_, err := kit.Session(ctx, h.d, p, header)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		hook.Reach(ctx, "chat.create_channel.before_lock")
		// Lock namespace first, then all identity rows in ascending order.
		if err := channels.LockScopes(ctx, tx, h.d.DB, &p, c.Name); err != nil {
			return ports.IdemResult{}, err
		}
		lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, ids...)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := access.Decide(&lp, "create_channel", access.CreationFacts(lp, "create_channel", h.d.Settings.Access))
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !locked.Allowed() {
			return ports.IdemResult{}, problem.New(locked.Code(), "Administrator access is required.")
		}
		for i, e := range acl {
			if e.IdentityID() == 0 {
				continue
			}
			v := rows[e.IdentityID()]
			if !channels.GranteeVisible(lp, v) {
				return ports.IdemResult{}, unknownGrantee(i)
			}
			if v.Retired() {
				return ports.IdemResult{Problem: invalid(aclMember(i), "identity is retired")}, nil
			}
		}
		id, err := h.s.Channels.CreateChannel(ctx, tx, c)
		if err != nil {
			return createFailure(err)
		}
		// A read failure must roll back the creation. A keyless caller
		// otherwise retries a write that already committed.
		value, err = h.channelBody(ctx, tx, lp, id)
		if err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: http.StatusCreated, ID: id}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if replayed {
		attempt.Skip() // the first attempt was audited
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	attempt.Target(strconv.FormatInt(res.ID, 10))
	if replayed {
		value, err = h.channelBody(ctx, h.d.DB.SQL(), p, res.ID)
		if err != nil {
			return nil, kit.Problem(h.d, err)
		}
	}
	var body api.CreateChannel201JSONResponseBody
	switch v := value.(type) {
	case api.Channel:
		err = body.FromChannel(v)
	case api.ChannelReceipt:
		err = body.FromChannelReceipt(v)
	default:
		err = errors.New("unexpected channel response")
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	return api.CreateChannel201JSONResponse{Body: body}, nil
}
