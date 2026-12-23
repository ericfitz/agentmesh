package storetest

import (
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Freezer makes sockets that go silent together: while it is frozen, reads of
// every socket it wrapped block until the read deadline or Close, and writes
// are swallowed, like a peer that stopped answering without closing. Pass
// Wrap to store.OpenForTest or store.SetDialWrapForTest. The zero value is
// ready and thawed.
type Freezer struct{ frozen atomic.Bool }

// Freeze silences every socket wrapped so far and every later one.
func (f *Freezer) Freeze() { f.frozen.Store(true) }

// Thaw lets sockets answer again. A socket closed while frozen stays closed,
// and bytes written while frozen are gone, so a session that was frozen
// mid-call cannot be used again; sessions dialed after the thaw are fine.
func (f *Freezer) Thaw() { f.frozen.Store(false) }

// Frozen reports whether the freezer is frozen.
func (f *Freezer) Frozen() bool { return f.frozen.Load() }

// Wrap returns c as a socket this freezer controls.
func (f *Freezer) Wrap(c net.Conn) net.Conn {
	return &frozenConn{Conn: c, frozen: &f.frozen, closed: make(chan struct{})}
}

type frozenConn struct {
	net.Conn
	frozen    *atomic.Bool
	mu        sync.Mutex
	deadline  time.Time
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *frozenConn) Read(b []byte) (int, error) {
	var tick *time.Ticker
	for c.frozen.Load() {
		if tick == nil {
			tick = time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
		}
		c.mu.Lock()
		dl := c.deadline
		c.mu.Unlock()
		if !dl.IsZero() && time.Now().After(dl) {
			return 0, os.ErrDeadlineExceeded
		}
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-tick.C:
		}
	}
	return c.Conn.Read(b)
}

func (c *frozenConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func (c *frozenConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *frozenConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

// Close closes the underlying socket, which sends a FIN (or RST) to the peer:
// the server sees a closed client. No case built on Freezer therefore models
// a peer that sends nothing at all, only one whose bytes stop arriving.
func (c *frozenConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// Holder makes sockets that hold their first bytes: the first Write of each
// wrapped socket waits for the hold, or for Close (then it fails), before it
// goes out. A slow dial, as a peer that accepts the connection and then takes
// a long time to speak. The zero hold lets everything through.
type Holder struct {
	hold atomic.Int64
	held atomic.Int32
}

// Held counts the sockets whose first write has been held so far.
func (h *Holder) Held() int { return int(h.held.Load()) }

// SetHold sets how long each later socket holds its first write (zero: not at all).
func (h *Holder) SetHold(d time.Duration) { h.hold.Store(int64(d)) }

// Wrap returns c as a socket this holder controls.
func (h *Holder) Wrap(c net.Conn) net.Conn {
	return &heldConn{Conn: c, h: h, hold: time.Duration(h.hold.Load()), closed: make(chan struct{})}
}

type heldConn struct {
	net.Conn
	h         *Holder
	hold      time.Duration
	first     sync.Once
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *heldConn) Write(b []byte) (int, error) {
	var err error
	c.first.Do(func() {
		if c.hold <= 0 {
			return
		}
		c.h.held.Add(1)
		t := time.NewTimer(c.hold)
		defer t.Stop()
		select {
		case <-t.C:
		case <-c.closed:
			err = net.ErrClosed
		}
	})
	if err != nil {
		return 0, err
	}
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	return c.Conn.Write(b)
}

func (c *heldConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
