//go:build apitest

package cross

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }
