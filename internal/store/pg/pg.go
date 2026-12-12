// Package pg is the Postgres engine module.
package pg

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
)

// NewConnector returns a pgx connector for connect (a key=value or URL
// connection string without credentials) logged in as user, whose dial is
// bounded by connectTimeout. Every timestamptz is scanned in UTC. The returned
// error never holds connect or the password.
//
// A non-nil dial makes every raw socket, so the caller can close one whose
// handshake stalls.
//
// connect must pass the key policy (checkKeys): only the allowed keys, spelled
// exactly, each once. The TLS judgment is CheckConnect's, not the connector's;
// the configuration loader is to call CheckConnect (ADR 0004, Task 3).
func NewConnector(connect, user, password string, connectTimeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (driver.Connector, error) {
	if _, err := checkKeys(connect); err != nil {
		return nil, err
	}
	cfg, err := parse(connect)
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
