package access

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

var (
	scopedAdmin   = Principal{identityID: 14, name: "bad-admin", kind: Agent, admin: true, scopeID: ptr(5)}
	scopedHuman   = Principal{identityID: 17, name: "bad-human", kind: Human, scopeID: ptr(5)}
	zeroIDAgent   = Principal{identityID: 0, name: "zero", kind: Agent}
	zeroIDAdmin   = Principal{identityID: 0, name: "zero-admin", kind: Agent, admin: true}
	scopedB       = Principal{identityID: 15, name: "s2", kind: Agent, scopeID: ptr(6)}
	defaultSet    = Settings{inboxes: true, channelCreationOpen: true}
	adminOnlySet  = Settings{inboxes: true, channelCreationOpen: false}
	noInboxesSet  = Settings{inboxes: false, channelCreationOpen: true}
	agentView     = IdentityView{id: 10, name: "a", kind: Agent}
	humanView     = IdentityView{id: 11, name: "h", kind: Human}
	adminView     = IdentityView{id: 12, name: "root", kind: Agent, admin: true}
	scopedAView   = IdentityView{id: 13, name: "s", kind: Agent, scopeID: ptr(5)}
	scopedBView   = IdentityView{id: 15, name: "s2", kind: Agent, scopeID: ptr(6)}
	scopedPView   = IdentityView{id: 16, name: "s-peer", kind: Agent, scopeID: ptr(5)}
	retiredView   = IdentityView{id: 20, name: "old", kind: Agent, retired: true}
	serverView    = IdentityView{id: 1, name: "server", kind: Server}
	unscopedChat  = ChannelView{id: 100, name: "general", kind: ChannelChat}
	scoped5Chat   = ChannelView{id: 101, name: "s5/chat", kind: ChannelChat, scopeID: ptr(5)}
	scoped6Chat   = ChannelView{id: 102, name: "s6/chat", kind: ChannelChat, scopeID: ptr(6)}
	everyoneRWACL = []Entry{{group: "everyone", permissions: Read | Write}}
	everyoneRACL  = []Entry{{group: "everyone", permissions: Read}}
	everyoneWACL  = []Entry{{group: "everyone", permissions: Write}}
)

func inboxOf(id int64, owner IdentityView) ChannelView {
	o := owner
	return ChannelView{
		id:      id,
		name:    "dm/" + o.name,
		kind:    ChannelInbox,
		scopeID: o.scopeID,
		owner:   &o,
	}
}

func TestRule_access_01_ZeroFactsDeny(t *testing.T) {
	principals := []struct {
		name string
		p    *Principal
	}{
		{"nil", nil},
		{"agent", &agent},
		{"human", &human},
		{"admin", &admin},
		{"scoped agent", &scopedA},
	}
	badPrincipals := []struct {
		name string
		p    *Principal
	}{
		{"scoped admin", &scopedAdmin},
		{"scoped human", &scopedHuman},
		{"zero-id agent", &zeroIDAgent},
		{"zero-id admin", &zeroIDAdmin},
	}

	for op, req := range table {
		op, req := op, req
		t.Run(op, func(t *testing.T) {
			for _, bp := range badPrincipals {
				if d, err := Decide(bp.p, op, ServerFacts(op)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
					t.Errorf("%s with ServerFacts: got (%+v, %v), want ErrBadPrincipal", bp.name, d, err)
				}
				if d, err := Decide(bp.p, op, Facts{}); !errors.Is(err, ErrBadPrincipal) || d.allowed {
					t.Errorf("%s with Facts{}: got (%+v, %v), want ErrBadPrincipal", bp.name, d, err)
				}
			}

			switch req {
			case reqOpen:
				allowed(t, nil, op, Facts{})
				allowed(t, nil, op, ServerFacts(op))
				allowed(t, &agent, op, Facts{})
				return
			case reqAuthenticated:
				denied(t, nil, op, Facts{}, problem.Unauthenticated, "")
				denied(t, nil, op, ServerFacts(op), problem.Unauthenticated, "")
				allowed(t, &agent, op, Facts{})
				allowed(t, &agent, op, ServerFacts(op))
				return
			}

			for _, tc := range principals {
				d, err := Decide(tc.p, op, Facts{})
				if err != nil || d.allowed {
					t.Errorf("Facts{} with %s: got (%+v, %v), want denied without error", tc.name, d, err)
				}
			}

			for _, tc := range principals {
				if tc.p == &admin && req == reqAdministrator {
					// Positive case: an unscoped administrator with ServerFacts(op)
					// is allowed on every administrator row.
					allowed(t, tc.p, op, ServerFacts(op))
					continue
				}
				d, err := Decide(tc.p, op, ServerFacts(op))
				if err != nil || d.allowed {
					t.Errorf("ServerFacts(%s) with %s: got (%+v, %v), want denied without error", op, tc.name, d, err)
				}
			}
		})
	}
}

