package bus

import (
	"context"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

// trustState is what a forced renewal writes: the leaf rows, the leaf CRLs,
// the trust number and the receipt of key.
type trustState struct {
	leaves   []string
	crls     int
	number   int64
	hasReply bool
}

func (h *harness) trustState(identity, key string) trustState {
	h.t.Helper()
	var s trustState
	h.tx(func(ctx context.Context, tx ab2store.Tx) error {
		ls, err := tx.TrustCertificates(ctx, ab2store.TrustLeaf)
		if err != nil {
			return err
		}
		for _, l := range ls {
			s.leaves = append(s.leaves, l.Thumbprint)
		}
		slices.Sort(s.leaves)
		crls, err := tx.CRLs(ctx)
		if err != nil {
			return err
		}
		s.crls = len(crls)
		if s.number, err = tx.TrustNumber(ctx); err != nil {
			return err
		}
		if key != "" {
			_, s.hasReply, err = tx.Receipt(ctx, identity, key, h.core.NowMs())
		}
		return err
	})
	return s
}

// TestForcedRenewalNeedsHuman: over TCP with real bearers, a forced renewal by
// an administrator agent is forbidden and changes nothing, twice, with and
// without an idempotency key; a human administrator succeeds; a human who is
// not an administrator is forbidden; listing still works for the agent.
func TestForcedRenewalNeedsHuman(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		bearer := h.bearerBuses()
		h.admin("root")
		h.human("eric@corp.example")
		h.human("hal@corp.example")
		h.tx(func(ctx context.Context, tx ab2store.Tx) error { return tx.SetAdmin(ctx, "eric@corp.example", true) })

		agentAdmin := bearer("root", token.KindAgent, "")
		before := h.trustState("root", "k1")
		for i := 0; i < 2; i++ {
			for _, key := range []string{"", "k1"} {
				_, err := agentAdmin.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{IdempotencyKey: key})
				codeOf(t, err, ab2bus.CodeForbidden)
				if got := h.trustState("root", "k1"); !equalTrust(got, before) {
					t.Fatalf("round %d key %q: a refused renewal changed the store: %+v, was %+v", i, key, got, before)
				}
			}
		}
		// The agent's bearer claimed agent while the row is an administrator: an
		// agent bearer for the human administrator's identity is refused too.
		_, err := bearer("eric@corp.example", token.KindAgent, "").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		codeOf(t, err, ab2bus.CodeForbidden)

		if list, err := agentAdmin.ListSigningKeys(ctx); err != nil || len(list.Keys) == 0 {
			t.Fatalf("ListSigningKeys by the administrator agent = %+v, %v", list, err)
		}

		_, err = bearer("hal@corp.example", token.KindHuman, "hal@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		codeOf(t, err, ab2bus.CodeForbidden)
		if got := h.trustState("root", "k1"); !equalTrust(got, before) {
			t.Fatalf("a refused renewal by a human non-administrator changed the store: %+v, was %+v", got, before)
		}

		rot, err := bearer("eric@corp.example", token.KindHuman, "eric@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		if err != nil || rot.Current.Thumbprint == "" {
			t.Fatalf("RotateSigningKey by a human administrator = %+v, %v", rot, err)
		}
		if got := h.trustState("root", "k1"); equalTrust(got, before) {
			t.Fatal("the human administrator's renewal changed nothing")
		}
	})
}

func equalTrust(a, b trustState) bool {
	return slices.Equal(a.leaves, b.leaves) && a.crls == b.crls && a.number == b.number && a.hasReply == b.hasReply
}
