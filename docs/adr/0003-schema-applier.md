# ADR 0003: A hand-written schema applier

- Status: accepted
- Date: 2026-12-09
- Decided by: the part 1 plan's decision rule (Task 9, Step 1); the rule itself was approved with the plan

## Context

The product schema is a list of numbered SQL files per engine (`internal/store/schema/{postgres,oracle}/NNNN_name.sql`). Each statement carries a header that names the object it creates or drops, so the applier can check the catalog without parsing DDL. Oracle commits each DDL statement on its own, so a file can stop part-way, and only the statement at which a run stopped may already be applied.

The plan's decision rule: adopt an existing tool only if it meets all five criteria.

- (a) It runs against go-ora with `CGO_ENABLED=0`.
- (b) It has a committed lease with fencing on the database clock and a named take-over.
- (c) It records progress per statement, resumes, and checks the catalog for the one statement that may have been applied.
- (d) It uses one pinned session with DDL lock timeouts.
- (e) It does not rely on DDL parsing or on `IF NOT EXISTS`.

## Findings (2026-12-09)

Sources: the current documentation through Context7 (`/pressly/goose`, `/golang-migrate/migrate`) and the module sources, downloaded into a scratch module outside the repository: goose v3.30.2 and golang-migrate v4.20.1, the latest at the time.

goose v3.30.2:

- (a) Partly met. goose has no Oracle dialect. Its dialects are clickhouse, dsql, mssql, mysql, postgres, redshift, sqlite3, spanner, starrocks, tidb, turso, ydb and the deprecated vertica. `DialectCustom` with `WithStore` takes a store written by the caller. A stub Oracle store, built with go-ora v2.9.0 under `CGO_ENABLED=0 GOOS=linux go build`, compiles. So goose can run on go-ora only with an Oracle version store that we write ourselves.
- (b) Not met. The lockers are `NewPostgresSessionLocker` (an advisory lock) and the Postgres and MySQL table lockers (`lock/postgres.go`, `lock/mysql.go`). The table locker keeps a lease on the database clock (`now() + interval`), with a heartbeat and automatic expiry. Migration statements are not fenced by the lease, nothing takes over a lease by name, and no locker exists for Oracle.
- (c) Not met. Progress is recorded per migration file (`runSQLMigration` inserts the version after all statements). A migration marked `NO TRANSACTION` that fails part-way leaves no record of which statements ran, and nothing checks the catalog.
- (d) Not met. The session locker pins a connection for the lock only; statements run on the `*sql.DB` pool. goose sets no DDL lock timeout.
- (e) Met. goose splits statements on its own annotations and parses no DDL. Its Postgres version table and its lock table are created with a plain `CREATE TABLE` (`internal/dialects/postgres.go:20`, `lock/internal/store/postgres.go:65`); only its ClickHouse and StarRocks dialects use `CREATE TABLE IF NOT EXISTS`.

golang-migrate v4.20.1:

- (a) Not met. The drivers under `database/` are cassandra, clickhouse, cockroachdb, crate, firebird, mongodb, mysql, neo4j, pgx, postgres, ql, redshift, rqlite, snowflake, spanner, sqlcipher, sqlite, sqlite3, sqlserver and yugabytedb. None is for Oracle, and no driver in the module uses go-ora.
- (b) Not met. Each driver's lock is its own: the Postgres driver uses `pg_advisory_lock`. There is no lease with fencing and no named take-over.
- (c) Not met. Progress is a version and a `dirty` flag per migration. A failed migration leaves the database dirty, and an operator must `force` a version by hand.
- (d) Not met. There is no DDL lock timeout. The pinned connection is the driver's own.
- (e) Not met for the Postgres driver, which creates its table with `CREATE TABLE IF NOT EXISTS`.

## Decision

Neither tool meets all five criteria. goose meets (e) and fails (b), (c) and (d), and meets (a) only through a store we would write; golang-migrate fails all five. The applier is written by hand (plan Tasks 10 and 11), as the plan expected.

- The schema files carry one header per statement (`-- +stmt <kind> <object>`, twelve kinds), and `${RUNTIME_ROLE}` is their only substitution (`internal/store/schema`).
- `dialect.Catalog` (`Has`, `Snapshot`) reads each engine's catalog for one owner. Oracle reads the `USER_*` views and refuses (`ErrNotOwnerSession`) unless both the session's `SESSION_USER` and its `CURRENT_SCHEMA` are the owner. Postgres filters by the owner's schema as a bound value.

