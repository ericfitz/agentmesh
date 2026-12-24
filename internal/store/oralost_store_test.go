//go:build store

package store_test

import (
	"database/sql/driver"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// TestOraSession_RowsWrapped: rows of a direct and of a prepared query are the
// wrapper that notes a lost connection, and keep go-ora's optional interfaces.
func TestOraSession_RowsWrapped(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.DB.Dialect().Engine() != dialect.Oracle {
			t.Skip("Oracle only: the wrapper is go-ora's")
		}
		ctx := t.Context()
		conn, err := env.DB.SQL().Conn(ctx)
		if err != nil {
			t.Fatal(env.DB.Describe("conn", err))
		}
		defer func() { _ = conn.Close() }()
		check := func(name string, rows driver.Rows, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(env.DB.Describe(name, err))
			}
			defer func() { _ = rows.Close() }()
			if !store.IsOraRows(rows) {
				t.Errorf("%s: rows are %T, not wrapped", name, rows)
			}
			_, a := rows.(driver.RowsColumnTypeDatabaseTypeName)
			_, b := rows.(driver.RowsColumnTypeLength)
			_, c := rows.(driver.RowsColumnTypeNullable)
			_, d := rows.(driver.RowsColumnTypeScanType)
			if !a || !b || !c || !d {
				t.Errorf("%s: optional interfaces lost: type name %v, length %v, nullable %v, scan type %v", name, a, b, c, d)
			}
		}
		err = conn.Raw(func(raw any) error {
			q, a := raw.(driver.QueryerContext)
			p, b := raw.(driver.ConnPrepareContext)
			if !a || !b {
				t.Fatalf("the connection is %T", raw)
			}
			rows, err := q.QueryContext(ctx, "SELECT 1 FROM dual", nil)
			check("direct", rows, err)
			st, err := p.PrepareContext(ctx, "SELECT 1 FROM dual")
			if err != nil {
				t.Fatal(env.DB.Describe("prepare", err))
			}
			defer func() { _ = st.Close() }()
			rows, err = st.(driver.StmtQueryContext).QueryContext(ctx, nil)
			check("prepared", rows, err)
			return nil
		})
		if err != nil {
			t.Fatal(env.DB.Describe("raw", err))
		}
	})
}

// TestSession_CloseRollsBack: closing a session with an open transaction rolls
// it back. go-ora's own Close (v3.0.1 still) logs off, which commits on
// Oracle; oraSession.Close cuts the socket first.
func TestSession_CloseRollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only: go-ora's Close")
		}
		scratch(t, env, "close_probe", "(id bigint)", "(id NUMBER(19))")
		ctx := t.Context()
		conn, err := env.DB.SQL().Conn(ctx)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		_ = conn.Raw(func(raw any) error {
			if _, err := raw.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{}); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if _, err := raw.(driver.ExecerContext).ExecContext(ctx, "INSERT INTO close_probe (id) VALUES (1)", nil); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			return driver.ErrBadConn
		})
		_ = conn.Close()
		var n int
		// Lock the table: waits until the closed session's transaction has ended.
		tx, err := env.Owner.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "LOCK TABLE close_probe IN EXCLUSIVE MODE WAIT 60"); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM close_probe").Scan(&n); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if n != 0 {
			t.Errorf("Close committed %d rows", n)
		}
	})
}
