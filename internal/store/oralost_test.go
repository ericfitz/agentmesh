package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
)

// TestOraSession_LostConnectionDiscarded: a session whose call failed with
// a lost connection is refused at its next reuse, so database/sql dials a
// new one instead of handing out the dead session forever (go-ora itself
// marks only some transport errors bad: not a read on a closed socket).
func TestOraSession_LostConnectionDiscarded(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		err error
		bad bool
	}{
		"closed socket":  {&net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed}, true},
		"unexpected EOF": {fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true},
		"server error":   {&network.OracleError{ErrCode: 1}, false},
		"desync":         {errors.New("TTC error: received code 99 during response reading"), true},
		"no error":       {nil, false},
	} {
		s := &oraSession{Connection: &goora.Connection{}, sockets: &socketSet{}}
		s.noteErr(ctx, tc.err)
		err := s.ResetSession(ctx)
		if got := errors.Is(err, driver.ErrBadConn); got != tc.bad {
			t.Errorf("%s: ResetSession = %v, want bad %v", name, err, tc.bad)
		}
	}
}

// fakeRows answers Next and Close with fixed errors.
type fakeRows struct{ next, close error }

func (f fakeRows) Next([]driver.Value) error { return f.next }
func (f fakeRows) Close() error              { return f.close }

// TestOraRows_LostConnectionDiscarded: a query that succeeded and then
// lost its connection while fetching marks the session; the end of results
// (io.EOF) does not.
func TestOraRows_LostConnectionDiscarded(t *testing.T) {
	ctx := context.Background()
	lost := &net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed}
	for name, tc := range map[string]struct {
		rows fakeRows
		bad  bool
	}{
		"fetch lost":   {fakeRows{next: lost}, true},
		"close lost":   {fakeRows{next: io.EOF, close: lost}, true},
		"end of rows":  {fakeRows{next: io.EOF}, false},
		"server error": {fakeRows{next: &network.OracleError{ErrCode: 1}}, false},
	} {
		s := &oraSession{Connection: &goora.Connection{}, sockets: &socketSet{}}
		r := &oraRows{core: tc.rows, s: s}
		_ = r.Next(nil)
		_ = r.Close()
		err := s.ResetSession(ctx)
		if got := errors.Is(err, driver.ErrBadConn); got != tc.bad {
			t.Errorf("%s: ResetSession = %v, want bad %v", name, err, tc.bad)
		}
	}
}
