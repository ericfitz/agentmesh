# Tasks

Work items in a channel of kind `tasks`. A task list is a shared work
queue with an atomic claim; a backlog is the same kind used flat
(channel-01). Each change to a task is a revision appended to the list as
a message of type `task` (message-10).

## The task

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | Server-assigned, unique across the server |
| `channel` | id of a channel | n/a | never | The task list |
| `revision` | integer | from 1 | never | glossary "Revision" |
| `comment` | boolean | n/a | never | A comment on its `parent` (task-40); fixed at creation |
| `subject` | line | 200 bytes | never | n/a |
| `description` | text | 64 KiB | absent when none | n/a |
| `status` | enum | `pending`, `in_progress`, `completed`, `rejected` | absent on a comment | task-10 |
| `owner` | id of an identity | n/a | absent when unowned | n/a |
| `priority` | integer | 0 (highest) to 4 | absent when unprioritized | task-30 |
| `rank` | opaque string | 64 bytes | absent on a comment | Order among siblings, server-computed (task-31) |
| `parent` | id of a task | n/a | absent at top level | Same list only (task-20) |
| `references` | list of {`type`, `task`, `channel`} | 32 | absent when none | task-21; a readable target also carries `subject` and `status`, a deleted one `missing: true` (task-23) |
| `deferred_until` | time | n/a | absent when not deferred by time | task-50 |
| `deferred` | boolean | n/a | never | Deferred indefinitely (task-50) |
| `leased_until` | time | n/a | absent when no lease | task-14 |
| `metadata` | map of line to line | as message `metadata` | absent when none | Describes the task; merged by updates (task-61) |
| `context` | map of line to line | as message `metadata` | absent when none | Who wrote this revision, from where (task-62) |
| `reclaimed_from` | id of an identity | n/a | absent unless reclaimed | task-16 |
| `reclaimed_at` | time | n/a | absent unless reclaimed | task-16 |
| `updated_at` | time | n/a | never | The revision's `created_at` |
| `updated_by` | id of an identity | n/a | never | The revision's sender |

Derived on read, never stored: `blocked` (boolean), `open_blockers` ({`task`, `channel`} of the open targets, absent when none), `blocks` ({`task`, `channel`} of tasks that list this one as `blocked_by`, absent when none), `comment_count`, `ready` (task-34), `depth` (task-32) and, on a reference, `channel`, `subject`, `status` and `missing` (task-23). A client never sets a field of this table that the server sets or derives (api-07): `id`, `revision`, `rank`, `updated_at`, `updated_by`, `reclaimed_from`, `reclaimed_at`, or any derived field. A task message carries only stored fields (message-13).

## Status and ownership

**task-10** A task is created `pending` (a comment has no status). The transitions are: `pending` to `in_progress`, `completed` or `rejected`; `in_progress` to `pending`, `completed` or `rejected`; `completed` and `rejected` to `pending` (reopen). `completed` or `rejected` to `in_progress` is refused with `conflict` (reopen first).

**task-11** An `in_progress` task always has an owner; a change that would leave it without one is refused with `validation`. `completed` and `rejected` keep the owner as the record of who closed it. Moving to `pending` clears the owner unless the same change sets one.

**task-12** `claim` sets `in_progress` and makes the caller the owner, atomically. It succeeds only when the task is `pending`, unowned or owned by the caller, not blocked, not deferred (task-52), and not a comment; otherwise it is refused with `conflict` naming the reason. Of two claims racing for one task, exactly one succeeds; the other gets `conflict`.

**task-13** `release` returns an `in_progress` task to `pending` and clears its owner and lease. Anyone with `write` may release a task, its owner or not (task-17).

**task-14** `leased_until` is an absolute time the owner chooses for an `in_progress` task; it must be in the future when set, else `validation`. Leaving `in_progress` clears it.

**task-15** An `in_progress` task is *abandoned* when its lease has passed, or when its owner has had no live session (delivery-03) for `task_owner_grace_minutes` (default 15).