func TestRule_access_01_OperationBound(t *testing.T) {
	cases := []struct {
		name    string
		p       *Principal
		op      string
		builtAs string
		facts   Facts
	}{
		{
			name:    "channel facts send to history",
			p:       &agent,
			op:      "get_history",
			builtAs: "send_message",
			facts:   ChannelFacts(agent, "send_message", unscopedChat, everyoneRWACL, false, defaultSet),
		},
		{
			name:    "server facts on another admin op",
			p:       &admin,
			op:      "retire_identity",
			builtAs: "create_identity",
			facts:   ServerFacts("create_identity"),
		},
		{
			name:    "server facts on open op",
			p:       nil,
			op:      "get_liveness",
			builtAs: "get_info",
			facts:   ServerFacts("get_info"),
		},
		{
			name:    "session facts receive to watch",
			p:       &agent,
			op:      "watch",
			builtAs: "receive",
			facts:   SessionFacts(agent, "receive", SessionView{id: 1, identityID: agent.identityID, state: SessionLive}),
		},
		{
			name:    "creation facts on get_channel",
			p:       &agent,
			op:      "get_channel",
			builtAs: "create_channel",
			facts:   CreationFacts(agent, "create_channel", defaultSet),
		},
		{
			name:    "client update facts on revoke_token",
			p:       nil,
			op:      "revoke_token",
			builtAs: "update_client",
			facts:   ClientUpdateFacts("update_client", agentView, RegTokenView{identityID: agentView.id, valid: true}),
		},
		{
			name:    "revocation facts on update_client",
			p:       nil,
			op:      "update_client",
			builtAs: "revoke_token",
			facts:   RevocationFacts("revoke_token", ServerTokenView{identityID: agentView.id, found: true}),
		},
		{
			name:    "empty op in constructor returns ErrFactsOperation",
			p:       &agent,
			op:      "send_message",
			builtAs: "",
			facts:   ChannelFacts(agent, "", unscopedChat, everyoneRWACL, false, defaultSet),
		},
		{
			name:    "empty op in server facts on open row returns ErrFactsOperation",
			p:       nil,
			op:      "get_liveness",
			builtAs: "",
			facts:   ServerFacts(""),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.p, tc.op, tc.facts)
			if !errors.Is(err, ErrFactsOperation) || d.allowed {
				t.Errorf("Decide(%s with %s facts) = (%+v, %v), want ErrFactsOperation", tc.op, tc.builtAs, d, err)
			}
		})
	}
}

func TestRule_access_01_Order(t *testing.T) {
	cases := []struct {
		name    string
		p       *Principal
		op      string
		facts   Facts
		wantOK  bool
		code    problem.Code
		missing string
	}{
		{
			name:  "step 1 auth beats out-of-scope and hidden",
			p:     nil,
			op:    "send_message",
			facts: ChannelFacts(scopedA, "send_message", unscopedChat, nil, false, defaultSet),
			code:  problem.Unauthenticated,
		},
		{
			name:  "step 2 scope gate beats visibility and permission (access-01 step 2)",
			p:     &scopedA,
			op:    "send_message",
			facts: ChannelFacts(scopedA, "send_message", unscopedChat, everyoneRWACL, true, defaultSet),
			code:  problem.NotFound,
		},
		{
			name:  "step 2 scope gate beats missing permission (not_found before forbidden)",
			p:     &scopedA,
			op:    "send_message",
			facts: ChannelFacts(scopedA, "send_message", unscopedChat, everyoneRACL, false, defaultSet),
			code:  problem.NotFound,
		},
		{
			name:  "step 2 scope gate beats subscription on unsubscribe",
			p:     &scopedA,
			op:    "unsubscribe",
			facts: ChannelFacts(scopedA, "unsubscribe", unscopedChat, nil, true, defaultSet),
			code:  problem.NotFound,
		},
		{
			name:  "step 3 visibility denies hidden channel with not_found",
			p:     &agent,
			op:    "send_message",
			facts: ChannelFacts(agent, "send_message", unscopedChat, nil, false, defaultSet),
			code:  problem.NotFound,
		},
		{
			name:    "step 4 visible channel without write is forbidden",
			p:       &agent,
			op:      "send_message",
			facts:   ChannelFacts(agent, "send_message", unscopedChat, everyoneRACL, false, defaultSet),
			code:    problem.Forbidden,
			missing: "write",
		},
		{
			name:    "step 4 visible channel without read is forbidden",
			p:       &agent,
			op:      "get_history",
			facts:   ChannelFacts(agent, "get_history", unscopedChat, everyoneWACL, false, defaultSet),
			code:    problem.Forbidden,
			missing: "read",
		},
		{
			name:    "step 4 admin sees empty-ACL channel but lacks read",
			p:       &admin,
			op:      "get_history",
			facts:   ChannelFacts(admin, "get_history", unscopedChat, nil, false, defaultSet),
			code:    problem.Forbidden,
			missing: "read",
		},
		{
			name:   "all steps pass",
			p:      &scopedA,
			op:     "send_message",
			facts:  ChannelFacts(scopedA, "send_message", scoped5Chat, everyoneRWACL, false, defaultSet),
			wantOK: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantOK {
				allowed(t, tc.p, tc.op, tc.facts)
				return
			}
			denied(t, tc.p, tc.op, tc.facts, tc.code, tc.missing)
		})
	}
}

func TestRule_access_42_ScopeGateOnAdminRows(t *testing.T) {
	for _, op := range adminOps {
		t.Run(op, func(t *testing.T) {
			if d, err := Decide(&scopedAdmin, op, ServerFacts(op)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
				t.Errorf("scoped admin on %s: got (%+v, %v), want ErrBadPrincipal", op, d, err)
			}
			if d, err := Decide(&scopedHuman, op, ServerFacts(op)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
				t.Errorf("scoped human on %s: got (%+v, %v), want ErrBadPrincipal", op, d, err)
			}
			if d, err := Decide(&zeroIDAdmin, op, ServerFacts(op)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
				t.Errorf("zero-id admin on %s: got (%+v, %v), want ErrBadPrincipal", op, d, err)
			}
			allowed(t, &admin, op, ServerFacts(op))
		})
	}
}

