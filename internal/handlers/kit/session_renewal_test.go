package kit_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// These CreateChannel tests live in kit_test because they construct a
// principal, session view and settings. TestModule_ConstructorsOnlyInAllowedPackages
// permits those access constructors here and forbids them in chat tests.

// Stop at the first possible receipt lookup. This exercises the same
// authorization callback on the replay and mutation paths.
type renewalProbe struct {
	checks, resolving int
	preflight         error
	refusal           error
	lookedUp          bool
}

func (p *renewalProbe) CheckSession(context.Context, int64, string) error {
	p.checks++
	return p.preflight
}
func (p *renewalProbe) ResolveSession(context.Context, int64, string) (access.SessionView, error) {
	p.resolving++
	return access.NewSessionView(1, 7, "test", access.SessionLive), p.refusal
}
func (p *renewalProbe) Run(ctx context.Context, _ ports.IdemRequest, authorize func(context.Context) error, _ func(context.Context, *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) {
	if err := authorize(ctx); err != nil {
		return ports.IdemResult{}, false, err
	}
	p.lookedUp = true
	return ports.IdemResult{}, false, ports.ErrNotFound
}

func TestCreateChannel_SessionRenewedOnce(t *testing.T) {
	ctx := access.WithPrincipal(t.Context(), access.NewPrincipal(7, "", access.Agent, true, nil, time.Time{}))
	session := "1"
	valid := &api.CreateChannelRequest{Kind: "chat", Name: "general/test"}
	for _, tc := range []struct {
		name     string
		header   *string
		body     *api.CreateChannelRequest
		refusal  error
		renewals int
		lookup   bool
		want     problem.Code
	}{
		{"named", &session, valid, nil, 1, true, problem.NotFound},
		{"unnamed", nil, valid, nil, 0, true, problem.NotFound},
		{"lapsed", &session, valid, ports.ErrSessionLapsed, 1, false, problem.SessionLapsed},
		{"live but invalid body", &session, nil, nil, 1, false, problem.ValidationFailed},
		{"lapsed before invalid body", &session, nil, ports.ErrSessionLapsed, 1, false, problem.SessionLapsed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &renewalProbe{refusal: tc.refusal}
			h := chat.New(kit.Deps{Sessions: p, Idem: p, Settings: kit.Settings{Access: access.NewSettings(true, true)}}, chat.Stores{})
			_, err := h.CreateChannel(ctx, api.CreateChannelRequestObject{Params: api.CreateChannelParams{AgentmeshSession: tc.header}, Body: tc.body})
			if e, ok := errors.AsType[*problem.Error](err); !ok || e.Code != tc.want {
				t.Fatalf("error=%v, want %s", err, tc.want)
			}
			if p.resolving != tc.renewals || p.lookedUp != tc.lookup {
				t.Fatalf("renewals=%d lookup=%v, want %d %v", p.resolving, p.lookedUp, tc.renewals, tc.lookup)
			}
		})
	}
}

func TestCreateChannel_SessionBeforeGrantReads(t *testing.T) {
	ctx := access.WithPrincipal(t.Context(), access.NewPrincipal(7, "", access.Agent, true, nil, time.Time{}))
	sid := "1"
	id := int64(9)
	group := api.AclEntryInputGroup("everyone")
	read := []api.AclEntryInputPermissions{"read"}
	for _, tc := range []struct {
		name          string
		entry         api.AclEntryInput
		check, renew  error
		want          problem.Code
		checks, calls int
	}{
		{"foreign", api.AclEntryInput{Identity: &id, Permissions: read}, ports.ErrSessionNotFound, nil, problem.NotFound, 1, 0},
		{"lapsed", api.AclEntryInput{Identity: &id, Permissions: read}, ports.ErrSessionLapsed, nil, problem.SessionLapsed, 1, 0},
		{"group only", api.AclEntryInput{Group: &group, Permissions: read}, nil, ports.ErrSessionNotFound, problem.NotFound, 0, 1},
		{"invalid grant", api.AclEntryInput{}, nil, nil, problem.ValidationFailed, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &renewalProbe{preflight: tc.check, refusal: tc.renew}
			h := chat.New(kit.Deps{Sessions: p, Idem: p, Settings: kit.Settings{Access: access.NewSettings(true, true)}}, chat.Stores{})
			// An identity grant needs a database. The invalid session must
			// short-circuit before the first identity lookup.
			body := &api.CreateChannelRequest{Kind: "chat", Name: "general/test", Acl: &[]api.AclEntryInput{tc.entry}}
			_, err := h.CreateChannel(ctx, api.CreateChannelRequestObject{Params: api.CreateChannelParams{AgentmeshSession: &sid}, Body: body})
			if e, ok := errors.AsType[*problem.Error](err); !ok || e.Code != tc.want {
				t.Fatalf("error=%v, want %s", err, tc.want)
			}
			if p.checks != tc.checks || p.resolving != tc.calls || p.lookedUp {
				t.Fatalf("checks=%d renewals=%d lookup=%v", p.checks, p.resolving, p.lookedUp)
			}
		})
	}
}
