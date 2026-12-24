package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
	"github.com/ericfitz/agentmesh/internal/secret"
)

// The http.Server's bounds. There is no ReadTimeout (the chain's body read
// deadline bounds every body) and no WriteTimeout (part 2's watch holds
// responses open).
const (
	headerTimeout  = 10 * time.Second
	idleTimeout    = 120 * time.Second
	maxHeaderBytes = 65536
	// h2MaxStreams caps the streams of one HTTP/2 connection: each stream may
	// buffer up to max_request_bytes while its body is read under the body
	// timeout, so the cap bounds what one connection can hold.
	h2MaxStreams = 32
	// Shutdown budget: httpDrainTimeout (6.5 s, clear of net/http's 5 s + 500 ms
	// idle-new-connection close edge) + pollerStopTimeout (2.5 s, 1 s above
	// store.AbortGrace = 1.5 s) = 9 s, leaving 1 s margin for db.Close and exit
	// inside shutdownTimeout (10 s).
	shutdownTimeout   = 10 * time.Second
	httpDrainTimeout  = 6500 * time.Millisecond
	pollerStopTimeout = 2500 * time.Millisecond
)

// checkListenRule is the design's TLS rule: with TLS any IP literal; without
// it only a loopback IP (127.0.0.0/8, ::1) or a Unix socket. listen never
// takes a host name, so the rule is judged on a parsed IP.
func checkListenRule(listen string, withTLS bool) error {
	if err := config.ValidListen(listen); err != nil {
		return err
	}
	if strings.HasPrefix(listen, "unix:") || withTLS {
		return nil
	}
	ap := netip.MustParseAddrPort(listen) // ValidListen parsed it
	if !ap.Addr().Unmap().IsLoopback() {
		return errors.New("listen: plain HTTP is allowed only on a loopback IP or a Unix socket; set tls_cert_file and tls_key_file")
	}
	return nil
}

// loadKeyPair loads the certificate and its key. The key is opened once, so
// the bytes read are those of the file whose mode was checked.
func loadKeyPair(certFile, keyFile string) (tls.Certificate, error) {
	refused := errors.New("tls_cert_file and tls_key_file do not load as a certificate and its key")
	f, err := os.Open(keyFile) //nolint:gosec // the operator names the key file
	if err != nil {
		return tls.Certificate{}, refused
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return tls.Certificate{}, refused
	}
	if err := secret.CheckMode(fi); err != nil {
		return tls.Certificate{}, fmt.Errorf("tls_key_file: %w", err)
	}
	key, err := io.ReadAll(f)
	if err != nil {
		return tls.Certificate{}, refused
	}
	certPEM, err := os.ReadFile(certFile) //nolint:gosec // the operator names the certificate file
	if err != nil {
		return tls.Certificate{}, refused
	}
	cert, err := tls.X509KeyPair(certPEM, key)
	if err != nil {
		return tls.Certificate{}, refused
	}
	return cert, nil
}

// server is the http.Server on its open listener.
type server struct {
	srv          *http.Server
	ln           net.Listener
	tls          *tls.Config
	log          *slog.Logger
	draining     chan struct{}
	drainOnce    sync.Once
	drainTimeout time.Duration
	connMu       sync.Mutex
	conns        map[net.Conn]struct{}
}

// newServer checks the listener rule, opens the listener and builds the
// http.Server around h. header is the ReadHeaderTimeout (headerTimeout in
// production).
func newServer(cfg config.Config, h http.Handler, log *slog.Logger, header time.Duration) (*server, error) {
	if err := checkListenRule(cfg.Listen, cfg.TLS()); err != nil {
		return nil, err
	}
	var tlsCfg *tls.Config
	if cfg.TLS() {
		cert, err := loadKeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, err
		}
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}
	path, unix := strings.CutPrefix(cfg.Listen, "unix:")
	var ln net.Listener
	var err error
	if unix {
		ln, err = listenUnix(path)
	} else {
		ln, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", cfg.Listen)
		if err != nil {
			err = fmt.Errorf("listen: cannot listen on %s", cfg.Listen)
		}
	}
	if err != nil {
		return nil, err
	}
	if unix {
		// Ruling 6: every Unix socket peer has one fixed limiter key.
		inner := h
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = ratelimit.UnixPeer
			inner.ServeHTTP(w, r)
		})
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	kind := listenerKind(ln.Addr(), tlsCfg != nil)
	s := &server{
		ln:           ln,
		tls:          tlsCfg,
		log:          log,
		draining:     make(chan struct{}),
		drainTimeout: httpDrainTimeout,
		conns:        map[net.Conn]struct{}{},
	}
	// net/http answers OPTIONS * and malformed request lines itself, outside
	// the handler chain (no problem body, no request id): accepted, not wrapped.
	s.srv = &http.Server{
		Handler:           h,
		ReadHeaderTimeout: header,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: h2MaxStreams},
		ErrorLog:          stdlog.New(transportLog{log: log}, "", 0),
		TLSConfig:         tlsCfg,
		// Each connection carries its listener's kind for the Host check (api-35).
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return middleware.WithListenerKind(ctx, kind)
		},
		ConnState: func(c net.Conn, st http.ConnState) {
			s.connMu.Lock()
			switch st {
			case http.StateNew:
				s.conns[c] = struct{}{}
			case http.StateHijacked, http.StateClosed:
				delete(s.conns, c)
			}
			s.connMu.Unlock()
		},
	}
	return s, nil
}

// umaskMu serializes the umask change: it is process-wide.
var umaskMu sync.Mutex