func TestRule_channel_07_ComputedInboxACL(t *testing.T) {
	humanInbox := inboxOf(200, humanView)
	adminInbox := inboxOf(201, adminView)
	agentInbox := inboxOf(202, agentView)
	scopedAInbox := inboxOf(203, scopedAView)
	scopedBInbox := inboxOf(204, scopedBView)
	scopedPeerInbox := inboxOf(205, scopedPView)

	cases := []struct {
		name    string
		p       Principal
		op      string
		ch      ChannelView
		acl     []Entry
		s       Settings
		wantOK  bool
		code    problem.Code
		missing string
	}{
		{
			name:   "owner reads own inbox",
			p:      scopedA,
			op:     "get_history",
			ch:     scopedAInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name:   "owner subscribes to own inbox",
			p:      human,
			op:     "subscribe",
			ch:     humanInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name:   "owner writes to own inbox",
			p:      scopedA,
			op:     "send_message",
			ch:     scopedAInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name:   "scoped agent writes to human inbox (access-22)",
			p:      scopedA,
			op:     "send_message",
			ch:     humanInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name:   "scoped agent writes to admin inbox (access-22)",
			p:      scopedA,
			op:     "send_message",
			ch:     adminInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name:   "scoped agent writes to same-scope peer inbox",
			p:      scopedA,
			op:     "send_message",
			ch:     scopedPeerInbox,
			s:      defaultSet,
			wantOK: true,
		},
		{
			name: "scoped agent cannot read human inbox (access-22 send only)",
			p:    scopedA,
			op:   "get_history",
			ch:   humanInbox,
			s:    defaultSet,
			code: problem.NotFound,
		},
		{
			name: "scoped agent cannot get human inbox (access-22 send only)",
			p:    scopedA,
			op:   "get_channel",
			ch:   humanInbox,
			s:    defaultSet,
			code: problem.NotFound,
		},
		{
			name:    "scoped agent sees same-scope peer inbox but cannot read it",
			p:       scopedA,
			op:      "get_history",
			ch:      scopedPeerInbox,
			s:       defaultSet,
			code:    problem.Forbidden,
			missing: "read",
		},
		{
			name: "scoped agent cannot write to unscoped non-admin agent inbox",
			p:    scopedA,
			op:   "send_message",
			ch:   agentInbox,
			s:    defaultSet,
			code: problem.NotFound,
		},
		{
			name: "scoped agent cannot write to other-scope agent inbox",
			p:    scopedA,
			op:   "send_message",
			ch:   scopedBInbox,
			s:    defaultSet,
			code: problem.NotFound,
		},
		{
			name:    "unscoped agent writes but cannot read another agent inbox",
			p:       agent,
			op:      "get_history",
			ch:      scopedAInbox,
			s:       defaultSet,
			code:    problem.Forbidden,
			missing: "read",
		},
		{
			name:    "stored acl argument is ignored for inbox",
			p:       agent,
			op:      "get_history",
			ch:      humanInbox,
			acl:     everyoneRWACL,
			s:       defaultSet,
			code:    problem.Forbidden,
			missing: "read",
		},
		{
			name: "inboxes false hides inbox from owner",
			p:    human,
			op:   "get_history",
			ch:   humanInbox,
			s:    noInboxesSet,
			code: problem.NotFound,
		},
		{
			name: "inboxes false hides inbox from admin",
			p:    admin,
			op:   "get_channel",
			ch:   humanInbox,
			s:    noInboxesSet,
			code: problem.NotFound,
		},
		{
			name: "inboxes false hides inbox from sender",
			p:    scopedA,
			op:   "send_message",
			ch:   humanInbox,
			s:    noInboxesSet,
			code: problem.NotFound,
		},
		{
			name: "retired owner inbox is not_found",
			p:    admin,
			op:   "send_message",
			ch:   inboxOf(206, retiredView),
			s:    defaultSet,
			code: problem.NotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ChannelFacts(tc.p, tc.op, tc.ch, tc.acl, false, tc.s)
			if tc.wantOK {
				allowed(t, &tc.p, tc.op, f)
				return
			}
			denied(t, &tc.p, tc.op, f, tc.code, tc.missing)
		})
	}
}

