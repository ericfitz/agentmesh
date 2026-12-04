package identities

import (
	"context"
	"crypto"
	"errors"

	"github.com/ericfitz/agentmesh/internal/auth/keys"
	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/channels"
	"github.com/ericfitz/agentmesh/internal/core/notify"
	"github.com/ericfitz/agentmesh/internal/names"
	"github.com/ericfitz/agentmesh/internal/store"
)

// requireRegistered is not_registered with a hint for the host commands (the
// plan's text: "identity %q is not registered; register it first"). It
// applies access.Resolve's rule (not "", not a reserved name, and a row
// exists) but does not call it: Resolve maps every store error
// through core.FromStore, which would turn a retryable engine error inside
// this transaction into a final bus error before the Store's retry loop saw
// it, so any other store error is returned as it came.
func requireRegistered(ctx context.Context, tx store.Tx, name string) error {
	if name != "" && !store.ReservedIdentity(name) {
		_, err := tx.Identity(ctx, name)
		if err == nil {
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return core.E(bus.CodeNotRegistered, "identity %q is not registered; register it first", name)
}

// MakeAdmin sets or clears the administrator flag; idempotent. It keeps the
// {admins, identity, name} reference and the flag together (spec 6.2).
func (s Service) MakeAdmin(ctx context.Context, name string, admin bool) error {
	return core.FromStore(s.Store.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := requireRegistered(ctx, tx, name); err != nil {
			return err
		}
		r := store.Reference{List: store.ListAdmins, Kind: store.RefIdentity, Value: name}
		if admin {
			_, err := addReference(ctx, tx, r, s.NowMs())
			return err
		}
		if _, err := removeReference(ctx, tx, r); err != nil {
			return err
		}
		// A flag without a row (set before the lists existed) is cleared too.
		return tx.SetAdmin(ctx, name, false)
	}))
}

// ResetCredential removes every registered key of the identity and returns
// how many (0 is success; Decision 58).
func (s Service) ResetCredential(ctx context.Context, name string) (int, error) {
	var n int
	err := s.Store.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		n, err = resetCredential(ctx, tx, name)
		return err
	})
	return n, core.FromStore(err)
}

func resetCredential(ctx context.Context, tx store.Tx, name string) (int, error) {
	if name != "" {
		if err := names.NameRule(name); err != nil {
			return 0, core.E(bus.CodeValidation, "identity %s", err)
		}
	}
	if err := requireRegistered(ctx, tx, name); err != nil {
		return 0, err
	}
	id, err := tx.Identity(ctx, name)
	if err != nil {
		return 0, err
	}
	if id.Kind == store.IdentityHuman {
		// A human holds no keys: the reset clears the recorded provider
		// subject, so the next sign-in binds afresh (spec 6.3), and the
		// Slack account bound to it (Slack bridge, plan choice): the next
		// verified Slack message binds afresh. The Slack row goes whatever
		// the subject was.
		if _, err := tx.DeleteSlackUser(ctx, name); err != nil {
			return 0, err
		}
		b, err := tx.HumanBinding(ctx, name)
		if errors.Is(err, store.ErrNotFound) || (err == nil && b.ProviderSubject == "") {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if err := tx.SetHumanSubject(ctx, name, "", ""); err != nil {
			return 0, err
		}
		return 1, nil
	}
	return tx.DeletePublicKeys(ctx, name)
}

type resetCredentialPayload struct {
	Name string `json:"name"`
}

type resetCredentialResult struct {
	Removed int `json:"removed"`
}

// ResetCredentialAs is ResetCredential for an administrator over the API
// (Decision 73), idempotent under key.
func (s Service) ResetCredentialAs(ctx context.Context, admin, name string, key string) (int, error) {
	var res resetCredentialResult
	err := s.Store.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		res = resetCredentialResult{}
		if err := s.RequireServerAdmin(ctx, tx, admin); err != nil {
			return err
		}
		_, err := s.WithReceipt(ctx, tx, admin, key, resetCredentialPayload{name}, &res, func() error {
			n, err := resetCredential(ctx, tx, name)
			res = resetCredentialResult{n}
			return err
		})
		return err
	})
	if err != nil {
		return 0, core.FromStore(err)
	}
	return res.Removed, nil
}

// PublicKey returns the identity's key with the given kid, not_found when
// there is none.
func (s Service) PublicKey(ctx context.Context, identity, kid string) (crypto.PublicKey, keys.Algorithm, error) {
	var der []byte
	err := s.Store.Read(ctx, func(ctx context.Context, tx store.Tx) error {
		ks, err := tx.PublicKeys(ctx, identity)
		if err != nil {
			return err
		}
		for _, k := range ks {
			if k.KID == kid {
				der = k.Key
				return nil
			}
		}
		return core.E(bus.CodeNotFound, "no such key")
	})
	if err != nil {
		return nil, "", core.FromStore(err)
	}
	pub, alg, err := keys.ParsePublic(der)
	if err != nil {
		return nil, "", bus.Internal(err)
	}
	return pub, alg, nil
}

type resetPayload struct {
	Scope bus.ResetScope `json:"scope"`
}

// Reset wipes the bus data (Eric, 2026-10-21, Milestone 5 item 1; ported
// from v1 internal/bus/admin.go Reset). Scope data (or "") keeps identities,
// keys, tokens and the signing key; everything also removes the other
// identities with their keys and every token, keeping the caller and the
// signing key; it also empties the users list and restarts the admins list as
// exactly {identity caller} (Decision 12), while data touches neither list
// nor any human binding. general is recreated and every remaining identity subscribed.
//
// State (Definition of Done D): a second run gives the same empty state; the
// receipt is stored after the wipe, so the same key replays.
func (s Service) Reset(ctx context.Context, admin string, key string, scope bus.ResetScope) error {
	switch scope {
	case "":
		scope = bus.ResetData
	case bus.ResetData, bus.ResetEverything:
	default:
		return core.E(bus.CodeValidation, "unknown reset scope %q", string(scope))
	}
	var done struct{}
	err := s.Store.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := s.RequireServerAdmin(ctx, tx, admin); err != nil {
			return err
		}
		_, err := s.WithReceipt(ctx, tx, admin, key, resetPayload{scope}, &done, func() error {
			if err := tx.ResetData(ctx); err != nil {
				return err
			}
			if scope == bus.ResetEverything {
				if err := tx.ResetRegistry(ctx, admin); err != nil {
					return err
				}
				// Decision 12: the lists restart as exactly {admins
				// identity admin}, so the caller stays an administrator.
				if _, err := addReference(ctx, tx, store.Reference{List: store.ListAdmins, Kind: store.RefIdentity, Value: admin}, s.NowMs()); err != nil {
					return err
				}
			}
			seq, err := tx.MaxSeq(ctx)
			if err != nil {
				return err
			}
			var acl []store.ACLEntry
			if s.Cfg.DefaultACL != nil {
				acl = s.Cfg.DefaultACL("")
			}
			now := s.NowMs()
			gen, err := tx.CreateChannel(ctx, store.ChannelCreate{
				Name: channels.GeneralChannel, Kind: store.KindOrdinary, ACL: acl, CreatedSeq: seq, CreatedAt: now,
			})
			if err != nil {
				return err
			}
			ids, err := tx.ListIdentities(ctx)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if store.ReservedIdentity(id.Name) {
					continue // slack-bridge holds no general subscription
				}
				if err := tx.Subscribe(ctx, id.Name, gen.ID, seq, now); err != nil {
					return err
				}
			}
			return nil
		})
		return err
	})
	if err != nil {
		return core.FromStore(err)
	}
	s.Publish(notify.Hint{})
	return nil
}
