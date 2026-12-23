package delivery

import (
	"context"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
)

func TestBackfillRetry_OnlyBootstrapAfterCleanRollback(t *testing.T) {
	ctx := t.Context()
	if !retryBootstrap(ctx, errBootstrapTimeout, 0) {
		t.Fatal("first timeout should retry")
	}
	for _, err := range []error{nil, errors.New("owner lock failed"), errors.Join(errBootstrapTimeout, store.ErrNotRetried), errors.Join(errBootstrapTimeout, store.ErrCommitUnknown)} {
		if retryBootstrap(ctx, err, 0) {
			t.Errorf("retried %v", err)
		}
	}
	if retryBootstrap(ctx, errBootstrapTimeout, 2) {
		t.Fatal("retry budget exceeded")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if retryBootstrap(canceled, errBootstrapTimeout, 0) {
		t.Fatal("retried after cancellation")
	}
}
