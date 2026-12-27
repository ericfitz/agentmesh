# One dependency counter per scope (#256)

Status: approved by Eric, 2026-12-26. On 2026-12-25 Eric decided that the fix comes before the first release.

## Why

Every write that adds a `blocked_by` reference bumps one server-wide counter, `task_graph`. When another such write committed since the request's cycle walk, the request walks again while it holds the counter. A long walk in one team therefore makes every other team's dependency writes wait, up to `store.LockWait` (5 seconds), and then answer `unavailable`. Use case 2 puts independent teams on one server; they must not wait on each other here.

## Goals and non-goals

- A dependency write in one scope never waits for a dependency write in another scope.
- No cycle can be committed, on Postgres or Oracle (task-21, api-72).
- Not a goal: separating teams that all work in unscoped lists. They share one counter (`shortcut:` below).
- Not a goal: the counter `commit_order`, which stays server-wide and is held only for the last inserts.

## Approaches

- **A. One counter per scope, and no `blocked_by` across scopes. Chosen (Eric, 2026-12-26).** The smallest change. It narrows the contract: a human, an administrator or an unscoped agent could until now make a task of one scope wait for a task of another. No use case needs that, and the waiting team's agents would see a blocked task whose blocker they cannot read.
- **B. One counter per scope; the first link between two scopes moves both to a shared counter for good.** Keeps the contract; adds a flag, a second lock and a transition, and linked scopes wait on each other.
- **C. One counter per connected group of lists.** The issue's wording. Adds two tables, and merges of groups that race with writes.
- A counter per scope or per list without a closure rule is unsafe. With B→C and D→A stored, the writes A→B and C→D touch different counters and together commit a cycle.

## Contract

- **task-21** gains: a `blocked_by` reference whose target is in a list of another scope is refused with `validation`; lists outside every scope (access-35) count as one scope for this rule. The other three types may cross scopes.
- **task-22** gains: the same holds for a `blocks` entry.
- Two facts the design relies on are stated: a channel's scope never changes (access-32), and a task stays in the list it was created in (task-21). Both hold in the code today.
- The decision is recorded under "Decisions" in `docs/contract/tasks.md` as Eric's, 2026-12-26.
- `api/openapi.yaml`: the descriptions of `create_task`, `update_task`, `references` and `blocks` name the new refusal. No schema changes.

The refusal is `validation` on `references`, also when a `blocks` entry causes it, as the cycle refusal is, with a reason of its own: "a blocked_by reference cannot cross scopes". It comes after the access checks, so a target the caller cannot see is still `not_found`, and it names no task or scope.

## Store

- **Counters.** The seeded row `task_graph` serves the lists outside every scope. Each scope has the row `task_graph/<scope id>` (at most 27 of the column's 30 bytes), inserted by `identities.Store.CreateScope` in the transaction that inserts the scope. No table or column changes. One function in `counters` builds the name from the integer scope id. The name allowlist `known` and `ErrUnknownCounter` go: names come only from code, and a missing row fails closed. A retired scope's row stays.
- **Which counter.** One helper maps a list to its scope and counter name, and both `Walk` and `write` call it (`write` before its first counter). The scope is read without a lock, because it never changes.
- **The scope check** is part of `Store.cycle`, before the walk. One query, through the existing `grouped`, reads the `scope_id` of the lists of the request's `blocked_by` targets and `blocks` entries; Go compares each with the request's own scope, so "no scope" needs no NULL logic in SQL. A deleted target has no row and passes (task-23).
- **Before the locks, always.** Today `Walk` returns early for a create that names `blocks` and no `references`. That return goes, so every request that names either runs `cycle` before it locks a list. Otherwise a refused cross-scope request would hold the other scope's list while it waited for its own scope's counter.
- **Write.** Unchanged except for the counter's name: bump it after the row writes, compare with the value read before the walk, walk again when it moved.

**Why no cycle can be committed.** Every stored `blocked_by` edge joins two lists of one scope, so a cycle lies in one scope. Every write that adds an edge there bumps that scope's counter and holds it until it commits. This is the argument of the tasks slice design with "server" replaced by "scope".

**Lock order.** Unchanged: a request takes one `task_graph` counter, after every row lock and before `commit_order`.

**State.** `CreateScope` inserts both rows or neither. A missing counter row fails the write closed. Existing databases are recreated, as before (no migration).

`shortcut:` teams that work in unscoped lists share one counter; give such teams scopes, or count per connected group, when their dependency writes queue.

## Tests

On both engines, in the existing files:

- **Two scopes do not wait (the regression test).** A transaction holds scope one's counter; an edge-adding write in scope two commits meanwhile. It times out when both scopes map to one counter, as today. (Not a whole write left open: that would also hold `commit_order`, which stays server-wide.)
- **The forced race** (`TestRule_api_72_GraphRace`) moves into a scope. The unscoped counter stays covered by the existing reference and delete tests.
- **The refusal**, from `Walk`, with nothing written: `references` from a scoped list to another scope's; `blocks` on a create without `references`, from a scoped list to an unscoped one; and `references` from an unscoped list to a scoped one. `relates_to` across scopes is accepted. A cross-scope edge would break the cycle guarantee, so the refusal is tested.
- **API**: an unscoped caller gets `validation` on `references`. That a scoped agent still gets `not_found` is already tested.

## Also changed

`docs/superpowers/specs/2026-12-24-tasks-slice-design.md` (the lock table, the counter order, the dependency graph paragraph and default 4) and the `shortcut:` in `internal/store/tasks/write.go`.

## Defaults I chose

1. Unscoped lists count as one scope: a scoped and an unscoped list cannot be joined by `blocked_by`.
2. The refusal is reported on `references` in both cases, with its own reason.
3. A retired scope's counter row is not deleted.
