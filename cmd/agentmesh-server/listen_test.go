package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestListenRule(t *testing.T) {
	plainOK := []string{"127.0.0.1:8420", "127.8.9.1:1", "[::1]:8420", "unix:/tmp/x.sock"}
	tlsOnly := []string{"0.0.0.0:8420", "192.168.1.5:8420", "[::]:8420"}
	never := []string{"localhost:8420", ":8420"}
	for _, l := range plainOK {
		if err := checkListenRule(l, false); err != nil {
			t.Errorf("%s plain: %v", l, err)
		}
	}
	for _, l := range tlsOnly {
		if err := checkListenRule(l, false); err == nil || !strings.Contains(err.Error(), "listen") {
			t.Errorf("%s plain: err = %v, want a refusal naming listen", l, err)
		}
		if err := checkListenRule(l, true); err != nil {
			t.Errorf("%s TLS: %v", l, err)
		}
	}
	for _, l := range never {
		for _, tl := range []bool{false, true} {
			if err := checkListenRule(l, tl); err == nil || !strings.Contains(err.Error(), "listen") {
				t.Errorf("%s (TLS %v): err = %v, want a refusal naming listen", l, tl, err)
			}
		}
	}
}

// fakeAuth knows one token.
type fakeAuth struct{ hash string }

func (f fakeAuth) Lookup(_ context.Context, hash string) (access.Principal, error) {
	if hash == f.hash {
		return access.NewPrincipal(1, "agent-1", access.Agent, false, nil, time.Now().Add(time.Hour)), nil
	}
	return access.Principal{}, tokens.ErrNotFound
}

// stubHandler is the chain around the stub with a fake authenticator; it
// returns the handler and the token the authenticator knows.
func stubHandler(t *testing.T, mod func(*httpserver.Deps)) (http.Handler, string) {
	t.Helper()
	raw, hash, err := tokens.New()
	if err != nil {
		t.Fatal(err)
	}
	d := httpserver.Deps{
		Log: middleware.NewLogger(io.Discard, slog.LevelInfo), Impl: handlerstest.New(), Implemented: handlerstest.Implemented,
		Auth: fakeAuth{hash: hash}, StoreClass: pg.Dialect{}.Classify, AuthLookups: 1, MaxRequestBytes: 1 << 20, Now: time.Now,
	}
	if mod != nil {
		mod(&d)
	}
	h, err := httpserver.New(d)
	if err != nil {
		t.Fatal(err)
	}
	return h, raw
}

// startServer opens the real listener for cfg and serves h until the test ends.
func startServer(t *testing.T, cfg config.Config, h http.Handler, header time.Duration) *server {
	t.Helper()
	s, err := newServer(cfg, h, slog.New(slog.DiscardHandler), header)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return s
}

// certFiles writes a self-signed certificate for 127.0.0.1 and its key.
func certFiles(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

func tlsConfig(t *testing.T) (config.Config, *x509.CertPool) {
	c, k, pool := certFiles(t)
	return config.Config{Listen: "127.0.0.1:0", TLSCertFile: c, TLSKeyFile: k}, pool
}

func TestServe_RefusesOpenTLSKey(t *testing.T) {
	cert, key, _ := certFiles(t)
	if err := os.Chmod(key, 0o644); err != nil { //nolint:gosec // the mode under test
		t.Fatal(err)
	}
	cfg := config.Config{Listen: "127.0.0.1:0", TLSCertFile: cert, TLSKeyFile: key}
	s, err := newServer(cfg, http.NotFoundHandler(), slog.New(slog.DiscardHandler), time.Second)
	if !errors.Is(err, secret.ErrTooOpen) || s != nil {
		t.Fatalf("newServer with a 0644 key: %v, want ErrTooOpen", err)
	}
}

func TestServe_TLSMinVersion(t *testing.T) {
	cfg, pool := tlsConfig(t)
	h, _ := stubHandler(t, nil)
	s := startServer(t, cfg, h, headerTimeout)
	dial := func(maxV uint16) error {
		c, err := (&tls.Dialer{Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS10, MaxVersion: maxV}}).DialContext(t.Context(), "tcp", s.Addr().String()) //nolint:gosec // the test offers old versions on purpose
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	err := dial(tls.VersionTLS11)
	if err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Errorf("TLS 1.1 handshake: err = %v, want the server's protocol version alert", err)
	}
	if err := dial(tls.VersionTLS12); err != nil {
		t.Errorf("TLS 1.2 handshake: %v", err)
	}
}

