//go:build store

package store_test

import (
	"crypto/x509"
	"errors"
	"net"
	"regexp"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

var hostPattern = regexp.MustCompile(`(?i)\(\s*host\s*=\s*([^)\s]+)\s*\)`)

// TestOra_ServerNameMatch proves the server-name match on the ADB: the run's
// descriptor, its host replaced by that host's IP address, dialed from the
// run's wallet snapshot as the run's runtime user, fails on the server's
// certificate before any login, and the error names neither the host nor the
// address.
func TestOra_ServerNameMatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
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

// serverNameFailure judges the error of a dial whose descriptor names the
// server by an IP address instead of its host: it returns "" when err is
// the certificate's name mismatch (x509.HostnameError) and its text names
// neither host nor addr, and otherwise a message of fixed words and
// DescribeError's code or class, never err's text, host or addr.
func serverNameFailure(err error, host, addr string) string {
	if err == nil {
		return "the dial by IP address succeeded: the server name is not matched"
	}
	var he x509.HostnameError
	var hep *x509.HostnameError
	if !errors.As(err, &he) && !errors.As(err, &hep) {
		return "the dial by IP address failed, but not on the server's name: " + storetest.DescribeError("open", err).Error()
	}
	if text := err.Error(); strings.Contains(text, host) || strings.Contains(text, addr) {
		return "the error handed to the caller names the host or the address"
	}
	return ""
}
