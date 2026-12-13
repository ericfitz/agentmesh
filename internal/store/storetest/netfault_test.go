package storetest

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

func pipe(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		got <- c
	}()
	client, err = new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server = <-got
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return client, server
}

// A frozen socket swallows writes, ends a read at its deadline or its close,
// and works again after the thaw.
func TestFreezer(t *testing.T) {
	var f Freezer
	client, server := pipe(t)
	c := f.Wrap(client)
	f.Freeze()
	if !f.Frozen() {
		t.Fatal("not frozen")
	}
	if n, err := c.Write([]byte("lost")); n != 4 || err != nil {
		t.Fatalf("a frozen write = %d, %v; want it swallowed", n, err)
	}
	_ = server.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _ := server.Read(make([]byte, 8)); n != 0 {
		t.Fatalf("the peer read %d bytes of a frozen write", n)
	}
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	begun := time.Now()
	if _, err := c.Read(make([]byte, 8)); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(begun) > time.Second {
		t.Fatalf("a frozen read = %v after %v, want the deadline", err, time.Since(begun))
	}
	_ = c.SetReadDeadline(time.Time{})
	done := make(chan error, 1)
	go func() { _, err := c.Read(make([]byte, 8)); done <- err }()
	time.Sleep(50 * time.Millisecond)
	_ = c.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("a frozen read ended by Close = %v, want net.ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not end the frozen read")
	}
	f.Thaw()
	client2, server2 := pipe(t)
	c2 := f.Wrap(client2)
	if _, err := c2.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2)
	_ = server2.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := server2.Read(b); n != 2 || err != nil {
		t.Fatalf("after the thaw the peer read %d, %v", n, err)
	}
}

// A held socket sends its first write after the hold, a close ends the hold,
// and no hold lets writes through at once.
func TestHolder(t *testing.T) {
	var h Holder
	client, server := pipe(t)
	c := h.Wrap(client)
	if _, err := c.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	h.SetHold(300 * time.Millisecond)
	client2, server2 := pipe(t)
	c2 := h.Wrap(client2)
	begun := time.Now()
	if _, err := c2.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begun); d < 250*time.Millisecond {
		t.Fatalf("the first write was held %v, want at least 300 ms", d)
	}
	begun = time.Now()
	if _, err := c2.Write([]byte("c")); err != nil || time.Since(begun) > 200*time.Millisecond {
		t.Fatalf("the second write = %v after %v, want it at once", err, time.Since(begun))
	}
	buf := make([]byte, 2)
	_ = server2.SetReadDeadline(time.Now().Add(time.Second))
	if n, _ := server2.Read(buf); n < 1 {
		t.Fatal("the held bytes never arrived")
	}
	_ = server
	h.SetHold(time.Hour)
	client3, _ := pipe(t)
	c3 := h.Wrap(client3)
	res := make(chan error, 1)
	go func() { _, err := c3.Write([]byte("d")); res <- err }()
	time.Sleep(50 * time.Millisecond)
	_ = c3.Close()
	select {
	case err := <-res:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("a held write ended by Close = %v, want net.ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not end the hold")
	}
}
