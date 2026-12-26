# One Dependency Counter per Scope Implementation Plan (#256)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A write that adds a `blocked_by` reference in one scope never waits for such a write in another scope, and no cycle can be committed.

**Architecture:** Each scope gets its own row in `counters`; the seeded row `task_graph` serves the lists outside every scope. `blocked_by` across scopes is refused, so every cycle would lie inside one scope, and that scope's counter orders the writes that could close it. The refusal is part of `Store.cycle`, which every request that names `references` or `blocks` runs before it locks a list.

**Tech Stack:** Go, `database/sql` over Postgres and Oracle through `internal/store/dialect`, OpenAPI with oapi-codegen.

**Spec:** `docs/superpowers/specs/2026-12-26-task-graph-per-scope-design.md` (approved and frozen). Read it first.

## Global Constraints

- No schema change: no table, column or seed is added.
- Every statement goes through the dialect seam (`dialect.Binder`, `d.Placeholder`, `d.Now()`) and binds its values. Store tests use `storetest.EachEngine` and `//go:build store`; API tests use `//go:build apitest`.
- Lock order is unchanged: receipt, the caller's identity row, channel rows ascending, one `task_graph` counter, `commit_order`.
- The refusal: `validation` on `references`, reason exactly `a blocked_by reference cannot cross scopes`, for `references` and `blocks` alike.
- Counter names: `task_graph` for no scope, `task_graph/<scope id>` for a scope.
- No new caps, options or measurements. No tests for test helpers.
- American English. One commit per task with only that task's files, on branch `agentmesh/task-graph-per-scope`; do not push. The repository is public: no host names, account names or machine paths.
- zsh: quote words that start with `=`; search with `rg PATTERN <path>`. One `make` at a time. Never read a key file: the make targets load credentials themselves.

## Review Focus

Each is pinned by a test in the task named.

1. A create that names only `blocks`, in another scope: refused by `Walk`, before any list lock (Task 1).
2. A stored cross-scope `relates_to` changed to `blocked_by`: refused (Task 1).
3. A `blocked_by` whose target was deleted, sent back unchanged: still accepted (Task 1).
4. An unscoped list in either direction: refused, never treated as "no scope to compare" (Task 1).
5. A human or unscoped agent with access to both lists: a 400 that says why, not a 500 (Task 2).

---

### Task 1: The counters and the scope rule in the store

