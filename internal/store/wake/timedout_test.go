package wake_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/wake"
)

type timeoutErr struct{ timeout bool }

func (e timeoutErr) Error() string   { return "net" }
func (e timeoutErr) Timeout() bool   { return e.timeout }
func (e timeoutErr) Temporary() bool { return false }

func TestTimedOut(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"deadline":        {fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		"network timeout": {fmt.Errorf("x: %w", timeoutErr{true}), true},
		"network other":   {timeoutErr{false}, false},
		"plain":           {errors.New("x"), false},
		"canceled":        {context.Canceled, false},
	} {
		if got := wake.TimedOut(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