// shortDir is a directory for sockets: macOS caps a socket path at 104 bytes.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "am") //nolint:usetesting // t.TempDir is too long for a socket path on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func unixClient(path string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
}

func TestServe_UnixSocket(t *testing.T) {
	h, _ := stubHandler(t, nil)
	t.Run("mode_and_livez", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		startServer(t, config.Config{Listen: "unix:" + path}, h, headerTimeout)
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
			t.Errorf("socket mode = %v, want a socket with 0600", fi.Mode())
		}
		resp, err := getURL(t, unixClient(path), "http://unix/livez")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("/livez = %d", resp.StatusCode)
		}
	})
	t.Run("stale_socket_replaced", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		old.SetUnlinkOnClose(false)
		_ = old.Close()
		startServer(t, config.Config{Listen: "unix:" + path}, h, headerTimeout)
		resp, err := getURL(t, unixClient(path), "http://unix/livez")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	})
	t.Run("live_socket_refused", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		startServer(t, config.Config{Listen: "unix:" + path}, h, headerTimeout)
		_, err := newServer(config.Config{Listen: "unix:" + path}, h, slog.New(slog.DiscardHandler), headerTimeout)
		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("second start: err = %v, want a refusal naming listen", err)
		}
		resp, err := getURL(t, unixClient(path), "http://unix/livez") //nolint:bodyclose // getURL closes the body
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("the first server no longer answers: %v", err)
		}
	})
	// Another process holds the socket's lock (here, a
	// separate open of the lock file, which conflicts on flock). Even a stale
	// socket at the path is then left alone: its owner may be between its
	// removal and its bind.
	t.Run("lock_held_refused", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		old.SetUnlinkOnClose(false)
		_ = old.Close()
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lf.Close() }()
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a small fd
			t.Fatal(err)
		}
		_, err = newServer(config.Config{Listen: "unix:" + path}, h, slog.New(slog.DiscardHandler), headerTimeout)
		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("err = %v, want a refusal naming listen", err)
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("the socket was replaced or removed: %v", err)
		}
	})
	t.Run("two_starts_one_wins", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		startServer(t, config.Config{Listen: "unix:" + path}, h, headerTimeout)
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = listenUnix(path)
		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("second listenUnix: err = %v, want a refusal naming listen", err)
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("the loser touched the winner's socket: %v", err)
		}
		resp, err := getURL(t, unixClient(path), "http://unix/livez") //nolint:bodyclose // getURL closes the body
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("the first server no longer answers: %v", err)
		}
		fi, err := os.Lstat(path + ".lock")
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("lock file: %v %v, want a regular 0600 file", fi, err)
		}
	})
	t.Run("lock_symlink_refused", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s.sock")
		target := filepath.Join(dir, "target")
		if err := os.Symlink(target, path+".lock"); err != nil {
			t.Fatal(err)
		}
		_, err := listenUnix(path)
		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("err = %v, want a refusal naming listen", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the symlink's target was created: %v", err)
		}
	})
	// A socket whose dial fails with EACCES (mode 000) cannot
	// be judged stale: the start is refused and the socket is left alone.
	t.Run("unreachable_socket_left_alone", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores the socket's mode")
		}
		path := filepath.Join(shortDir(t), "s.sock")
		old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		old.SetUnlinkOnClose(false)
		_ = old.Close()
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = listenUnix(path)
		if err == nil || !strings.Contains(err.Error(), "cannot be judged stale") {
			t.Fatalf("err = %v, want the cannot-be-judged refusal", err)
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("the socket was replaced or removed: %v", err)
		}
	})
	// Closing the listener releases the socket's lock: a new start on the same
	// path succeeds (the lock file stays, unlocked).
	t.Run("close_releases_lock", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		first, err := listenUnix(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := listenUnix(path); err == nil {
			t.Fatal("a second start succeeded while the first held the lock")
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		second, err := listenUnix(path)
		if err != nil {
			t.Fatalf("start after the first listener closed: %v", err)
		}
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("regular_file_refused", func(t *testing.T) {
		path := filepath.Join(shortDir(t), "s.sock")
		if err := os.WriteFile(path, []byte("keep"), 0o644); err != nil { //nolint:gosec // a test file
			t.Fatal(err)
		}
		_, err := newServer(config.Config{Listen: "unix:" + path}, h, slog.New(slog.DiscardHandler), headerTimeout)
		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("err = %v, want a refusal naming listen", err)
		}
		if b, _ := os.ReadFile(path); string(b) != "keep" { //nolint:gosec // the test's own file
			t.Errorf("the file changed: %q", b)
		}
	})
}

// Ruling 6: every peer on a Unix socket has the fixed limiter key "unix".
func TestServe_UnixPeerKey(t *testing.T) {
	path := filepath.Join(shortDir(t), "s.sock")
	got := make(chan string, 2)
	probe := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- r.RemoteAddr
		got <- ratelimit.SourceAddress(r, nil)
	})
	startServer(t, config.Config{Listen: "unix:" + path}, probe, headerTimeout)
	resp, err := getURL(t, unixClient(path), "http://unix/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if a, k := <-got, <-got; a != ratelimit.UnixPeer || k != "unix" {
		t.Errorf("RemoteAddr %q, key %q; want unix, unix", a, k)
	}
}

