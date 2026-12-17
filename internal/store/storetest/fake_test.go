package storetest

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/ericfitz/agentmesh/internal/secret"
)

// recordingConnector numbers the sessions it dials and records every
// statement each one sees. A broken session answers driver.ErrBadConn.
type recordingConnector struct {
	mu       sync.Mutex
	database string
	sessions []*fakeSession
	broken   map[int]bool
	// failOn maps a statement fragment to the error a statement holding it
	// gets, once per entry in the slice (the last entry repeats).
	failOn map[string][]error
	// rows maps a query fragment to the rows it returns.
	rows map[string][][]driver.Value
	// args holds each query's last bound values.
	args map[string][]driver.Value
	// onRecord, when set, sees each statement before it is answered.
	onRecord func(q string)
	// events records "begin", "rollback", "commit" and "close" in order.
	events []string
}

func (c *recordingConnector) event(e string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

func (c *recordingConnector) eventLog() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.events...)
}

type fakeTx struct{ c *recordingConnector }

func (t fakeTx) Commit() error   { t.c.event("commit"); return nil }
func (t fakeTx) Rollback() error { t.c.event("rollback"); return nil }

func newRecordingConnector(database string) *recordingConnector {
	return &recordingConnector{database: database, broken: map[int]bool{}, failOn: map[string][]error{}, rows: map[string][][]driver.Value{}, args: map[string][]driver.Value{}}
}

func (c *recordingConnector) Connect(context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &fakeSession{id: len(c.sessions) + 1, c: c}
	c.sessions = append(c.sessions, s)
	return s, nil
}

func (c *recordingConnector) Driver() driver.Driver { return fakeDriver{} }

func (c *recordingConnector) dials() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}

func (c *recordingConnector) statements(session int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if session > len(c.sessions) {
		return nil
	}
	return append([]string(nil), c.sessions[session-1].seen...)
}

func (c *recordingConnector) breakSession(session int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.broken[session] = true
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake: use the connector")
}

type fakeSession struct {
	id   int
	c    *recordingConnector
	seen []string
}

func (s *fakeSession) record(q string) error {
	if s.c.onRecord != nil {
		s.c.onRecord(q)
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.c.broken[s.id] {
		return driver.ErrBadConn
	}
	s.seen = append(s.seen, q)
	for frag, errs := range s.c.failOn {
		if strings.Contains(q, frag) && len(errs) > 0 {
			err := errs[0]
			if len(errs) > 1 {
				s.c.failOn[frag] = errs[1:]
			}
			var e echoError
			if errors.As(err, &e) {
				e.stmt = q
				return e
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// all returns every statement of every session, in order.
func (c *recordingConnector) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, s := range c.sessions {
		out = append(out, s.seen...)
	}
	return out
}

func (s *fakeSession) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake: no prepare")
}
func (s *fakeSession) Close() error {
	s.c.event("close")
	return nil
}
func (s *fakeSession) Begin() (driver.Tx, error) {
	s.c.event("begin")
	return fakeTx{s.c}, nil
}

func (s *fakeSession) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if err := s.record(q); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), nil
}

func (s *fakeSession) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.record(q); err != nil {
		return nil, err
	}
	s.c.mu.Lock()
	vals := make([]driver.Value, 0, len(args))
	for _, a := range args {
		vals = append(vals, a.Value)
	}
	s.c.args[q] = vals
	s.c.mu.Unlock()
	switch {
	case strings.Contains(q, "current_database()"):
		return &fakeRows{vals: [][]driver.Value{{s.c.database}}}, nil
	case strings.Contains(q, "createrole_self_grant"):
		return &fakeRows{vals: [][]driver.Value{{"set, inherit"}}}, nil
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	for frag, rows := range s.c.rows {
		if strings.Contains(q, frag) {
			return &fakeRows{vals: rows}, nil
		}
	}
	return &fakeRows{}, nil
}

type fakeRows struct {
	vals [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string {
	if len(r.vals) == 0 {
		return []string{"v"}
	}
	cols := make([]string, len(r.vals[0]))
	for i := range cols {
		cols[i] = "c" + string(rune('0'+i))
	}
	return cols
}
func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.i])
	r.i++
	return nil
}

// forceChecked gives an admin a session marked checked, as a passed
// CheckIdentity would, for admins whose check cannot pass here (Oracle).
func forceChecked(t *testing.T, p *pinned) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.fresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.checked = true
}

func testTarget(host string) pgTarget {
	return pgTarget{Host: host, Port: 5432, Database: "agentmesh_test", User: "am_test_admin", Password: secret.New("x")}
}

// pinOf returns an admin's pinned session.
func pinOf(a Admin) *pinned {
	switch x := a.(type) {
	case *pgAdmin:
		return x.p
	case *oraAdmin:
		return x.p
	}
	panic("unknown admin")
}

// newOraAdmin is an Oracle admin over a recording connector, for tests that
// mark its session checked with forceChecked (its CheckIdentity cannot pass).
func newOraAdmin(c driver.Connector) *oraAdmin { return &oraAdmin{p: newPinned(c)} }
