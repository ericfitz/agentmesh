package chat

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
)

// ErrACLIdentity wraps ErrACL. A missing grantee must never turn into a
// storable validation problem merely because the store detected it last.
func TestCreateFailure_GranteeUnavailable(t *testing.T) {
	res, err := createFailure(fmt.Errorf("store: %w", channels.ErrACLIdentity))
	p, ok := errors.AsType[*problem.Error](err)
	if !ok || p.Code != problem.NotFound || res.Problem != nil {
		t.Fatalf("missing grantee: problem %v, error %v", res.Problem, err)
	}
	res, err = createFailure(channels.ErrACL)
	if err != nil || res.Problem == nil || res.Problem.Code != problem.ValidationFailed {
		t.Fatalf("malformed grant: problem %v, error %v", res.Problem, err)
	}
}