// closedWithin reads c until it is closed by the peer, failing if that takes
// longer than d.
func closedWithin(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the connection was still open after %v", d)
	}
}

const createChannel = "/v1/channels"

func TestServe_SlowBodyClosed(t *testing.T) {
	mod := func(d *httpserver.Deps) { d.BodyReadTimeout = 200 * time.Millisecond }
	t.Run("http1", func(t *testing.T) {
		h, tok := stubHandler(t, mod)
		s := startServer(t, config.Config{Listen: "127.0.0.1:0"}, h, headerTimeout)
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "POST "+createChannel+" HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+tok+
			"\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"n"); err != nil {
			t.Fatal(err)
		}
		resp := readResponse(t, c, time.Second)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status %d, want 400 (the token was accepted and the body timed out)", resp.StatusCode)
		}
		closedWithin(t, c, time.Second)
	})
	t.Run("http2", func(t *testing.T) {
		h, tok := stubHandler(t, mod)
		cfg, pool := tlsConfig(t)
		s := startServer(t, cfg, h, headerTimeout)
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
		defer tr.CloseIdleConnections()
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		go func() { _, _ = io.WriteString(pw, "{\"n") }()
		req, err := http.NewRequestWithContext(t.Context(), "POST", "https://"+s.Addr().String()+createChannel, pr)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = 100
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		start := time.Now()
		resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("protocol %s, want HTTP/2", resp.Proto)
		}
		if el := time.Since(start); el > time.Second || resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status %d after %v; want 400 within 1s", resp.StatusCode, el)
		}
	})
}

// readResponse reads one HTTP/1.1 response from c within d.
func readResponse(t *testing.T, c net.Conn, d time.Duration) *http.Response {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no response within %v: %v", d, err)
	}
	return resp
}

// endlessChunks sends chunks on c until it fails or stop closes.
func endlessChunks(c net.Conn, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		if _, err := io.WriteString(c, "400\r\n"+strings.Repeat("x", 1024)+"\r\n"); err != nil {
			return
		}
	}
}

func TestServe_UnreadBodyClosed(t *testing.T) {
	h, _ := stubHandler(t, func(d *httpserver.Deps) { d.Limits.AuthPerMinute = 1 })
	s := startServer(t, config.Config{Listen: "127.0.0.1:0"}, h, headerTimeout)
	send := func(t *testing.T, head string, wantStatus int, wantBody string) {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		start := time.Now()
		if _, err := io.WriteString(c, head+"Host: 127.0.0.1\r\nTransfer-Encoding: chunked\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		defer close(stop)
		go endlessChunks(c, stop)
		resp := readResponse(t, c, time.Second)
		defer func() { _ = resp.Body.Close() }()
		el := time.Since(start)
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != wantStatus || !resp.Close || el > 200*time.Millisecond {
			t.Errorf("status %d, Connection: close %v, after %v; want %d with close in under 200ms", resp.StatusCode, resp.Close, el, wantStatus)
		}
		if !bytes.Contains(body, []byte(wantBody)) {
			t.Errorf("body %s, want it to hold %s", body, wantBody)
		}
		closedWithin(t, c, time.Second)
	}
	t.Run("no_token", func(t *testing.T) {
		send(t, "POST "+createChannel+" HTTP/1.1\r\nContent-Type: application/json\r\n", http.StatusUnauthorized, "unauthenticated")
	})
	t.Run("auth_limit", func(t *testing.T) {
		head := "POST /oauth/token HTTP/1.1\r\nContent-Type: application/x-www-form-urlencoded\r\n"
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, head+"Host: 127.0.0.1\r\nContent-Length: 0\r\n\r\n")
		first := readResponse(t, c, 2*time.Second)
		_ = first.Body.Close()
		_ = c.Close()
		send(t, head, http.StatusTooManyRequests, "temporarily_unavailable")
	})
}

