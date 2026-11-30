package postgres

import (
	"context"
	"embed"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/ericfitz/agentmesh/internal/store/sqlstore"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// Migrations is the Postgres migration set, numbered from version 1
// (Decision 53). Version 1 is the whole schema: the pre-release steps were
// flattened before the first release (ADR 0004 addendum, 2026-10-25); later
// steps add 0002 and up. Each step executes its embedded file as one statement list;
// the files must not contain BEGIN or COMMIT.
func Migrations() []sqlstore.Migration {
	return []sqlstore.Migration{
		{Version: 1, Up: runFile("schema/0001_initial.sql"), Tables: schemaTables("schema/0001_initial.sql"), Columns: schemaColumns("schema/0001_initial.sql")},
	}
}

func runFile(name string) func(context.Context, *sqlx.Tx) error {
	return func(ctx context.Context, tx *sqlx.Tx) error {
		b, err := schemaFS.ReadFile(name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(b)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
}

// schemaTables derives a step's table list from its embedded file (issue #42).
func schemaTables(name string) []string {
	b, err := schemaFS.ReadFile(name)
	if err != nil {
		panic(err) // the file is embedded: a missing one is a build error
	}
	return sqlstore.CreatedTables(string(b))
}

// schemaColumns derives a step's column lists from its embedded file (issue #53).
func schemaColumns(name string) map[string][]string {
	b, err := schemaFS.ReadFile(name)
	if err != nil {
		panic(err) // the file is embedded: a missing one is a build error
	}
	return sqlstore.CreatedColumns(string(b))
}
