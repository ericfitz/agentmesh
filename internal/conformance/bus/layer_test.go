package bus

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/trust"
)

const layerProfile = "suite"

// trustBundle is the harness server's current bundle as the client's trust
// store takes it (discover's: root and installation included).
func (h *harness) trustBundle() trust.Bundle {
	b := h.core.Trust().Bundle()
	return trust.Bundle{
		TrustNumber: b.TrustNumber, Intermediates: b.Intermediates, RootCRL: b.RootCRL,
		LeafCRLs: b.LeafCRLs, Root: b.Root, Installation: b.Installation,
	}
}

// layerOptions pins a fresh trust directory from the harness's bundle and
// returns the options of a layer over it, without session rules (Plan ruling
// 14: the suite's buses hold no session state files).
func (h *harness) layerOptions(identity string) client.LayerOptions {
	h.t.Helper()
	if h.core.Trust() == nil {
		h.t.Fatal("layerOptions needs a harness with a trust source")
	}
	st := trust.Store{Dir: filepath.Join(h.t.TempDir(), "trust", layerProfile)}
	exp := trust.Expect{Server: "http://inproc"}
	b := h.trustBundle()
	if _, err := st.Accept(b, exp, false); err != nil {
		h.t.Fatalf("trust Accept: %v", err)
	}
	if _, err := st.Apply(b); err != nil {
		h.t.Fatalf("trust Apply: %v", err)
	}
	return client.LayerOptions{
		Store: st, DataDir: h.t.TempDir(), Profile: layerProfile, Identity: identity,
		Now: h.clock.Now, Expect: exp,
		Discover: func(context.Context) (trust.Bundle, error) { return h.trustBundle(), nil },
	}
}

// layered puts the client trust layer over inner.
// A harness whose Core has no trust source gets inner as it is: local mode
// (Core.Trust() is nil there, no leaf signs and no message carries a blob to
// verify) or a test that replaced the Core. The layer has nothing to check in
// either case; a server-mode harness with signing always has a source.
func (h *harness) layered(inner ab2bus.Bus, identity string) ab2bus.Bus {
	if h.core.Trust() == nil {
		return inner
	}
	return client.NewLayer(inner, h.layerOptions(identity))
}

// rawExec runs one statement against the harness's database outside the
// Store, the way a manual edit or an earlier build could. ? stands for each
// argument.
func (h *harness) rawExec(query string, args ...any) {
	h.t.Helper()
	db, err := sql.Open(h.e.Driver, h.dsn)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if h.e.Name == "postgres" {
		for i := 1; strings.Contains(query, "?"); i++ {
			query = strings.Replace(query, "?", "$"+strconv.Itoa(i), 1)
		}
	}
	if _, err := db.Exec(query, args...); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
}
