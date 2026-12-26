package applier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// progress is one file's record in schema_progress.
type progress struct {
	checksum  string
	done      int
	completed bool
}

// readState reads the schema version and every file's progress, under the
// lease, on the pinned session.
func (r *run) readState(ctx context.Context) (version int, recs map[int]progress, err error) {
	if err := r.conn.QueryRowContext(ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, errors.New("applier: the schema_version row is missing")
		}
		return 0, nil, r.describe("read the schema version", err)
	}
	//nolint:gosec // G202: only a placeholder written in code is concatenated, never input
	rows, err := r.conn.QueryContext(ctx,
		"SELECT file_version, checksum, statements_done, CASE WHEN completed = "+r.d.Placeholder(1)+
			" THEN 1 ELSE 0 END FROM schema_progress", r.d.Bool(true))
	if err != nil {
		return 0, nil, r.describe("read the schema progress", err)
	}
	defer func() { _ = rows.Close() }()
	recs = map[int]progress{}
	for rows.Next() {
		var v, done, completed int
		var p progress
		if err := rows.Scan(&v, &p.checksum, &done, &completed); err != nil {
			return 0, nil, r.describe("read the schema progress", err)
		}
		p.done, p.completed = done, completed == 1
		recs[v] = p
	}
	if err := rows.Err(); err != nil {
		return 0, nil, r.describe("read the schema progress", err)
	}
	return version, recs, nil
}

// checkState refuses a state the files do not explain, before any
// statement: a changed file, a version or a record ahead of the files, or a
// record past its file's statement count.
func checkState(files []schema.File, version int, recs map[int]progress) error {
	last := files[len(files)-1].Version
	if version > last {
		return fmt.Errorf("applier: the database is at schema version %d, ahead of the files (%d)", version, last)
	}
	for v := range recs {
		if v < 1 || v > last {
			return fmt.Errorf("applier: schema_progress has a record of version %d, which no file has", v)
		}
	}
	for _, f := range files {
		p, ok := recs[f.Version]
		if !ok {
			continue
		}
		if p.checksum != f.Checksum {
			return &ChangedFileError{File: f.Name}
		}
		if p.done < 0 || p.done > len(f.Statements) || p.completed != (p.done == len(f.Statements)) {
			return fmt.Errorf("applier: schema_progress for %s records %d of %d statements done (completed %v)",
				f.Name, p.done, len(f.Statements), p.completed)
		}
	}
	return nil
}

// record writes file f's progress (done statements) in q, a transaction:
// an update of its row or, when there is none, an insert; with the last
// statement it also sets the schema version to the file's.
func (r *run) record(ctx context.Context, q *sql.Tx, f *schema.File, done int) error {
	// The fence: the lease row, locked in q, must name this run and be live,
	// or nothing is written (and on Postgres the statement rolls back with q).
	holder, _, expired, err := r.lockLeaseIn(ctx, q)
	if err != nil {
		return err
	}
	if !holder.Valid || holder.String != r.o.Holder || expired {
		return ErrLeaseLost
	}
	p := r.d.Placeholder
	completed := done == len(f.Statements)
	//nolint:gosec // G202: only placeholders written in code are concatenated, never input
	res, err := q.ExecContext(ctx, "UPDATE schema_progress SET checksum = "+p(1)+", statements_done = "+p(2)+
		", completed = "+p(3)+" WHERE file_version = "+p(4), f.Checksum, done, r.d.Bool(completed), f.Version)
	var n int64
	if err == nil {
		n, err = res.RowsAffected()
	}
	if err == nil && n == 0 {
		//nolint:gosec // G202: only placeholders written in code are concatenated, never input
		_, err = q.ExecContext(ctx, "INSERT INTO schema_progress (file_version, checksum, statements_done, completed) VALUES ("+
			p(1)+", "+p(2)+", "+p(3)+", "+p(4)+")", f.Version, f.Checksum, done, r.d.Bool(completed))
	}
	if err == nil && completed {
		//nolint:gosec // G202: only a placeholder written in code is concatenated, never input
		_, err = q.ExecContext(ctx, "UPDATE schema_version SET version = "+p(1)+" WHERE id = 1", f.Version)
	}
	if err != nil {
		return r.describe(fmt.Sprintf("record the progress of %s", f.Name), err)
	}
	return nil
}