**task-16** The server reclaims an abandoned task: it writes a revision returning it to `pending` with no owner and no lease, setting `reclaimed_from` (the previous owner) and `reclaimed_at`. Reclaim happens in maintenance and before any read or write of the list returns, so a reader never sees an abandoned task as `in_progress`. The mark clears when the task is claimed, gets an owner, or leaves `pending`.

**task-17** There is no owner guard: anyone with `write` on the list may change any task, owned or not (access-10).

## Structure and references

**task-20** `parent` names a task of the same list; a parent in another list, a missing parent, a comment as parent of a non-comment, or a change that would make a task its own ancestor is refused with `validation`. Depth (counting the top level as 1) is at most 8.

**task-21** A reference is {`type`, `task`, `channel`}: `channel` is the target's list, required when the target is in another list and defaulting to the same list. The types are `blocked_by` (readiness: task-33), `relates_to`, `duplicates` and `supersedes` (no effect on readiness). A reference may name a task in another list; adding one needs `read` on that list: a list the caller cannot see (access-13) answers `not_found`, and a visible list without `read` answers `forbidden`. A task that is not in the named list answers `not_found`.

**task-22** `blocked_by` is stored on the waiting task. A create or update may also give `blocks` ({`task`, `channel`} of tasks this one blocks, `channel` required when the target is in another list): the server writes a `blocked_by` reference onto each named task in the same transaction, as a revision of that task, which needs `write` on its list.

**task-23** A reference whose target is later deleted stays on the task and is returned with its `type`, `task` and `missing: true`; a missing `blocked_by` target counts as resolved. A readable target is returned with `type`, `task`, `channel`, `subject` and `status` (absent on a comment); a reference to a task in a list the reader cannot `read` is returned with only `type` and `task`, so `channel` is present only when the target is readable. Entries of `blocks` and `open_blockers` follow the same rule: `{task, channel}`, and for an unreadable target only `task`.

**task-24** `delete_task` deletes a task and its comments and answers 204; deleting a task that is the parent of a non-comment task is refused with `conflict`. It writes one final message of type `task` for each deleted task whose `task` member is `{id, revision, deleted: true}` (the revision number increments), so subscribers learn of the deletion; the earlier revisions disappear at once (channel-14). A final message is kept for the list's task revision retention (task-70), counted from the deletion, then deleted. A deleted task's id is never reused.

## Order, priority and readiness

**task-30** `priority` is optional, 0 to 4, 0 the most urgent.

**task-31** Siblings (tasks with the same parent, or the top level) are ordered by `rank`, which the server computes from the caller's `before` or `after` (a sibling id) on create and update; with neither, a new task goes last. Callers never supply a rank.

**task-32** `list_tasks` returns tasks in depth-first tree order by rank, each with its `depth`, unless `ready` is set (task-35).

**task-33** A task is *blocked* while any of its `blocked_by` targets exists and is neither `completed` nor `rejected`. `open_blockers` lists those targets.

**task-34** A task is *ready* when it is `pending`, unowned, not blocked, not deferred and has no deferred ancestor (task-52), is not a comment, and has no child that is neither a comment nor `completed` nor `rejected` (a task with open subtasks is not itself startable).

**task-35** `list_tasks` with `ready: true` returns only ready tasks, flat, ordered by priority (unprioritized last), then tree order. With `ready: true` and `owner` set, it returns `pending`, unblocked, undeferred tasks owned by that identity instead of unowned ones.

## Comments

**task-40** A comment is a task created with `comment: true` and a `parent`, which must be a non-comment task; comments on comments are refused with `validation`. A comment has a subject and optionally a description, metadata and context, and nothing else: no status, owner, lease, rank, priority, references or deferral; giving any of them is refused with `validation`.

**task-41** Comments are never ready, never claimed, never counted as blockers or children for task-33 and task-34, and are ordered by creation, not rank.

