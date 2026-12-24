# ADR 0009: Per-worktree Postgres and a session budget on the one test ADB

- Status: accepted
- Date: 2026-12-23
- Decided by: Eric (human decision, 2026-12-23)

## Context

When multiple agents work in parallel worktrees, sharing one local Postgres container (`agentmesh-dev` on `127.0.0.1:55433`) serializes `scripts/dev-db.sh` on a machine-wide lock and couples worktrees through one Postgres cluster.

On Oracle, an Always Free Autonomous Database (ADB) is limited to 30 simultaneous sessions and two Always Free ADBs per tenancy. Earlier store and API suites could peak at 14 to 17 sessions each (because `ownerPoolCap` was 2, `ExtraOwners` kept 2 idle connections each, and `Env.SecondPool` inherited `runtimePoolCap = 4`, with some tests opening two second pools at once), risking `ORA-12516` / `ORA-00018` when two Oracle suites overlapped. Issue #207 weighed provisioning a second Always Free ADB against keeping one ADB and enforcing a per-suite session budget.

## Decision

1. **One local Postgres per worktree.** The main checkout keeps compose project `agentmesh-dev` on `127.0.0.1:55433`. Each linked worktree derives its own compose project (`agentmesh-wt-<8-hex>`) and loopback port (`55434..56433`, probing on collision) from its canonical path (`scripts/lib/pg-target.sh`), writes its port into its own `.local/test-db.json`, and uses its own container, volume and per-project lock. A worktree's container and volume are removed when the worktree is removed (`scripts/dev-down.sh --purge`, or `scripts/dev-down.sh --prune` for leftovers).
2. **One test ADB with a per-suite session budget (no second ADB).** All worktrees continue to share the single Always Free test ADB, isolated by per-run schemas and roles. The store and API test harnesses trim per-suite session peaks to 9 to 11 sessions for store suites (`ownerPoolCap = 1`, `secondPoolCap = 2` with 1 idle, `ExtraOwners` with `MaxIdleConns = 0`, and `counters_store_test.go` reusing `env.DB` + `env.SecondPool`) and at most `PairSessionBudget = 13` for API pair tests, without weakening any race test, so two concurrent Oracle suites fit comfortably under the 30-session cap with no lock.
3. **Exclusive-use exception for performance-criteria tests (Eric's words).** *"not for any test where performance is a test pass criterion. Tests that have performance criteria to pass must use the database exclusively."*
   - When a test has a performance pass criterion, the runner must hold an agentbus lease (`lease_acquire` on `agentmesh/oracle-adb`) for exclusive use of the test ADB while that test runs, and release it immediately afterward.
   - **Status as of 2026-12-23:** No test in this repository currently uses performance as a pass criterion. ADR 0007 Decision 2 parked all latency targets and throughput benchmarks; every elapsed-time check in the suites is a hang bound or lock-timeout enforcement check, not a performance pass criterion.

## Consequences

- Parallel worktrees run `make check` on Postgres concurrently with zero database contention and no machine-wide lock.
- Two concurrent Oracle store suites (or one store suite and one API pair suite, or two API pair suites) fit under the Always Free ADB's 30-session cap without provisioning or maintaining a second OCI database.
- Any future test that adds a performance pass criterion (for example, once ADR 0007 Decision 2 is lifted) must acquire the `agentmesh/oracle-adb` agentbus lease before running against the shared ADB.
- `docs/test-databases.md` and `docs/team/working-agreement.md` are updated to reflect per-worktree Postgres teardown, the session budget, and the exclusive-use rule.
