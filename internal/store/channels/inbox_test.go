package channels_test

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
)

// Backfill may skip only these structural failures, before any SQL.
func TestInsertInbox_RejectsInvalidOwnerBeforeWriting(t *testing.T) {
	scope := int64(5)
	for _, owner := range []access.IdentityView{
		access.NewIdentityView(1, "!bad", access.Agent, false, nil, false),
		access.NewIdentityView(2, "scoped", access.Agent, true, &scope, false),
		access.NewIdentityView(3, "person", access.Human, false, &scope, false),
		access.NewIdentityView(4, "retired", access.Agent, false, nil, true),
	} {
		id, err := channels.NewStore(nil).InsertInbox(t.Context(), nil, owner)
		if id != 0 || !errors.Is(err, channels.ErrInvalidInboxOwner) {
			t.Errorf("owner %d: got %d, %v", owner.ID(), id, err)
		}
	}
}
