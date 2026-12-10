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

- The schema files carry one header per statement (`-- +stmt <kind> <object>`, eleven kinds), and `${RUNTIME_ROLE}` is their only substitution (`internal/store/schema`).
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
