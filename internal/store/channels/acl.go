package channels

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Validate live grantees together under the caller's identity locks. The
// grantee's scope is deliberately irrelevant here (access-20).
func (s *Store) validateACL(ctx context.Context, tx *sql.Tx, acl []access.Entry) error {
	if len(acl) > 100 {
		return ErrACL
	}
	groups := map[string]bool{}
	seen := map[int64]bool{}
	var ids []any
	for _, e := range acl {
		if e.Permissions() == 0 || e.Permissions()&^(access.Read|access.Write|access.Admin) != 0 {
			return ErrACL
		}
		id, g := e.IdentityID(), e.Group()
		switch g {
		case "everyone", "admins", "humans":
			if id != 0 || groups[g] {
				return ErrACL
			}
			groups[g] = true
		case "":
			if id <= 0 || seen[id] {
				return ErrACL
			}
			seen[id] = true
			ids = append(ids, id)
		default:
			return ErrACL
		}
	}
	if len(ids) == 0 {
		return nil
	}
	count := len(ids)
	// Bound statement shapes to two sizes. Repeated ids do not affect IN.
	size := 10
	if count > 10 {
		size = 100
	}
	ph := make([]string, size)
	for i := range ph {
		ph[i] = s.db.Dialect().Placeholder(i + 1)
		if i >= count {
			ids = append(ids, ids[0])
		}
	}
	var live int
	stmt := "SELECT COUNT(*) FROM identities WHERE retired_at IS NULL AND kind IN ('agent','human') AND id IN (" + strings.Join(ph, ",") + ")"
	if err := tx.QueryRowContext(ctx, stmt, ids...).Scan(&live); err != nil {
		return s.db.Describe("channels: validate ACL", err)
	}
	if live != count {
		return ErrACLIdentity
	}
	return nil
}

func (s *Store) insertACL(ctx context.Context, tx *sql.Tx, id int64, entries []access.Entry) error {
	p := s.db.Dialect().Placeholder
	values := " VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ")"
	for _, e := range entries {
		stmt := "INSERT INTO acl_groups (channel_id,group_name,permissions)"
		var key any = e.Group()
		if e.IdentityID() != 0 {
			stmt = "INSERT INTO acl_identities (channel_id,identity_id,permissions)"
			key = e.IdentityID()
		}
		if _, err := tx.ExecContext(ctx, stmt+values, id, key, int64(e.Permissions())); err != nil {
			return s.db.Describe("channels: insert ACL", err)
		}
	}
	return nil
}

// ErrProtected refuses an agent that would take a permission from a protected
// entry (access-19).
var ErrProtected = errors.New("channels: the entry is protected")

// maxACL is the most entries a channel's ACL holds (access-25).
const maxACL = 1000

type grantee struct {
	id    int64
	group string
}

func granteeOf(e access.Entry) grantee { return grantee{e.IdentityID(), e.Group()} }

// ChangeACL sets each named principal's permissions exactly, none deleting its
// entry (access-23), and returns the ACL before and after in access-21 order.
// The caller holds the row locks of p, of every identity named, whose views are
// rows, and of the channel. A retired identity's entry can only be deleted. A refusal is ErrProtected or ErrACL.
func (s *Store) ChangeACL(ctx context.Context, tx *sql.Tx, p access.Principal, id int64, changes []access.Entry, rows map[int64]access.IdentityView) (before, after []access.Entry, err error) {
	before, err = s.ACL(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	held := make(map[grantee]access.Permissions, len(before))
	for _, e := range before {
		held[granteeOf(e)] = e.Permissions()
	}
	var drop, add []access.Entry
	count := len(before)
	seen := map[grantee]bool{}
	for _, e := range changes {
		g := granteeOf(e)
		if seen[g] {
			return nil, nil, ErrACLDuplicate
		}
		seen[g] = true
		have, want := held[g], e.Permissions()
		if have == want {
			continue
		}
		v := rows[g.id]
		if g.group == "" && v.Retired() && want != 0 {
			return nil, nil, ErrACLRetired
		}
		protected := g.group != "" || v.Kind() == access.Human || v.Admin()
		if protected && have&^want != 0 && p.Kind() == access.Agent && !p.Admin() {
			return nil, nil, ErrProtected
		}
		if have != 0 {
			drop = append(drop, e)
			count--
		}
		if want != 0 {
			add = append(add, e)
			count++
		}
	}
	if count > maxACL {
		return nil, nil, ErrACLTooLarge
	}
	if len(drop)+len(add) == 0 {
		return before, before, nil
	}
	ph := s.db.Dialect().Placeholder
	for _, e := range drop {
		stmt, key := "DELETE FROM acl_groups WHERE channel_id = "+ph(1)+" AND group_name = "+ph(2), any(e.Group()) //nolint:gosec // dialect placeholders only
		if e.IdentityID() != 0 {
			stmt, key = "DELETE FROM acl_identities WHERE channel_id = "+ph(1)+" AND identity_id = "+ph(2), e.IdentityID() //nolint:gosec // dialect placeholders only
		}
		if _, err := tx.ExecContext(ctx, stmt, id, key); err != nil {
			return nil, nil, s.db.Describe("channels: delete ACL entry", err)
		}
	}
	if err := s.insertACL(ctx, tx, id, add); err != nil {
		return nil, nil, err
	}
	after, err = s.ACL(ctx, tx, id)
	return before, after, err
}

// ACL returns the stored grants in access-21 order. Inboxes have no rows.
func (s *Store) ACL(ctx context.Context, q dialect.Queryer, channelID int64) ([]access.Entry, error) {
	p := s.db.Dialect().Placeholder
	stmt := "SELECT 0 AS grantee, group_name, permissions, CASE group_name WHEN 'everyone' THEN 1 WHEN 'admins' THEN 2 ELSE 3 END AS ord, NULL AS nm" +
		" FROM acl_groups WHERE channel_id = " + p(1) +
		" UNION ALL SELECT a.identity_id, NULL, a.permissions, 4, i.name FROM acl_identities a JOIN identities i ON i.id = a.identity_id" +
		" WHERE a.channel_id = " + p(2) + " ORDER BY 4,5"
	rows, err := q.QueryContext(ctx, stmt, channelID, channelID)
	if err != nil {
		return nil, s.db.Describe("channels: ACL", err)
	}
	defer func() { _ = rows.Close() }()
	var out []access.Entry
	for rows.Next() {
		var id, ord int64
		var group, nm sql.NullString
		var perms access.Permissions
		if err := rows.Scan(&id, &group, &perms, &ord, &nm); err != nil {
			return nil, s.db.Describe("channels: scan ACL", err)
		}
		out = append(out, access.NewEntry(id, group.String, perms))
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("channels: read ACL", err)
	}
	return out, nil
}
