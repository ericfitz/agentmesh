package channels

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Load reads the inputs of DecideChannel for a live channel. Writers that
// need stable rows must take their locks before loading through the same tx.
func (s *Store) Load(ctx context.Context, q dialect.Queryer, callerID, id int64) (Channel, []access.Entry, bool, error) {
	ch, err := s.Get(ctx, q, id)
	if err != nil {
		return Channel{}, nil, false, err
	}
	acl, err := s.ACL(ctx, q, id)
	if err != nil {
		return Channel{}, nil, false, err
	}
	subscribed, err := s.IsSubscribed(ctx, q, callerID, id)
	if err != nil {
		return Channel{}, nil, false, err
	}
	return ch, acl, subscribed, nil
}

// IsSubscribed reads the subscription flag without interpreting ACLs.
func (s *Store) IsSubscribed(ctx context.Context, q dialect.Queryer, callerID, id int64) (bool, error) {
	p := s.db.Dialect().Placeholder
	var subscribed int
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), callerID, id).Scan(&subscribed); err != nil {
		return false, s.db.Describe("channels: load subscription", err)
	}
	return subscribed != 0, nil
}

// CreationEntry converts a single proposed grant into an ACL entry. The
// store still validates the whole ACL and grantee liveness under lock.
func CreationEntry(id int64, group string, names []string) (access.Entry, error) {
	if len(names) == 0 {
		return access.Entry{}, ErrACL
	}
	return ChangeEntry(id, group, names)
}

// permissionNames are the grants a request may name, in the order a response
// lists them. relay is not one until relayed sends exist (access-50).
var permissionNames = []struct {
	name string
	bit  access.Permissions
}{{"read", access.Read}, {"write", access.Write}, {"admin", access.Admin}}

// PermissionNames is an entry's permissions as a response names them.
func PermissionNames(e access.Entry) []string {
	var out []string
	for _, n := range permissionNames {
		if e.Permissions()&n.bit != 0 {
			out = append(out, n.name)
		}
	}
	return out
}

// ChangeEntry is CreationEntry for ChangeACL, where no names deletes the
// entry (access-23).
func ChangeEntry(id int64, group string, names []string) (access.Entry, error) {
	if id < 0 || (id == 0) == (group == "") {
		return access.Entry{}, ErrACL
	}
	if group != "" && group != "everyone" && group != "admins" && group != "humans" {
		return access.Entry{}, ErrACL
	}
	var perms access.Permissions
	for _, name := range names {
		var bit access.Permissions
		for _, n := range permissionNames {
			if n.name == name {
				bit = n.bit
			}
		}
		if bit == 0 || perms&bit != 0 {
			return access.Entry{}, ErrACL
		}
		perms |= bit
	}
	return access.NewEntry(id, group, perms), nil
}

// GranteeVisible applies access-20 to the named identity independently of
// whether the new channel will be inside that identity's scope.
func GranteeVisible(p access.Principal, v access.IdentityView) bool {
	var scope *int64
	if id, ok := v.ScopeID(); ok {
		scope = &id
	}
	return access.CanSeeIdentity(p, v.Kind(), v.Admin(), scope)
}
