# One dependency counter per scope (#256)

Status: draft. Eric chose the approach on 2026-12-26 (approach A below) and decided on 2026-12-25 that the fix comes before the first release.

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
- The decision is recorded under "Decisions" in `docs/contract/tasks.md` as Eric's, 2026-12-26.
- `api/openapi.yaml`: the descriptions of `create_task`, `update_task`, `references` and `blocks` name the new refusal. No schema changes.

The refusal is `validation` on `references`, also when a `blocks` entry causes it, as the cycle refusal is, with a reason of its own: "a blocked_by reference cannot cross scopes". It comes after the access checks, so a target the caller cannot see is still `not_found`, and it names no task or scope.

## Store

- **Counters.** The seeded row `task_graph` serves the lists outside every scope. Each scope has the row `task_graph/<scope id>` (at most 27 of the column's 30 bytes), inserted by `identities.Store.CreateScope` in the transaction that inserts the scope. No table or column changes. A retired scope's row stays.
- **Which counter.** A request uses the counter of its own list's scope. A channel's scope never changes (access-32), so it is read without a lock.
- **The scope check** is part of `Store.cycle`, before the walk: one query finds any task among the request's `blocked_by` targets and `blocks` entries whose list has another scope than the request's list. A deleted target has no row and passes (task-23). Every request that can add an edge runs `cycle` before its locks or, without a valid `Walked`, under the counter, so no path skips the check.
- **Write.** Unchanged except for the counter's name: bump it after the row writes, compare with the value read before the walk, walk again when it moved.

**Why no cycle can be committed.** Every stored `blocked_by` edge joins two lists of one scope, so a cycle lies in one scope. Every write that adds an edge there bumps that scope's counter and holds it until it commits. This is the argument of the tasks slice design with "server" replaced by "scope".

**Lock order.** Unchanged: a request takes one `task_graph` counter, after every row lock and before `commit_order`.

**State.** `CreateScope` inserts both rows or neither. A missing counter row fails the write closed, with `counters: the ... row is missing`. Existing databases are recreated, as before (no migration).

`shortcut:` teams that work in unscoped lists share one counter; give such teams scopes, or count per connected group, when their dependency writes queue.

## Tests

On both engines, in the existing files:

- **Two scopes do not wait (the regression test).** One transaction holds scope one's counter; an edge-adding write in scope two commits. It fails on today's code.
- **The forced race** (`TestRule_api_72_GraphRace`) also runs in a scope, on that scope's counter.
- **The refusal**, for `references` and for `blocks`: between two scopes, and between a scope and an unscoped list; nothing is written. `relates_to` across scopes is accepted. Accepting a cross-scope edge would break the cycle guarantee, so the rejection is tested.
- **API**: an unscoped caller gets `validation` on `references`; a scoped agent naming another scope's list still gets `not_found`.

## Also changed

`docs/superpowers/specs/2026-12-24-tasks-slice-design.md` (the lock table, the counter order, the dependency graph paragraph and default 4) and the `shortcut:` in `internal/store/tasks/write.go`.

## Defaults I chose

1. Unscoped lists count as one scope: a scoped and an unscoped list cannot be joined by `blocked_by`.
2. The refusal is reported on `references` in both cases, with its own reason.
3. A retired scope's counter row is not deleted.
