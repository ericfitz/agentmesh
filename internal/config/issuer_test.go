package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestConfig_Issuer(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"loopback v4", Config{Listen: "127.0.0.1:8420"}, "http://127.0.0.1:8420"},
		{"loopback v6", Config{Listen: "[::1]:8420"}, "http://[::1]:8420"},
		{"a leading-zero port is written as its number", Config{Listen: "127.0.0.1:08420"}, "http://127.0.0.1:8420"},
		{"an IPv4-mapped loopback is written as given", Config{Listen: "[::ffff:127.0.0.1]:8420"}, "http://[::ffff:127.0.0.1]:8420"},
		{"a set value wins", Config{Listen: "0.0.0.0:8420", PublicBaseURL: "https://mesh.example"}, "https://mesh.example"},
		{"a set value wins over TLS and a socket", Config{Listen: "unix:/tmp/am.sock", TLSCertFile: "c", PublicBaseURL: "https://mesh.example"}, "https://mesh.example"},
	} {
		got, err := c.cfg.Issuer()
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	for name, cfg := range map[string]Config{
		"a Unix socket alone":     {Listen: "unix:/tmp/am.sock"},
		"a loopback listener TLS": {Listen: "127.0.0.1:8420", TLSCertFile: "c", TLSKeyFile: "k"},
		"0.0.0.0":                 {Listen: "0.0.0.0:8420"},
		"a host name":             {Listen: "localhost:8420"},
		"port 0":                  {Listen: "127.0.0.1:0"},
		"port 00":                 {Listen: "127.0.0.1:00"},
		"a routable address":      {Listen: "10.1.2.3:8420"},
		"no listener":             {},
	} {
		got, err := cfg.Issuer()
		if err == nil || got != "" || !strings.Contains(err.Error(), "public_base_url") {
			t.Errorf("%s: %q, %v; want an error naming public_base_url", name, got, err)
		}
	}
}

// The listener "exactly one" condition: Load takes a single listen key, so a second listener cannot be configured.
func TestConfig_Issuer_ThroughLoad(t *testing.T) {
	c, err := Load(write(t, withKey("listen", "127.0.0.1:8420")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Issuer(); err != nil || got != "http://127.0.0.1:8420" {
		t.Errorf("%q, %v", got, err)
	}
	c, err = Load(write(t, withKey("public_base_url", "https://mesh.example/")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Issuer(); err != nil || got != "https://mesh.example" {
		t.Errorf("a trailing slash is not stored: %q, %v", got, err)
	}
}

func TestConfig_PublicBaseURL_Rules(t *testing.T) {
	for in, want := range map[string]string{
		"https://mesh.example":       "https://mesh.example",
		"https://mesh.example/":      "https://mesh.example",
		"https://mesh.example:8443/": "https://mesh.example:8443",
		"http://127.0.0.1:8420":      "http://127.0.0.1:8420",
		"http://localhost/":          "http://localhost",
		"https://mesh.example:0443":  "https://mesh.example:443",
		"https://EXAMPLE.com":        "https://example.com",
		"HTTPS://Mesh.Example:8443/": "https://mesh.example:8443",
		"http://[::1]:8420":          "http://[::1]:8420",
	} {
		c, err := Load(write(t, withKey("public_base_url", strconv.Quote(in))), nil)
		if err != nil || c.PublicBaseURL != want {
			t.Errorf("%s: %q, %v; want %q", in, c.PublicBaseURL, err, want)
		}
	}
	for _, bad := range []string{
		"http://example.com", "http://10.1.2.3:8420", "https://mesh.example/base", "https://mesh.example//", "http://127.0.0.1/base",
		"https://mesh.example?x=1", "https://u:p@mesh.example", "https://mesh.example#f", "mesh.example", "/relative", "ftp://mesh.example",
		"https://example.com:", "https://example.com:0", "https://example.com:65536", "https://example.com:99999", "http://[::1%eth0]:8420", "http://[::1%25eth0]:8420",
	} {
		_, err := Load(write(t, withKey("public_base_url", strconv.Quote(bad))), nil)
		if err == nil || !strings.Contains(err.Error(), "public_base_url") || strings.Contains(err.Error(), "p@") {
			t.Errorf("%q: err = %v, want one naming the key", bad, err)
		}
	}
}

func TestRule_identity_10_DefaultNotLocal(t *testing.T) {
	rows := []struct {
		name, extra, want string
	}{
		{"alone", "", "open"},
		{"public https origin", withKey("public_base_url", "https://mesh.example"), "enrollment"},
		{"trusted proxies", withKey("trusted_proxies", "[10.0.0.0/8]"), "enrollment"},
		{"loopback origin", withKey("public_base_url", "http://127.0.0.1:8420"), "open"},
	}
	for _, r := range rows {
		c, err := Load(write(t, withKey("listen", "127.0.0.1:8420")+r.extra), nil)
		if err != nil || c.Registration != r.want {
			t.Errorf("%s: %q, %v; want %s", r.name, c.Registration, err, r.want)
		}
		c, err = Load(write(t, withKey("listen", "127.0.0.1:8420")+withKey("registration", "open")+r.extra), nil)
		if err != nil || c.Registration != "open" {
			t.Errorf("%s configured open: %q, %v", r.name, c.Registration, err)
		}
	}
}

func TestRule_identity_10_ExplicitOpenWarns_Condition(t *testing.T) {
	for _, c := range []struct {
		name   string
		extra  string
		listen string
		want   []string
	}{
		{"public origin", withKey("public_base_url", "https://mesh.example"), "127.0.0.1:8420", []string{"public_base_url"}},
		{"trusted proxies", withKey("trusted_proxies", "[10.0.0.0/8]"), "127.0.0.1:8420", []string{"trusted_proxies"}},
		{"0.0.0.0", withKey("public_base_url", "http://127.0.0.1:8420"), "0.0.0.0:8420", []string{"listen"}},
		{"all three", withKey("public_base_url", "https://mesh.example") + withKey("trusted_proxies", "[10.0.0.0/8]"), "0.0.0.0:8420", []string{"listen", "public_base_url", "trusted_proxies"}},
		{"purely local", "", "127.0.0.1:8420", nil},
		{"unix socket", "", "unix:/tmp/am.sock", nil},
	} {
		cfg, err := Load(write(t, withKey("listen", strconv.Quote(c.listen))+withKey("registration", "open")+c.extra), nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := cfg.NotLocal(); !slices.Equal(got, c.want) {
			t.Errorf("%s: NotLocal() = %v, want %v", c.name, got, c.want)
		}
	}
	// A default of open is always purely local.
	cfg, err := Load(write(t, withKey("listen", "127.0.0.1:8420")), nil)
	if err != nil || len(cfg.NotLocal()) != 0 {
		t.Errorf("defaulted open: %v, %v", cfg.NotLocal(), err)
	}
}

// listen takes IP literals only, so a host name is not a loopback listener: Issuer refuses it and NotLocal names listen.
func TestConfig_NotLocal_HostNameListen(t *testing.T) {
	if _, err := Load(write(t, withKey("listen", "localhost:8420")), nil); err == nil {
		t.Error("Load accepted a host name in listen")
	}
	if got := (Config{Listen: "localhost:8420"}).NotLocal(); !slices.Equal(got, []string{"listen"}) {
		t.Errorf("NotLocal() = %v", got)
	}
}