// listenUnix takes the socket's lock (lockSocket), replaces a stale socket
// at path (one whose dial is refused), refuses a live socket or anything else
// there, and binds under a umask of 0177, so the socket is 0600 from the
// start (bind creates it 0777 less the umask: 077 would leave 0700; no chmod
// after the bind, which would leave a window). The lock is held until the
// returned listener is closed.
func listenUnix(path string) (net.Listener, error) {
	lock, err := lockSocket(path)
	if err != nil {
		return nil, err
	}
	ln, err := bindUnix(path)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return &lockedListener{Listener: ln, lock: lock}, nil
}

// lockSocket takes an exclusive, non-blocking flock on <path>.lock, so two
// servers (two processes) never judge and replace the same socket at once:
// the loser is refused before it looks at the socket. The file is created
// 0600 under the same umask as the socket; O_NOFOLLOW refuses a planted
// symlink and O_NONBLOCK keeps a planted FIFO from blocking the open, and
// anything but a regular file is refused. The file is left in place at
// shutdown: removing it would let a third server lock a new file while a
// second still holds the old one.
func lockSocket(path string) (*os.File, error) {
	umaskMu.Lock()
	old := syscall.Umask(0o177)
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600) //nolint:gosec // the operator names the socket path
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, errors.New("listen: cannot open the Unix socket's lock file (it must be a regular file, not a symlink)")
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("listen: the Unix socket's lock file is not a regular file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // an fd fits in int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("listen: another server holds the Unix socket's lock")
		}
		return nil, errors.New("listen: cannot lock the Unix socket's lock file")
	}
	return f, nil
}

// lockedListener releases the socket's lock after the listener closes.
type lockedListener struct {
	net.Listener
	lock *os.File
	once sync.Once
	err  error
}

func (l *lockedListener) Close() error {
	l.once.Do(func() {
		l.err = l.Listener.Close()
		_ = l.lock.Close() // closing the file releases the flock
	})
	return l.err
}

// bindUnix replaces a stale socket at path and binds; the caller holds the
// socket's lock.
func bindUnix(path string) (net.Listener, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("listen: the Unix socket path exists and is not a socket")
		}
		// Only a socket nothing listens on is replaced: a dial that is
		// refused. A live server's socket, or one that cannot be judged, is
		// left alone. The check and the removal are not atomic, so the
		// socket's parent directory must be writable only by the service user.
		if err := staleSocket(path); err != nil {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, errors.New("listen: cannot remove the stale socket")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("listen: cannot inspect the Unix socket path")
	}
	umaskMu.Lock()
	old := syscall.Umask(0o177)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, errors.New("listen: cannot listen on the Unix socket")
	}
	return ln, nil
}

// staleSocket reports nil when a dial of path is refused (ECONNREFUSED).
func staleSocket(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err == nil {
		_ = c.Close()
		return errors.New("listen: a server is already listening on the Unix socket")
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil
	}
	return errors.New("listen: the existing Unix socket cannot be judged stale; it is left alone")
}

// transportLog is http.Server's ErrorLog sink. net/http's text can quote
// the client's bytes (a bogus HTTP/2 greeting, say), so it is never written:
// each line becomes one fixed message with a category from its prefix.
type transportLog struct{ log *slog.Logger }

func (t transportLog) Write(p []byte) (int, error) {
	category := "other"
	switch {
	case bytes.HasPrefix(p, []byte("http: TLS handshake error")):
		category = "tls_handshake"
	case bytes.HasPrefix(p, []byte("http2:")):
		category = "http2"
	}
	t.log.Warn("http transport error", slog.String("category", category))
	return len(p), nil
}

// Addr is the listener's address.
func (s *server) Addr() net.Addr { return s.ln.Addr() }

func (s *server) closeDraining() {
	s.drainOnce.Do(func() { close(s.draining) })
}

func (s *server) openConns() int {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return len(s.conns)
}

// Run serves until ctx ends, then closes the drain signal so held responses
// (such as watch) can finish cleanly and shuts down within drainTimeout. A
// drain timeout forces remaining connections closed, logs an error with the
// count of closed connections and returns nil so SIGTERM with a lingering
// client exits 0 rather than looking like a crash.
func (s *server) Run(ctx context.Context) error {
	errc := make(chan error, 1)
	go func() {
		if s.tls != nil {
			errc <- s.srv.ServeTLS(s.ln, "", "")
		} else {
			errc <- s.srv.Serve(s.ln)
		}
	}()
	select {
	case err := <-errc:
		s.closeDraining()
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	s.closeDraining()
	sctx, cancel := context.WithTimeout(context.Background(), s.drainTimeout)
	defer cancel()
	err := s.srv.Shutdown(sctx)
	remaining := 0
	if err != nil {
		remaining = s.openConns()
		_ = s.srv.Close()
	}
	<-errc
	if errors.Is(err, context.DeadlineExceeded) {
		s.log.Error("shutdown timed out; closed remaining connections", slog.Int("closed_connections", remaining))
		return nil
	}
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// listenerKind is the kind of the listener bound at addr (api-35): a TCP
// listener without TLS on a loopback IP address is PlainLoopback; a wildcard
// address, any other address, TLS and a Unix socket are Other.
func listenerKind(addr net.Addr, useTLS bool) middleware.ListenerKind {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || useTLS {
		return middleware.Other
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok || ip.Zone() != "" || !ip.IsLoopback() {
		return middleware.Other
	}
	return middleware.PlainLoopback
}
