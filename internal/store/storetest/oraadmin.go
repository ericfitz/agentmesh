package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store"
)

// errOracleTargetCheck is CheckIdentity's answer until Task 6 wires it to the
// target check: the Oracle harness creates nothing before that check exists.
var errOracleTargetCheck = errors.New("storetest: the Oracle target check is not wired yet (Task 6 wires CheckIdentity to CheckTarget); the Oracle harness creates nothing until then")

// oraAdmin is the Oracle test admin.
type oraAdmin struct {
	p *pinned
}

func newOraAdmin(c driver.Connector) *oraAdmin { return &oraAdmin{p: newPinned(c)} }

func (a *oraAdmin) close() error { return a.p.close() }

// CheckIdentity dials nothing and fails until Task 6.
func (a *oraAdmin) CheckIdentity(context.Context) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	a.p.drop()
	return errOracleTargetCheck
}

func oq(name string) string { return `"` + strings.ToUpper(name) + `"` }

// CreateRun creates each owner with its default tablespace and quota in the
// CREATE USER statement (no ALTER USER is needed or held), the runtime role,
// then the runtime user, which owns nothing and holds the role. Passwords are
// checked against NewPassword's form and always quoted (one may begin with a
// digit); no error carries a statement. On failure the error is a
// *CreateRunError naming only what this call created.
func (a *oraAdmin) CreateRun(ctx context.Context, names RunNames) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return ErrNotChecked
	}
	if err := names.validate(true); err != nil {
		return err
	}
	for _, u := range append(names.owners(), names.Runtime) {
		if err := checkPassword(u); err != nil {
			return err
		}
	}
	created := RunNames{RunID: names.RunID}
	fail := func(err error) error { return &CreateRunError{Created: created, Err: err} }
	for i, o := range names.owners() {
		if err := a.createUser(ctx, o, " DEFAULT TABLESPACE DATA QUOTA UNLIMITED ON DATA"); err != nil {
			return fail(err)
		}
		if i == 0 {
			created.Owner.Name = o.Name
		} else {
			created.ExtraOwners = append(created.ExtraOwners, RunUser{Name: o.Name})
		}
		if err := a.p.do(ctx, "grant to "+o.Name, "GRANT CREATE SESSION, CREATE TABLE, CREATE SEQUENCE, CREATE PROCEDURE TO "+oq(o.Name)); err != nil {
			return fail(err)
		}
	}
	if err := a.p.do(ctx, "create role "+names.Role, "CREATE ROLE "+oq(names.Role)); err != nil {
		return fail(err)
	}
	created.Role = names.Role
	if err := a.createUser(ctx, names.Runtime, ""); err != nil {
		return fail(err)
	}
	created.Runtime.Name = names.Runtime.Name
	if err := a.p.do(ctx, "grant to "+names.Runtime.Name, "GRANT CREATE SESSION, "+oq(names.Role)+" TO "+oq(names.Runtime.Name)); err != nil {
		return fail(err)
	}
	return nil
}

func (a *oraAdmin) createUser(ctx context.Context, u RunUser, tail string) error {
	pw := u.Password.Reveal()
	//nolint:gosec // the name matched the run-name pattern; the password matched [A-Za-z0-9]{24}.
	stmt := "CREATE USER " + oq(u.Name) + ` IDENTIFIED BY "` + pw + `"` + tail
	return a.p.do(ctx, "create user "+u.Name, stmt, pw)
}

// KillSessions kills every live session of user, on every instance (the ADB
// is RAC), as 'sid,serial#,@inst_id'. Sessions already marked KILLED are not
// killed again; ORA-00030 (already ended) counts as done.
func (a *oraAdmin) KillSessions(ctx context.Context, user string) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	return a.kill(ctx, user)
}

func (a *oraAdmin) kill(ctx context.Context, user string) error {
	if !a.p.checked {
		return ErrNotChecked
	}
	if _, _, _, ok := ParseRunName(user); !ok {
		return fmt.Errorf("storetest: kill sessions: %q is not a run name", user)
	}
	type sess struct{ sid, serial, inst int64 }
	var found []sess
	err := a.p.query(ctx, "SELECT sid, serial#, inst_id FROM gv$session WHERE username = :1 AND status <> 'KILLED'",
		func(r *sql.Rows) error {
			var s sess
			if err := r.Scan(&s.sid, &s.serial, &s.inst); err != nil {
				return err
			}
			found = append(found, s)
			return nil
		}, strings.ToUpper(user))
	if err != nil {
		if errors.Is(err, ErrNotChecked) {
			return err
		}
		return store.DescribeError("storetest: read sessions of "+user, err)
	}
	for _, s := range found {
		id := strconv.FormatInt(s.sid, 10) + "," + strconv.FormatInt(s.serial, 10) + ",@" + strconv.FormatInt(s.inst, 10)
		if err := a.p.dropStep(ctx, "kill session of "+user, "ALTER SYSTEM KILL SESSION '"+id+"' IMMEDIATE"); err != nil {
			return err
		}
	}
	return nil
}

// dropUserAttempts bounds the attempts of DROP USER on ORA-01940.
const dropUserAttempts = 10

// dropUserPause is the pause between those attempts; tests shorten it.
var dropUserPause = time.Second

// DropRun kills the sessions of every run login (the owner, each extra owner,
// the runtime user) first, then drops those users (CASCADE), retrying
// ORA-01940 (user connected) up to 10 times one second apart, then drops the
// role. Empty names are skipped; ORA-01918, ORA-01919 and ORA-00030 count as
// done.
func (a *oraAdmin) DropRun(ctx context.Context, names RunNames) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return ErrNotChecked
	}
	if err := names.validate(false); err != nil {
		return err
	}
	var users []string
	for _, u := range append(names.owners(), names.Runtime) {
		if u.Name != "" {
			users = append(users, u.Name)
		}
	}
	for _, u := range users {
		if err := a.kill(ctx, u); err != nil {
			return err
		}
	}
	for _, u := range users {
		if err := a.dropUser(ctx, u); err != nil {
			return err
		}
	}
	if names.Role != "" {
		if err := a.p.dropStep(ctx, "drop role "+names.Role, "DROP ROLE "+oq(names.Role)); err != nil {
			return err
		}
	}
	return nil
}

func (a *oraAdmin) dropUser(ctx context.Context, name string) error {
	for attempt := 1; ; attempt++ {
		err := a.p.dropStep(ctx, "drop user "+name, "DROP USER "+oq(name)+" CASCADE")
		if err == nil {
			return nil
		}
		var oe *network.OracleError
		if !errors.As(err, &oe) || oe.ErrCode != 1940 || attempt >= dropUserAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("storetest: drop user %s: %w", name, ctx.Err())
		case <-time.After(dropUserPause):
		}
	}
}