func TestServe_SlowHeaderClosed(t *testing.T) {
	h, _ := stubHandler(t, nil)
	s := startServer(t, config.Config{Listen: "127.0.0.1:0"}, h, 200*time.Millisecond)
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, "GET /li"); err != nil {
		t.Fatal(err)
	}
	closedWithin(t, c, time.Second)
}

// Ruling 2: the server's SETTINGS frame announces 32 concurrent streams.
func TestServe_HTTP2MaxStreams(t *testing.T) {
	cfg, pool := tlsConfig(t)
	h, _ := stubHandler(t, nil)
	s := startServer(t, cfg, h, headerTimeout)
	conn, err := (&tls.Dialer{Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}}}).DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := conn.(*tls.Conn) //nolint:forcetypeassert // a tls.Dialer returns a *tls.Conn
	defer func() { _ = c.Close() }()
	if p := c.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("ALPN %q, want h2", p)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	// The client preface and an empty SETTINGS frame.
	if _, err := c.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), 0, 0, 0, 4, 0, 0, 0, 0, 0)); err != nil {
		t.Fatal(err)
	}
	var hdr [9]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		t.Fatal(err)
	}
	n := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
	if hdr[3] != 4 {
		t.Fatalf("first frame type %d, want SETTINGS", hdr[3])
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(c, payload); err != nil {
		t.Fatal(err)
	}
	for i := 0; i+6 <= len(payload); i += 6 {
		if binary.BigEndian.Uint16(payload[i:]) == 3 { // SETTINGS_MAX_CONCURRENT_STREAMS
			if v := binary.BigEndian.Uint32(payload[i+2:]); v != h2MaxStreams || h2MaxStreams != 32 {
				t.Fatalf("MAX_CONCURRENT_STREAMS = %d, want 32", v)
			}
			return
		}
	}
	t.Fatal("the SETTINGS frame has no MAX_CONCURRENT_STREAMS")
}

func TestServe_HTTPServerSettings(t *testing.T) {
	h, _ := stubHandler(t, nil)
	s, err := newServer(config.Config{Listen: "127.0.0.1:0"}, h, slog.New(slog.DiscardHandler), headerTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.ln.Close() }()
	if s.srv.ReadHeaderTimeout != 10*time.Second || s.srv.IdleTimeout != 120*time.Second || s.srv.MaxHeaderBytes != 65536 ||
		s.srv.ReadTimeout != 0 || s.srv.WriteTimeout != 0 || s.srv.ErrorLog == nil {
		t.Errorf("server settings: header %v idle %v max header %d read %v write %v errorlog %v",
			s.srv.ReadHeaderTimeout, s.srv.IdleTimeout, s.srv.MaxHeaderBytes, s.srv.ReadTimeout, s.srv.WriteTimeout, s.srv.ErrorLog)
	}
}

// getURL GETs u with c and closes the body.
func getURL(t *testing.T, c *http.Client, u string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return resp, err
}