## Changes to the reset design

The first-slice design records these as decisions (see "Changes to the reset design" in `docs/superpowers/specs/2026-12-06-first-slice-design.md`). They came as proposals from the `oracle-db-admin` review.

- Tests are isolated by unique data names, not by transaction rollback or truncation, because a rollback cannot test behavior that depends on a commit.
- Wake-up works by polling on both engines, not by Postgres `LISTEN/NOTIFY`. That is one mechanism, and the 3-second bound holds with a 500 ms poll.
- Locks are rows on both engines, not advisory locks or `DBMS_LOCK`.
- An admin command applies the schema as the schema owner; `serve` never does (Eric). `serve` runs as a runtime user that reaches the owner's tables through the connector's session setting and a role (proposal).

## Consequences

- We own the applier's lease, progress, resume and catalog check, and their tests on both engines.
- Postgres keeps no declared length for a `string(n)` column; `n` is in the inline `CHECK (octet_length(c) <= n)`. The Postgres catalog reads `n` from that check, and only in the exact form `pg_get_constraintdef` returns for it. A column with any other form, or with two such checks, reads as an `other:` type and matches no header. This is the one place the catalog reads a check's text. Every other check is compared by name, kind and columns only.

## Oracle DDL lock waits (probe of 2026-12-10, Task 10)

`DDL_LOCK_TIMEOUT` is the applier's main bound on a blocked DDL statement. A probe on the test ADB set `DDL_LOCK_TIMEOUT = 2` on the session running the DDL, with another session holding an uncommitted `INSERT` on the target table (for a foreign key, also on the parent table). Results:

- ORA-00054 within the timeout: `ALTER TABLE ... MODIFY c NOT NULL`, `MODIFY c NULL`, `CREATE INDEX`, `ADD CONSTRAINT` for a primary key, a unique key, a check, and a foreign key (with either the child or the parent table locked), `DROP CONSTRAINT`, `DROP COLUMN`, and `DROP TABLE`.
- Not blocked: `CREATE TABLE` of a new table, and `GRANT`.
- Waits without limit and ignores `DDL_LOCK_TIMEOUT`: `ALTER TABLE ... ADD` of a nullable column (and `LOCK TABLE`, which the applier does not use). The wait event could not be read: `V$SESSION` answers ORA-00942 to the owner.

Decision (controller ruling, after an `oracle-db-admin` consult): on Oracle only, a statement of a kind that waits without limit and does metadata work only (`column`) runs under a child context of `LockWait` plus one second. When that deadline ends it while the caller's context is alive, the applier returns an error of class `LockTimeout` (an ORA-00054 made by the applier), names the file and statement, discards the interrupted session and releases the lease on a fresh session (see "Release paths" below). The deadline is never applied to a statement that does row work (index, validating constraint, `not-null`, `drop-column`), because canceling such work part-way is worse than waiting. A canceled `ADD` that completed on the server is found at the next run's resume point (ORA-01430, confirmed by `Catalog.Has`).

Accepted risk: none of the row-work kinds waited without limit in the probe. If one does on another Oracle version, it waits until the operator cancels it. The apply runs with the replicas stopped, so no application transaction should hold a lock.

The `column` kind assumes a metadata-only `ADD` (a nullable column, or one with a constant default). An `ADD` with an identity, a virtual column or a LOB default does row work and would be cut at `LockWait` plus one second, so such a form needs a statement kind of its own before a schema file uses it.

The bound on Oracle's own ORA-00054 is `DDL_LOCK_TIMEOUT` plus an engine margin, not `LockWait` plus 3 seconds: on the test ADB, at `DDL_LOCK_TIMEOUT = 2`, a blocked `MODIFY ... NOT NULL` answered after about 10 seconds (fix round 1 probe: 10.2 to 10.9 s on an empty table and on one holding a committed row, its segment created, with the blocker's row inserting a value, inserting NULL, or updating the committed row; so the delay is not a deferred-segment effect). The not-null case of `TestApplier_DDLLockTimeout` asserts `LockWait` plus 15 seconds, and `Options` refuses a lease that is not longer than `LockWait` plus 15 seconds.

## Fix round 1 (2026-12-10, Task 10 reviews)

Decided by the controller's rulings on the Task 10 reviews:

