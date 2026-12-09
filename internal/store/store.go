// Package store opens the database: one pool per store, through a connector
// that points every new session at the schema owner's tables.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// Config says how to reach the store. Connect is a connection string without
// credentials (Postgres key=value or URL) or a full Oracle connect descriptor;
// no alias is resolved.
type Config struct {
	Engine                           dialect.Engine
	Connect, User, WalletDir, Owner  string
	Password                         secret.String
	MaxOpenConns, MaxIdleConns       int
	ConnMaxLifetime, ConnMaxIdleTime time.Duration
}

var ownerPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// ValidOwner reports whether name may be used as the schema owner: it cannot
// be bound, so it is checked against ^[a-z][a-z0-9_]{0,29}$ and written quoted.
func ValidOwner(name string) bool { return ownerPattern.MatchString(name) }

// connectTimeout bounds the whole handshake (dial, TLS, login and session
// setup) of every new connection, not only Open's first; tests shorten it.
var connectTimeout = 10 * time.Second

// DB is an open store.
type DB struct {
	db *sql.DB
	d  dialect.Dialect
}

// SQL returns the pool.
func (d *DB) SQL() *sql.DB { return d.db }

// Dialect returns the engine's dialect.
func (d *DB) Dialect() dialect.Dialect { return d.d }

// Close closes the pool.
func (d *DB) Close() error { return d.db.Close() }

func (c Config) validate() error {
	switch {
	case !c.Engine.Valid():
		return errors.New("store: db_engine must be postgres or oracle")
	case !ValidOwner(c.Owner):
		return errors.New("store: db_owner must match ^[a-z][a-z0-9_]{0,29}$")
	case c.Connect == "":
		return errors.New("store: db_connect is empty")
	case c.User == "":
		return errors.New("store: db_user is empty")
	case c.Password.IsZero():
		return errors.New("store: db_password is empty")
	case c.MaxOpenConns < 1:
		return errors.New("store: db_max_open_conns must be at least 1")
	case c.MaxIdleConns < 1:
		return errors.New("store: db_max_idle_conns must be at least 1")
	case c.ConnMaxLifetime < 0:
		return errors.New("store: db_conn_max_lifetime must not be negative")
	case c.ConnMaxIdleTime < 0:
		return errors.New("store: db_conn_max_idle_time must not be negative")
	}
	return nil
}

// Open validates cfg, opens the pool and pings it under a connect deadline of
// 10 seconds derived from ctx (the drivers' own dials are bounded the same
// way). Errors name the store and engine and carry a server code or redacted
// text, never the connect string or the password.
func Open(ctx context.Context, cfg Config) (*DB, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	switch cfg.Engine {
	case dialect.Postgres:
		inner, err := pg.NewConnector(cfg.Connect, cfg.User, cfg.Password.Reveal(), connectTimeout, Dial)
		if err != nil {
			return nil, DescribeError("store: open "+string(cfg.Engine)+" store", err, cfg.Connect, cfg.Password.Reveal())
		}
		return openWith(ctx, cfg, inner, nil)
	case dialect.Oracle:
		dsn := ora.DSN(cfg.Connect, cfg.User, cfg.Password.Reveal(), cfg.WalletDir, int((connectTimeout+time.Second-1)/time.Second))
		inner, err := ora.NewConnector(dsn, Dial)
		if err != nil {
			return nil, err
		}
		return openWith(ctx, cfg, inner, []string{dsn})
	default:
		return nil, fmt.Errorf("store: db_engine %q is not postgres or oracle", cfg.Engine)
	}
}

// openWith opens the pool over inner; extra are more values errors are
// redacted of (the DSN).
func openWith(ctx context.Context, cfg Config, inner driver.Connector, extra []string) (*DB, error) {
	var d dialect.Dialect = pg.Dialect{}
	if cfg.Engine == dialect.Oracle {
		d = ora.Dialect{}
	}
	redact := append([]string{cfg.Password.Reveal(), cfg.Connect}, extra...)
	conn := newSessionConnector(inner, d.SessionSetup(cfg.Owner))
	conn.redact = redact
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(min(cfg.MaxIdleConns, cfg.MaxOpenConns))
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	pctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		_ = db.Close()
		return nil, DescribeError("store: open "+string(cfg.Engine)+" store", err, redact...)
	}
	return &DB{db: db, d: d}, nil
}
