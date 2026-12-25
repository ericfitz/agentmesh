# Tasks slice: design

Status: draft for Eric's approval, 2026-12-24. Not planned or built. The contract is fixed and this document does not change it: `docs/contract/tasks.md`, access-10, access-13, access-24, message-10 to message-13, channel-01, channel-03, channel-10, channel-14, identity-71, api-04, api-13, api-51, delivery-08, health-05 and `api/openapi.yaml`. Where a rule is silent or two rules disagree, the point is listed under "Contract questions" with the answer this design builds.

Settled before this spec: the slice lands in three steps under this one spec, each merged on its own, and anything not built yet answers 501 naming the operation or input (api-13). There are no pull requests before the first release (Eric, 2026-12-24, working agreement). Source references are to `main` at `2865704`.

## Goal and non-goals

Goal (use case 1): a team shares task lists, so an agent that joins can orient itself and find work. Today every task operation answers 501 and a `tasks` channel cannot be created.

Not in this slice; each keeps answering 501, or does not exist yet:

- Write inspection (inspect-01 to inspect-05): no `inspection_endpoint` setting exists. `createTask` and `updateTask` are already flagged as content writes in `internal/opmeta`.
- The session default context (task-62's second clause, delivery-01): `open_session` still refuses `context` with 501, so a revision written without `context` has none.
- Retention and compaction (task-70, task-71, channel-13, channel-16, channel-17) and `health` (health-02 to health-04). Step 3 builds the maintenance loop with one duty, the task sweep; it records nothing for `health`.
- Search over tasks (task-52's mention of search), `delete_channel`, `change_acl`, `redact_message`.
- A `tasks` channel in the bootstrap file: `internal/bootstrapfile` keeps refusing every kind but `chat`. The controller of use case 2 creates channels through the API.
- New caps or latency work (moratorium). The limits here are the contract's own.

## What exists today (checked against the source)

- `channels.CreateChannel` writes the literal kind `'chat'` (`internal/store/channels/create.go`); the handler refuses any other kind, and `chat.Unsupported` answers 501 for `kind` `tasks` and `memory` on `createChannel` and `listChannels` (`internal/handlers/chat`).
- `messages.content` is NOT NULL and `messages.Append` writes type `'chat'` only, for an agent or human sender (`internal/store/messages/store.go`). `Append` locks the channel's row (`channels.LockLive`) and takes the commit-order counter last, so writes to one channel already run one at a time.
- The lock order is fixed (part 2 plan, "Code"): the request's idempotency receipt, lock rows, enrollment tokens, scopes, identities, sessions, channels in ascending id, then the counter rows, `watch` before `commit_order`; no row lock after a counter row, and as few round trips as possible after `commit_order`.
- `identities.Retire` calls one seam, `ports.Retirer.OnRetire`, implemented by the delivery store (sessions, subscriptions, the inbox, the watch counter). Its comment forbids writing a message there (`internal/store/delivery/retire.go`).
- A handler's access decision is inline and named after its own operation, and `kit.LockCaller` is called directly in the operation method (`internal/handlers/guard_test.go`, `inflight_test.go`). `kit.Authorizer` repeats the decision before a replay; `ports.IdemResult` stores a status, an id, a seq, a reference number and a time.
- The validation middleware keeps `null` members in a merge-patch body and already computes which top-level members were sent as `null` (`removableNulls`, `internal/middleware/validate.go`), but the generated `UpdateTaskRequest` has pointer fields, so the handler cannot tell `null` from absent. `reqjson.Merge` exists and has no caller.
- There is no maintenance loop and no setting for one. The pool has at least two connections (`db_max_open_conns` is 2 to 100).

## Approaches considered

### Storage of tasks and revisions

1. **The revision as JSON in `messages.content`.** No new table. Rejected: a revision holds a 64 KiB description plus subject, metadata and context, over the column's 65536-byte bound; every list, claim and ready query would parse text; a current-state table is needed anyway.
2. **Revisions only**, current state being the latest revision per task. Rejected: every list query needs "latest per task", which has no shared form on the two engines, and the indexes would hold all history.
3. **A `tasks` row plus revision rows keyed by the message's `seq`** (the lead's first lean). Workable, but `seq` is known only after the commit-order counter is taken, so the revision row and its child rows are written while the server-wide counter is held: four statements per revision instead of one, and for a retirement or a reclaim of N tasks, 4N.
4. **Chosen: a `tasks` head row, immutable revision rows keyed by (`task_id`, `revision`), and the message row pointing at its revision.** The revision number is known under the list's lock before the counter, so everything except the one `messages` insert is written first. A reader that has a head row's revision number reads a row that never changes, so a multi-statement read is stable without a transaction.

Within approach 4, the maps and references of a revision are child tables keyed by (`task_id`, `revision`), not text columns (the Oracle store note in issue #2: one form, not both; JSON text of 32 entries can pass the text bound after escaping). Current metadata, context and references are read from the current revision's rows; there is no second copy.

### Reclaim (task-15, task-16)

1. **Maintenance only.** Rejected: task-16 requires that no reader sees an abandoned task as `in_progress`.
2. **Reclaim virtually on read**, show the task as `pending` and write the revision later. Rejected: the reader would see a state no revision holds, with a fabricated `reclaimed_at`, and a claim still needs the real write.
3. **Take the list's lock on every read.** Rejected: every `get_task` and `list_tasks` would serialize with the list's writers.
4. **Chosen: one function, `Sweep`, run under the list's channel lock.** Every task write runs it first, inside the write's transaction. Every task read first asks one unlocked question ("does this list hold an abandoned task?") and only on yes runs `Sweep` in a short transaction of its own, then reads. Step 3's maintenance loop calls the same function per list. `Sweep` re-evaluates under the lock, so whoever arrives second finds nothing to do.

## Schema

`0001_foundation.sql` is edited in place on both engines with matching statement sequences (ADR 0003 amendment); databases are dropped and recreated. Types below are the file's logical types (id, integer, boolean, string(n), time, text) and take the same engine forms the file already uses. Every new table gets the runtime grant.

**`messages` (changed, step 1).** Closes the #250 checklist item.

- `content` becomes nullable. `msg_content_ck`: content is present exactly when `msg_type = 'chat'` and the message is not redacted. Three test fixtures that set `redacted` by a direct UPDATE must also clear `content`.
- New nullable columns `task_id` and `task_revision` (integers, no foreign key: the final message of a deleted task outlives it). `msg_task_ck`: both are present exactly when `msg_type = 'task'`.
- New unique index `msg_task_rev_uq (task_id, task_revision)`: one message per revision, and the path from a revision to its `created_at`, sender and session. Rows with both columns NULL do not collide on either engine.
- `msg_size_bytes_ck` stays (`>= 1`). A task message's `size_bytes` is the bytes of the revision's subject, description and map entries; a deletion message stores 1.

**`tasks` (new, step 1): the head, one row per task or comment.** It holds what queries filter and order by; the text lives in the revision.

| Column | Type | Notes |
|---|---|---|
| `id` | id | identity, never reused |
| `channel_id` | id, NOT NULL | FK `channels` |
| `revision` | integer, NOT NULL | the current revision number, from 1 |
| `comment` | boolean, NOT NULL | fixed at creation |
| `parent_id` | id | FK `tasks`; same list, enforced in code |
| `rank` | string(64) | NULL on a comment |
| `status` | string(12) | NULL on a comment |
| `owner_id` | id | FK `identities` |
| `priority` | integer | 0 to 4 |
| `leased_until` | time | |
| `deferred`, `deferred_until` | boolean NOT NULL, time | added in step 3 |

Checks, inline in the table statement: `status` in the four values; `priority` 0 to 4; `revision >= 1`; a comment has a parent and no status, rank, owner, priority or lease, and a task has a status and a rank; `status <> 'in_progress' OR owner_id IS NOT NULL` (task-11); `leased_until IS NULL OR status = 'in_progress'` (task-14); in step 3, a deferral only on a `pending` task and never both forms at once (task-50).

Indexes: `(channel_id, status)` for the list read, the channel foreign key and the per-list probe; `(parent_id)` for the self reference and a task's comments; `(owner_id)` for retirement and the owner foreign key. Step 3's maintenance pass scans `tasks` once per interval with no index of its own (performance work is parked).

**`task_revisions` (new, step 1): one immutable row per revision.** Primary key (`task_id`, `revision`); `task_id` references `tasks`. Columns: `subject` string(200) NOT NULL, `description` text, and the snapshot of `status`, `owner_id`, `priority`, `rank`, `parent_id`, `leased_until`, `reclaimed_from`, `reclaimed_at`, and in step 3 `deferred` and `deferred_until`. The snapshot columns carry no foreign keys: they were checked when written, and identities are never deleted. `updated_at`, `updated_by` and the session are the message row's `created_at`, `sender_id` and `session_id`.

**`task_revision_maps` (new, step 1).** (`task_id`, `revision`, `map_kind` in `metadata`/`context`, `map_key` string(64), `map_value` string(1024) NOT NULL); primary key on the first four; foreign key to `task_revisions`.

**`task_revision_refs` (new, step 2).** (`task_id`, `revision`, `ordinal`, `ref_type` in the four types, `target_id`); primary key on the first three; foreign key to `task_revisions`; no foreign key on `target_id` (task-23: a reference outlives its target); index `(target_id)` for the derived `blocks` list.

**`lock_rows` seed.** Step 2 adds `task_graph`; step 3 adds `maintenance`.

`shortcut:` the derived `blocks` lookup reads every stored revision's reference to the target and keeps those of current revisions; give current references their own table when a list's history makes that slow.

## Store and handlers

### Store

- `internal/store/messages/task.go`: the `TaskRevision` type (a revision's stored fields); `WriteTaskRevisions` (the revision and child rows, before the counter); `AppendTasks` (the counter, then one `messages` row per revision, type `task`, no content, `thread_root` its own seq; the sender may be the `server` identity); the readers by (`task_id`, `revision`) used by `get_task`, `list_tasks`, `get_task_history` and replays. `BySeqs` attaches the revision to each `task` message, so `get_history` and `receive` share one path. The package owns the message log and its typed members; memories will follow the same shape.
- `internal/store/tasks/`: `store.go` (the store, its errors, the `tasks` head), `write.go` (`Create`, `Update`, `Claim`, `Release`: each loads the task under the list's lock, computes the new state in Go, and calls one `write` that updates the head and hands the revision to `messages`), `rules.go` (pure: transitions, owner and lease rules, comment rules, the merge), `rank.go` (pure: a rank strictly between two neighbors), `tree.go` (pure, over the list's skeleton: tree order, depth, comment counts, `ready`), `read.go` (`Get`, `List`, `History`), `sweep.go` (`Sweep` and the unlocked probe), `retire.go` (identity-71). Step 2 adds `refs.go` (references, `blocks`, the cycle walk, the derived fields). Step 3 adds deferral and delete to `write.go` and `SweepAll` to `sweep.go`.
- `internal/store/channels/create.go`: `ports.NewChannel` gains `Kind`; `CreateChannel` binds it. The bootstrap apply passes `chat`.
- `internal/maintenance/` (step 3): the loop. It takes the pass to run as one function; it is not a registry.

`list_tasks` reads the list's skeleton (id, revision, parent, rank, comment, status, owner, priority, and from step 3 the deferral) in one statement, computes order, depth, counts and readiness in Go, cuts the page, then reads the page's revisions and maps by id. This is a deliberate departure from "every list filter in SQL": tree order, `ready`, `depth` and the left-out count are properties of the whole tree, the access filter is one decision on the channel, and no row is dropped after a LIMIT. The cursor is the last item's task id (`cursor.Position.ID`). `shortcut:` every page reads the whole list's skeleton (no text); move to a stored tree key when a list outgrows that.

Rank is a fractional index: a string over the ASCII letters and digits, compared by bytes (glossary-12), strictly between its neighbors. `shortcut:` when two neighbors leave no rank of at most 64 bytes between them (several hundred inserts into the same gap) the write is refused with `conflict`; upgrade to re-ranking the sibling group when a list reaches that.

### Handlers

- `internal/handlers/tasks/`: `handlers.go` (`Handlers`, `Stores`, `Implemented`, `Unsupported`), `write.go` and `read.go` (one method per operation), `project.go` (a revision to `api.Task` for a reader, or the receipt; store errors to problems).
- Each write method follows `SendMessage`: principal; `Channels.Load`; `access.DecideChannel` with its own operation name; the gate; the channel must be of kind `tasks`; `Idem.Run` with `kit.Authorizer` (decision and session again); inside the transaction `kit.LockCaller` (the caller and, when the request sets one, the owner), `Channels.LockLive`, the ACL, the decision again with the locked principal, then the store call. The response is built inside the transaction.
- `internal/access/table.go` gains rows: `create_task`, `update_task`, `claim_task`, `release_task` (and in step 3 `defer_task`, `undefer_task`, `delete_task`) need `write`; `get_task`, `list_tasks`, `get_task_history` need `read`. The write operations join `opmeta.LocksIdentity`. The reads are not added to the in-flight limiter (moratorium).
- `internal/handlers/server.go` embeds the fourth handler set; `internal/wire/tasks.go` builds the stores and handlers and wraps the retirement seam; `chat` and `delivery` handlers render the `task` member of a message through one shared function in `kit`.
- `send_message` to a `tasks` channel is refused with `validation` (channel-03), checked after the decision; the kind never changes (channel-01).

### `update_task`: null against absent

The middleware already knows which top-level members were sent as `null`. It puts that list in the request context (as it does the idempotency key), and `kit.PatchNulls(ctx)` returns it. The handler builds a typed patch from the two sources: a generated pointer that is set is a value; a nil pointer whose name is in the list is a removal; a nil pointer that is not is absent. `metadata` needs no help: its generated type is `map[string]*string`. No generator option and no second decode. The merge is typed and lives in `rules.go`; `reqjson.Merge`, which has no caller, is deleted in step 1 (memories will take the same typed path).

- Removal applies to `description`, `owner`, `priority`, `parent`, `references`, `leased_until` and `metadata` (task-61, api-04), subject to task-11 and task-14.
- `null` on `blocks`, `before`, `after` or `context` does nothing (api-04).
- `null` on `status` is `validation` naming `status`, as for `subject`: a task always has one (api-04, "removing a required member"). It never clears state (the note carried from #25).
- "Changes nothing" compares the stored fields other than `context`. `{}`, removable nulls on absent fields, and an update carrying only `context` write nothing and return the current revision.

## Locking and concurrency

All writes to one list hold that list's channel row lock, so no task row is locked on its own. Revision numbers, ranks, the parent check, the depth check and the claim are decided under it.

| Operation | Locks, in order |
|---|---|
| create, update, claim, release; step 3: defer, undefer, delete | receipt; caller's identity row, and the owner's when the request sets one, ascending; the list's channel row; `commit_order` |
| step 2: a request with a `blocked_by` reference or `blocks` | receipt; lock row `task_graph`; identities; the channel rows of the list and of every `blocks` target's list, ascending (at most 33); `commit_order` |
| `Sweep` before a read, or from maintenance | the list's channel row; `commit_order` only when it writes |
| the maintenance pass (step 3) | lock row `maintenance`, alone in its own transaction for the pass |
| retirement | as today, with the owned lists' channel rows (ascending) taken before the delivery half, and `commit_order` last |

- **Claim (task-12, api-72).** Two claims serialize on the channel row; the second sees `in_progress` and answers `conflict`. A lock wait past `store.LockWait` is the usual retryable `unavailable`.
- **Owner (task-11).** Every request that sets an owner, on create or update and on `pending` tasks too, locks that identity's row with the caller's (`kit.LockCaller`) and checks it there: live, an agent or a human, visible to the caller (`channels.GranteeVisible`). All four failures give one `validation` on `owner` with one detail. The id is looked up before the transaction, so a missing row never surfaces as a foreign-key error. Retirement holds the same row lock, which is the serialization task-11 asks for.
- **The dependency graph (step 2, task-21, task-22).** A request that adds a `blocked_by` edge takes the lock row `task_graph` first, so cycle checks never race across lists. The walk is in Go, breadth first, with a visited set, over all the request's new edges at once, reading edges in groups of at most 1000 ids; it counts edges against the 10000 budget and levels against the 1000 chain bound, ignores the caller's read access, and its refusal names no task. `shortcut:` every request that adds a `blocked_by` edge serializes server-wide on that row; narrow it when such requests queue.
- **Cross-list blockers.** A read that shows a readable target's `status` from another list first runs the probe on that list and, when it is due, `Sweep` (task-16), once per list per request. `blocked` then reads a target's status without that list's lock. A blocker reopened while a claim commits gives the same result as the claim followed by the reopen, which the contract allows.
- **Order after the counter.** A request first writes every head and revision row it changes, then takes `commit_order` and inserts its message rows, one seq each. Nothing is locked after the counter.
- **A refused write** rolls back with its transaction (`Idem.Run`), and with it any reclaim its `Sweep` wrote. The refusal was still judged on the swept state; the next read, write or maintenance pass writes the reclaim.

### Reclaim, retirement and maintenance: second runs, overlaps, leftovers

**`Sweep(list)`.** Under the list's lock it selects the abandoned tasks and writes one revision for each: `pending`, no owner, no lease, `reclaimed_from`, `reclaimed_at`, sent by the `server` identity with no session and no context. A task is abandoned when it is `in_progress` and its lease has passed, or its owner is retired, or its owner is an agent with no session live at any moment in the last `task_owner_grace_minutes` (default 15; delivery-03's liveness, read from `sessions.lease_expires_at` and `closed_at`) and no revision of the task sent by the owner in that time either. A `pending` task whose owner is retired is due too: `Sweep` clears the owner and sets no `reclaimed_from` (identity-71). All comparisons use the database clock. In step 3 `Sweep` also clears each `deferred_until` that has passed.

One SQL predicate, with the list id as an optional filter, serves the unlocked probe, `Sweep`'s select under the lock and step 3's `SweepAll`, so a new term is added in one place. `Sweep` writes heads and revisions and returns the messages; its caller appends them last. A request sweeps every list it locks, the lists of its `blocks` targets included.

- Second run: nothing is abandoned, nothing is written.
- Overlapping runs (two readers, a writer, maintenance): each waits for the channel row and re-selects under it; the later one finds nothing.
- A failed run: it is one transaction, so it leaves nothing. A read whose `Sweep` fails answers `unavailable` (retryable) instead of showing an abandoned task as `in_progress`.
- A read reflects the list as of its sweep's clock reading; a task that becomes abandoned a moment later is reclaimed by the next read or write.
- Constraint on the later purge of session rows (maintenance slice): it must keep a session row until its last live moment is older than the grace.

**Retirement (identity-71).** `tasks.Retirer` wraps the delivery store's `OnRetire` and is what `identities.Seams.Retire` holds. `identities.Retire` sets `retired_at` before it calls the seam, so inside the retirement transaction the identity's open tasks are already due by `Sweep`'s own predicate; retirement has no select or write of its own. The wrapper (1) finds the lists holding a `pending` or `in_progress` task the identity owns, locks their channel rows in ascending id (a list hidden meanwhile is skipped) and runs `Sweep` on each; (2) runs the delivery half unchanged (sessions, subscriptions, inbox, watch counter); (3) appends the messages, sender `server`. Nobody can add to the set after the identity lock: setting an owner needs that lock. Other tasks already due in those lists are reclaimed with them. `completed` and `rejected` tasks keep their owner (task-11).

- Lock-order note: the lists' rows are taken before the delivery half's session update and inbox row, which bends "sessions, then channels ascending". It cannot deadlock: sessions of the identity are only touched under its identity lock, retirements run one at a time under the `admins` lock row, and no other transaction holds an inbox row and a task list's row together. The counters keep their order, `watch` then `commit_order`.
- Second run: `Retire` returns early for a retired identity and writes nothing. Overlap: serialized by `admins` and the identity row. Failure: one transaction, nothing left. An identity that owns no open task takes no list's lock and no `commit_order`, so such a retirement still writes no message (identity-69's test).
- Backstop: a `pending` or `in_progress` task still naming a retired owner is due at the next `Sweep` of its list.

**Maintenance (step 3, health-05).** Every `maintenance_interval_seconds` (1 to 3600, default 60) the loop opens a transaction that takes the lock row `maintenance`; if another replica holds it, the tick is skipped. While holding it, `SweepAll` selects the lists with an abandoned task or a passed `deferred_until` and runs `Sweep` on each in its own transaction, logging a failed list and going on.

- Second run: nothing is due. Overlap (the lock lost, or a read sweeping the same list): `Sweep` is idempotent under the channel lock. A crash: the database releases the lock row with the session; lists already swept stay swept, the rest wait one interval. A pass longer than the interval delays the next tick; passes of one process never overlap.
- Until step 3 lands, an abandoned task in a list nobody reads or writes stays stored as `in_progress`. No reader can see it, but subscribers are not woken by its reclaim until someone touches the list.

## Access and disclosure

- **The list.** Every operation decides on the channel first. A hidden list is `not_found`, a missing permission `forbidden` naming it, as for messages. A task id that is unknown, deleted or in another list is one `not_found`. `parent`, `before` and `after` that do not name a usable task of the same list are one `validation`, whatever the reason, so they are not a probe for other lists.
- **Receipts (access-24).** The transaction already holds the locked ACL: `access.MayRead` picks the full task or `{id, revision}`. A write-only caller's `conflict` carries a fixed reason word (`not_pending`, `owned`, `blocked`, `deferred`, `comment`, `not_in_progress`) and names no identity or task.
- **Replays (api-51).** The receipt stores the status, the task id and the revision number. A replay runs the decision and the session check again, then reads that revision: the full task when the caller may read the list now, the receipt when not or when the revision is gone. A stored `validation` or `conflict` replays its code and errors only (api-52); `not_found` and `forbidden` are never stored. `delete_task` stores the task's id and final revision; its replay is 204 with no body, so api-52's "each object's id" has nothing to show.
- **Messages.** `get_history`, `receive` and `watch` need `read` on the list, as today. The `task` member carries stored fields only, with references as `{type, task}` (message-13), so a message never names another list.
- **Reads that write.** A caller with only `read` can cause a reclaim. It is the server's write, the same whoever triggers it, and it happens only after the caller's decision allowed the read, so a hidden list is never probed.
- **Cross-list references (step 2).** Adding a reference to another list needs `read` there: unseen is `not_found`, visible without `read` is `forbidden`, a task not in the named list is `not_found`. A `blocks` entry needs `write` on the target's list, with the same two answers. These are decisions on a second channel, which the guard does not allow under the operation's own name, so `internal/access` gains one function in the style of `FilterChannel` (`TaskTarget`, with a flag for the `blocks` case) and the guard's allowed list names it: a trust-boundary change with its own security review. Its refusals are returned as errors, never stored in a receipt.
- **Derived fields for the reader (task-23, task-33).** `blocked` and `ready` are computed over every target. Readability of each referenced list is resolved once per request with `access.MayRead`: a readable target adds `channel`, `subject` and `status`; an unreadable one is `{type, task}`; a target with no row is `missing`. `open_blockers` and `blocks` list only readable tasks.
- **Revisions written into another list by `blocks`** carry the acting identity as sender (task-64), with the request's session and context, and go only to that list's readers. The response returns the caller's own task only.
- **Server-written revisions** are full snapshots, subject and description included, and are delivered only to readers of the list.
- **Client times (#191).** `leased_until` and `deferred_until` are compared with the database clock and never added to, so no stored client time can leave the range that renders.

## The three steps

**Step 1: lists, tasks, comments, claim, reclaim, retirement.**
`create_channel` and `list_channels` accept kind `tasks`; `send_message` refuses a `tasks` channel (channel-01, channel-03, channel-10). Operations: `createTask`, `getTask`, `listTasks`, `updateTask`, `claimTask`, `releaseTask`, `getTaskHistory`. Task messages in `get_history`, `receive` and `watch` (message-10 to message-13). `Sweep` on reads and writes; retirement (identity-71); the setting `task_owner_grace_minutes` (default 15, 1 to 1440).
Answering 501: the operations `deleteTask`, `deferTask`, `undeferTask`; the inputs `references`, `blocks`, `deferred`, `deferred_until` on `createTask`; `references`, `blocks` on `updateTask`; `ready`, `owner`, `include_deferred` on `listTasks`; kind `memory` as today.

**Step 2: references and readiness.**
`references`, `blocks`, the cycle check, the derived `blocked`, `open_blockers` and `blocks`, the `blocked` term of claim, and `ready` and `owner` on `listTasks`. Adds `task_revision_refs`, the `task_graph` lock row and the access function.

**Step 3: deferral, delete, maintenance.**
`deferTask`, `undeferTask`, `deleteTask`; `deferred` and `deferred_until` on create; `include_deferred` and `deferred_left_out`; the deferral terms of claim, `ready` and the ready filter; the maintenance loop and `maintenance_interval_seconds`. `delete_task` removes the task, its comments, their revision rows and their earlier messages, and writes one final message per deleted task whose (`task_id`, `task_revision`) names no revision row; a reader renders such a message as `{id, revision, deleted: true}`, told apart from a row lost to a concurrent delete by an EXISTS in the same statement.

| Rule | Step | Note |
|---|---|---|
| task-10, task-11, task-13, task-14, task-17 | 1 | |
| task-12 | 1 | the `blocked` term in 2, the `deferred` term in 3; neither state can exist earlier |
| task-15, task-16 | 1 | on reads and writes; by maintenance in 3 |
| task-20, task-30, task-31, task-32 | 1 | |
| task-21, task-22, task-33, task-35 | 2 | task-35's deferral term in 3 |
| task-23 | 2 | `missing` falls out of the join; tested in 3, when a target can be deleted |
| task-24, task-50, task-51, task-52 | 3 | |
| task-34 | 1 | the derived `ready` member; its `blocked` term in 2, its deferral terms in 3 |
| task-40, task-41, task-42 | 1 | |
| task-60, task-61 | 1 | defer, undefer, delete in 3; `references` in 2 |
| task-62 | 1 | explicit `context` only; the session default waits for `open_session` |
| task-63 | 1 | |
| task-64 | 1 | reclaim and retirement; `blocks` writes in 2; expiry in 3 |
| task-70, task-71 | none | retention slice |
| identity-71; channel-01, -03, -10; message-10 to -13; access-24; api-04; api-51 | 1 | |
| health-05 | 3 | the loop and its lock only |

Checks on the split:

- Moved: channel-03's refusal of `send` lands in step 1 with the kind; otherwise step 1 ships task lists that accept chat messages.
- Moved: the derived `ready` and `blocked` members are returned from step 1 (`blocked` is false: nothing can be blocked yet). Only the filter waits for step 2. The alternative, omitting them and adding them later, changes the response shape twice.
- Confirmed: claim is right in step 1 because `references`, `blocks` and deferral are refused with 501 until the step that also adds their term to claim. Each of those steps must land the input and the claim term in the same merge.
- Confirmed: retirement belongs in step 1, with claim; a claim without it would leave tasks nobody can release.
- Accepted gap, steps 1 and 2: no maintenance reclaim (see above). Comments cannot be deleted until step 3.

## Tests, by rule

One `TestRule_<area>_<NN>` per rule, store tests on both engines through `storetest.EachEngine` (`internal/store/tasks`, `internal/store/messages`), API tests in `internal/apitest/tasks`. Races are forced with `hook.Pause`, never left to timing. `tasks` joins the Makefile's store areas. Test code stays within 1.5 times the product code of each package.

| Rule | Test |
|---|---|
| task-10 | every allowed transition, and one refused (`completed` to `in_progress`) |
| task-11 | the four owner failures give byte-identical problems; an assignment held at the lock while the owner is retired, both orders |
| task-12, api-72 | two claims, one held inside its transaction: one 200, one `conflict`; step 2: a blocked task; step 3: a deferred task |
| task-13, task-14 | release by a non-owner; a lease in the past; leaving `in_progress` clears it; the largest accepted `leased_until` round-trips (#191) |
| task-15, task-16 | lease passed; agent without a live session past the grace, and inside it; a human owner without a lease is not reclaimed; the reader never sees `in_progress`; two readers held to overlap write one revision; the mark clears on claim |
| identity-71 | `in_progress` and `pending` tasks in two lists; sender `server`; a retirement with no tasks moves no counter; a second retirement writes nothing |
| task-20, task-31, task-32 | own ancestor, depth 9 with a subtree, a parent in another list; `before`, `after`, default last; tree order and `depth` across pages |
| task-34, task-35 | each term of `ready`; step 2: the filter's order and the `owner` form |
| task-40 to task-42 | a comment with a forbidden field; a comment on a comment; `include_comments`; `comment_count` |
| task-60, access-24 | a write-only caller gets the receipt from every write, the no-change update included; one transaction, one revision |
| task-61, api-04 | `null`, absent and a value for each removable field; `metadata` key removal; `status: null` refused; `{}` writes nothing |
| task-62, task-63, task-64 | context per revision, never merged; history newest first; reclaim sent by `server` |
| message-13, channel-03 | the `task` member in `get_history` and `receive`, stored fields only; a watch wakes on a revision; `send` to a list refused |
| channel-01, channel-10 | create and list a `tasks` channel |
| api-51 | a replay after losing `read` is a receipt; a replay after regaining it is the task |
| api-13 | each step's 501 inputs, by name, before any lookup |
| task-21 to task-23, task-33 (step 2) | unseen and unreadable target lists; a cycle across two lists with both requests held; the 1000 and 10000 bounds as a unit test of the walk over in-memory edges; `blocks` writes one revision per target; reader-filtered `open_blockers` and `blocks` |
| task-24, task-50 to task-52 (step 3) | delete with comments and the final messages; delete of a parent refused; defer rules; hidden subtree and the left-out count; `missing` on a reference |
| health-05, task-51 (step 3) | a pass reclaims and clears a passed deferral; two loops, one holding the lock; a second pass writes nothing |

## Defaults I chose

1. A reclaim or deferral expiry is sent by the `server` identity even when a request's read or write triggered it (contract question 2).
2. The agent grace runs from the later of the owner's last live session and the owner's own last revision of the task (contract question 1).
3. A task operation on a channel that is not of kind `tasks` is `validation` naming `channel_id`, after the access decision (contract question 3).
4. `status: null` is `validation`; `metadata: null` removes all metadata (contract question 5); an update carrying only `context` writes nothing.
5. `leased_until` on a task that the same request does not leave `in_progress` is `validation`.
6. A request's session and `context` go on every revision it writes, the `blocks` targets included; server-written revisions have neither.
7. History items, and a replay of a revision that is no longer current, carry stored fields and reader-filtered references but not `blocked`, `ready`, `open_blockers`, `blocks`, `depth` or `comment_count`, which describe the present.
8. In `list_tasks` with `include_comments`, a task's comments follow it in creation order, before its subtasks, one level deeper. A comment's parent may be changed to another task of the list, never removed.
9. A `list_tasks` cursor whose task no longer exists is `validation` (invalid cursor); the client starts the listing again.
10. `owner` without `ready` on `list_tasks` is `validation`; two references with the same type and target in one request are `validation`.
11. Rank exhaustion is `conflict` (`shortcut:`, contract question 4). Tree order is computed per request (`shortcut:`). `blocked_by` writers serialize server-wide (`shortcut:`).
12. A read whose sweep fails answers `unavailable` rather than stale state.
13. `task_owner_grace_minutes` accepts 1 to 1440. Task reads are not counted by the in-flight limiter.
14. A deferred task's status cannot be changed by `update_task` (`conflict`; contract question 6).
15. Comments per task are not capped (moratorium; contract question 7). A read sweeps the readable lists its references point into, as well as its own.
16. The bootstrap file keeps refusing kind `tasks`. `reqjson.Merge` is deleted.

## Contract questions

Each has a recommended answer, which is what this design builds. None blocks step 1.

1. **task-15, an agent owner with no session.** An agent that claims without a session, or whose session rows are gone, "has had no live session" from the first instant, so its claim would be reclaimed by the next read. Recommended: the grace is measured from the later of the owner's last live session and the owner's own last revision of the task; another identity's revision does not renew it. Note what the rule already means as written: a lease does not protect an agent from the grace, so a harness that never opens a session keeps a task at most `task_owner_grace_minutes` after its own last write to it.
2. **task-64 against identity-09, the sender of a reclaim that a request triggers.** task-64 gives the acting identity "when a request caused" a server-written revision; identity-09 lists reclaims as the server's. Read literally, a caller with only `read` becomes the sender of a message on the list. Recommended: reclaims and deferral expiries are always sent by `server`; only `blocks` writes carry the acting identity.
3. **A task operation on a channel that is not a task list.** No rule states the answer. Recommended: `validation`, as channel-03 answers a `send` to a task list; a caller who passed the decision may already read the kind from `get_channel`.
4. **task-31, no rank left between two siblings.** The 64-byte bound can be exhausted. Recommended for now: `conflict`; later, the server re-ranks the sibling group, one server-written revision per changed task.
5. **task-61 and `metadata: null`.** api-04 and memory-02 say a `null` member is removed; task-61's list of removable fields leaves `metadata` out. Recommended: it removes all metadata, and task-61's list gains it.
6. **task-50 and a status change on a deferred task.** Only a `pending` task may be deferred, and claim refuses a deferred task, but `update_task` to another status is unstated. Recommended: `conflict`, undefer first, the same answer claim gives.
7. **`TaskDetail.comments` has `maxItems: 10000` and no rule caps comments.** Recommended: drop the bound from the schema; this design builds no cap. The alternative is a rule that refuses the next comment.

## Questions for Eric

None that changes what gets built: every open point above has a fail-closed default. Two things to confirm when approving, because they are easy to miss:

- Three read operations (`get_task`, `list_tasks`, `get_task_history`) can write a server-sent revision. task-16 requires it.
- Contract question 1's note: as the contract stands, an agent must keep a session alive to hold a task longer than the grace, lease or not. If custom harnesses without sessions (use case 1) should be able to hold a leased task, that is a contract change to task-15, not part of this design.