func TestRule_access_15_FilterChannel(t *testing.T) {
	cases := []struct {
		name       string
		p          Principal
		ch         ChannelView
		acl        []Entry
		subscribed bool
		s          Settings
		wantOK     bool
		wantCode   problem.Code
	}{
		{
			name:       "not visible and not subscribed is not_found",
			p:          agent,
			ch:         unscopedChat,
			acl:        nil,
			subscribed: false,
			s:          defaultSet,
			wantCode:   problem.NotFound,
		},
		{
			name:       "subscribed without read or visibility is allowed by filter",
			p:          agent,
			ch:         unscopedChat,
			acl:        nil,
			subscribed: true,
			s:          defaultSet,
			wantOK:     true,
		},
		{
			name:       "visible without read and not subscribed is allowed by filter",
			p:          agent,
			ch:         unscopedChat,
			acl:        everyoneWACL,
			subscribed: false,
			s:          defaultSet,
			wantOK:     true,
		},
		{
			name:       "outside scope is not_found even when visible and subscribed (access-01 step 2)",
			p:          scopedA,
			ch:         unscopedChat,
			acl:        everyoneRWACL,
			subscribed: true,
			s:          defaultSet,
			wantCode:   problem.NotFound,
		},
		{
			name:       "human inbox outside scoped agent scope is not_found",
			p:          scopedA,
			ch:         inboxOf(200, humanView),
			subscribed: true,
			s:          defaultSet,
			wantCode:   problem.NotFound,
		},
		{
			name:       "deleted channel is not_found even when subscribed",
			p:          agent,
			ch:         ChannelView{id: 100, name: "gone", kind: ChannelChat, deleted: true},
			acl:        everyoneRWACL,
			subscribed: true,
			s:          defaultSet,
			wantCode:   problem.NotFound,
		},
		{
			name:       "inbox with inboxes false is not_found",
			p:          human,
			ch:         inboxOf(200, humanView),
			subscribed: true,
			s:          noInboxesSet,
			wantCode:   problem.NotFound,
		},
		{
			name:       "server principal is refused",
			p:          Principal{identityID: 1, kind: Server},
			ch:         unscopedChat,
			acl:        everyoneRWACL,
			subscribed: true,
			s:          defaultSet,
			wantCode:   problem.NotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := FilterChannel(tc.p, tc.ch, tc.acl, tc.subscribed, tc.s)
			if tc.wantOK {
				if !d.allowed || d.code != "" || d.missing != "" {
					t.Errorf("FilterChannel = %+v, want Allowed", d)
				}
				return
			}
			if d.allowed || d.code != tc.wantCode {
				t.Errorf("FilterChannel = %+v, want denied with %s", d, tc.wantCode)
			}
		})
	}
}

