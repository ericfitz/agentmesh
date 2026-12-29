# Tasks slice: design

Status: approved by Eric 2026-12-24 with these changes (the rulings below, the six answered contract points and the fixes from the design's two security reviews), and amended by his two rulings of 2026-12-25. Step 1 is planned in `docs/superpowers/plans/2026-12-25-tasks-step-1.md`; step 2 is planned in `docs/superpowers/plans/2026-12-25-tasks-step-2.md`; step 3 is planned in `docs/superpowers/plans/2026-12-25-tasks-step-3.md`; all three steps are built. The contract and `api/openapi.yaml` were changed in the same commit as this revision; rule numbers below are the amended rules.

Settled before this spec: the slice lands in three steps under this one spec, each merged on its own, and anything not built yet answers 501 naming the operation or input (api-13). There are no pull requests before the first release (Eric, 2026-12-24, working agreement). Source references are to `main` at `2865704`.

## Decisions made by Eric

Decisions 1 to 4 are of 2026-12-24, decisions 5 and 6 of 2026-12-25.

1. **Retirement leaves task lists alone (identity-71).** Retiring an identity writes nothing to a task list. A task of a retired owner is due for reclaim, so the next read or write of its list, or maintenance, returns it to `pending` (and clears the owner of a `pending` task). No reader sees it as `in_progress`.
2. **Comments are not capped; they are paged (task-42).** `get_task` returns no comments. One task's comments are read in pages.
3. **A lease protects a claim (task-15).** While an `in_progress` task has an unexpired lease the agent grace does not apply. Without a lease the grace applies, measured from the later of the owner's last live session and the owner's own last revision of the task. A retired owner's task is abandoned whatever its lease.
4. **The recommended answers to the six contract points are approved** and are now contract text: the grace counts the owner's own last revision (task-15); reclaims and deferral expiries are always sent by `server` (task-64, identity-09); a task operation on a channel that is not a task list is `validation` (task-18); no rank left between two siblings is `conflict` (task-31); `metadata: null` removes all metadata and `status: null` is `validation` (task-61); a change of `status` on a deferred task is `conflict` (task-50).
5. **Stored bytes are charged (api-30).** The stored size of every revision a request writes is charged to `rate_write_bytes_per_minute`, the existing limiter, with no new setting: claims, releases and the copies a `blocks` write makes in other tasks included. Server-written reclaims are charged to nobody.
6. **`include_comments` is dropped from `list_tasks` (task-42).** `list_task_comments` is the only way to read comments.

## Goal and non-goals

Goal (use case 1): a team shares task lists, so an agent that joins can orient itself and find work. Today every task operation answers 501 and a `tasks` channel cannot be created.

Not in this slice; each keeps answering 501, or does not exist yet:

- Write inspection (inspect-01 to inspect-05): no `inspection_endpoint` setting exists. `createTask` and `updateTask` are already flagged as content writes in `internal/opmeta`.
- The session default context (task-62's second clause, delivery-01): `open_session` still refuses `context` with 501, so a revision written without `context` has none.
- Retention and compaction (task-70, task-71, channel-13, channel-16, channel-17) and `health` (health-02 to health-04). Step 3 builds the maintenance loop with one duty, the task sweep; it records nothing for `health`.
- Search over tasks, `delete_channel`, `change_acl`, `redact_message`.
- A `tasks` channel in the bootstrap file: `internal/bootstrapfile` keeps refusing every kind but `chat`. The controller of use case 2 creates channels through the API.

## What exists today (checked against the source)

- `channels.CreateChannel` writes the literal kind `'chat'` (`internal/store/channels/create.go`); `chat.Unsupported` answers 501 for `kind` `tasks` and `memory` on `createChannel` and `listChannels`.
- `messages.content` is NOT NULL and `messages.Append` writes type `'chat'` only (`internal/store/messages/store.go`). `Append` locks the channel's row (`channels.LockLive`) and takes the commit-order counter last, one seq per call (`counters.NextSeq`).
- The lock order is fixed (part 2 plan, "Code"): the idempotency receipt, lock rows (`bootstrap` before `admins`), enrollment tokens, scopes, identities, sessions, channels in ascending id, then the counter rows, `watch` before `commit_order`; no row lock after a counter row, and as few round trips as possible after `commit_order`.
- A handler's access decision is inline and named after its own operation, and `kit.LockCaller` is called directly in the operation method (`internal/handlers/guard_test.go`, `inflight_test.go`). `access.FilterChannel` and `access.MayRead` are the helpers that decide on a channel under a fixed table row, through `DecideChannel`.
- The in-flight limiter counts the operations of `opmeta.InFlightLimited`: those that lock the caller's identity row, plus `getHistory`. It admits before the handler runs.
- `history` bounds a page by bytes: `messages.MaxPageBytes` (1 MiB) and `messages.PageFits`, the first item always included (message-50).
- The validation middleware keeps `null` members in a merge-patch body and already computes which top-level members were sent as `null` (`removableNulls`, `internal/middleware/validate.go`), but the generated `UpdateTaskRequest` has pointer fields, so the handler cannot tell `null` from absent. `reqjson.Merge` exists and has no caller.
- There is no maintenance loop and no setting for one. The pool has at least two connections.

## Approaches considered

**Storage.** (1) The revision as JSON in `messages.content`: rejected, a revision exceeds the column's 65536 bytes and every query would parse text. (2) Revisions only, current state being the latest per task: rejected, "latest per task" has no shared form on the two engines. (3) A `tasks` row plus revision rows keyed by the message's `seq`: rejected, `seq` is known only under the server-wide counter, so every revision's rows would be written while it is held. (4) **Chosen: a `tasks` head row, immutable revision rows keyed by (`task_id`, `revision`), and the message row pointing at its revision.** The revision number is known under the list's lock before the counter, so only the `messages` insert runs under the counter, and a reader holding a head's revision number reads rows that never change. A revision's maps and references are child tables, not JSON text (the Oracle store note in issue #2).

**Reclaim (task-15, task-16).** Maintenance only: rejected, a reader would see an abandoned task as `in_progress`. Showing the task as `pending` without writing: rejected, the reader would see a state no revision holds. Taking the list's lock on every read: rejected, reads would queue behind writers. **Chosen: one function, `Sweep`, in its own transaction under the list's lock, and one unlocked probe.** Every task request, read or write, first probes the lists it names and sweeps those with something due; step 3's maintenance loop calls the same function.

## Schema

`0001_foundation.sql` is edited in place on both engines with matching statement sequences (ADR 0003 amendment). Types are the file's logical types. Every new table gets the runtime grant.

**`messages` (changed, step 1).** Closes the #250 checklist item.

- `content` becomes nullable. `msg_content_ck`: content is present exactly when `msg_type = 'chat'` and the message is not redacted. Three test fixtures that set `redacted` by a direct UPDATE must also clear `content`.
- New nullable columns `task_id` and `task_revision` (integers, no foreign key: the final message of a deleted task outlives it). `msg_task_ck`: both are present exactly when `msg_type = 'task'`.
- New unique index `msg_task_rev_uq (task_id, task_revision)`: one message per revision, and the path from a revision to its `created_at`, sender, session and `size_bytes`.
- A task message's `size_bytes` is its revision's `size_bytes` plus the bytes of the revision's context entries; a deletion message stores 1.

**`tasks` (new, step 1): the head, one row per task or comment.**

| Column | Type | Notes |
|---|---|---|
| `id` | id | identity, never reused |
| `channel_id` | id, NOT NULL | FK `channels` |
| `revision` | integer, NOT NULL | the current revision number, from 1 |
| `is_comment` | boolean, NOT NULL | fixed at creation (`comment` is a reserved word on Oracle) |
| `parent_id` | id | FK `tasks`; same list, enforced in code |
| `rank_key` | string(64) | the task's `rank`; NULL on a comment |
| `status` | string(12) | NULL on a comment |
| `owner_id` | id | FK `identities` |
| `priority` | integer | 0 to 4 |
| `leased_until` | time | |
| `deferred`, `deferred_until` | boolean NOT NULL, time | added in step 3 |

Checks: `status` in the four values; `priority` 0 to 4; `revision >= 1`; a comment has a parent and no status, rank, owner, priority or lease, and a task has a status and a rank; `status <> 'in_progress' OR owner_id IS NOT NULL` (task-11); `leased_until IS NULL OR status = 'in_progress'` (task-14); in step 3, a deferral only on a `pending` task and never both forms at once (task-50). Indexes: `(channel_id, status)`, `(parent_id)` and `(owner_id)`: a store test requires an index that leads with each foreign key's columns (`TestSchema_EveryForeignKeyIndexed`).

**`task_revisions` (new, step 1): one immutable row per revision.** Primary key (`task_id`, `revision`); `task_id` references `tasks`. Columns: `subject` string(200) NOT NULL; `description` text; `size_bytes` integer NOT NULL; and the snapshot of `status`, `owner_id`, `priority`, `rank_key`, `parent_id`, `leased_until`, `reclaimed_from`, `reclaimed_at`, and in step 3 `deferred` and `deferred_until`. The snapshot columns carry no foreign keys. `updated_at`, `updated_by` and the session are the message row's.

- Every revision stores its description in full. Storing it once and pointing at it from later revisions was considered and rejected: task-70 deletes every revision of a closed task but the current one, which rarely is the one that set the description, so retention would have to rewrite rows this design keeps immutable, and metadata is copied with every revision anyway (see "Stored bytes").
- `size_bytes` is the bytes of the revision's subject, description and metadata, so a reclaim copies it, and takes its message's size from it, without reading any text.

**`task_revision_maps` (new, step 1).** (`task_id`, `revision`, `map_kind` in `metadata`/`context`, `map_key` string(64), `map_value` string(1024) NOT NULL); primary key on the first four; foreign key to `task_revisions`. Every revision stores its full metadata.

**`task_revision_refs` (new, step 2).** (`task_id`, `revision`, `ordinal`, `ref_type`, `target_id`); primary key on the first three; foreign key to `task_revisions`; no foreign key on `target_id` (task-23); index `(target_id)`. `shortcut:` the derived `blocks` lookup reads every stored revision's reference to the target and keeps those of current revisions; give current references their own table when a list's history makes that slow.

**Seeds.** Step 2 adds the counter row `task_graph`, which serves the lists outside every scope; each scope has its own row `task_graph/<scope id>` (`2026-12-26-task-graph-per-scope-design.md`). Step 3 adds the one-row table `maintenance_lease` (`id` with `CHECK (id = 1)`, `holder` string(64), `expires_at` time).

## Store and handlers

### Store

- `internal/store/messages/task.go`: the `TaskRevision` type; `WriteTaskRevisions` (the revision and child rows, before the counter; it checks byte bounds, UTF-8 and the line rules exactly as `stored()` does for a chat message, whatever the handler checked); `AppendTasks` (the counter, then the `messages` rows, type `task`, no content, `thread_root` its own seq); the readers by (`task_id`, `revision`). `BySeqs` attaches the revision to each `task` message, so `get_history` and `receive` share one path.
- `internal/store/tasks/`: `store.go` (the store, its errors, the head), `write.go` (`Create`, `Update`, `Claim`, `Release`: each loads the task under the list's lock, computes the new state in Go, and calls one `write`), `rules.go` (pure: transitions, owner and lease rules, comment rules, the merge), `rank.go` (pure), `tree.go` (pure, over the list's skeleton: tree order, depth, comment counts, `ready`), `read.go` (`Get`, `List`, `Comments`, `History`), `sweep.go` (the due predicate, the probe, `Sweep`, `Current`). Step 2 adds `refs.go`; step 3 adds deferral to `write.go` and `rules.go`, `delete.go` (`Delete`), `lease.go` (the maintenance lease) and `Pass` to `sweep.go`.
- `internal/store/counters`: `NextSeq` takes a count and returns the first seq of the range.
- `internal/store/channels/create.go`: `ports.NewChannel` gains `Kind`, whose zero value is `chat`, so the bootstrap apply and the other existing callers do not change.
- `internal/maintenance/` (step 3): the loop. It takes the pass to run as one function; it is not a registry.

**The three paged reads (task-65).** Each reads ids and sizes first, cuts the page, then reads the page's revisions and maps by id, so no text is read for an item that is not returned. The cut is `limit` items or `messages.MaxPageBytes` of the messages' `size_bytes`, whichever comes first, with `messages.PageFits` (the first item always fits). Without the byte bound a page of 200 items of about 130 KiB each (description, metadata and context at their bounds) would be about 26 MiB.

- `list_tasks` reads the skeleton of the list's tasks (id, revision, parent, rank, status, owner, priority, size, and from step 3 the deferral) in one statement, and the number of comments per task in a second, grouped one; comments are never items of this list (task-42). It computes order, depth and readiness in Go. This departs from "every list filter in SQL" on purpose: tree order, `ready`, `depth` and the left-out count are properties of the whole tree, and the access filter is one decision on the channel. The cursor is the last item's task id. `shortcut:` every page reads the whole list's skeleton (no text); move to a stored tree key when a list outgrows that.
- `list_task_comments` (`GET .../tasks/{task_id}/comments`, new) returns one task's comments by id, oldest first (task-41), as a `TaskPage`; the cursor is the last comment's id. It is `task_history`'s shape with another filter and order: same parameters, same page type, same store path.
- `task_history` pages by revision number, newest first.
- A cursor that names no task of this list, whether the task is missing, deleted or in another list, is the one `validation` of an invalid cursor.

Rank is a fractional index over the ASCII letters and digits, compared by bytes (glossary-12). `shortcut:` when two neighbors leave no rank of at most 64 bytes between them the write is `conflict` (task-31); upgrade to re-ranking the sibling group when a list reaches that.

### Handlers

- `internal/handlers/tasks/`: `handlers.go` (`Handlers`, `Stores`, `Implemented`, `Unsupported`), `write.go` and `read.go` (one method per operation), `project.go` (a revision to `api.Task` for a reader, or the receipt; store errors to problems).
- Every operation: principal; `Channels.Load`; `access.DecideChannel` with its own operation name; the gate; the channel must be of kind `tasks`, else `validation` on `channel_id` (task-18); in step 2, `access.TaskTarget` on every other list the request names; then `tasks.Current` on those lists (see "Reclaim").
- Each write then follows `SendMessage`: `Idem.Run` with `kit.Authorizer`; inside the transaction `kit.LockCaller` (the caller only), `Channels.LockLive`, the ACL, the decision again with the locked principal, then the store call. The response is built inside the transaction.
- `internal/access/table.go` gains rows: the write operations need `write`; `get_task`, `list_tasks`, `list_task_comments`, `get_task_history` need `read`. The writes join `opmeta.LocksIdentity`; the four reads join `opmeta.InFlightLimited` (api-30), so an over-limit read is refused before `Channels.Load` and uses no connection.
- `internal/handlers/server.go` embeds the fourth handler set; `internal/wire/tasks.go` builds it; `chat` and `delivery` render the `task` member of a message through one shared function in `kit`.
- `send_message` to a `tasks` channel is refused with `validation` (channel-03), after the decision.

### The stored-bytes charge (api-30)

Every revision a request writes is charged to the caller's `rate_write_bytes_per_minute` bucket by its stored size, which is the `size_bytes` of its message. The limiter is the existing in-memory one (`internal/ratelimit`, used by `middleware.WriteBytes`).

- **Where and how.** `middleware.WriteBytes` puts a charge record in the request context, today for content writes only; it will do so for every authenticated request. A new `middleware.ChargeStored(ctx, n)` charges through it with `Limiter.Allow`. The handler hands it to the store as a function, and the store's one `write` function calls it once, under the locks, after every check that comes before the writes and before its first INSERT, with the total size of all the revisions it is about to write (in step 2 the revisions a `blocks` write adds to other tasks included). A request that then loses to a cycle found under `task_graph` has been charged, as for any later failure of its transaction. Each size is known then: it is computed in Go from the loaded revision and the request.
- **No double count.** The body of `createTask` and `updateTask` is already charged before validation. `ChargeStored` charges only the excess of the stored total over the body bytes charged for this request. A claim or a release has no charged body and pays its full stored size.
- **Refusal.** Over the limit `ChargeStored` returns the limiter's `rate_limited` problem with its `Retry-After` (api-31). The transaction rolls back, nothing is written, and nothing is stored in the receipt.
- **Not charged.** A replay never reaches the callback and an update that changes nothing makes `write` store no revision, so neither pays for revisions it does not write. `Sweep` charges nobody.
- A charge is not refunded when the transaction fails after it. A request whose stored total exceeds the whole per-minute budget is always refused (`Limiter.Allow` refuses a cost over the capacity): the largest step 1 request stores about 132 KiB and the largest step 2 request, 33 revisions, about 4.3 MiB, against a default budget of 8 MiB.

### `update_task`: null against absent

The middleware puts its list of top-level members sent as `null` in the request context, and `middleware.PatchNulls(ctx)` returns it. The handler builds a typed patch: a generated pointer that is set is a value; a nil pointer whose name is in the list is a removal; any other nil pointer is absent. No generator option and no second decode. The merge is typed and lives in `rules.go`; `reqjson.Merge`, which has no caller, is deleted in step 1.

- Removal applies to `description`, `owner`, `priority`, `parent`, `references`, `leased_until` and `metadata` (task-61), subject to task-11 and task-14. `null` on `blocks`, `before`, `after` or `context` does nothing (api-04). `null` on `subject` or `status` is `validation`.
- "Changes nothing" compares the stored fields other than `context`. `{}`, removable nulls on absent fields, and an update carrying only `context` write nothing and return the current revision.

## Locking and concurrency

All writes to one list hold that list's channel row lock, so no task row is locked on its own. Revision numbers, ranks, the parent check, the depth check and the claim are decided under it.

| Transaction | Locks, in order |
|---|---|
| `Sweep(list)`, from any request or from maintenance | the list's channel row; `commit_order` |
| create, update, claim, release; step 3: defer, undefer, delete | receipt; the caller's identity row; the list's channel row; `commit_order` |
| step 2: a request with `blocks` or a new `blocked_by` reference | receipt; the caller's identity row; the channel rows of the list and of every `blocks` target's list, ascending (at most 33); the `task_graph` counter of the list's scope (`2026-12-26-task-graph-per-scope-design.md`) when the locked diff adds a `blocked_by` edge; `commit_order` |
| the maintenance tick (step 3) | the `maintenance_lease` row, in one UPDATE, and nothing else |

- **Order.** This slice adds no lock row: `bootstrap` and `admins` stay the only two, and no task transaction takes either. The maintenance lease is one UPDATE that commits at once, so it is never held with another lock. Counter rows are taken in the order `task_graph` (the one of the list's scope, `2026-12-26-task-graph-per-scope-design.md`), `watch`, `commit_order`. A request first writes every head and revision row it changes, then takes its counters and inserts its message rows. Nothing is locked after a counter that another transaction can hold: a delete removes the heads after its messages are written, and only the holder of the list's row, which it has, may lock those.
- **Claim (task-12, api-72).** Two claims serialize on the channel row; the second sees `in_progress` and answers `conflict`. A lock wait past `store.LockWait` is the usual retryable `unavailable`.
- **Owner (task-11) and retirement.** The owner a request sets is checked once, as the first step inside `Idem.Run`'s callback and before `kit.LockCaller`, with no lock on that identity's row: it exists, is live, is an agent or a human, and is visible to the caller (`channels.GranteeVisible`). All four failures give one byte-identical `validation` on `owner`. A replay never reaches the check, so it returns the first result (api-51). The race with retirement is safe without a lock: if the retirement commits first the check refuses; if it commits at any later moment, the commit of the assignment included, the task names a retired owner, which is due by `Sweep`'s predicate, and the next request on the list reclaims it before anything is returned. That is the same outcome as an assignment followed by a retirement, and a row the caller may not see is never locked.
- **The dependency graph (step 2, task-21, task-22).** The cycle walk runs at the start of `Idem.Run`'s callback, before `kit.LockCaller`, when the request holds only its own receipt row. It reads the counter of its list's scope (`task_graph` or `task_graph/<scope id>`; `2026-12-26-task-graph-per-scope-design.md`), then walks in Go, breadth first with a visited set, from every `blocked_by` reference and every `blocks` entry the request names, whether or not that edge is already stored: which edges are new is never decided from an unlocked read. It reads edges in groups of at most 1000 ids, counts edges against the 10000 budget and levels against the 1000 chain bound, and ignores the caller's read access. Under the list locks the request compares its edges with the locked current revisions. When that diff adds a `blocked_by` edge, the request locks and bumps the counter after its row writes. If the counter still had the value read before the walk, no edge was committed since and the walk stands. If not, the request walks once more while it holds the counter row, which no other edge-adding request of the scope can pass, and that walk decides; it is never refused for the race (api-72). Edges removed meanwhile cannot make a cycle. Lock order: the counter comes after every row lock and the second walk only reads, so the order holds. Worst-case hold: one walk, at most 10000 edges in at most 1000 statements, during which the request holds the counter row, its channel rows (its list and up to 32 `blocks` target lists) and its caller's identity row; other edge-adding requests of the scope wait up to `store.LockWait` and then answer `unavailable`. That hold happens only when another edge was committed during the first walk. `shortcut:` teams that work in unscoped lists share one counter (`2026-12-26-task-graph-per-scope-design.md`).
- **A refused write** rolls back with its transaction (`Idem.Run`). Reclaims are never part of it.

### Reclaim: `Current`, `Sweep`, and maintenance

**The due predicate.** One SQL predicate, with the list ids as an optional filter, serves the probe and `Sweep`, for a request's lists and for step 3's maintenance pass over all lists. A task is due when it is `in_progress` and its owner is retired, or its `leased_until` has passed, or it has no lease and its owner is an agent with no session live at any moment in the last `task_owner_grace_minutes` (delivery-03's liveness, from `sessions.lease_expires_at` and `closed_at`) and no message of this task sent by the owner in that time; or when it is `pending` and its owner is retired; or, in step 3, when its `deferred_until` has passed. All comparisons use the database clock.

**`Sweep(list)`** is one transaction with a fixed number of statements whatever the number of due tasks. Under the list's channel row lock (a hidden list is skipped):

1. One INSERT ... SELECT writes the next revision row of at most 100 due tasks, by task id: `pending`, no owner, no lease; `reclaimed_from` and `reclaimed_at` for a task that was `in_progress`; subject, description and `size_bytes` carried over; no context.
2. One INSERT ... SELECT copies those tasks' metadata rows to the new revisions, another their references, then one UPDATE moves each head to the revision row one past its own.
3. `NextSeq(n)` once, then one INSERT ... SELECT gives the n revisions a seq each from the range (ROW_NUMBER) and writes their `messages` rows: sender `server`, no session (task-64). If it does not insert n rows the transaction fails.

Only step 3 runs under `commit_order`: one statement of at most 100 rows, then the commit. The batch size 100 is a constant: it bounds what one sweep copies (at most about 10 MiB of descriptions and metadata, before the counter) and how long it holds the server-wide counter, not how many tasks a list may hold.

**`Current(lists)`** is what every task request calls after its access decisions and before its own work: one statement probes all the named lists and returns those with a due task; each of those is swept, one transaction per sweep, until a sweep takes fewer than 100 tasks or the list has had 10 sweeps. It returns the lists it left unfinished. A request names its own list, the lists of its `blocks` targets (decided by `TaskTarget` first) and, in step 2, the readable lists whose tasks' `status` the response shows (resolved with `access.MayRead` after the page is cut, before those statuses are read). The server sets no request deadline, so a request runs `Current` under a deadline of its own, 10 seconds.

- A reader never sees an abandoned task as `in_progress` (task-16): it reads only when `Current` left nothing unfinished, and `Sweep` selects again under the lock. A list with more than 100 due tasks takes several sweeps, each committed. An unfinished list, the deadline or a failed sweep answers `unavailable` (retryable), and the next request continues from what was committed.
- The request reflects its lists as of that probe's clock reading. A task that becomes due a moment later is reclaimed by the next request; a write judges on the same state, so a claim arriving in that moment answers `conflict` and succeeds when retried.
- `blocked` does not depend on a sweep: a reclaim moves a blocker from `in_progress` to `pending`, and both block. So an unreadable list is never probed for the reader.
- Second run: nothing is due, nothing is written. Overlapping runs: each waits for the channel row and selects again under it; the later one finds nothing. A failed run is one transaction and leaves nothing.
- Retirement (identity-71) has no code here: `identities.Retire` is unchanged, and a retired owner's tasks are due by the predicate. A retirement writes no message and moves no counter for tasks.
- Constraint on the later purge of session rows: it must keep a session row until its last live moment is older than the grace.

**Maintenance (step 3, health-05).** The maintenance lock is a lease, as the contract's guidance to the builder says (delivery.md, "Maintenance lease ideas"). Every `maintenance_interval_seconds` (1 to 3600, default 60) the loop runs one conditional UPDATE on `maintenance_lease`: it sets `holder` to this process's random id and `expires_at` to the database clock plus three intervals when the lease is its own, or its `expires_at` is not after the database clock. The process's clock is never used. A tick that changes no row is skipped. The holder then calls `Pass`, which probes every list and sweeps each due one as `Current` does (`Current` with no list does nothing, so no request can sweep every list); one pass gives a list at most 10 sweeps and a list that keeps falling due cannot hold up the others; it logs a list that is unfinished or whose sweep fails and goes on. Nothing is held open during the pass. A clean shutdown releases the lease with an UPDATE conditional on `holder` being this process, so it never releases another replica's lease.

- Second run: nothing is due. Overlap, with a request or with a second replica after a lease expired under a slow pass: `Sweep` is idempotent under the channel lock. A crash: the lease expires after three intervals; lists already swept stay swept. Passes of one process never overlap.
- Until step 3 lands, a due task in a list nobody reads or writes stays stored as `in_progress`. No reader can see it, but subscribers are not woken by its reclaim until someone touches the list.

## Access and disclosure

- **The list.** Every operation decides on the channel first. A hidden list is `not_found`, a missing permission `forbidden`, as for messages. A task id that is unknown, deleted or in another list is one `not_found`. `parent`, `before` and `after` that do not name a usable task of the same list are one `validation`, whatever the reason.
- **Conflicts.** Every `conflict` of a task operation carries one fixed reason word for its cause and nothing else, for every caller, with or without `read`: `not_pending`, `owned`, `blocked`, `deferred` and `comment` for a claim (task-12), and one word each for an illegal transition, a release of a task that is not `in_progress`, a deferral of one that is, a parent with subtasks and no rank left. It names no task and no identity.
- **Receipts (access-24).** The transaction holds the locked ACL: `access.MayRead` picks the full task or `{id, revision}`.
- **Replays (api-51).** The receipt stores the status, the task id and the revision number. A replay runs the decision and the session check again, then reads that revision: the full task when the caller may read the list now, the receipt when not or when the revision is gone. A stored `validation` or `conflict` replays its code and errors only (api-52); `not_found`, `forbidden`, `unavailable` and `rate_limited` are never stored.
- **Messages.** `get_history`, `receive` and `watch` need `read` on the list, as today. The `task` member carries stored fields only, with references as `{type, task}` (message-13), so a message never names another list.
- **Reads that write.** A caller with only `read` can cause a reclaim. It is the server's write, sent by `server` whoever triggers it (task-64), and it happens only after the caller's decision allowed the request. Even when `server` is the sender, the revision's `subject`, `description` and `metadata` remain user-authored content and must be treated as untrusted by clients.
- **Targets in other lists (step 2).** `internal/access` gains one function, `TaskTarget`, in the style of `FilterChannel`: it delegates to `DecideChannel` under the table row of `get_task` (a reference: `read`) or `update_task` (a `blocks` entry: `write`), and any error fails closed to `not_found`. The guard's allowed list names it: a trust-boundary change with its own security review. Unseen is `not_found`, visible without the permission is `forbidden`, and a target whose channel is not of kind `tasks`, or whose task is not in the named list, is `not_found`. Every target is decided from unlocked reads before `Current` is given its list and before `Idem.Run`, so no list is probed, swept or locked for a caller who may not name it; a replay decides again, as it does for its own list. A `blocks` target's list is then locked with the request's own, and `TaskTarget` is decided again on the locked ACL. These refusals are returned as errors, never stored. A caller with `write` and no `read` learns from a `validation` refusal on `blocks` that a writable target is a comment or already holds 32 references, and from a `claim` `conflict` (`blocked`) that a task is blocked.
- **Cycle refusals (task-21).** A cycle, a chain over the bound and an exhausted budget are one identical `validation` problem that names no task.
- **Derived fields for the reader (task-23, task-33).** `blocked` and `ready` are computed over every target. Readability of each referenced list is resolved once per request with `access.MayRead`: a readable target adds `channel`, `subject` and `status`; an unreadable one is `{type, task}`; a target with no row is `missing`. `open_blockers` and `blocks` list only readable tasks.
- **Revisions written into another list by `blocks`** carry the acting identity as sender (task-64), with the request's session and context, and go only to that list's readers.
- **The `owner` filter of `list_tasks` (step 2)** is not validated: an unknown, retired or invisible identity gives an empty page, the same as an identity that owns nothing.
- **Client times (#191).** `leased_until` and `deferred_until` are compared with the database clock and never added to.
- **No way to remove a secret in steps 1 and 2.** A secret written into a task or comment stays readable in `task_history` and in the list's messages until step 3's `delete_task`, which removes the task, its comments, their revisions and their earlier messages. `redact_message` and write inspection are not built. Until step 3 the only removal is by an administrator in the database.
- **Stored bytes.** A revision stores its subject, description and metadata again, whatever the request sent: up to about 99 KiB for a claim, a release or a one-key update. Every such byte a request stores is charged (see "The stored-bytes charge"), so a caller with `write` and no `read` can estimate a task's stored size from what a `claim` (or write-only update) costs its own byte budget; only revisions written by the server are not charged: a reclaim needs a task that some charged request put `in_progress`, and the end of a deferral needs a charged request that set it.

## The three steps

**Step 1: lists, tasks, comments, claim, reclaim.**
`create_channel` and `list_channels` accept kind `tasks`; `send_message` refuses a `tasks` channel. Operations: `createTask`, `getTask`, `listTasks`, `listTaskComments`, `updateTask`, `claimTask`, `releaseTask`, `getTaskHistory`. Task messages in `get_history`, `receive` and `watch`. `Current` and `Sweep` on every task request; the stored-bytes charge; the setting `task_owner_grace_minutes`; the four reads in the in-flight limiter.
Answering 501: the operations `deleteTask`, `deferTask`, `undeferTask`; the inputs `references`, `blocks`, `deferred`, `deferred_until` on `createTask`; `references`, `blocks` on `updateTask`; `ready`, `owner`, `include_deferred` on `listTasks`; kind `memory` as today.

**Step 2: references and readiness.**
`references`, `blocks`, the cycle walk, the derived `blocked`, `open_blockers` and `blocks`, the `blocked` term of claim, and `ready` and `owner` on `listTasks`. Adds `task_revision_refs`, the `task_graph` counter and `access.TaskTarget`.

**Step 3: deferral, delete, maintenance.**
`deferTask`, `undeferTask`, `deleteTask`; `deferred` and `deferred_until` on create; `include_deferred` and `deferred_left_out`; the deferral terms of claim, `ready`, the ready filter and the due predicate; the maintenance loop and `maintenance_interval_seconds`. `delete_task` removes the task, its comments, their revision rows and their earlier messages, and writes one final message per deleted task whose (`task_id`, `task_revision`) names no revision row; a reader renders such a message as `{id, revision, deleted: true}`.

| Rule | Step | Note |
|---|---|---|
| task-10, task-11, task-13, task-14, task-17, task-18 | 1 | |
| task-12 | 1 | the `blocked` term in 2, the `deferred` term in 3; neither state can exist earlier |
| task-15, task-16, identity-71 | 1 | on every task request; by maintenance in 3 |
| task-20, task-30, task-31, task-32 | 1 | |
| task-21, task-22, task-33, task-35 | 2 | task-35's deferral term in 3 |
| task-23 | 2 | `missing` falls out of the join; tested in 3, when a target can be deleted |
| task-24, task-50, task-51, task-52 | 3 | |
| task-34 | 1 | the derived `ready` member; its `blocked` term in 2, its deferral terms in 3 |
| task-40, task-41, task-42, task-65 | 1 | |
| task-60, task-61, task-63 | 1 | defer, undefer, delete in 3; `references` in 2 |
| task-62 | 1 | explicit `context` only; the session default waits for `open_session` |
| task-64 | 1 | reclaims; `blocks` writes in 2; expiry in 3 |
| task-70, task-71 | none | retention slice |
| channel-01, -03, -10; message-10 to -13; access-24; api-04; api-30; api-51 | 1 | |
| health-05 | 3 | the loop and its lease only |

Checks on the split:

- channel-03's refusal of `send` lands in step 1 with the kind; otherwise step 1 ships task lists that accept chat messages.
- The derived `ready` and `blocked` members are returned from step 1 (`blocked` is false: nothing can be blocked yet), so the response shape does not change twice. Only the filter waits for step 2.
- Claim is right in step 1 because `references`, `blocks` and deferral are refused with 501 until the step that also adds their term to claim. Each of those steps lands the input and the claim term in the same merge.
- Accepted gaps in steps 1 and 2: no maintenance reclaim, and nothing can be deleted (see "No way to remove a secret").

## Tests, by rule

One `TestRule_<area>_<NN>` per rule, store tests on both engines through `storetest.EachEngine` (`internal/store/tasks`, `internal/store/messages`), API tests in `internal/apitest/tasks`. Races are forced with `hook.Pause`, never left to timing. `internal/store/tasks` joins the directories of the Makefile's `chat` store area, whose packages it imports. Test code stays within 1.5 times the product code of each package.

| Rule | Test |
|---|---|
| task-10 | every allowed transition, and one refused (`completed` to `in_progress`) |
| task-11 | the four owner failures give byte-identical problems |
| task-12, api-72 | two claims, one held inside its transaction: one 200, one `conflict`; the conflict body is identical for a caller with `read` and one without; step 2: a blocked task; step 3: a deferred task |
| task-13, task-14 | release by a non-owner; a lease in the past; leaving `in_progress` clears it; the largest accepted `leased_until` round-trips (#191) |
| task-15, task-16 | lease passed; an agent with an unexpired lease and no session is not reclaimed; without a lease, past the grace and inside it; the owner's own revision renews the grace and another identity's does not; a human without a lease is not reclaimed; the reader never sees `in_progress`; two readers held to overlap write one revision; more due tasks than one batch; a list still due after 10 sweeps answers `unavailable`; a replayed assignment returns its first result after the owner retired |
| identity-71 | retiring an owner writes no message; the next read shows its `in_progress` task `pending` with `reclaimed_from`, and its `pending` task unowned, both sent by `server`; a retired owner's unexpired lease does not protect; an assignment that commits after the retirement is reclaimed by the next request |
| task-18 | a task operation on a chat channel is `validation`; on a hidden one `not_found` |
| task-20, task-31, task-32 | own ancestor, depth 9 with a subtree, a parent in another list; `before`, `after`, default last; tree order and `depth` across pages |
| task-34, task-35 | each term of `ready`; step 2: the filter's order, the `owner` form, an unknown owner gives an empty page |
| task-40 to task-42 | a comment with a forbidden field; a comment on a comment; `get_task` and `list_tasks` return none; `list_task_comments` across pages; a comment id as its task is `not_found`; `comment_count` |
| task-65 | each of the three reads cuts a page at 1 MiB and always returns the first item; a cursor naming a task of another list is refused as a missing one is |
| task-60, access-24 | a write-only caller gets the receipt from every write, the no-change update included; one transaction, one revision |
| task-61, api-04 | `null`, absent and a value for each removable field; `metadata: null`; `status: null` refused; `{}` writes nothing |
| task-62 to task-64 | context per revision, never merged; history newest first; a reclaim triggered by a read is sent by `server` |
| message-13, channel-03 | the `task` member in `get_history` and `receive`, stored fields only; a watch wakes on a revision; `send` to a list refused; `WriteTaskRevisions` refuses an over-long or invalid field |
| channel-01, channel-10 | create and list a `tasks` channel |
| api-30 | a third concurrent task read is 429; a claim is charged its stored size; a create is charged its body and then only the excess; a write over the budget is 429, writes nothing and is not stored; a replay and a no-change update are not charged; a reclaim is charged to nobody |
| api-51, api-13 | a replay after losing `read` is a receipt; each step's 501 inputs, by name, before any lookup |
| task-21 to task-23, task-33 (step 2) | `TaskTarget`: unseen, unreadable, wrong kind, a `blocks` target losing `write` while the request waits for its lock; a cycle across two lists; two edge-adding requests held to overlap both commit when no cycle results, and the second is refused when the first made its edge a cycle; a re-sent edge that is already stored is walked and bumps nothing; a `blocks` write is charged for each target's revision; cycle, chain and budget refusals are byte-identical; the bounds as a unit test of the walk over in-memory edges; reader-filtered `open_blockers` and `blocks` |
| task-24, task-50 to task-52 (step 3) | delete with comments and the final messages; delete of a parent refused; defer rules; a status change on a deferred task; hidden subtree and the left-out count; `missing` on a reference |
| health-05, task-51 (step 3) | a pass reclaims and clears a passed deferral; a second loop's take changes no row while the lease runs and takes it once expired; a release by a process that is not the holder changes nothing; a list due again after 10 sweeps is left for the next pass; a second pass writes nothing |

## Defaults I chose

1. The owner's identity row is not locked. The security review asked for "check unlocked, then lock and check again"; with Eric's first decision a retired owner is reclaimed by the next request either way, so the lock would protect nothing, and not taking it means no request ever locks a row its caller may not see. Flagged for the security re-review.
2. A write does not sweep inside its own transaction; it judges on the list as `Current` left it a moment earlier. This keeps reclaims in transactions of their own, with a fixed size.
3. `Sweep` takes at most 100 tasks per transaction; `Current` gives a list at most 10 sweeps per call, and a request gives `Current` 10 seconds. The maintenance lock is a lease row taken by one UPDATE, not a lock row held in an open transaction, which with a pool of two connections would leave one for requests.
4. `task_graph`, one row per scope (`2026-12-26-task-graph-per-scope-design.md`), is a counter, not a lock: the walk runs unlocked and is repeated under the counter only when another edge was committed meanwhile (`shortcut:` unscoped lists share one counter).
5. `list_task_comments` is a new operation that returns a `TaskPage`. A comment's `parent` cannot be changed (`validation`).
6. The byte bound of task-65 covers all three paged task reads, not only comments.
7. Every revision stores its description and metadata in full. The stored-bytes charge is the excess over the charged body, is not refunded when the transaction later fails, and always refuses a request that stores more than the whole per-minute budget.
8. `task_owner_grace_minutes` accepts 1 to 1440.
9. `leased_until` on a task that the same request does not leave `in_progress` is `validation`.
10. A request's session and `context` go on every revision it writes, the `blocks` targets included; server-written revisions have neither.
11. History items, and a replay of a revision that is no longer current, carry stored fields and reader-filtered references but not `blocked`, `ready`, `open_blockers`, `blocks`, `depth` or `comment_count`, which describe the present.
12. `owner` without `ready` on `list_tasks` is `validation`; two references with the same type and target in one request are `validation`.
13. Tree order is computed per request (`shortcut:`). Rank exhaustion is `conflict` (`shortcut:`, task-31).
14. The bootstrap file keeps refusing kind `tasks`. `reqjson.Merge` is deleted.
15. Step 3's plan holds its defaults. Those that change what this document said: maintenance calls `Pass`, not `Current` with no list; `serve` starts the loop, beside the listener, and the API test servers do not; the receipt of a delete stores the named task's id and revision only.
