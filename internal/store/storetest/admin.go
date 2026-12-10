package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// Admin runs the test-database operations that create, drop or kill, as the
// test admin login. An Admin works on one pinned session of its own, never a
// pool: nothing that creates, drops or kills is sent before CheckIdentity has
// passed on that session, and a lost session makes the admin unchecked until
// its next CheckIdentity, which takes a new session.
type Admin interface {
	CreateRun(ctx context.Context, names RunNames) error
	DropRun(ctx context.Context, names RunNames) error
	KillSessions(ctx context.Context, user string) error
	CheckIdentity(ctx context.Context) error
	ListRunNames(ctx context.Context) (users, roles []string, err error)
	Engine() dialect.Engine
}

// ErrNotChecked is returned, and nothing is sent, by an admin whose session
// has not passed CheckIdentity.
var ErrNotChecked = errors.New("storetest: the admin session has not passed CheckIdentity")

// RunUser is a login a run creates.
type RunUser struct {
	Name     string
	Password secret.String
}

// RunNames are the names of a run's users and role, all from one run id. A
// name left empty is skipped by DropRun, so it can finish a partial run.
type RunNames struct {
	RunID       string
	Owner       RunUser
	Runtime     RunUser
	Role        string
	ExtraOwners []RunUser

	// noSchema names owners whose login this attempt created but whose schema
	// it did not (CreateRunError.Created only): their schema is never dropped.
	noSchema map[string]bool
}

// NewRunNames names a run's users and role and generates their passwords.
func NewRunNames(runID string, extraOwners int) (RunNames, error) {
	if extraOwners < 0 || extraOwners > 99 {
		return RunNames{}, fmt.Errorf("storetest: run names: %d extra owners, want 0 to 99", extraOwners)
	}
	n := RunNames{RunID: runID, Role: RunName(runID, "g")}
	users := []*RunUser{&n.Owner, &n.Runtime}
	n.Owner.Name = RunName(runID, "o")
	n.Runtime.Name = RunName(runID, "u")
	n.ExtraOwners = make([]RunUser, extraOwners)
	for i := range n.ExtraOwners {
		n.ExtraOwners[i].Name = RunName(runID, "a"+strconv.Itoa(i+1)+"o")
		users = append(users, &n.ExtraOwners[i])
	}
	for _, u := range users {
		pw, err := NewPassword()
		if err != nil {
			return RunNames{}, err
		}
		u.Password = pw
	}
	return n, n.validate(true)
}

// owners are the run's owner and every extra owner.
func (n RunNames) owners() []RunUser { return append([]RunUser{n.Owner}, n.ExtraOwners...) }

// validate checks every non-empty name against the run-name pattern and the
// run id, so nothing else is ever created or dropped. complete also asks for
// every name and password.
func (n RunNames) validate(complete bool) error {
	check := func(name, want string) error {
		if name == "" {
			if complete {
				return fmt.Errorf("storetest: run names: the %s name is empty", want)
			}
			return nil
		}
		id, suffix, _, ok := ParseRunName(name)
		suffixOK := suffix == want || (want == "a" && strings.HasPrefix(suffix, "a"))
		if !ok || id != n.RunID || !suffixOK {
			return fmt.Errorf("storetest: run names: %q is not a run name of %s with the suffix %s", name, n.RunID, want)
		}
		return nil
	}
	if err := check(n.Owner.Name, "o"); err != nil {
		return err
	}
	if err := check(n.Runtime.Name, "u"); err != nil {
		return err
	}
	if err := check(n.Role, "g"); err != nil {
		return err
	}
	for i, u := range n.ExtraOwners {
		if u.Name != "" && u.Name != RunName(n.RunID, "a"+strconv.Itoa(i+1)+"o") {
			return fmt.Errorf("storetest: run names: extra owner %d is %q", i+1, u.Name)
		}
		if err := check(u.Name, "a"); err != nil {
			return err
		}
	}
	if complete {
		for _, u := range append(n.owners(), n.Runtime) {
			if u.Password.IsZero() {
				return fmt.Errorf("storetest: run names: %s has no password", u.Name)
			}
		}
	}
	return nil
}

// pinned is an admin's one session and whether it passed the identity check.
// Its mutex makes the admin's calls run one at a time.
type pinned struct {
	mu      sync.Mutex
	db      *sql.DB
	conn    *sql.Conn
	checked bool
}

func newPinned(c driver.Connector) *pinned {
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	// A released session is closed, never pooled, so a new check always
	// takes a new session.
	db.SetMaxIdleConns(0)
	return &pinned{db: db}
}

// drop ends the pinned session and marks the admin unchecked. Caller holds mu.
func (p *pinned) drop() {
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
	p.checked = false
}

// fresh takes a new session for a check. Caller holds mu.
func (p *pinned) fresh(ctx context.Context) error {
	p.drop()
	if p.db == nil {
		return ErrNotChecked
	}
	c, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	p.conn = c
	return nil
}

// exec runs one statement on the checked session. A lost session unchecks
// the admin and the statement is not sent again. Caller holds mu.
func (p *pinned) exec(ctx context.Context, stmt string, args ...any) error {
	if !p.checked || p.conn == nil {
		return ErrNotChecked
	}
	_, err := p.conn.ExecContext(ctx, stmt, args...)
	if (err != nil && lostSession(err)) || interrupted(ctx, err) {
		// The result stands (a CREATE that succeeded is still reported);
		// only the session is not reused.
		p.drop()
	}
	return err
}

