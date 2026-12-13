package main

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/middleware"
)

// TestRule_api_35_OnlyPlainLoopback (the listener's side): only a TCP
// listener without TLS on a loopback IP address is PlainLoopback. A wildcard
// address is Other, so a connection that reaches 127.0.0.1 through it is not
// checked (api-35's first edge).
func TestRule_api_35_OnlyPlainLoopback(t *testing.T) {
	tcp := func(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 8420} }
	cases := []struct {
		name string
		addr net.Addr
		tls  bool
		want middleware.ListenerKind
	}{
		{"127.0.0.1", tcp("127.0.0.1"), false, middleware.PlainLoopback},
		{"127.9.9.9", tcp("127.9.9.9"), false, middleware.PlainLoopback},
		{"::1", tcp("::1"), false, middleware.PlainLoopback},
		{"127.0.0.1 with TLS", tcp("127.0.0.1"), true, middleware.Other},
		{"::1 with TLS", tcp("::1"), true, middleware.Other},
		{"0.0.0.0", tcp("0.0.0.0"), false, middleware.Other},
		{"::", tcp("::"), false, middleware.Other},
		{"192.0.2.1", tcp("192.0.2.1"), false, middleware.Other},
		{"unix socket", &net.UnixAddr{Name: "/run/agentmesh.sock", Net: "unix"}, false, middleware.Other},
		{"no IP", &net.TCPAddr{Port: 8420}, false, middleware.Other},
	}
	for _, c := range cases {
		if got := listenerKind(c.addr, c.tls); got != c.want {
			t.Errorf("%s: kind %v, want %v", c.name, got, c.want)
		}
	}
}

// rawStatus sends head (request line and headers) over a new connection to
// addr and returns the status line and the body of the one answer.
func rawStatus(t *testing.T, addr, head string) (status, body string) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(head + "\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.Status, string(b)
}

// TestHostCheck_ListenerWiring: newServer wires the listener's kind into every connection: a plain loopback
// listener refuses a foreign Host in each request form, and a TLS listener does
// not check (api-35).
func TestHostCheck_ListenerWiring(t *testing.T) {
	h, _ := stubHandler(t, func(d *httpserver.Deps) { d.IssuerHost = "mesh.example" })
	loop := startServer(t, config.Config{Listen: "127.0.0.1:0"}, h, headerTimeout).Addr().String()

	for name, head := range map[string]string{
		"foreign Host":  "GET /livez HTTP/1.1\r\nHost: evil-marker.example",
		"HTTP/1.0":      "GET /livez HTTP/1.0",
		"absolute form": "GET http://evil-marker.example/livez HTTP/1.1\r\nHost: 127.0.0.1",
	} {
		status, body := rawStatus(t, loop, head)
		if !strings.HasPrefix(status, "400") || !strings.Contains(body, "host not allowed") || strings.Contains(body, "evil-marker") {
			t.Errorf("%s: %s %s", name, status, body)
		}
	}
	for name, head := range map[string]string{
		"loopback literal": "GET /livez HTTP/1.1\r\nHost: " + loop,
		"localhost":        "GET /livez HTTP/1.1\r\nHost: LOCALHOST",
		"issuer host":      "GET /livez HTTP/1.1\r\nHost: mesh.example:9000",
		"absolute form ok": "GET http://127.0.0.1/livez HTTP/1.1\r\nHost: evil-marker.example",
	} {
		if status, body := rawStatus(t, loop, head); !strings.HasPrefix(status, "200") {
			t.Errorf("%s: %s %s", name, status, body)
		}
	}

	// A TLS listener, even on 127.0.0.1, is kind Other: not checked. (A plain
	// listener on a wildcard address does not start: the listener rule refuses it.)
	cfg, pool := tlsConfig(t)
	tlsAddr := startServer(t, cfg, h, headerTimeout).Addr().String()
	conn, err := (&tls.Dialer{Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}).DialContext(t.Context(), "tcp", tlsAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("GET /livez HTTP/1.1\r\nHost: evil-marker.example\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("TLS listener: %s", resp.Status)
	}
}
