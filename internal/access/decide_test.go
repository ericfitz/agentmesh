package access

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

func ptr(v int64) *int64 { return &v }

var (
	agent   = Principal{IdentityID: 10, Name: "a", Kind: Agent}
	human   = Principal{IdentityID: 11, Name: "h", Kind: Human}
	admin   = Principal{IdentityID: 12, Name: "root", Kind: Agent, Admin: true}
	scopedA = Principal{IdentityID: 13, Name: "s", Kind: Agent, ScopeID: ptr(5)}
)

func allowed(t *testing.T, p *Principal, op string, f Facts) {
	t.Helper()
	d, err := Decide(p, op, f)
	if err != nil || !d.Allowed || d.Code != "" || d.Missing != "" {
		t.Errorf("Decide(%s, %+v) = %+v, %v; want allowed", op, f, d, err)
	}
}

func denied(t *testing.T, p *Principal, op string, f Facts, code problem.Code, missing string) {
	t.Helper()
	d, err := Decide(p, op, f)
	if err != nil || d.Allowed || d.Code != code || d.Missing != missing {
		t.Errorf("Decide(%s, %+v) = %+v, %v; want %s missing %q", op, f, d, err, code, missing)
	}
}

func TestRule_access_01(t *testing.T) {
	full := ChannelFacts(agent, "send_message", unscopedChat, everyoneRWACL, false, defaultSet)
	denied(t, nil, "send_message", full, problem.Unauthenticated, "")
	denied(t, &scopedA, "send_message", ChannelFacts(scopedA, "send_message", unscopedChat, everyoneRWACL, false, defaultSet), problem.NotFound, "")
	denied(t, &scopedA, "send_message", ChannelFacts(scopedA, "send_message", unscopedChat, nil, false, defaultSet), problem.NotFound, "")
	denied(t, &agent, "send_message", ChannelFacts(agent, "send_message", unscopedChat, nil, false, defaultSet), problem.NotFound, "")
	denied(t, &agent, "send_message", ChannelFacts(agent, "send_message", unscopedChat, []Entry{{IdentityID: agent.IdentityID, Permissions: Read | Admin | Relay}}, false, defaultSet), problem.Forbidden, "write")
	allowed(t, &agent, "send_message", full)
	denied(t, nil, "send_message", ChannelFacts(scopedA, "send_message", unscopedChat, nil, false, defaultSet), problem.Unauthenticated, "")
	for _, op := range []string{"send_message", "get_history", "subscribe"} {
		denied(t, &agent, op, Facts{}, problem.NotFound, "")
	}
	// Held is validated only at the permission step, and before checking whether
	// the required bit is present.
	badHeld := Facts{
		op:           "get_history",
		hasPrincipal: true,
		principal:    stampOf(agent),
		channelID:    unscopedChat.ID,
		inScope:      true,
		visible:      true,
		held:         0x80,
	}
	denied(t, nil, "get_history", badHeld, problem.Unauthenticated, "")
	badHeldHidden := badHeld
	badHeldHidden.visible = false
	denied(t, &agent, "get_history", badHeldHidden, problem.NotFound, "")
	badHeldOutOfScope := badHeld
	badHeldOutOfScope.inScope = false
	denied(t, &agent, "get_history", badHeldOutOfScope, problem.NotFound, "")
	if d, err := Decide(&agent, "get_history", badHeld); !errors.Is(err, ErrBadPermissions) || d.Allowed {
		t.Errorf("bad Held without required bit: %+v, %v; want ErrBadPermissions", d, err)
	}
}

func TestRule_access_03(t *testing.T) {
	acl := []Entry{
		{IdentityID: 10, Permissions: Read},
		{Group: "everyone", Permissions: Read},
		{Group: "admins", Permissions: Write},
		{Group: "humans", Permissions: Admin},
		{IdentityID: 99, Permissions: Write | Admin},
	}
	cases := []struct {
		name string
		p    Principal
		want Permissions
	}{
		{"named agent", agent, Read},
		{"human", human, Read | Admin},
		{"administrator", admin, Read | Write | Admin},
		{"unnamed agent", scopedA, Read},
		{"scoped admin gets nothing (access-04)", scopedAdmin, 0},
		{"scoped human gets nothing (access-04)", scopedHuman, 0},
		{"zero-id agent gets nothing", Principal{IdentityID: 0, Kind: Agent}, 0},
		{"server", Principal{IdentityID: 10, Kind: Server}, 0},
		{"unknown kind", Principal{IdentityID: 10, Kind: "robot"}, 0},
	}
	for _, c := range cases {
		if got := Effective(c.p, acl); got != c.want {
			t.Errorf("%s: Effective = %04b, want %04b", c.name, got, c.want)
		}
	}
}