- The runtime role is a role: a name that can log in is refused before any statement (Oracle: it is in `ALL_USERS`, which every user can read; Postgres: `pg_roles.rolcanlogin`). On Oracle the `ORACLE_MAINTAINED` check runs when `DBA_ROLES` is readable, else the fixed list does; the test ADB's owner cannot read `DBA_ROLES` (ORA-00942) and takes the fixed-list branch. A name that does not exist is refused by `checkRole` up front (Postgres, and Oracle when `DBA_ROLES` is readable); only on the fallback branch does it fail at its grant (ORA-01917/ORA-01919), naming the role.
- Bounded DML on Oracle: the bootstrap rows (`schema_version`, `schema_lease`) and `seed` statements may wait on another transaction's row, which `DDL_LOCK_TIMEOUT` does not cover. They run under the same child deadline as `column` (`LockWait` plus one second; class `LockTimeout`, naming the step or statement). Seeds must therefore be small inserts of fixed rows.
- Progress is fenced: each progress record locks the lease row in its own transaction and writes only while the row names this run and is live; otherwise `ErrLeaseLost`, nothing is written, and on Postgres the statement rolls back with it.
- The release is conditional (`SET holder = NULL WHERE holder = :me`) and runs only for a run that took the lease, or whose take's commit outcome is unknown (fix round 2: never after a definitive refusal, `ErrTakeOverRefused` or a `*LeaseHeldError`, since a concurrent run with the same holder name may hold the lease). For a run that took the lease it runs on every return but a simulated death, including after `ErrLeaseLost`. This replaces the plan's "after `ErrLeaseLost` there is no release" (deliberate change): a lease of this run that expired during a long statement is no longer left held.
- `Options` refuses a lease under 1 second, a lease not longer than `LockWait` plus 15 seconds, and `TakeOver` equal to `Holder`.
- The pinned session, and the fresh release session, must be the owner's (Oracle: `SESSION_USER` and `CURRENT_SCHEMA`; Postgres: `current_schema()`); otherwise the run is refused before any statement.
- Changing the runtime role between runs is unsupported: the grants of completed files stay with the old role. An operator who changes it revokes from the old role by hand. Detecting the drift is tracked as an issue.
- No schema file may name `schema_version`, `schema_lease` or `schema_progress` as a statement's table, referenced table or grant object (the loader refuses it). The loader checks headers only; statement bodies are trusted repository content.
- The fixed-list fallback for built-in roles logs at Warn.

### Release paths (fix round 2)

- A run that took the lease (or whose take's commit outcome is unknown) releases on return, on its pinned session, under a context of its own (5 seconds, independent of the caller's cancellation). Its `FOR UPDATE` waits at most `min(LockWait, 4 s)`, so on the pinned session a held lease row answers `LockTimeout` before that context ends. On the fresh-session path the dial and session check share the same 5 seconds, so that guarantee does not hold there.
- A take whose `COMMIT` is in doubt still releases, by holder name. If a concurrent run with the same `Holder` won the lease in that window, this release frees it and that run fails closed with `ErrLeaseLost` at its next renewal or fenced record (a liveness cost only); holders are unique per run in practice (`NewHolder`).
- A release that answers `LockTimeout` is not retried on a fresh session: the row is held by another session, and a fresh session would wait as long.
- Any other failure of the pinned release, and every return after the applier's own deadline fired (`errDeadline`), releases on a fresh session instead. After `errDeadline` the pinned session is never used for the release: a seed transaction may still be open on the interrupted session, and the release's commit must never commit it. Acquiring the fresh session, checking that it is the owner's, and the release all use one bounded, cancellation-independent context.
- The lease must outlast the longest statement. A statement longer than the lease loses the fence: on Postgres (and for a seed on both engines) it rolls back with its fenced record, and it repeats on every run until the lease is made longer.

## Amendment: one initial schema file until the first release (Eric, 2026-12-23)

Decided by Eric, a human decision, in his words: "Both changes, but don't do any migrations or anything. We're not even code complete so I only want the initial migration; we'll drop and recreate whenever we need to test."

- Until the first release there is one initial schema file per engine, `0001_foundation.sql`, edited in place. Schema changes go into it, with final column definitions and no `ALTER` or `DROP` history.
- A database made from an earlier form of the file is dropped and recreated. There is no upgrade path.
- "An applied file is never edited" takes effect at the first release: from then on a change is a new numbered pair of files.
- The applier is unchanged: it still applies several files in order, refuses a changed file (by checksum) and refuses a database at a version ahead of its files.
- The former files 0002 to 0005 are folded into 0001. File numbers in earlier records (this ADR, ADR 0005, the specs and plans) name those former files.