func TestAccess_MayReadIncludesScopeGate(t *testing.T) {
	cases := []struct {
		name string
		p    Principal
		ch   ChannelView
		acl  []Entry
		s    Settings
		want bool
	}{
		{
			name: "channel in own scope with read",
			p:    scopedA,
			ch:   scoped5Chat,
			acl:  everyoneRACL,
			s:    defaultSet,
			want: true,
		},
		{
			name: "channel outside scope does not read even with everyone read (delivery-24)",
			p:    scopedA,
			ch:   unscopedChat,
			acl:  everyoneRWACL,
			s:    defaultSet,
			want: false,
		},
		{
			name: "other scope channel does not read even with explicit entry",
			p:    scopedA,
			ch:   scoped6Chat,
			acl:  []Entry{{identityID: scopedA.identityID, permissions: Read}},
			s:    defaultSet,
			want: false,
		},
		{
			name: "own inbox reads when inboxes enabled",
			p:    scopedA,
			ch:   inboxOf(203, scopedAView),
			s:    defaultSet,
			want: true,
		},
		{
			name: "own inbox does not read when inboxes disabled",
			p:    scopedA,
			ch:   inboxOf(203, scopedAView),
			s:    noInboxesSet,
			want: false,
		},
		{
			name: "deleted channel does not read",
			p:    agent,
			ch:   ChannelView{id: 100, name: "gone", kind: ChannelChat, deleted: true},
			acl:  everyoneRWACL,
			s:    defaultSet,
			want: false,
		},
		{
			name: "admin without explicit read does not read (access-11)",
			p:    admin,
			ch:   unscopedChat,
			acl:  nil,
			s:    defaultSet,
			want: false,
		},
		{
			name: "server principal never reads",
			p:    Principal{identityID: 1, kind: Server, admin: true},
			ch:   unscopedChat,
			acl:  everyoneRWACL,
			s:    defaultSet,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MayRead(tc.p, tc.ch, tc.acl, tc.s); got != tc.want {
				t.Errorf("MayRead = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRule_task_21_TaskTarget(t *testing.T) {
	list := ChannelView{id: 110, name: "plan", kind: ChannelTasks}
	hidden := ChannelView{id: 111, name: "s6/plan", kind: ChannelTasks, scopeID: ptr(6)}
	tests := []struct {
		name    string
		p       Principal
		blocks  bool
		ch      ChannelView
		acl     []Entry
		code    problem.Code // empty: allowed
		missing string
	}{
		{"reference without read", agent, false, list, everyoneWACL, problem.Forbidden, "read"},
		{"reference with read", agent, false, list, everyoneRACL, "", ""},
		{"blocks without write", agent, true, list, everyoneRACL, problem.Forbidden, "write"},
		{"blocks with write", agent, true, list, everyoneWACL, "", ""},
		{"readable chat channel", agent, false, unscopedChat, everyoneRWACL, problem.NotFound, ""},
		{"chat channel without read", agent, false, unscopedChat, everyoneWACL, problem.NotFound, ""},
		{"own inbox", agent, false, inboxOf(112, agentView), nil, problem.NotFound, ""},
		{"list of another scope", scopedA, false, hidden, everyoneRWACL, problem.NotFound, ""},
		{"decision error", zeroIDAgent, false, list, everyoneRWACL, problem.NotFound, ""},
	}
	for _, tt := range tests {
		d := TaskTarget(tt.p, tt.blocks, tt.ch, tt.acl, true, defaultSet)
		if d.Allowed() != (tt.code == "") || d.Code() != tt.code || d.Missing() != tt.missing {
			t.Errorf("%s: got %+v, want code %q missing %q", tt.name, d, tt.code, tt.missing)
		}
	}
}

func TestAccess_ClientUpdateFacts(t *testing.T) {
	cases := []struct {
		name   string
		target IdentityView
		tok    RegTokenView
		wantOK bool
	}{
		{
			name:   "zero views deny",
			target: IdentityView{},
			tok:    RegTokenView{},
		},
		{
			name:   "valid flag with zero identity id denies",
			target: IdentityView{kind: Agent},
			tok:    RegTokenView{valid: true},
		},
		{
			name:   "matching live agent with valid token allows",
			target: agentView,
			tok:    RegTokenView{identityID: agentView.id, valid: true},
			wantOK: true,
		},
		{
			name:   "invalid token denies",
			target: agentView,
			tok:    RegTokenView{identityID: agentView.id, valid: false},
		},
		{
			name:   "token of another identity denies",
			target: agentView,
			tok:    RegTokenView{identityID: scopedAView.id, valid: true},
		},
		{
			name:   "retired target denies",
			target: retiredView,
			tok:    RegTokenView{identityID: retiredView.id, valid: true},
		},
		{
			name:   "human target denies",
			target: humanView,
			tok:    RegTokenView{identityID: humanView.id, valid: true},
		},
		{
			name:   "server target denies",
			target: serverView,
			tok:    RegTokenView{identityID: serverView.id, valid: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ClientUpdateFacts("update_client", tc.target, tc.tok)
			if tc.wantOK {
				allowed(t, nil, "update_client", f)
				return
			}
			denied(t, nil, "update_client", f, problem.Unauthenticated, "")
		})
	}
}

func TestAccess_RevocationFacts(t *testing.T) {
	cases := []struct {
		name   string
		tok    ServerTokenView
		wantOK bool
	}{
		{
			name: "zero view denies",
			tok:  ServerTokenView{},
		},
		{
			name: "not found with identity id denies",
			tok:  ServerTokenView{identityID: agentView.id, found: false},
		},
		{
			name: "found with zero identity id denies",
			tok:  ServerTokenView{identityID: 0, found: true},
		},
		{
			name:   "found token allows",
			tok:    ServerTokenView{identityID: agentView.id, found: true},
			wantOK: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := RevocationFacts("revoke_token", tc.tok)
			if tc.wantOK {
				allowed(t, nil, "revoke_token", f)
				return
			}
			// identity-26: every denial must carry no renderable problem.Code.
			d, err := Decide(nil, "revoke_token", f)
			if err != nil || d != (Decision{}) {
				t.Errorf("Decide(revoke_token) = (%+v, %v), want empty Decision{} without error", d, err)
			}
		})
	}
	// Facts{} and ServerFacts produce the exact same empty Decision{}.
	for _, f := range []Facts{{}, ServerFacts("revoke_token")} {
		d, err := Decide(nil, "revoke_token", f)
		if err != nil || d != (Decision{}) {
			t.Errorf("Decide(revoke_token, %+v) = (%+v, %v), want empty Decision{}", f, d, err)
		}
	}
}

func TestAccess_TableRows(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(sliceOps) != 58 || len(table) != 58 {
		t.Fatalf("%d slice operations and %d table rows, want 58 each", len(sliceOps), len(table))
	}
	seen := make(map[string]bool, len(sliceOps))
	for _, id := range sliceOps {
		if _, ok := tab.ByID(id); !ok {
			t.Errorf("%s is not in the OpenAPI spec", id)
		}
		name := opmeta.SnakeName(id)
		if seen[name] {
			t.Errorf("duplicate operation %s", name)
		}
		seen[name] = true
		if _, ok := table[name]; !ok {
			t.Errorf("operation %s missing from table", name)
		}
	}
	if table["update_client"] != reqRegistrationToken {
		t.Errorf("update_client req = %v, want reqRegistrationToken", table["update_client"])
	}
	if table["revoke_token"] != reqTokenHolder {
		t.Errorf("revoke_token req = %v, want reqTokenHolder", table["revoke_token"])
	}
	if table["update_client"] == reqOpen || table["revoke_token"] == reqOpen {
		t.Error("update_client and revoke_token must not be reqOpen")
	}
}

func TestAccess_SessionFacts(t *testing.T) {
	ownLive := SessionView{id: 7, identityID: agent.identityID, state: SessionLive}
	ownLapsed := SessionView{id: 7, identityID: agent.identityID, state: SessionLapsed}
	ownGone := SessionView{id: 7, identityID: agent.identityID, state: SessionGone}
	ownBadState := SessionView{id: 7, identityID: agent.identityID, state: SessionState(99)}
	otherLive := SessionView{id: 8, identityID: human.identityID, state: SessionLive}
	zeroID := SessionView{id: 0, identityID: agent.identityID, state: SessionLive}

	cases := []struct {
		name   string
		p      Principal
		op     string
		sess   SessionView
		wantOK bool
	}{
		{"live own receive", agent, "receive", ownLive, true},
		{"lapsed own receive allowed for handler lapsed check", agent, "receive", ownLapsed, true},
		{"gone own receive denied", agent, "receive", ownGone, false},
		{"gone own watch denied", agent, "watch", ownGone, false},
		{"gone own touch_session denied", agent, "touch_session", ownGone, false},
		{"gone own close_session allowed (delivery-07)", agent, "close_session", ownGone, true},
		{"unknown state close_session denied", agent, "close_session", ownBadState, false},
		{"other identity close_session denied", agent, "close_session", otherLive, false},
		{"other identity receive denied", agent, "receive", otherLive, false},
		{"zero session view denied", agent, "close_session", SessionView{}, false},
		{"zero session id denied", agent, "receive", zeroID, false},
		{"scoped agent own live session allowed", scopedA, "receive", SessionView{id: 9, identityID: scopedA.identityID, state: SessionLive}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := SessionFacts(tc.p, tc.op, tc.sess)
			if tc.wantOK {
				allowed(t, &tc.p, tc.op, f)
				return
			}
			denied(t, &tc.p, tc.op, f, problem.NotFound, "")
		})
	}
}

func TestAccess_ChannelAndCreationEdgeCases(t *testing.T) {
	t.Run("unrecognized channel kind fails closed", func(t *testing.T) {
		ch := ChannelView{id: 100, name: "bad", kind: ChannelKind("unknown")}
		denied(t, &admin, "get_channel", ChannelFacts(admin, "get_channel", ch, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	})
	t.Run("zero channel id fails closed", func(t *testing.T) {
		ch := ChannelView{name: "general", kind: ChannelChat}
		denied(t, &admin, "get_channel", ChannelFacts(admin, "get_channel", ch, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	})
	t.Run("inbox with nil owner fails closed", func(t *testing.T) {
		ch := ChannelView{id: 200, name: "dm/x", kind: ChannelInbox}
		denied(t, &admin, "get_channel", ChannelFacts(admin, "get_channel", ch, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	})
	t.Run("inbox with server owner fails closed", func(t *testing.T) {
		ch := inboxOf(200, serverView)
		denied(t, &admin, "get_channel", ChannelFacts(admin, "get_channel", ch, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	})
	t.Run("inbox with mismatched scope fails closed", func(t *testing.T) {
		o := scopedAView
		ch := ChannelView{id: 200, name: "dm/s", kind: ChannelInbox, scopeID: ptr(6), owner: &o}
		denied(t, &scopedA, "get_history", ChannelFacts(scopedA, "get_history", ch, nil, false, defaultSet), problem.NotFound, "")
	})
	t.Run("inbox with omitted channel scope uses owner scope", func(t *testing.T) {
		o := scopedAView
		ch := ChannelView{id: 200, name: "dm/s", kind: ChannelInbox, owner: &o}
		allowed(t, &scopedA, "get_history", ChannelFacts(scopedA, "get_history", ch, nil, false, defaultSet))
		denied(t, &scopedB, "send_message", ChannelFacts(scopedB, "send_message", ch, nil, false, defaultSet), problem.NotFound, "")
	})
	t.Run("non-inbox with owner fails closed", func(t *testing.T) {
		o := agentView
		ch := ChannelView{id: 100, name: "general", kind: ChannelChat, owner: &o}
		denied(t, &admin, "get_channel", ChannelFacts(admin, "get_channel", ch, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	})
	t.Run("scoped admin rejected by Decide on creation", func(t *testing.T) {
		if d, err := Decide(&scopedAdmin, "create_channel", CreationFacts(scopedAdmin, "create_channel", adminOnlySet)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
			t.Errorf("scoped admin create_channel: got (%+v, %v), want ErrBadPrincipal", d, err)
		}
	})
	t.Run("zero-id principal rejected on channel and creation facts", func(t *testing.T) {
		if d, err := Decide(&zeroIDAgent, "get_channel", ChannelFacts(zeroIDAgent, "get_channel", unscopedChat, everyoneRWACL, true, defaultSet)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
			t.Errorf("zero-id agent get_channel: got (%+v, %v), want ErrBadPrincipal", d, err)
		}
		if d, err := Decide(&zeroIDAgent, "create_channel", CreationFacts(zeroIDAgent, "create_channel", defaultSet)); !errors.Is(err, ErrBadPrincipal) || d.allowed {
			t.Errorf("zero-id agent create_channel: got (%+v, %v), want ErrBadPrincipal", d, err)
		}
		if got := ChannelFacts(zeroIDAgent, "send_message", unscopedChat, everyoneRWACL, true, defaultSet); got.inScope || got.visible || got.held != 0 {
			t.Errorf("zero-id ChannelFacts granted bits: %+v", got)
		}
	})
	t.Run("principal-bound rows refuse missing hasPrincipal", func(t *testing.T) {
		denied(t, &admin, "create_channel", Facts{constructed: true, op: "create_channel", creationChecked: true, creationOpen: true}, problem.Forbidden, "administrator")
		denied(t, &admin, "receive", Facts{constructed: true, op: "receive", sessionID: 1, ownSession: true}, problem.NotFound, "")
		denied(t, &admin, "send_message", Facts{constructed: true, op: "send_message", channelID: 1, inScope: true, visible: true, held: Write}, problem.NotFound, "")
	})
	t.Run("zero object ID refused on channel and session rows", func(t *testing.T) {
		denied(t, &admin, "send_message", Facts{constructed: true, op: "send_message", hasPrincipal: true, principal: stampOf(admin), channelID: 0, inScope: true, visible: true, held: Write}, problem.NotFound, "")
		denied(t, &admin, "receive", Facts{constructed: true, op: "receive", hasPrincipal: true, principal: stampOf(admin), sessionID: 0, ownSession: true}, problem.NotFound, "")
	})
	t.Run("scoped agent allowed creation when open", func(t *testing.T) {
		allowed(t, &scopedA, "create_channel", CreationFacts(scopedA, "create_channel", defaultSet))
	})
	t.Run("mismatched principal on channel facts fails closed", func(t *testing.T) {
		f := ChannelFacts(admin, "send_message", unscopedChat, everyoneRWACL, false, defaultSet)
		denied(t, &agent, "send_message", f, problem.NotFound, "")
	})
	t.Run("mismatched principal on creation facts fails closed", func(t *testing.T) {
		f := CreationFacts(admin, "create_channel", adminOnlySet)
		denied(t, &agent, "create_channel", f, problem.Forbidden, "administrator")
	})
	t.Run("stale principal with same id but changed scope fails closed", func(t *testing.T) {
		unscopedCopy := Principal{identityID: scopedA.identityID, name: scopedA.name, kind: Agent}
		f := ChannelFacts(unscopedCopy, "send_message", unscopedChat, everyoneRWACL, false, defaultSet)
		denied(t, &scopedA, "send_message", f, problem.NotFound, "")
	})
	t.Run("wrong constructor for matching op fails closed", func(t *testing.T) {
		denied(t, &admin, "create_identity", ClientUpdateFacts("create_identity", agentView, RegTokenView{identityID: agentView.id, valid: true}), problem.Forbidden, "administrator")
		denied(t, &admin, "create_identity", ChannelFacts(admin, "create_identity", unscopedChat, everyoneRWACL, false, defaultSet), problem.Forbidden, "administrator")
		denied(t, &admin, "send_message", SessionFacts(admin, "send_message", SessionView{id: 1, identityID: admin.identityID, state: SessionLive}), problem.NotFound, "")
	})
}

func TestAccess_OneCallHelpers(t *testing.T) {
	chA := ChannelView{id: 301, name: "s5/a", kind: ChannelChat, scopeID: ptr(5)}
	chB := ChannelView{id: 302, name: "s6/b", kind: ChannelChat, scopeID: ptr(6)}
	own := SessionView{id: 11, identityID: agent.identityID, state: SessionLive}
	other := SessionView{id: 12, identityID: human.identityID, state: SessionLive}

	t.Run("DecideChannel evaluates each channel independently", func(t *testing.T) {
		dA, err := DecideChannel(&scopedA, "send_message", chA, everyoneRWACL, false, defaultSet)
		if err != nil || !dA.allowed {
			t.Fatalf("channel A: got (%+v, %v), want Allowed", dA, err)
		}
		dB, err := DecideChannel(&scopedA, "send_message", chB, everyoneRWACL, false, defaultSet)
		if err != nil || dB.allowed || dB.code != problem.NotFound {
			t.Fatalf("channel B: got (%+v, %v), want NotFound", dB, err)
		}
		if fA := ChannelFacts(scopedA, "send_message", chA, everyoneRWACL, false, defaultSet); fA.channelID != chA.id {
			t.Errorf("ChannelFacts channelID = %d, want %d", fA.channelID, chA.id)
		}
	})
	t.Run("DecideChannel nil principal returns unauthenticated", func(t *testing.T) {
		d, err := DecideChannel(nil, "send_message", unscopedChat, everyoneRWACL, false, defaultSet)
		if err != nil || d.allowed || d.code != problem.Unauthenticated {
			t.Errorf("nil principal: got (%+v, %v), want Unauthenticated", d, err)
		}
	})
	t.Run("DecideChannel refuses non-channel and unknown ops", func(t *testing.T) {
		for _, op := range []string{"get_liveness", "whoami", "create_identity", "create_channel", "receive", "update_client", "revoke_token"} {
			if d, err := DecideChannel(&admin, op, unscopedChat, everyoneRWACL, true, defaultSet); !errors.Is(err, ErrFactsOperation) || d.allowed {
				t.Errorf("DecideChannel(%s) = (%+v, %v), want ErrFactsOperation", op, d, err)
			}
		}
		if d, err := DecideChannel(&admin, "no_such_op", unscopedChat, everyoneRWACL, true, defaultSet); !errors.Is(err, ErrNoRow) || d.allowed {
			t.Errorf("DecideChannel(no_such_op) = (%+v, %v), want ErrNoRow", d, err)
		}
	})
	t.Run("DecideSession evaluates each session independently", func(t *testing.T) {
		dOwn, err := DecideSession(&agent, "receive", own)
		if err != nil || !dOwn.allowed {
			t.Fatalf("own session: got (%+v, %v), want Allowed", dOwn, err)
		}
		dOther, err := DecideSession(&agent, "receive", other)
		if err != nil || dOther.allowed || dOther.code != problem.NotFound {
			t.Fatalf("other session: got (%+v, %v), want NotFound", dOther, err)
		}
		dNil, err := DecideSession(nil, "receive", own)
		if err != nil || dNil.allowed || dNil.code != problem.Unauthenticated {
			t.Fatalf("nil principal: got (%+v, %v), want Unauthenticated", dNil, err)
		}
		if fOwn := SessionFacts(agent, "receive", own); fOwn.sessionID != own.id {
			t.Errorf("SessionFacts sessionID = %d, want %d", fOwn.sessionID, own.id)
		}
	})
	t.Run("DecideSession refuses non-session and unknown ops", func(t *testing.T) {
		for _, op := range []string{"get_liveness", "whoami", "create_identity", "create_channel", "send_message", "update_client", "revoke_token"} {
			if d, err := DecideSession(&admin, op, SessionView{id: 1, identityID: admin.identityID, state: SessionLive}); !errors.Is(err, ErrFactsOperation) || d.allowed {
				t.Errorf("DecideSession(%s) = (%+v, %v), want ErrFactsOperation", op, d, err)
			}
		}
		if d, err := DecideSession(&admin, "no_such_op", own); !errors.Is(err, ErrNoRow) || d.allowed {
			t.Errorf("DecideSession(no_such_op) = (%+v, %v), want ErrNoRow", d, err)
		}
	})
}

// TestRule_memory_42_Rows: restore and clear need a human with write; an agent
// that sees the channel is refused as no human, whatever it holds.
func TestRule_memory_42_Rows(t *testing.T) {
	everyone := func(p Permissions) []Entry { return []Entry{{group: "everyone", permissions: p}} }
	for _, op := range []string{"restore_memory", "clear_memory_flag"} {
		for name, c := range map[string]struct {
			p       Principal
			held    Permissions
			code    problem.Code
			missing string
		}{
			"human with write":    {human, Write, "", ""},
			"human without write": {human, Read, problem.Forbidden, "write"},
			"human not seeing":    {human, 0, problem.NotFound, ""},
			"agent with write":    {agent, Read | Write, problem.Forbidden, "human"},
			"agent with read":     {agent, Read, problem.Forbidden, "human"},
			"administrator agent": {admin, Write, problem.Forbidden, "human"},
			"agent not seeing":    {agent, 0, problem.NotFound, ""},
		} {
			d, err := DecideChannel(&c.p, op, unscopedChat, everyone(c.held), false, defaultSet)
			if err != nil || d.allowed != (c.code == "") || d.code != c.code || d.missing != c.missing {
				t.Errorf("%s, %s: (%+v, %v)", op, name, d, err)
			}
		}
	}
}

// TestAccess_ConstructorRowMatrix verifies all 6 constructors x 27 table rows
// x 2 principals (nil and unscoped admin) = 324 cells using each constructor's
// most permissive output, ensuring no wrong constructor can open any row.
func TestAccess_ConstructorRowMatrix(t *testing.T) {
	ownSess := SessionView{id: 77, identityID: admin.identityID, state: SessionLive}
	constructors := []struct {
		name  string
		build func(op string) Facts
		allow func(req requirement, hasPrincipal bool) bool
	}{
		{
			name:  "ServerFacts",
			build: func(op string) Facts { return ServerFacts(op) },
			allow: func(req requirement, hasPrincipal bool) bool {
				return req == reqOpen || (hasPrincipal && (req == reqAuthenticated || req == reqAdministrator))
			},
		},
		{
			name: "ChannelFacts",
			build: func(op string) Facts {
				return ChannelFacts(admin, op, unscopedChat, everyoneRWACL, true, defaultSet)
			},
			allow: func(req requirement, hasPrincipal bool) bool {
				if req == reqOpen {
					return true
				}
				if !hasPrincipal {
					return false
				}
				switch req {
				case reqAuthenticated, reqSee, reqRead, reqWrite, reqAdmin, reqReadOrAdministrator, reqChannelAdministrator, reqUnsubscribe:
					return true
				}
				return false
			},
		},
		{
			name:  "SessionFacts",
			build: func(op string) Facts { return SessionFacts(admin, op, ownSess) },
			allow: func(req requirement, hasPrincipal bool) bool {
				return req == reqOpen || (hasPrincipal && (req == reqAuthenticated || req == reqOwnSession))
			},
		},
		{
			name:  "CreationFacts",
			build: func(op string) Facts { return CreationFacts(admin, op, defaultSet) },
			allow: func(req requirement, hasPrincipal bool) bool {
				return req == reqOpen || (hasPrincipal && (req == reqAuthenticated || req == reqCreation))
			},
		},
		{
			name: "ClientUpdateFacts",
			build: func(op string) Facts {
				return ClientUpdateFacts(op, agentView, RegTokenView{identityID: agentView.id, valid: true})
			},
			allow: func(req requirement, hasPrincipal bool) bool {
				return req == reqOpen || req == reqRegistrationToken || (hasPrincipal && req == reqAuthenticated)
			},
		},
		{
			name: "RevocationFacts",
			build: func(op string) Facts {
				return RevocationFacts(op, ServerTokenView{identityID: agentView.id, found: true})
			},
			allow: func(req requirement, hasPrincipal bool) bool {
				return req == reqOpen || req == reqTokenHolder || (hasPrincipal && req == reqAuthenticated)
			},
		},
	}

	principals := []struct {
		name string
		p    *Principal
	}{
		{"nil", nil},
		{"admin", &admin},
	}

	var cells int
	for _, ctor := range constructors {
		for op, req := range table {
			for _, pr := range principals {
				cells++
				d, err := Decide(pr.p, op, ctor.build(op))
				if err != nil {
					t.Errorf("%s / %s / %s: unexpected error %v", ctor.name, op, pr.name, err)
					continue
				}
				want := ctor.allow(req, pr.p != nil)
				if d.allowed != want {
					t.Errorf("%s / %s / %s: Allowed = %v, want %v (decision %+v)", ctor.name, op, pr.name, d.allowed, want, d)
				}
			}
		}
	}
	if cells != 6*58*2 {
		t.Fatalf("tested %d cells, want %d", cells, 6*58*2)
	}
}
