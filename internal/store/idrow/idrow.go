// Package idrow reads and locks rows of the identities table. Both streams
// import it; neither modifies it.
package idrow

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

type execQueryer interface {
	dialect.Queryer
	dialect.Execer
}

// View reads one identity row by id: ports.ErrNotFound when absent or id <= 0.
func View(ctx context.Context, q dialect.Queryer, d dialect.Dialect, id int64) (access.IdentityView, error) {
	if id <= 0 {
		return access.IdentityView{}, ports.ErrNotFound
	}
	p := d.Placeholder
	row := q.QueryRowContext(ctx,
		"SELECT id, name, kind, CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END, scope_id, retired_at"+
			" FROM identities WHERE id = "+p(2),
		d.Bool(true), id)
	return scanView(d, "idrow: view", row)
}

// ViewByName reads one identity row by name: ports.ErrNotFound when absent or empty.
func ViewByName(ctx context.Context, q dialect.Queryer, d dialect.Dialect, name string) (access.IdentityView, error) {
	if name == "" {
		return access.IdentityView{}, ports.ErrNotFound
	}
	p := d.Placeholder
	row := q.QueryRowContext(ctx,
		"SELECT id, name, kind, CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END, scope_id, retired_at"+
			" FROM identities WHERE name = "+p(2),
		d.Bool(true), name)
	return scanView(d, "idrow: view by name", row)
}

// Lock locks the identities row FOR UPDATE (waiting at most store.LockWait)
// and returns it, retired rows included: ports.ErrNotFound when absent.
func Lock(ctx context.Context, tx *sql.Tx, d dialect.Dialect, id int64) (access.IdentityView, error) {
	return lockOne(ctx, tx, d, id)
}

// LockLive locks the identities row FOR UPDATE (waiting at most store.LockWait)
// and returns it: ports.ErrNotFound when absent, ports.ErrRetired when
// retired_at is set.
func LockLive(ctx context.Context, tx *sql.Tx, d dialect.Dialect, id int64) (access.IdentityView, error) {
	v, err := lockOne(ctx, tx, d, id)
	if err != nil {
		return access.IdentityView{}, err
	}
	if v.Retired {
		return access.IdentityView{}, ports.ErrRetired
	}
	return v, nil
}

// LockAll locks the rows one single-row statement per row, in ascending id
// order, retired rows included; an id with no row (or <= 0) is absent from the
// result.
func LockAll(ctx context.Context, tx *sql.Tx, d dialect.Dialect, ids ...int64) (map[int64]access.IdentityView, error) {
	return lockAll(ctx, tx, d, ids...)
}

func lockAll(ctx context.Context, q execQueryer, d dialect.Dialect, ids ...int64) (map[int64]access.IdentityView, error) {
	ordered := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			ordered = append(ordered, id)
		}
	}
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)

	out := make(map[int64]access.IdentityView, len(ordered))
	for i, id := range ordered {
		v, err := lockOne(ctx, q, d, id)
		if errors.Is(err, ports.ErrNotFound) {
			if i == 0 {
				hook.Reach(ctx, "idrow.lock_all.after_first")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		out[v.ID] = v
		if i == 0 {
			hook.Reach(ctx, "idrow.lock_all.after_first")
		}
	}
	return out, nil
}

func lockOne(ctx context.Context, q execQueryer, d dialect.Dialect, id int64) (access.IdentityView, error) {
	if id <= 0 {
		return access.IdentityView{}, ports.ErrNotFound
	}
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return access.IdentityView{}, err
	}
	if setup != "" {
		if _, err := q.ExecContext(ctx, setup); err != nil {
			return access.IdentityView{}, describe(d, "idrow: lock", err)
		}
	}
	p := d.Placeholder
	row := q.QueryRowContext(ctx,
		"SELECT id, name, kind, CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END, scope_id, retired_at"+
			" FROM identities WHERE id = "+p(2)+suffix,
		d.Bool(true), id)
	raw, serr := scanRaw(d, "idrow: lock", row)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted on driver/server error and reset would fail too.
		return access.IdentityView{}, serr
	}
	if reset != "" {
		if _, err := q.ExecContext(ctx, reset); err != nil {
			return access.IdentityView{}, describe(d, "idrow: lock", err)
		}
	}
	if errors.Is(serr, sql.ErrNoRows) {
		return access.IdentityView{}, ports.ErrNotFound
	}
	return buildView(raw)
}

type rawRow struct {
	id        int64
	name      string
	kind      string
	admin     int64
	scope     sql.NullInt64
	retiredAt sql.NullTime
}

func scanRaw(d dialect.Dialect, op string, row *sql.Row) (rawRow, error) {
	var r rawRow
	err := row.Scan(&r.id, &r.name, &r.kind, &r.admin, &r.scope, &r.retiredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return rawRow{}, sql.ErrNoRows
	}
	if err != nil {
		return rawRow{}, describe(d, op, err)
	}
	return r, nil
}

func buildView(r rawRow) (access.IdentityView, error) {
	v := access.IdentityView{
		ID:      r.id,
		Name:    r.name,
		Admin:   r.admin == 1,
		Retired: r.retiredAt.Valid,
	}
	switch k := access.Kind(r.kind); k {
	case access.Agent, access.Human, access.Server:
		v.Kind = k
	default:
		return access.IdentityView{}, errors.New("idrow: unknown identity kind")
	}
	if r.scope.Valid {
		s := r.scope.Int64
		v.ScopeID = &s
	}
	return v, nil
}

func scanView(d dialect.Dialect, op string, row *sql.Row) (access.IdentityView, error) {
	r, err := scanRaw(d, op, row)
	if errors.Is(err, sql.ErrNoRows) {
		return access.IdentityView{}, ports.ErrNotFound
	}
	if err != nil {
		return access.IdentityView{}, err
	}
	return buildView(r)
}

func describe(d dialect.Dialect, op string, err error) error {
	if d.Engine() == dialect.Oracle {
		return ora.Describe(op, err)
	}
	return pg.Describe(op, err)
}
