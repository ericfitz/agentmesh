// Package bootstrap applies a parsed bootstrap YAML file in one database
// transaction under the bootstrap lock row (identity-61 to identity-68,
// access-33, ADR 0005 Decision 17). It never queries the channels table
// directly, using ports.ChannelCreator for all channel operations.
package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/bootstrapfile"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	kindScope       = "scope"
	kindIdentity    = "identity"
	kindChannel     = "channel"
	kindEnrollToken = "enroll_token"

	credKindSecret = "client_secret_basic" //nolint:gosec // OAuth 2.0 auth method name, not a credential
	credKindKeys   = "private_key_jwt"     //nolint:gosec // OAuth 2.0 auth method name, not a credential

	// bootstrapLockWait bounds how long a starting replica waits on the
	// database-wide bootstrap lock row while another replica applies the
	// bootstrap file (a first apply over a remote database can exceed
	// store.LockWait's 5s request-handler bound).
	bootstrapLockWait = 60 * time.Second
)

// Store applies bootstrap files through the identities store and the
// ChannelCreator seam.
type Store struct {
	db  *store.DB
	ids *identities.Store
	ch  ports.ChannelCreator
}

// NewStore returns a bootstrap Store backed by db, ids, and ch.
func NewStore(db *store.DB, ids *identities.Store, ch ports.ChannelCreator) *Store {
	return &Store{db: db, ids: ids, ch: ch}
}

// Result summarizes what one Apply call did.
type Result struct {
	Created   []string // e.g. "scope pai", "identity orchestrator", "channel ops"
	Readded   []string // admins references added again to an identity bound earlier
	Skipped   []string // admins references whose identity is retired
	Unchanged int
}

type channelBinding struct {
	EntryName string
	ObjectID  int64
	LiveName  string
	Found     bool
}