// lockedBuf is a log sink safe for the server's goroutines.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// Transport errors are logged as one fixed message with a category; the
// client's bytes, which net/http quotes, never reach the log.
func TestServe_TransportErrorsNotLogged(t *testing.T) {
	const marker = "MARKER-7c1e-client-bytes"
	cfg, pool := tlsConfig(t)
	h, _ := stubHandler(t, nil)
	var logs lockedBuf
	s, err := newServer(cfg, h, middleware.NewLogger(&logs, slog.LevelDebug), headerTimeout)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()

	// An invalid HTTP/2 preface over TLS.
	conn, err := (&tls.Dialer{Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}}}).DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, marker+" is not a preface\r\n\r\n")
	closedWithin(t, conn, 2*time.Second)
	_ = conn.Close()
	// A ClientHello that is not one.
	raw, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(raw, "\x16\x03\x01\x00\x20"+marker+"-padding-padding")
	closedWithin(t, raw, 2*time.Second)
	_ = raw.Close()

	deadline := time.Now().Add(3 * time.Second)
	for strings.Count(logs.String(), "http transport error") < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	out := logs.String()
	if strings.Contains(out, "MARKER") {
		t.Fatalf("the log holds the client's bytes: %s", out)
	}
	for _, want := range []string{`"category":"http2"`, `"category":"tls_handshake"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %s: %s", want, out)
		}
	}
}

// Regression test for #45: an http.Server Shutdown timeout on SIGTERM must
// close remaining connections, log an error with the closed-connection count
// (visible even at log_level error) and return nil (exit 0), not an error (exit 1).
func TestServe_ShutdownTimeoutExitsCleanly(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	var logs lockedBuf
	s, err := newServer(config.Config{Listen: "127.0.0.1:0"}, h, middleware.NewLogger(&logs, slog.LevelError), headerTimeout)
	if err != nil {
		t.Fatal(err)
	}
	s.drainTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		_, _ = getURL(t, &http.Client{}, "http://"+s.Addr().String()+"/held") //nolint:bodyclose // getURL closes the body
	}()
	<-entered
	begun := time.Now()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error on shutdown timeout: %v (want nil so serve exits 0)", err)
		}
		if elapsed := time.Since(begun); elapsed > 2*time.Second {
			t.Errorf("Run took %v with 100 ms drainTimeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after shutdown timeout")
	}
	<-reqDone
	out := logs.String()
	if !strings.Contains(out, "shutdown timed out") || !strings.Contains(out, `"closed_connections":1`) {
		t.Errorf("error-level logs lack shutdown timeout or closed_connections=1: %s", out)
	}
}

// Regression test for #45: shutdown closes the drain channel first so held
// responses (such as watch) exit immediately without canceling normal in-flight
// requests.
func TestServe_ShutdownClosesHeldResponsesFirst(t *testing.T) {
	heldEntered := make(chan struct{})
	heldDone := make(chan int, 1)
	normalEntered := make(chan struct{})
	normalRelease := make(chan struct{})
	normalCtxErr := make(chan error, 1)
	normalDone := make(chan int, 1)

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/held":
			close(heldEntered)
			select {
			case <-middleware.Draining(r.Context()):
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
			}
		case "/normal":
			close(normalEntered)
			<-normalRelease
			normalCtxErr <- r.Context().Err()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	var logs lockedBuf
	s, err := newServer(config.Config{Listen: "127.0.0.1:0"}, h, middleware.NewLogger(&logs, slog.LevelDebug), headerTimeout)
	if err != nil {
		t.Fatal(err)
	}
	s.drainTimeout = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	go func() {
		resp, err := getURL(t, &http.Client{}, "http://"+s.Addr().String()+"/held") //nolint:bodyclose // getURL closes the body
		if err != nil {
			heldDone <- -1
			return
		}
		heldDone <- resp.StatusCode
	}()
	go func() {
		resp, err := getURL(t, &http.Client{}, "http://"+s.Addr().String()+"/normal") //nolint:bodyclose // getURL closes the body
		if err != nil {
			normalDone <- -1
			return
		}
		normalDone <- resp.StatusCode
	}()

	<-heldEntered
	<-normalEntered
	cancel()

	select {
	case code := <-heldDone:
		if code != http.StatusNoContent {
			t.Fatalf("held response status = %d, want 204", code)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("held response did not unblock when drain began")
	}

	close(normalRelease)
	if err := <-normalCtxErr; err != nil {
		t.Errorf("normal in-flight request context canceled during drain: %v", err)
	}
	if code := <-normalDone; code != http.StatusOK {
		t.Errorf("normal in-flight request status = %d, want 200", code)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after both requests completed")
	}
	if strings.Contains(logs.String(), "shutdown timed out") {
		t.Errorf("unexpected shutdown timeout warning: %s", logs.String())
	}
}

func TestServe_ShutdownBudget(t *testing.T) {
	if httpDrainTimeout+pollerStopTimeout > shutdownTimeout || shutdownTimeout != 10*time.Second || shutdownTimeout-(httpDrainTimeout+pollerStopTimeout) < time.Second {
		t.Fatalf("httpDrainTimeout (%v) + pollerStopTimeout (%v) must leave at least 1 s inside shutdownTimeout (%v, want 10s)",
			httpDrainTimeout, pollerStopTimeout, shutdownTimeout)
	}
	if pollerStopTimeout < store.AbortGrace+time.Second {
		t.Fatalf("pollerStopTimeout (%v) must exceed store.AbortGrace (%v) by at least 1 s",
			pollerStopTimeout, store.AbortGrace)
	}
}
