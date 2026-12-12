package storetest

import (
	"crypto/x509"
	"errors"
	"strings"
)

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
		return "the dial by IP address failed, but not on the server's name: " + DescribeError("open", err).Error()
	}
	if text := err.Error(); strings.Contains(text, host) || strings.Contains(text, addr) {
		return "the error handed to the caller names the host or the address"
	}
	return ""
}
