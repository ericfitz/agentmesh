package storetest

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestServerNameFailure: every verdict is fixed words and a code or class;
// the synthetic host and address never appear in it.
func TestServerNameFailure(t *testing.T) {
	const host, addr = "db.example.test", "192.0.2.17"
	he := x509.HostnameError{Host: addr}
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
	}{
		{"name mismatch, described", fmt.Errorf("store: open oracle store: Other: %w", he), true},
		{"text names the address", fmt.Errorf("x509: certificate is not valid for %s: %w", addr, he), false},
		{"text names the host", fmt.Errorf("dial %s: %w", host, he), false},
		{"other error", fmt.Errorf("dial tcp %s:1522 (%s): refused", addr, host), false},
		{"nil", nil, false},
		{"plain", errors.New("plain " + host), false},
	} {
		got := serverNameFailure(tc.err, host, addr)
		if (got == "") != tc.ok {
			t.Errorf("%s: verdict %q, want ok %v", tc.name, got, tc.ok)
		}
		if strings.Contains(got, host) || strings.Contains(got, addr) {
			t.Errorf("%s: the verdict names the host or the address", tc.name)
		}
	}
}