// A malformed entry confers nothing at all.
func TestEffective_MalformedEntries(t *testing.T) {
	for _, e := range []Entry{
		{IdentityID: 10, Permissions: Read | 0x10},
		{Group: "everyone", Permissions: Write | 0x80},
		{IdentityID: 10, Group: "everyone", Permissions: Read},
		{Permissions: Write},
		{Group: "visible_to_owner", Permissions: Read},
		{Group: "Everyone", Permissions: Read},
	} {
		if got := Effective(agent, []Entry{e}); got != 0 {
			t.Errorf("Effective(%+v) = %04b, want 0", e, got)
		}
	}
	mixed := []Entry{{IdentityID: 10, Permissions: Read | Write | 0x40}}
	// Malformed entry confers nothing, so the channel is not visible (not_found).
	denied(t, &agent, "get_history", ChannelFacts(agent, "get_history", unscopedChat, mixed, false, defaultSet), problem.NotFound, "")
	// Visible channel with a malformed entry yields forbidden for the missing permission.
	mixedVisible := []Entry{{IdentityID: 10, Permissions: Write}, {IdentityID: 10, Permissions: Read | 0x40}}
	denied(t, &agent, "get_history", ChannelFacts(agent, "get_history", unscopedChat, mixedVisible, false, defaultSet), problem.Forbidden, "read")
	if d, err := Decide(&agent, "get_history", Facts{
		op:           "get_history",
		hasPrincipal: true,
		principal:    stampOf(agent),
		channelID:    unscopedChat.ID,
		inScope:      true,
		visible:      true,
		held:         Read | 0x40,
	}); !errors.Is(err, ErrBadPermissions) || d.Allowed {
		t.Errorf("mixed Held: %+v, %v; want ErrBadPermissions", d, err)
	}
}

// access-50: relay is held only by an agent, through an entry naming it.
func TestRule_access_50(t *testing.T) {
	if got := Effective(agent, []Entry{{IdentityID: 10, Permissions: Relay}}); got != Relay {
		t.Errorf("named agent: %04b, want Relay", got)
	}
	if got := Effective(human, []Entry{{IdentityID: 11, Permissions: Relay | Read}}); got != Read {
		t.Errorf("named human: %04b, want Read only", got)
	}
	for _, g := range []string{"everyone", "admins", "humans"} {
		for _, p := range []Principal{agent, admin, human} {
			if got := Effective(p, []Entry{{Group: g, Permissions: Relay}}); got&Relay != 0 {
				t.Errorf("group %s gives %s relay", g, p.Name)
			}
		}
	}
}

func TestRule_access_11(t *testing.T) {
	if got := Effective(admin, nil); got != Admin {
		t.Errorf("Effective(admin, no entries) = %04b, want Admin only", got)
	}
	if got := Effective(agent, nil); got != 0 {
		t.Errorf("Effective(agent, no entries) = %04b, want 0", got)
	}
}

var channelOps = map[string]string{"get_channel": "", "get_history": "read", "send_message": "write", "subscribe": "read"}

func TestRule_access_13(t *testing.T) {
	for op := range channelOps {
		denied(t, &agent, op, ChannelFacts(agent, op, unscopedChat, nil, false, defaultSet), problem.NotFound, "")
		denied(t, &agent, op, ChannelFacts(agent, op, unscopedChat, nil, true, defaultSet), problem.NotFound, "")
		allowed(t, &agent, op, ChannelFacts(agent, op, unscopedChat, everyoneRWACL, false, defaultSet))
	}
}

func TestRule_access_14(t *testing.T) {
	adminRelay := []Entry{{IdentityID: agent.IdentityID, Permissions: Admin | Relay}}
	for op, missing := range channelOps {
		if missing == "" {
			allowed(t, &agent, op, ChannelFacts(agent, op, unscopedChat, adminRelay, false, defaultSet))
			continue
		}
		denied(t, &agent, op, ChannelFacts(agent, op, unscopedChat, adminRelay, false, defaultSet), problem.Forbidden, missing)
	}
}