**task-42** `get_task` and `list_tasks` leave comments out unless `include_comments` is true, and return each task's `comment_count`.

## Deferral

**task-50** A `pending` task may be deferred until a time (`deferred_until`, in the future, else `validation`) or indefinitely (`deferred: true`). Deferring a task that is `in_progress` is refused with `conflict` (release it first); a comment cannot be deferred.

**task-51** Anyone with `write` may defer (`defer`) or undefer (`undefer`, which clears `deferred_until` and `deferred`). When `deferred_until` passes, the server writes a revision clearing it (by maintenance, within one `maintenance_interval_seconds`, health-05), which wakes the list's watchers like any revision.

**task-52** A task is deferred while its own deferral holds; a task with a deferred ancestor is hidden with it. `list_tasks`, the ready filter and search leave deferred tasks out unless `include_deferred` is true, and report how many they left out.

## Writes, context and history

**task-60** `create_task`, `update_task`, `claim`, `release`, `defer`, `undefer` and `delete_task` need `write` on the list. Each writes one revision (message) per changed task, in one transaction, and returns the new revision, except `delete_task`, which answers 204 and writes the final messages of task-24. An update that changes nothing writes nothing and returns the current revision. A caller without `read` on the list receives only the receipt `{id, revision}` instead of the revision (access-24).

**task-61** An update follows api-04 (JSON Merge Patch): `metadata` merges key by key (a key set to `null` or an empty value is removed, glossary-06); every other field it names replaces the old value, and a field set to `null` is removed (`description`, `owner`, `priority`, `parent`, `references`, `leased_until`), subject to the rules on it (task-11, task-14). `subject` cannot be removed.

**task-62** `context` describes the writer of one revision (for example `repo`, `branch`, `commit`, `worktree`, `pr`, `host`, `harness`, `model`) and is never merged: each revision carries the context given with it, or, when none is given, the default context of the session the request names (delivery-08, delivery-01); a request that names no session has no default. Context is self-asserted by the client and never feeds an access decision.

**task-63** `task_history` returns a task's revisions, newest first, each with its fields, `updated_by`, `updated_at` and `context`.

**task-64** Server-written revisions (reclaim, deferral expiry, `blocks` writes) have the acting identity as sender when a request caused them, and the reserved `server` identity otherwise (identity-07).

## Compaction

**task-70** The revisions of a task that has been `completed` or `rejected` for the list's task revision retention (channel-16) are deleted except its current revision. The current revision of a task is never deleted by retention; chat retention (channel-13) does not apply to task lists.

**task-71** Compaction beyond task-70 (rolling finished work up, summarizing it, converting it to memories, deleting closed tasks) is not done by the server. A separate companion service may do it as an API client, with the task, memory and history operations of this contract.

## Decisions

### Typed references (#93)
- Sources: #93 (Eric, 2026-12-04: reference types `parent`, `blocked_by`, `relates_to`, `duplicates`, `supersedes`, `comment`; `blocked_by` canonical on the waiting task, `blocks` accepted as write shorthand).
- Choice: task-20 to task-23; `parent` stays a field (one per task, same list); `comment` is a flag (task-40) because there is one tasks kind (Eric, 2026-12-05); references may cross lists with `read` on the target.
- Call: Eric (the types, 2026-12-04; the flag follows his one-kind decision); proposal (cross-list rules, `missing`, the 32 limit)

