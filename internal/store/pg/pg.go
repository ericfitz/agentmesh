// Package pg is the Postgres engine module.
package pg

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Dialect is the Postgres dialect.
type Dialect struct{}

var _ dialect.Dialect = Dialect{}

// Engine returns dialect.Postgres.
func (Dialect) Engine() dialect.Engine { return dialect.Postgres }

// Placeholder returns $n.
func (Dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// Now is clock_timestamp(), the wall clock at the moment of the call, as a
// scalar subquery: never now(), which is the transaction's start (issue #2),
// and a subquery so it can be an index condition.
func (Dialect) Now() string { return "(SELECT clock_timestamp())" }

// SessionSetup sets the search path to the owner's schema alone.
func (Dialect) SessionSetup(owner string) string { return `SET search_path TO "` + owner + `"` }

// NewConnector returns a pgx connector for connect (a key=value or URL
// connection string without credentials) logged in as user, whose dial is
// bounded by connectTimeout. Every timestamptz is scanned in UTC. The returned
// error never holds connect or the password.
//
// A non-nil dial makes every raw socket, so the caller can close one whose
// handshake stalls.
func NewConnector(connect, user, password string, connectTimeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (driver.Connector, error) {
	cfg, err := pgx.ParseConfig(connect)
	if err != nil {
		return nil, errors.New("pg: the connection string does not parse")
	}
	cfg.User = user
	cfg.Password = password
	cfg.ConnectTimeout = connectTimeout
	if dial != nil {
		cfg.DialFunc = dial
	}
	return stdlib.GetConnector(*cfg, stdlib.OptionAfterConnect(scanUTC)), nil
}

// scanUTC makes the connection return timestamptz values in UTC rather than
// the host's local zone.
func scanUTC(_ context.Context, c *pgx.Conn) error {
	c.TypeMap().RegisterType(&pgtype.Type{
		Name:  "timestamptz",
		OID:   pgtype.TimestamptzOID,
		Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
	})
	return nil
}
