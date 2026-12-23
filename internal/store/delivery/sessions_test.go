package delivery_test

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/delivery"
)

func TestSessionID(t *testing.T) {
	for _, bad := range []string{"", "0", "01", "1.0", "-1", "+1", " 1", "9223372036854775808", "invalid"} {
		if _, ok := delivery.ParseSessionID(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, tc := range []struct {
		n int64
		s string
	}{{1, "1"}, {9007199254740991, "9007199254740991"}} {
		if got, ok := delivery.ParseSessionID(tc.s); !ok || got != tc.n || delivery.FormatSessionID(tc.n) != tc.s {
			t.Errorf("session id %q", tc.s)
		}
	}
}
