//go:build store

package storetest

import (
	"net"
	"regexp"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

var hostPattern = regexp.MustCompile(`(?i)\(\s*host\s*=\s*([^)\s]+)\s*\)`)

// TestOra_ServerNameMatch proves the server-name match on the ADB: the run's
// descriptor, its host replaced by that host's IP address, dialed from the
// run's wallet snapshot as the run's runtime user, fails on the server's
// certificate before any login, and the error names neither the host nor the
// address.
func TestOra_ServerNameMatch(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		cfg := env.Config
		m := hostPattern.FindAllStringSubmatch(cfg.Connect, -1)
		if len(m) == 0 {
			t.Fatal("the run's descriptor has no host")
		}
		host := m[0][1]
		addrs, err := net.DefaultResolver.LookupHost(t.Context(), host)
		if err != nil || len(addrs) == 0 {
			t.Fatal("the look-up of the descriptor's host failed") // its error names the host
		}
		addr := addrs[0]
		for _, a := range addrs {
			if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
				addr = a
				break
			}
		}
		cfg.Connect = hostPattern.ReplaceAllString(cfg.Connect, "(host="+addr+")")
		if strings.Contains(cfg.Connect, host) {
			t.Fatal("the host is still in the descriptor")
		}
		db, err := store.Open(t.Context(), cfg)
		if err == nil {
			_ = db.Close()
		}
		if msg := serverNameFailure(err, host, addr); msg != "" {
			t.Fatal(msg)
		}
	})
}