// query runs fn over the rows of one query on the checked session.
func (p *pinned) query(ctx context.Context, q string, fn func(*sql.Rows) error, args ...any) error {
	if !p.checked || p.conn == nil {
		return ErrNotChecked
	}
	err := p.readRows(ctx, q, fn, args...)
	if (err != nil && lostSession(err)) || interrupted(ctx, err) {
		p.drop()
	}
	return err
}

func (p *pinned) readRows(ctx context.Context, q string, fn func(*sql.Rows) error, args ...any) error {
	rows, err := p.conn.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (p *pinned) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drop()
	if p.db == nil {
		return nil
	}
	return p.db.Close()
}

// lostSession reports whether err leaves the session's state unknown. Only
// an error the server reported on a live session, with a code that does not
// end the session, keeps it; anything else (a driver or network error, a
// context end, sql.ErrConnDone, a session-ending code or a Postgres FATAL or
// PANIC severity) counts as lost, so the admin fails closed. Besides the
// LostConnection class, Postgres 57P02 and 57P03, ORA-01092 and 12570, and
// every code go-ora marks bad (OracleError.Bad) end the session.
// interrupted reports a statement whose ctx ended (whatever it returned,
// success included) or that was answered ORA-01013 or go-ora's break: the
// session may still owe the server's answer to a break, so it is never
// reused (the pin is dropped).
func interrupted(ctx context.Context, err error) bool {
	var oe *network.OracleError
	return ctx.Err() != nil || errors.Is(err, network.ErrConnReset) || (errors.As(err, &oe) && oe.ErrCode == 1013)
}

func lostSession(err error) bool {
	if errors.Is(err, sql.ErrConnDone) {
		return true
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		sev := pe.SeverityUnlocalized
		if sev == "" {
			sev = pe.Severity
		}
		return sev == "FATAL" || sev == "PANIC" || pe.Code == "57P02" || pe.Code == "57P03" ||
			pg.Classify(err) == dialect.LostConnection
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		switch oe.ErrCode {
		case 1092, 12570:
			return true
		}
		// go-ora marks its connection bad on these (OracleError.Bad).
		return oe.Bad() || ora.Classify(err) == dialect.LostConnection
	}
	return true
}

// alreadyGone reports whether a drop or kill failed only because its object
// was already gone: ORA-01918 (no such user), ORA-01919 (no such role),
// ORA-00030 (the session ended between the read and the kill), and Postgres
// 3F000 (no such schema) and 42704 (no such role). No other code counts.
func alreadyGone(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "3F000" || pe.Code == "42704"
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return oe.ErrCode == 1918 || oe.ErrCode == 1919 || oe.ErrCode == 30
	}
	return false
}

// do runs one statement; its error is labeled with op and carries a server
// code or its class only (DescribeError), never the statement or any text.
func (p *pinned) do(ctx context.Context, op, stmt string) error {
	if err := p.exec(ctx, stmt); err != nil {
		if errors.Is(err, ErrNotChecked) {
			return err
		}
		return DescribeError("storetest: "+op, err)
	}
	return nil
}

// dropStep runs one drop statement; an already-gone answer counts as done.
func (p *pinned) dropStep(ctx context.Context, op, stmt string) error {
	if err := p.do(ctx, op, stmt); err != nil && !alreadyGone(err) {
		return err
	}
	return nil
}

// passwordForm is NewPassword's form; createUser refuses anything else before
// any statement, so no other character can reach a quoted literal.
var passwordForm = regexp.MustCompile(`^[A-Za-z0-9]{24}$`)

func checkPassword(u RunUser) error {
	if !passwordForm.MatchString(u.Password.Reveal()) {
		return fmt.Errorf("storetest: the password of %s is not 24 characters of [A-Za-z0-9]", u.Name)
	}
	return nil
}

// CreateRunError is CreateRun's error. Created names only what this attempt
// created (other names empty), so a rollback drops nothing it did not make,
// such as another run's objects whose names collided.
type CreateRunError struct {
	Created RunNames
	Err     error
}

func (e *CreateRunError) Error() string { return e.Err.Error() }
func (e *CreateRunError) Unwrap() error { return e.Err }

// SecondConnectError is OnceConnector's answer to every Connect after the
// first: no dial was made. First holds the first attempt's error (nil when
// that login passed). The type has no Unwrap, so it neither is nor wraps
// driver.ErrBadConn and database/sql stops dialing at it.
type SecondConnectError struct{ First error }

func (e *SecondConnectError) Error() string {
	if e.First == nil {
		return "storetest: a second login was refused without dialing (one login per run; the first login passed)"
	}
	return "storetest: a second login was refused without dialing (one login per run; the first attempt failed)"
}

// OnceConnector wraps c so that it is dialed at most once: the first Connect
// calls c.Connect (guarded by a sync.Once, so a concurrent caller waits for
// it and sees its outcome), and every later Connect fails without dialing,
// returning a *SecondConnectError. ADMIN's Dialer opens its pool over it, so
// one ADMIN login per run is enforced below database/sql, which calls Connect
// again after a driver.ErrBadConn. Driver is forwarded, and Close when c
// implements io.Closer.
func OnceConnector(c driver.Connector) driver.Connector { return &onceConnector{c: c} }

type onceConnector struct {
	c     driver.Connector
	once  sync.Once
	first error
}

func (o *onceConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ran := false
	var conn driver.Conn
	o.once.Do(func() {
		ran = true
		conn, o.first = o.c.Connect(ctx)
	})
	if ran {
		return conn, o.first
	}
	return nil, &SecondConnectError{First: o.first}
}

func (o *onceConnector) Driver() driver.Driver { return o.c.Driver() }

func (o *onceConnector) Close() error {
	if cl, ok := o.c.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}