// recordAlone records progress in a transaction of its own.
func (r *run) recordAlone(ctx context.Context, f *schema.File, done int) error {
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		return r.describe("record progress", err)
	}
	if err := r.record(ctx, tx, f, done); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return r.describe("record progress: commit", err)
	}
	return nil
}

// ownTables are the applier's own tables in the plan's type mapping, with
// named primary keys and one fixed row each for the version and the lease.
var ownTables = map[dialect.Engine][]string{
	dialect.Postgres: {
		`CREATE TABLE schema_version (
    id bigint NOT NULL CONSTRAINT schema_version_one CHECK (id = 1),
    version bigint NOT NULL,
    CONSTRAINT schema_version_pk PRIMARY KEY (id)
)`,
		`CREATE TABLE schema_lease (
    id bigint NOT NULL CONSTRAINT schema_lease_one CHECK (id = 1),
    holder text COLLATE "C" CONSTRAINT schema_lease_holder_len CHECK (octet_length(holder) <= 64),
    expires_at timestamptz(3) NOT NULL,
    CONSTRAINT schema_lease_pk PRIMARY KEY (id)
)`,
		`CREATE TABLE schema_progress (
    file_version bigint NOT NULL,
    checksum text COLLATE "C" NOT NULL CONSTRAINT schema_progress_checksum_len CHECK (octet_length(checksum) <= 64),
    statements_done bigint NOT NULL,
    completed boolean NOT NULL,
    CONSTRAINT schema_progress_pk PRIMARY KEY (file_version)
)`,
	},
	dialect.Oracle: {
		`CREATE TABLE schema_version (
    id NUMBER(16) NOT NULL CONSTRAINT schema_version_one CHECK (id = 1),
    version NUMBER(16) NOT NULL,
    CONSTRAINT schema_version_pk PRIMARY KEY (id)
)`,
		`CREATE TABLE schema_lease (
    id NUMBER(16) NOT NULL CONSTRAINT schema_lease_one CHECK (id = 1),
    holder VARCHAR2(64 BYTE),
    expires_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT schema_lease_pk PRIMARY KEY (id)
)`,
		`CREATE TABLE schema_progress (
    file_version NUMBER(16) NOT NULL,
    checksum VARCHAR2(64 BYTE) NOT NULL,
    statements_done NUMBER(16) NOT NULL,
    completed NUMBER(1) NOT NULL CONSTRAINT schema_progress_completed_ck CHECK (completed IN (0, 1)),
    CONSTRAINT schema_progress_pk PRIMARY KEY (file_version)
)`,
	},
}

// createdCodes are the answers of a concurrent creator, tolerated when the
// applier creates its tables and their rows. 42710 is Postgres's "type already
// exists": the loser of two CREATE TABLEs can collide on the table's row type.
var createdCodes = map[dialect.Engine][]string{
	dialect.Postgres: {"42P07", "23505", "42710"},
	dialect.Oracle:   {"ORA-00955", "ORA-00001"},
}

// createOwn creates the applier's tables and their fixed rows, tolerating a
// concurrent (or earlier) creator.
func (r *run) createOwn(ctx context.Context) error {
	ok := func(err error) bool { return slices.Contains(createdCodes[r.d.Engine()], codeOf(err)) }
	for _, t := range ownTables[r.d.Engine()] {
		if _, err := r.conn.ExecContext(ctx, t); err != nil && !ok(err) {
			return r.describe("create the applier's tables", err)
		}
	}
	rows := []struct{ table, insert string }{
		{"schema_version", "INSERT INTO schema_version (id, version) VALUES (1, 0)"},
		{"schema_lease", "INSERT INTO schema_lease (id, holder, expires_at) VALUES (1, NULL, " + r.d.Now() + ")"},
	}
	for _, row := range rows {
		// The insert may wait on another initializer's uncommitted row:
		// bounded, as on Oracle no session setting bounds a row wait.
		if err := r.bounded(ctx, func(ctx context.Context) error { return r.createRow(ctx, row.table, row.insert, ok) }); err != nil {
			return r.describe("create the "+row.table+" row", err)
		}
	}
	return nil
}

// createRow inserts a fixed row of table unless it is there; ok tolerates a
// concurrent creator's answer.
func (r *run) createRow(ctx context.Context, table, insert string, ok func(error) bool) error {
	var n int
	if err := r.conn.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE id = 1").Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insert); err != nil {
		_ = tx.Rollback()
		if ok(err) {
			return nil
		}
		return err
	}
	return tx.Commit()
}