// Apply runs the whole file in one transaction under the bootstrap lock row.
// Every conflict or invalid entry returns *bootstrapfile.EntryError and rolls
// the whole transaction back.
func (s *Store) Apply(ctx context.Context, f bootstrapfile.File) (Result, error) {
	if err := validateFile(f); err != nil {
		return Result{}, err
	}
	var res Result
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		res = Result{}
		return s.applyTx(ctx, tx, f, &res)
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

func entryErr(entry, reason string) error {
	return &bootstrapfile.EntryError{Entry: entry, Reason: reason}
}

// validateFile enforces structural and cross-entry invariants before opening a
// transaction, so both bootstrapfile.Load output and Go-constructed File values
// fail fast with *bootstrapfile.EntryError.
func validateFile(f bootstrapfile.File) error {
	seenScopes := make(map[string]struct{}, len(f.Scopes))
	for _, sc := range f.Scopes {
		if !name.Valid(sc) {
			return entryErr("scopes["+sc+"]", "invalid or reserved scope name")
		}
		if _, dup := seenScopes[sc]; dup {
			return entryErr("scopes["+sc+"]", "duplicate scope name")
		}
		seenScopes[sc] = struct{}{}
	}

	declaredIDs := make(map[string]bootstrapfile.Identity, len(f.Identities))
	seenSecrets := make(map[string]string, len(f.Identities))
	for _, id := range f.Identities {
		if !name.Valid(id.Name) {
			return entryErr("identities["+id.Name+"]", "invalid or reserved identity name")
		}
		if _, dup := declaredIDs[id.Name]; dup {
			return entryErr("identities["+id.Name+"]", "duplicate identity name")
		}
		if !id.Secret.IsZero() && len(id.Keys) > 0 {
			return entryErr("identities["+id.Name+"]", "cannot set both secret_file and jwks")
		}
		if !id.Secret.IsZero() {
			h := credential.Hash(id.Secret.Reveal())
			if prev, dup := seenSecrets[h]; dup {
				return entryErr("identities["+id.Name+"]", fmt.Sprintf("duplicate secret value (already used by identities[%s])", prev))
			}
			seenSecrets[h] = id.Name
		}
		declaredIDs[id.Name] = id
	}

	seenAdmins := make(map[string]struct{}, len(f.Admins))
	for _, a := range f.Admins {
		if _, dup := seenAdmins[a]; dup {
			return entryErr("admins["+a+"]", "duplicate administrator reference")
		}
		ident, ok := declaredIDs[a]
		if !ok {
			return entryErr("admins["+a+"]", "identity was not created by the bootstrap file")
		}
		if ident.Scope != "" {
			return entryErr("admins["+a+"]", "scoped identity cannot be an administrator")
		}
		seenAdmins[a] = struct{}{}
	}

	seenTokenLabels := make(map[string]struct{}, len(f.Tokens))
	seenTokenHashes := make(map[string]string, len(f.Tokens))
	for _, tok := range f.Tokens {
		if tok.Label == "" || !name.ValidComponent(tok.Label) {
			return entryErr("enrollment_tokens["+tok.Label+"]", "invalid token label")
		}
		if _, dup := seenTokenLabels[tok.Label]; dup {
			return entryErr("enrollment_tokens["+tok.Label+"]", "duplicate token label")
		}
		if tok.Value.IsZero() {
			return entryErr("enrollment_tokens["+tok.Label+"]", "token_file value is empty")
		}
		if tok.IdentityName != "" && !name.Valid(tok.IdentityName) {
			return entryErr("enrollment_tokens["+tok.Label+"]", "invalid or reserved identity_name")
		}
		h := credential.Hash(tok.Value.Reveal())
		if prev, dup := seenTokenHashes[h]; dup {
			return entryErr("enrollment_tokens["+tok.Label+"]", fmt.Sprintf("duplicate token value (already used by enrollment_tokens[%s])", prev))
		}
		seenTokenLabels[tok.Label] = struct{}{}
		seenTokenHashes[h] = tok.Label
	}

	seenChannels := make(map[string]struct{}, len(f.Channels))
	for _, ch := range f.Channels {
		if ch.Name == "" || ch.Name == "general" {
			return entryErr("channels["+ch.Name+"]", "invalid or reserved channel name")
		}
		if _, dup := seenChannels[ch.Name]; dup {
			return entryErr("channels["+ch.Name+"]", "duplicate channel name")
		}
		if !ch.DefaultACL {
			for _, e := range ch.ACL {
				if !e.Group {
					if _, ok := declaredIDs[e.Principal]; !ok {
						return entryErr("channels["+ch.Name+"]", fmt.Sprintf("ACL principal %q is not a group or declared identity", e.Principal))
					}
				}
			}
		}
		seenChannels[ch.Name] = struct{}{}
	}
	return nil
}

func (s *Store) applyTx(ctx context.Context, tx *sql.Tx, f bootstrapfile.File, res *Result) error {
	d := s.db.Dialect()

	// 1. Acquire database-wide lock rows first (global lock order: lock_rows -> scopes -> identities).
	if err := locks.Acquire(ctx, tx, d, "bootstrap", bootstrapLockWait); err != nil {
		return err
	}
	if len(f.Admins) > 0 || len(f.Tokens) > 0 {
		if err := s.ids.LockForIssue(ctx, tx, bootstrapLockWait); err != nil {
			return err
		}
	}

	// 2. Pre-lock every existing scope that any section of the file may touch, in ascending id order.
	if err := s.prelockScopes(ctx, tx, f); err != nil {
		return err
	}

	// 3. Apply scopes.
	scopeIDByName, err := s.applyScopes(ctx, tx, f, res)
	if err != nil {
		return err
	}

	// 4. Apply identities.
	boundIDByName, createdNow, err := s.applyIdentities(ctx, tx, f, scopeIDByName, res)
	if err != nil {
		return err
	}

	// 5. Lock all identities named by admins references or channel ACLs in ascending id order.
	lockedViews, err := s.lockReferencedIdentities(ctx, tx, f, boundIDByName)
	if err != nil {
		return err
	}

	// 6. Apply admins references (ADR 0005 Decision 17).
	if err := s.applyAdmins(ctx, tx, f.Admins, boundIDByName, createdNow, lockedViews, res); err != nil {
		return err
	}

	// 7. Apply enrollment tokens.
	if err := s.applyTokens(ctx, tx, f.Tokens, scopeIDByName, res); err != nil {
		return err
	}

	// 8. Apply channels through ports.ChannelCreator.
	return s.applyChannels(ctx, tx, f.Channels, boundIDByName, res)
}

// prelockScopes locks every existing scope that any section of f may touch, in
// ascending id order. Caller contract: CreateScope does not check or acquire
// the "bootstrap" lock row itself; all callers creating scopes must hold the
// "bootstrap" lock row (acquired by applyTx before calling prelockScopes) so no
// concurrent transaction following that contract can create a new scope between
// prelockScopes and the later sections of applyTx.
func (s *Store) prelockScopes(ctx context.Context, tx *sql.Tx, f bootstrapfile.File) error {
	cand := make(map[string]struct{})
	for _, sc := range f.Scopes {
		cand[sc] = struct{}{}
	}
	for _, id := range f.Identities {
		if id.Scope != "" {
			cand[id.Scope] = struct{}{}
		}
	}
	for _, tok := range f.Tokens {
		if tok.Scope != "" {
			cand[tok.Scope] = struct{}{}
		}
	}
	for _, ch := range f.Channels {
		first, _, _ := strings.Cut(ch.Name, "/")
		if first != "" && !name.Reserved(first) {
			cand[first] = struct{}{}
		}
	}
	if len(cand) == 0 {
		return nil
	}

	var scopeIDs []int64
	for sc := range cand {
		id, _, err := s.ids.ScopeByName(ctx, tx, sc)
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		scopeIDs = append(scopeIDs, id)
	}
	slices.Sort(scopeIDs)
	for _, id := range slices.Compact(scopeIDs) {
		if err := s.ids.LockScope(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyScopes(ctx context.Context, tx *sql.Tx, f bootstrapfile.File, res *Result) (map[string]int64, error) {
	scopeIDByName := make(map[string]int64, len(f.Scopes))
	for _, sc := range f.Scopes {
		entry := "scopes[" + sc + "]"
		boundID, bound, err := s.lookupBinding(ctx, tx, kindScope, sc)
		if err != nil {
			return nil, err
		}
		if bound {
			id, _, err := s.ids.ScopeByName(ctx, tx, sc)
			if errors.Is(err, ports.ErrNotFound) || (err == nil && id != boundID) {
				return nil, entryErr(entry, "bound scope no longer matches database state")
			}
			if err != nil {
				return nil, err
			}
			scopeIDByName[sc] = boundID
			res.Unchanged++
			continue
		}

		// Unbound: check no existing scope or channel prefix already claims the name (identity-68, access-33).
		if _, _, err := s.ids.ScopeByName(ctx, tx, sc); err == nil {
			return nil, entryErr(entry, "scope name is already held by a scope the bootstrap file did not create")
		} else if !errors.Is(err, ports.ErrNotFound) {
			return nil, err
		}
		hasPrefix, err := s.ch.HasFirstComponent(ctx, tx, sc)
		if err != nil {
			return nil, err
		}
		if hasPrefix {
			return nil, entryErr(entry, "scope name conflicts with an existing channel prefix")
		}
		id, err := s.ids.CreateScope(ctx, tx, sc)
		if err != nil {
			if errors.Is(err, identities.ErrNameTaken) || errors.Is(err, identities.ErrBadInput) {
				return nil, entryErr(entry, err.Error())
			}
			return nil, err
		}
		if err := s.insertBinding(ctx, tx, kindScope, sc, id); err != nil {
			return nil, err
		}
		scopeIDByName[sc] = id
		res.Created = append(res.Created, "scope "+sc)
	}

	// Resolve any existing scopes referenced by identities or enrollment tokens.
	resolveScope := func(entry, sc string) error {
		if sc == "" {
			return nil
		}
		if _, ok := scopeIDByName[sc]; ok {
			return nil
		}
		id, _, err := s.ids.ScopeByName(ctx, tx, sc)
		if errors.Is(err, ports.ErrNotFound) {
			return entryErr(entry, fmt.Sprintf("scope %q does not exist", sc))
		}
		if err != nil {
			return err
		}
		scopeIDByName[sc] = id
		return nil
	}
	for _, ident := range f.Identities {
		if err := resolveScope("identities["+ident.Name+"]", ident.Scope); err != nil {
			return nil, err
		}
	}
	for _, tok := range f.Tokens {
		if err := resolveScope("enrollment_tokens["+tok.Label+"]", tok.Scope); err != nil {
			return nil, err
		}
	}
	return scopeIDByName, nil
}

func (s *Store) applyIdentities(
	ctx context.Context,
	tx *sql.Tx,
	f bootstrapfile.File,
	scopeIDByName map[string]int64,
	res *Result,
) (map[string]int64, map[string]bool, error) {
	d := s.db.Dialect()
	boundIDByName := make(map[string]int64, len(f.Identities))
	createdNow := make(map[string]bool, len(f.Identities))

	for _, ident := range f.Identities {
		entry := "identities[" + ident.Name + "]"
		wantMethod := credKindSecret
		if len(ident.Keys) > 0 {
			wantMethod = credKindKeys
		}
		var wantScope *int64
		if ident.Scope != "" {
			sid := scopeIDByName[ident.Scope]
			wantScope = &sid
		}

		boundID, bound, err := s.lookupBinding(ctx, tx, kindIdentity, ident.Name)
		if err != nil {
			return nil, nil, err
		}
		if bound {
			v, err := idrow.View(ctx, tx, d, boundID)
			if errors.Is(err, ports.ErrNotFound) {
				return nil, nil, entryErr(entry, "bound identity no longer exists")
			}
			if err != nil {
				return nil, nil, err
			}
			if v.Kind() != access.Agent {
				return nil, nil, entryErr(entry, "bound identity has a different kind")
			}
			if !sameScope(v, wantScope) {
				return nil, nil, entryErr(entry, "bound identity belongs to a different scope")
			}
			gotMethod, err := s.identityCredentialKind(ctx, tx, boundID)
			if err != nil {
				return nil, nil, err
			}
			if gotMethod != wantMethod {
				return nil, nil, entryErr(entry, "bound identity uses a different credential kind")
			}
			boundIDByName[ident.Name] = boundID
			createdNow[ident.Name] = false
			res.Unchanged++
			continue
		}

		created, err := s.ids.CreateAgent(ctx, tx, identities.NewAgent{
			Name:     ident.Name,
			ScopeID:  wantScope,
			Method:   wantMethod,
			Secret:   ident.Secret,
			Keys:     ident.Keys,
			RegToken: false,
		})
		if err != nil {
			switch {
			case errors.Is(err, identities.ErrNameTaken):
				return nil, nil, entryErr(entry, "identity name is already held by an identity the bootstrap file did not create")
			case errors.Is(err, identities.ErrScopeNotOpen),
				errors.Is(err, identities.ErrBadInput),
				errors.Is(err, ports.ErrNotFound),
				errors.Is(err, credential.ErrBadKeys):
				return nil, nil, entryErr(entry, err.Error())
			default:
				return nil, nil, err
			}
		}
		if err := s.insertBinding(ctx, tx, kindIdentity, ident.Name, created.View.ID()); err != nil {
			return nil, nil, err
		}
		boundIDByName[ident.Name] = created.View.ID()
		createdNow[ident.Name] = true
		res.Created = append(res.Created, "identity "+ident.Name)
	}
	return boundIDByName, createdNow, nil
}

func (s *Store) lockReferencedIdentities(
	ctx context.Context,
	tx *sql.Tx,
	f bootstrapfile.File,
	boundIDByName map[string]int64,
) (map[int64]access.IdentityView, error) {
	var ids []int64
	for _, a := range f.Admins {
		ids = append(ids, boundIDByName[a])
	}
	for _, ch := range f.Channels {
		if ch.DefaultACL {
			continue
		}
		for _, e := range ch.ACL {
			if !e.Group {
				ids = append(ids, boundIDByName[e.Principal])
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return idrow.LockAll(ctx, tx, s.db.Dialect(), ids...)
}

func (s *Store) applyAdmins(
	ctx context.Context,
	tx *sql.Tx,
	admins []string,
	boundIDByName map[string]int64,
	createdNow map[string]bool,
	lockedViews map[int64]access.IdentityView,
	res *Result,
) error {
	for _, adminName := range admins {
		entry := "admins[" + adminName + "]"
		id := boundIDByName[adminName]
		v, ok := lockedViews[id]
		if !ok {
			return entryErr(entry, "bound identity no longer exists")
		}
		if v.Retired() {
			res.Skipped = append(res.Skipped, adminName)
			continue
		}
		if _, scoped := v.ScopeID(); scoped {
			return entryErr(entry, "scoped identity cannot be an administrator")
		}
		hasRef, err := s.hasAdminRef(ctx, tx, id)
		if err != nil {
			return err
		}
		if v.Admin() && hasRef {
			res.Unchanged++
			continue
		}
		if err := s.ids.AddAdmin(ctx, tx, id); err != nil {
			if errors.Is(err, ports.ErrRetired) {
				res.Skipped = append(res.Skipped, adminName)
				continue
			}
			if errors.Is(err, identities.ErrScoped) || errors.Is(err, identities.ErrBadInput) {
				return entryErr(entry, err.Error())
			}
			return err
		}
		if createdNow[adminName] {
			res.Created = append(res.Created, "admin "+adminName)
		} else {
			res.Readded = append(res.Readded, adminName)
		}
	}
	return nil
}

func (s *Store) applyTokens(
	ctx context.Context,
	tx *sql.Tx,
	tokens []bootstrapfile.Token,
	scopeIDByName map[string]int64,
	res *Result,
) error {
	for _, tok := range tokens {
		entry := "enrollment_tokens[" + tok.Label + "]"
		_, bound, err := s.lookupBinding(ctx, tx, kindEnrollToken, tok.Label)
		if err != nil {
			return err
		}
		if bound {
			res.Unchanged++
			continue
		}

		var scopePtr *int64
		if tok.Scope != "" {
			sid := scopeIDByName[tok.Scope]
			scopePtr = &sid
		}
		issued, _, err := s.ids.IssueEnrollToken(ctx, tx, identities.NewEnrollToken{
			Value:        tok.Value,
			Label:        tok.Label,
			IdentityName: tok.IdentityName,
			ScopeID:      scopePtr,
			Uses:         tok.Uses,
			Lifetime:     tok.Lifetime,
		})
		if err != nil {
			switch {
			case s.db.Class(err) == dialect.UniqueViolation:
				return entryErr(entry, "token value is already in use")
			case errors.Is(err, identities.ErrScopeNotOpen),
				errors.Is(err, identities.ErrBadInput),
				errors.Is(err, ports.ErrNotFound):
				return entryErr(entry, err.Error())
			default:
				return err
			}
		}
		if err := s.insertBinding(ctx, tx, kindEnrollToken, tok.Label, issued.ID); err != nil {
			return err
		}
		res.Created = append(res.Created, "enroll_token "+tok.Label)
	}
	return nil
}

func (s *Store) applyChannels(
	ctx context.Context,
	tx *sql.Tx,
	chans []bootstrapfile.Channel,
	boundIDByName map[string]int64,
	res *Result,
) error {
	if len(chans) == 0 {
		return nil
	}
	bindings, err := s.listChannelBindings(ctx, tx)
	if err != nil {
		return err
	}
	resolved, err := resolveChannelBindings(ctx, s.ch, tx, bindings)
	if err != nil {
		return err
	}
	for _, ch := range chans {
		matched, err := matchChannelBinding(ch.Name, resolved)
		if err != nil {
			return err
		}
		if matched {
			res.Unchanged++
			continue
		}
		var acl []access.Entry
		if !ch.DefaultACL {
			acl = make([]access.Entry, 0, len(ch.ACL))
			for _, e := range ch.ACL {
				if e.Group {
					acl = append(acl, access.NewEntry(0, e.Principal, e.Permissions))
				} else {
					acl = append(acl, access.NewEntry(boundIDByName[e.Principal], "", e.Permissions))
				}
			}
		}
		id, err := s.ch.CreateChannel(ctx, tx, ports.NewChannel{
			Name:       ch.Name,
			DefaultACL: ch.DefaultACL,
			ACL:        acl,
		})
		if err != nil {
			if isStoreError(s.db, err) {
				return err
			}
			return entryErr("channels["+ch.Name+"]", err.Error())
		}
		if err := s.insertBinding(ctx, tx, kindChannel, ch.Name, id); err != nil {
			return err
		}
		resolved = append(resolved, channelBinding{
			EntryName: ch.Name,
			ObjectID:  id,
			LiveName:  ch.Name,
			Found:     true,
		})
		res.Created = append(res.Created, "channel "+ch.Name)
	}
	return nil
}

// resolveChannelBindings reads LiveName once per existing bootstrap channel
// binding through ports.ChannelCreator so applyChannels does not re-query the
// same bindings for every channel entry while holding the bootstrap lock.
func resolveChannelBindings(
	ctx context.Context,
	ch ports.ChannelCreator,
	q dialect.Queryer,
	bindings []channelBinding,
) ([]channelBinding, error) {
	out := make([]channelBinding, len(bindings))
	for i, b := range bindings {
		liveName, err := ch.LiveName(ctx, q, b.ObjectID)
		if errors.Is(err, ports.ErrNotFound) {
			out[i] = channelBinding{EntryName: b.EntryName, ObjectID: b.ObjectID, Found: false}
			continue
		}
		if err != nil {
			return nil, err
		}
		out[i] = channelBinding{
			EntryName: b.EntryName,
			ObjectID:  b.ObjectID,
			LiveName:  liveName,
			Found:     true,
		}
	}
	return out, nil
}

// matchChannelBinding checks whether a channel entry matches a pre-resolved
// bootstrap channel binding (identity-68):
//   - A binding recorded under entryName whose live name differs (or is gone)
//     is a conflict.
//   - A binding recorded under another name whose live name equals entryName
//     matches by channel id (the operator updated the file after a rename).
func matchChannelBinding(entryName string, bindings []channelBinding) (bool, error) {
	entry := "channels[" + entryName + "]"
	for _, b := range bindings {
		if b.EntryName != entryName {
			continue
		}
		if !b.Found {
			return false, entryErr(entry, "bound channel no longer exists")
		}
		if b.LiveName != entryName {
			return false, entryErr(entry, fmt.Sprintf("bound channel was renamed to %q", b.LiveName))
		}
		return true, nil
	}
	for _, b := range bindings {
		if b.Found && b.LiveName == entryName {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) lookupBinding(ctx context.Context, q dialect.Queryer, kind, entryName string) (int64, bool, error) {
	p := s.db.Dialect().Placeholder
	var id int64
	err := q.QueryRowContext(ctx,
		"SELECT object_id FROM bootstrap_bindings WHERE entry_kind = "+p(1)+" AND entry_name = "+p(2), //nolint:gosec // dialect placeholders only; values are bound
		kind, entryName).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, s.db.Describe("bootstrap: lookup binding", err)
	}
	return id, true, nil
}

func (s *Store) listChannelBindings(ctx context.Context, q dialect.Queryer) ([]channelBinding, error) {
	p := s.db.Dialect().Placeholder
	rows, err := q.QueryContext(ctx,
		"SELECT entry_name, object_id FROM bootstrap_bindings WHERE entry_kind = "+p(1)+" ORDER BY id ASC", //nolint:gosec // dialect placeholder only; kind is bound
		kindChannel)
	if err != nil {
		return nil, s.db.Describe("bootstrap: list channel bindings", err)
	}
	defer func() { _ = rows.Close() }()
	var out []channelBinding
	for rows.Next() {
		var b channelBinding
		if err := rows.Scan(&b.EntryName, &b.ObjectID); err != nil {
			return nil, s.db.Describe("bootstrap: scan channel binding", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("bootstrap: iterate channel bindings", err)
	}
	return out, nil
}

func (s *Store) insertBinding(ctx context.Context, tx *sql.Tx, kind, entryName string, objectID int64) error {
	d := s.db.Dialect()
	p := d.Placeholder
	_, err := tx.ExecContext(ctx,
		"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
		kind, entryName, objectID)
	if err != nil {
		return s.db.Describe("bootstrap: insert binding", err)
	}
	return nil
}

func (s *Store) identityCredentialKind(ctx context.Context, q dialect.Queryer, identityID int64) (string, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var kind string
	err := q.QueryRowContext(ctx,
		"SELECT kind FROM credentials WHERE identity_id = "+p(1)+" ORDER BY id DESC"+d.Limit(p(2)), //nolint:gosec // dialect text and placeholders only; values are bound
		identityID, 1).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", s.db.Describe("bootstrap: read credential kind", err)
	}
	return kind, nil
}

func (s *Store) hasAdminRef(ctx context.Context, q dialect.Queryer, identityID int64) (bool, error) {
	p := s.db.Dialect().Placeholder
	var n int64
	if err := q.QueryRowContext(ctx,
		"SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), //nolint:gosec // dialect placeholder only; id is bound
		identityID).Scan(&n); err != nil {
		return false, s.db.Describe("bootstrap: check admin ref", err)
	}
	return n > 0, nil
}

func sameScope(v access.IdentityView, want *int64) bool {
	got, scoped := v.ScopeID()
	if want == nil {
		return !scoped
	}
	return scoped && got == *want
}

func isStoreError(db *store.DB, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, locks.ErrNoLockRow) {
		return true
	}
	var de *dialect.DescribedError
	if errors.As(err, &de) {
		return true
	}
	return db != nil && db.Class(err) != dialect.Other
}
