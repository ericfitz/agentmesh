package ratelimit

import (
	"net/http"
	"net/netip"
	"runtime"
	"strings"
	"testing"
)

func TestRule_api_32(t *testing.T) {
	t.Run("source_address", func(t *testing.T) {
		ten := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
		req := func(peer string, xff ...string) *http.Request {
			r := &http.Request{RemoteAddr: peer, Header: http.Header{}}
			for _, v := range xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			return r
		}
		cases := []struct {
			name    string
			r       *http.Request
			trusted []netip.Prefix
			want    string
		}{
			{"untrusted peer", req("192.0.2.7:1000", "1.2.3.4"), nil, "192.0.2.7"},
			{"untrusted peer, others trusted", req("192.0.2.7:1000", "1.2.3.4"), ten, "192.0.2.7"},
			{"trusted peer", req("10.0.0.2:1000", "1.2.3.4"), ten, "1.2.3.4"},
			{"rightmost untrusted", req("10.0.0.2:1000", "1.2.3.4, 10.0.0.1"), ten, "1.2.3.4"},
			{"leftmost of three", req("10.0.0.2:1000", "1.2.3.4, 10.0.0.5, 10.0.0.1"), ten, "1.2.3.4"},
			{"all trusted", req("10.0.0.2:1000", "10.0.0.5, 10.0.0.1"), ten, "10.0.0.2"},
			{"unparseable never skipped", req("10.0.0.2:1000", "1.2.3.4, bogus, 10.0.0.1"), ten, "10.0.0.2"},
			{"two lines, one list", req("10.0.0.2:1000", "1.2.3.4", "5.6.7.8, 10.0.0.1"), ten, "5.6.7.8"},
			{"two lines, second trusted", req("10.0.0.2:1000", "1.2.3.4", "10.0.0.1"), ten, "1.2.3.4"},
			{"empty entry", req("10.0.0.2:1000", "1.2.3.4,,10.0.0.1"), ten, "10.0.0.2"},
			{"no header", req("10.0.0.2:1000"), ten, "10.0.0.2"},
			{"ipv6 /64 a", req("[2001:db8:1:2:a::1]:1000"), nil, "2001:db8:1:2::/64"},
			{"ipv6 /64 b", req("[2001:db8:1:2:b::2]:1000"), nil, "2001:db8:1:2::/64"},
			{"ipv6 in xff", req("10.0.0.2:1000", "2001:db8:1:2:b::2"), ten, "2001:db8:1:2::/64"},
			{"mapped ipv4", req("[::ffff:192.0.2.7]:1000"), nil, "192.0.2.7"},
			{"unparseable peer", req("garbage"), nil, "invalid"},
		}
		for _, tc := range cases {
			if got := SourceAddress(tc.r, tc.trusted); got != tc.want {
				t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

func TestSourceAddress_MappedPrefix(t *testing.T) {
	r := &http.Request{RemoteAddr: "10.0.0.2:1000", Header: http.Header{"X-Forwarded-For": {"1.2.3.4"}}}
	if got := SourceAddress(r, []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")}); got != "1.2.3.4" {
		t.Errorf("a ::ffff: trusted prefix did not match the unmapped peer: %q", got)
	}
}

func TestSourceAddress_Allocations(t *testing.T) {
	var b strings.Builder
	for b.Len() < 1<<20 {
		b.WriteString("10.0.0.1, ")
	}
	b.WriteString("1.2.3.4")
	r := &http.Request{RemoteAddr: "10.0.0.2:1000", Header: http.Header{"X-Forwarded-For": {b.String()}}}
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	if got := SourceAddress(r, trusted); got != "1.2.3.4" {
		t.Fatalf("got %q", got)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 10 {
		SourceAddress(r, trusted)
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / 10; per > 4096 {
		t.Errorf("%d bytes allocated per call for a 1 MiB header decided by its last entry; want O(1)", per)
	}
}

// A peer on a Unix socket has one fixed key, whatever X-Forwarded-For says;
// an address that does not parse keeps the invalid key.
func TestSourceAddress_UnixPeer(t *testing.T) {
	r := &http.Request{RemoteAddr: UnixPeer, Header: http.Header{"X-Forwarded-For": {"1.2.3.4"}}}
	all := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
	if got := SourceAddress(r, all); got != "unix" {
		t.Errorf("SourceAddress = %q, want unix", got)
	}
	if got := SourceAddress(&http.Request{RemoteAddr: "@"}, nil); got != invalidPeer {
		t.Errorf("unparsable peer = %q, want %q", got, invalidPeer)
	}
}
