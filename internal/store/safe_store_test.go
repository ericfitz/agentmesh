//go:build store

package store_test

import (
	"github.com/ericfitz/agentmesh/internal/store"
)

// safe formats err for test output with the describer of the engine under
// test ((*store.DB).Describe): operation and server code or class, never its text,
// which can hold values.
func safe(s *store.DB, err error) string {
	if err == nil {
		return "<nil>"
	}
	return s.Describe("error", err).Error()
}
