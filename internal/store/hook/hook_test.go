package hook_test

import (
	"context"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/hook"
)

// TestHook_OffInBinary carries no build tag and calls only Reach: it compiles
// in the server binary's build, where Pause does not exist, and Reach returns
// at once.
func TestHook_OffInBinary(t *testing.T) {
	hook.Reach(context.Background(), "any.point")
}
