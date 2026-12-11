package ratelimit

import (
	"net/http"
	"net/netip"
	"strings"
)

// invalidPeer is the key of a request whose TCP peer cannot be parsed.
const invalidPeer = "invalid"

// UnixPeer is the RemoteAddr the server gives every request on a Unix
// socket listener, and its fixed key: such peers have no address.
const UnixPeer = "unix"

// SourceAddress is api-32's source address of r, as a bounded key: UnixPeer
// for a request on a Unix socket, an IPv4
// address, or an IPv6 /64 prefix. It is the TCP peer, unless the peer is in
// trusted; then it is the rightmost X-Forwarded-For entry (all header lines
// in order, as one list) that is not in trusted. The peer is the answer when
// the header is absent, when every entry is trusted, and when an entry
// reached from the right does not parse (it is never skipped).
func SourceAddress(r *http.Request, trusted []netip.Prefix) string {
	if r.RemoteAddr == UnixPeer {
		return UnixPeer
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return invalidPeer
	}
	peer := ap.Addr().Unmap().WithZone("")
	if !in(peer, trusted) {
		return key(peer)
	}
	// Walk the entries from the right, the last line first, without
	// splitting the header: the first decisive entry ends the walk.
	lines := r.Header.Values("X-Forwarded-For")
	for i := len(lines) - 1; i >= 0; i-- {
		rest := lines[i]
		for {
			entry := rest
			cut := strings.LastIndexByte(rest, ',')
			if cut >= 0 {
				entry, rest = rest[cut+1:], rest[:cut]
			}
			a, err := netip.ParseAddr(strings.TrimSpace(entry))
			if err != nil {
				return key(peer)
			}
			a = a.Unmap().WithZone("")
			if !in(a, trusted) {
				return key(a)
			}
			if cut < 0 {
				break
			}
		}
	}
	return key(peer)
}

// in reports whether a (unmapped) is in a prefix; a prefix written in
// ::ffff: form of at least /96 is compared in its IPv4 form.
func in(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// key is a's string; an IPv6 address counts per /64.
func key(a netip.Addr) string {
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}