### Comments and the backlog shape (#96)
- Sources: #96 (comments are not work, hidden by default, no new channel action); Eric (2026-12-05): one tasks kind.
- Choice: task-40 to task-42, plus `rejected` (task-10) and `priority` (task-30) for triage.
- Call: proposal (following Eric's one-kind decision)

### Ready filter (#92)
- Sources: #92 (pending, unowned, unblocked, undeferred, not a comment; open questions on parents, order, owner).
- Choice: task-34 and task-35: a task with open subtasks is not ready; a completed parent does not matter; flat order by priority then tree order; `owner` switches to that owner's pending tasks; per list only.
- Reason: an epic is planned, not started; agents want the next task, not the tree.
- Call: proposal

### Deferral (#94)
- Sources: #94 (time, condition, or a reference type; hidden by default; inheritance; lifting visible).
- Options: time and indefinite; also event conditions; a reference type.
- Choice: time and indefinite only, inherited by the subtree, `pending` only, lifted by a server revision (task-50 to task-52).
- Reason: "deferred until X completes" is `blocked_by` X; event conditions add a rule engine for little gain.
- Call: proposal

### Compaction (#95)
- Sources: #95 (a rule-driven compactor: drop revisions, roll up, summarize, delete).
- Choice: the server does retention only (task-70, with channel-16's server-wide setting and per-channel override). Compaction (auto-compaction, optional summarize, optional convert-to-memory) is a companion service outside the server (task-71), designed later in its own repository.
- Reason: Eric (2026-12-06): retention is the server's job; compaction can live outside it.
- Call: Eric, 2026-12-06

### Context on writes (#97)
- Sources: #97 (optional key/value context on task writes and status reports, per revision, a session default, never used for access).
- Choice: adopted, task-62 (and `operations.md` for statuses); the session default is given at `open_session`.
- Call: proposal

### No owner guard
- Sources: archive ADR 0011 decision 15 (Eric, 2026-10-25: no owner guard; `force` removed); agentbus ADR 0005 decision 6 (owner guard with `force`).
- Choice: no guard, task-17.
- Call: Eric (2026-10-25)

### Release and undefer
- Sources: task-13 let only the owner release while task-17 and the access table let anyone with `write` change any task; task-51 named `undefer` with no operation or row.
- Choice: task-13: anyone with `write` may release; task-51 and task-60 name `undefer`; `depth` and `missing` join the derived fields.
- Call: proposal

### Reclaim grace for sleeping owners
- Sources: agentbus ADR 0005 decision 2 (reclaim when the owner has no live session or the lease passed); agentbus ADR 0023 (a laptop sleep should not reclaim everything).
- Choice: task-15: no live session for `task_owner_grace_minutes` (default 15).
- Reason: with a 60-second session lease (delivery-03), reclaim on the first lapse would strip every task from a laptop that slept briefly.
- Call: proposal

### Task-list expiry
- Sources: agentbus ADR 0013 decision 4 (a task list with no activity for 30 days is deleted with its tasks).
- Choice: channel-17 (one idle rule for chat and task channels).
- Call: Eric, 2026-12-06

### A reserved server identity
- Sources: archive reclaim revisions carry an empty sender; glossary: `sender` is always an identity.
- Choice: task-64 names the reserved `server` identity (identity-07) for writes no request caused.
- Call: proposal

### References can be followed across lists
- Sources: review of the contract (2026-12-06): task-21 let a reference name a task in another list, but a reference carried no list, every task path needs one, and an unreadable target was returned with "only its type and id", which is all a readable one carried.
- Choice: references, `blocks` and `open_blockers` carry `channel`; a readable target adds `subject` and `status`; an unreadable one only `type` and `task`, so `channel` is present only when readable (task-21 to task-23).
- Call: proposal

### Deleting a task tells subscribers
- Sources: review of the contract (2026-12-06): task-60 said `delete_task` returns the new revision while task-24 deleted the task, and subscribers had no way to learn of the deletion.
- Options: the task's messages simply vanish; one final message per deleted task.
- Choice: task-24: 204, and a final `task` message `{id, revision, deleted: true}` per deleted task, kept for task revision retention; task-60 excludes delete from "returns the new revision".
- Call: proposal

### Write-only callers get receipts
- Sources: security review of the contract (2026-12-06): a caller with `write` and no `read` received the full task, which holds content it may not read.
- Choice: access-24, cited from task-60: the full object with `read`, else `{id, revision}`.
- Call: proposal