**Trust boundary:** no. **Files:**
- Modify: `internal/store/counters/counters.go`, `internal/store/identities/store.go` (`CreateScope`), `internal/store/tasks/refs.go`, `internal/store/tasks/write.go`
- Test: `internal/store/counters/counters_store_test.go`, `internal/store/tasks/refs_store_test.go`, `internal/store/tasks/delete_store_test.go` (the constant's new form only)

**Interfaces, produced:**

```go
// package counters; the constant TaskGraph becomes a function.
// TaskGraph names the counter that orders new blocked_by edges among the lists
// of scope, or among the lists outside every scope when scope is 0 (task-21).
func TaskGraph(scope int64) string

// Create inserts the counter name at 0. A scope's is inserted with the scope.
func Create(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string) error

// package tasks
const ScopeReason = "a blocked_by reference cannot cross scopes"

// scope returns the scope of the list, 0 when it is outside every scope. A
// channel's scope never changes (access-32), so no lock is needed.
func (s *Store) scope(ctx context.Context, q dialect.Queryer, list int64) (int64, error)

// cycle gains the scope of the request's list, before task.
func (s *Store) cycle(ctx context.Context, q dialect.Queryer, scope, task int64, starts []int64, blocks []Link) error
```

- [ ] **Step 1: Write the failing tests** in `refs_store_test.go`.

`TestRule_task_21_Scopes`, on each engine. Agents `x` in scope one, `y` in scope two (`fixture.WithScope(fixture.NewScope(...))`), `z` unscoped, each with a `NewCleanedTaskList` and a task in it: `mine`, `theirs`, `open`. Every refusal must equal `&Refusal{Member: "references", Word: ScopeReason}`:

| `walkIt` on | names | expect |
|---|---|---|
| `x`'s list, task `mine` | `waits(theirs)` | refused |
| `x`'s list, task 0 (a create), `refs` nil | `blocks` `open` | refused |
| `z`'s list, task `open` | `waits(theirs)` | refused |
| `x`'s list, task `mine` | a `relates_to` on `theirs` | accepted; then `walked` stores it |
| `x`'s list, task `mine`, now holding that `relates_to` | `waits(theirs)` | refused |

Then `patch(mine, References: waits(theirs))` with a zero `Walked` is the same refusal, and `rows` and `refCount` of both lists are as before it.
Last, `mine` waits for a second task of `x`'s list, that task is deleted with `newStore(env).Delete` as `delete_store_test.go` does, and `walkIt` with the same `waits(...)` is accepted.

`TestRule_api_72_ScopesDoNotWait`, on each engine: two scopes, each with a list of two tasks. Open a transaction, `counters.Bump(ctx, tx, d, counters.TaskGraph(scopeOne), store.LockWait)`, and leave it open (roll back in a cleanup). `walked(t, ...)` then adds a `blocked_by` edge in scope two and succeeds, and `counter(t, env, counters.TaskGraph(scopeTwo))` moved by 1. Roll back; an edge added in scope one moves only scope one's counter.

`TestRule_api_72_GraphRace`: its agents `x` and `y` are created in one new scope, and `graph` reads `counters.TaskGraph(scope)`. Nothing else in it changes. Other uses of the constant become `counters.TaskGraph(0)`.

In `counters_store_test.go`: delete `TestCounters_Unknown` and the unknown-name assertion of `TestCounters_TaskGraph`.

- [ ] **Step 2: Run them; they fail to compile.** `make store-test AGENTMESH_TEST_ENGINES=postgres STORE_PKGS='./internal/store/tasks/... ./internal/store/counters/... ./internal/store/identities/...'`

- [ ] **Step 3: Implement.**
  - `counters.go`: add `TaskGraph` and `Create`; delete `known`, `ErrUnknownCounter` and their two uses. `lock` already fails on a missing row; so does the query of `Value`.
  - `CreateScope`: after the scope's insert, `counters.Create(ctx, tx, d, counters.TaskGraph(id))`. Say in its comment that the counter comes with the scope.
  - `Walk`: read `scope` first and take the value of `counters.TaskGraph(scope)`. Replace the switch so that there is no early return: `references != nil` gives `blockers(*references)`; otherwise a `task != 0` gives its stored edges; a create without references has no starts. `cycle` then always runs.
  - `cycle`: after `selfBlock` and before the walk, one `grouped` query over `starts` and the tasks of `blocks` selects the lists' `scope_id` (`tasks` joined to `channels`), scanned as `sql.NullInt64`; Go compares its `Int64` with `scope` (ids start at 1, so 0 is "no scope") and refuses with `invalid("references", ScopeReason)`. A target with no row passes.
  - `write`: when `newEdge`, read `scope` with the other reads before the first counter, and use it for the bump and the repeated `cycle`. `next.ChannelID` is the request's list.
  - The `shortcut:` in `write` becomes: lists outside every scope share one counter; give such teams scopes, or count per connected group of lists, when their dependency writes queue.
  - Update the comments of `Walk`, `Walked` and `cycle` that say otherwise.

- [ ] **Step 4: Run the packages on Postgres, then on Oracle** (the same command with `AGENTMESH_TEST_ENGINES=oracle`). Expected: all pass.

- [ ] **Step 5: Show that the regression test can fail.** Temporarily make `TaskGraph` return `task_graph` for every scope and `Create` do nothing; `TestRule_api_72_ScopesDoNotWait` must fail on the lock wait. Restore, run again, and report both results.

- [ ] **Step 6: `make lint`, then commit**: `feat: one dependency counter per scope; blocked_by stays in its scope (#256)`

### Task 2: The contract, the API description and the API test

**Files:**
- Modify: `docs/contract/tasks.md`, `docs/contract/access.md`, `api/openapi.yaml`, `internal/api/api.gen.go` (only through `make generate`), `docs/superpowers/specs/2026-12-24-tasks-slice-design.md`
- Test: `internal/apitest/tasks/refs_api_test.go`

**Interfaces, consumed:** `storetasks.ScopeReason`.

- [ ] **Step 1: Write the API test.** Append to the test in `refs_api_test.go` that ends with the scoped agents `one` and `two` (it has the list `foreign`, which everyone may read and write, and the task `theirs`): the unscoped agent `a` updates its own task `mine` of list `own` with `references: [waitsFor(theirs, foreign)]` through `refused(t, in, a, 400, "validation", "references", "PATCH", ...)`; the problem's one reason is `storetasks.ScopeReason`; `messageCount` of `foreign` is unchanged. Run `make api-test-postgres API_PKGS=./internal/apitest/tasks/...`: it passes, because Task 1 built the rule; it proves the status and body.

- [ ] **Step 2: Edit the contract.**
  - task-21, after the sentence on a reference to itself or a cycle: "A `blocked_by` reference to a task in a list of another scope is refused with `validation`; the lists outside every scope (access-35) count as one scope here. The other types may cross scopes. A task stays in the list it was created in."
  - task-22, after the sentence on `blocks` and cycles: "a `blocks` entry in a list of another scope is refused the same way (task-21)".
  - access-32, at the end: "A channel's scope never changes."
  - Under "Decisions" in `tasks.md`, in the section's format: "`blocked_by` stays in its scope". Source: #256. Options: the spec's three approaches in one line. Choice: task-21, task-22. Reason: teams of different scopes must not wait on each other's cycle checks, and no use case needs a blocker the waiting team cannot see. Call: Eric, 2026-12-26.

- [ ] **Step 3: Edit `api/openapi.yaml`.** The descriptions of `createTask`, `updateTask`, and `references` and `blocks` of both inputs name the refusal: a `blocked_by` reference (or `blocks` entry) across scopes is `validation` on `references` (task-21). Then `make generate` and `make generate-check`.

- [ ] **Step 4: Edit the tasks slice design** where it says the counter is server-wide: the seed, the lock table row, the dependency graph paragraph with its `shortcut:`, and default 4. Each gets the new fact and a pointer to the new spec, not a second explanation.

- [ ] **Step 5: `make check`** (Postgres, then CATS; about 30 minutes). Expected: it passes. Commit: `docs: blocked_by stays in its scope: contract, API description, API test (#256)`
