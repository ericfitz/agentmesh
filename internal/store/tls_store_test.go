//go:build store

package store_test

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// TestOracle_SessionTLSChecked: every new Oracle session is checked for TLS
// before it is handed out. A session whose check answers tcp is refused; the
// real ADB session answers tcps (every other store test opens through it).
func TestOracle_SessionTLSChecked(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		db, err := store.OpenWithSessionProtocolQueryForTest(t.Context(), env.Config, "SELECT 'tcp' FROM DUAL")
		if err == nil {
			_ = db.Close()
			t.Fatal("a session answering tcp was handed out")
		}
		if !errors.Is(err, store.ErrSessionNotTLS) {
			t.Fatalf("err = %s, want ErrSessionNotTLS", safe(env.DB, err))
		}
		if c := env.DB.Class(err); c != dialect.Other {
			t.Errorf("class %v, want Other", c)
		}
		ok, err := store.OpenWithSessionProtocolQueryForTest(t.Context(), env.Config, "SELECT SYS_CONTEXT('USERENV','NETWORK_PROTOCOL') FROM DUAL")
		if err != nil {
			t.Fatalf("the real protocol query: %s", safe(env.DB, err))
		}
		_ = ok.Close()
	})
}
