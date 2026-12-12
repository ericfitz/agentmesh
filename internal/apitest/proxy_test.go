//go:build apitest

package apitest

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// roundTrip writes one byte through c and reads it back on peer; it
// reports whether both worked within a second.
func roundTrip(c, peer net.Conn) bool {
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	done := make(chan bool, 1)
	go func() {
		b := make([]byte, 1)
		_, err := peer.Read(b)
		done <- err == nil
	}()
	if _, err := c.Write([]byte{1}); err != nil {
		return false
	}
	return <-done
}

func TestProxy_Gate(t *testing.T) {
	p := newGate()
	a, peerA := net.Pipe()
	t.Cleanup(func() { _ = peerA.Close() })
	live := p.wrap(a)
	if !roundTrip(live, peerA) {
		t.Fatal("a passed socket does not carry bytes")
	}
	p.Stop()
	if _, err := live.Write([]byte{1}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a live socket's write after Stop: %v, want io.ErrClosedPipe (closed)", err)
	}
	b, peerB := net.Pipe()
	t.Cleanup(func() { _ = peerB.Close() })
	if _, err := p.wrap(b).Write([]byte{1}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a socket dialed while stopped: write %v, want io.ErrClosedPipe (closed)", err)
	}
	p.Start()
	c, peerC := net.Pipe()
	t.Cleanup(func() { _ = peerC.Close() })
	again := p.wrap(c)
	if !roundTrip(again, peerC) {
		t.Error("a socket dialed after Start does not carry bytes")
	}
	_ = again.Close()
	p.mu.Lock()
	n := len(p.conns)
	p.mu.Unlock()
	if n != 0 {
		t.Errorf("%d sockets tracked after every one closed", n)
	}
}