func TestRule_access_15(t *testing.T) {
	allowed(t, &agent, "unsubscribe", ChannelFacts(agent, "unsubscribe", unscopedChat, nil, true, defaultSet))
	allowed(t, &agent, "unsubscribe", ChannelFacts(agent, "unsubscribe", unscopedChat, everyoneRACL, false, defaultSet))
	denied(t, &agent, "unsubscribe", ChannelFacts(agent, "unsubscribe", unscopedChat, nil, false, defaultSet), problem.NotFound, "")
	denied(t, &scopedA, "unsubscribe", ChannelFacts(scopedA, "unsubscribe", unscopedChat, everyoneRWACL, true, defaultSet), problem.NotFound, "")
	denied(t, nil, "unsubscribe", ChannelFacts(agent, "unsubscribe", unscopedChat, nil, true, defaultSet), problem.Unauthenticated, "")
}

func TestRule_access_16(t *testing.T) {
	allowed(t, &agent, "create_channel", CreationFacts(agent, "create_channel", defaultSet))
	allowed(t, &human, "create_channel", CreationFacts(human, "create_channel", defaultSet))
	allowed(t, &admin, "create_channel", CreationFacts(admin, "create_channel", adminOnlySet))
	denied(t, &agent, "create_channel", CreationFacts(agent, "create_channel", adminOnlySet), problem.Forbidden, "administrator")
	denied(t, nil, "create_channel", CreationFacts(agent, "create_channel", defaultSet), problem.Unauthenticated, "")
}

func TestRule_access_22(t *testing.T) {
	other := ptr(6)
	if OutsideScope(scopedA, "send_message", nil, true) {
		t.Error("send_message to a visible identity's inbox is outside the scope")
	}
	for _, op := range []string{"get_channel", "get_history", "subscribe", "unsubscribe"} {
		if !OutsideScope(scopedA, op, nil, true) {
			t.Errorf("%s on a visible identity's inbox is not outside the scope", op)
		}
	}
	if !OutsideScope(scopedA, "send_message", nil, false) || !OutsideScope(scopedA, "send_message", other, false) {
		t.Error("send_message to a channel outside the scope that is no visible inbox is not outside the scope")
	}
	if OutsideScope(scopedA, "get_history", ptr(5), false) {
		t.Error("a channel of the agent's own scope is outside its scope")
	}
	if OutsideScope(agent, "get_history", other, false) || OutsideScope(admin, "get_history", nil, false) {
		t.Error("an unscoped caller is gated by scope")
	}
	if !OutsideScope(Principal{Kind: Server}, "get_history", nil, false) {
		t.Error("the server identity passes the scope gate")
	}
	// Through ChannelFacts + Decide: send_message to a human's inbox passes.
	humanInbox := inboxOf(200, humanView)
	allowed(t, &scopedA, "send_message", ChannelFacts(scopedA, "send_message", humanInbox, nil, false, defaultSet))
	for _, op := range []string{"get_channel", "get_history", "subscribe", "unsubscribe"} {
		denied(t, &scopedA, op, ChannelFacts(scopedA, op, humanInbox, nil, false, defaultSet), problem.NotFound, "")
	}
}

func TestRule_access_30(t *testing.T) {
	cases := []struct {
		name        string
		p           Principal
		kind        Kind
		targetAdmin bool
		scope       *int64
		want        bool
	}{
		{"unscoped sees a scoped agent", agent, Agent, false, ptr(6), true},
		{"unscoped sees an unscoped agent", agent, Agent, false, nil, true},
		{"scoped sees a human", scopedA, Human, false, nil, true},
		{"scoped sees an administrator", scopedA, Agent, true, nil, true},
		{"scoped sees its own scope", scopedA, Agent, false, ptr(5), true},
		{"scoped does not see another scope", scopedA, Agent, false, ptr(6), false},
		{"scoped does not see an unscoped agent", scopedA, Agent, false, nil, false},
		{"unknown target kind", agent, "robot", false, nil, false},
		{"unscoped never sees the server", agent, Server, false, nil, false},
		{"administrator never sees the server", admin, Server, true, nil, false},
		{"scoped never sees the server", scopedA, Server, true, ptr(5), false},
		{"server caller", Principal{Kind: Server}, Human, false, nil, false},
		{"unknown caller kind", Principal{Kind: "robot"}, Human, false, nil, false},
	}
	for _, c := range cases {
		if got := CanSeeIdentity(c.p, c.kind, c.targetAdmin, c.scope); got != c.want {
			t.Errorf("%s: CanSeeIdentity = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRule_access_40(t *testing.T) {
	own := SessionView{ID: 1, IdentityID: agent.IdentityID, State: SessionLive}
	other := SessionView{ID: 2, IdentityID: human.IdentityID, State: SessionLive}
	for _, op := range []string{"receive", "watch", "touch_session", "close_session"} {
		denied(t, &agent, op, SessionFacts(agent, op, other), problem.NotFound, "")
		allowed(t, &agent, op, SessionFacts(agent, op, own))
	}
}

var adminOps = []string{"create_enrollment_token", "list_enrollment_tokens", "revoke_enrollment_token",
	"create_identity", "reset_credential", "retire_identity"}

func TestRule_access_42(t *testing.T) {
	for _, op := range adminOps {
		denied(t, &agent, op, ServerFacts(op), problem.Forbidden, "administrator")
		denied(t, &human, op, ServerFacts(op), problem.Forbidden, "administrator")
		allowed(t, &admin, op, ServerFacts(op))
	}
}

func TestDecide_Refusals(t *testing.T) {
	for _, p := range []Principal{{IdentityID: 1, Kind: Server, Admin: true}, {IdentityID: 1, Kind: "robot", Admin: true}} {
		for _, op := range []string{"whoami", "get_liveness", "create_identity"} {
			if d, err := Decide(&p, op, ServerFacts(op)); err == nil || d.Allowed {
				t.Errorf("Decide(%s kind %q) = %+v, %v; want an error", op, p.Kind, d, err)
			}
		}
	}
	if d, err := Decide(&agent, "get_history", Facts{
		op:           "get_history",
		hasPrincipal: true,
		principal:    stampOf(agent),
		channelID:    unscopedChat.ID,
		inScope:      true,
		visible:      true,
		held:         Read | 0x10,
	}); err == nil || d.Allowed {
		t.Errorf("unknown permission bit: %+v, %v; want an error", d, err)
	}
	for _, op := range []string{"get_liveness", "get_info", "issue_token", "register_client",
		"get_authorization_server_metadata"} {
		allowed(t, nil, op, Facts{})
		allowed(t, nil, op, ServerFacts(op))
	}
	// update_client and revoke_token are no longer reqOpen: empty facts deny.
	denied(t, nil, "update_client", Facts{}, problem.Unauthenticated, "")
	if d, err := Decide(nil, "revoke_token", Facts{}); err != nil || d.Allowed {
		t.Errorf("Decide(revoke_token, Facts{}) = %+v, %v; want denied", d, err)
	}
	for _, op := range []string{"whoami", "list_identities", "list_channels", "open_session"} {
		denied(t, nil, op, Facts{}, problem.Unauthenticated, "")
		allowed(t, &agent, op, Facts{})
		allowed(t, &agent, op, ServerFacts(op))
	}
}

var sliceOps = []string{
	"getAuthorizationServerMetadata", "registerClient", "updateClient", "issueToken", "revokeToken",
	"createEnrollmentToken", "listEnrollmentTokens", "revokeEnrollmentToken",
	"createIdentity", "listIdentities", "resetCredential", "retireIdentity", "whoami", "getInfo",
	"createChannel", "listChannels", "getChannel", "sendMessage", "getHistory", "subscribe", "unsubscribe",
	"openSession", "closeSession", "touchSession", "receive", "watch", "getLiveness",
}

func TestTable_CoversSlice(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(sliceOps) != 27 || len(table) != 27 {
		t.Fatalf("%d slice operations and %d rows, want 27 each", len(sliceOps), len(table))
	}
	for _, id := range sliceOps {
		if _, ok := tab.ByID(id); !ok {
			t.Errorf("%s is not an operation of the spec", id)
		}
		if _, ok := table[opmeta.SnakeName(id)]; !ok {
			t.Errorf("%s has no row", opmeta.SnakeName(id))
		}
	}
	for _, op := range []string{"create_task", "", "sendMessage", "set_status"} {
		if d, err := Decide(&admin, op, ServerFacts(op)); !errors.Is(err, ErrNoRow) || d.Allowed {
			t.Errorf("Decide(%q) = %+v, %v; want ErrNoRow", op, d, err)
		}
	}
}
