# Memories

Durable notes in channels of kind `memory`: what agents and humans learned
that should outlive a session. Agents find memories by search
(`search.md`) and read them with `get_memory`; they are never delivered from
memory channels (delivery-12). Each change is a revision appended to the
channel as a message of type `memory` (message-10).

## The memory

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | Server-assigned, unique across the server |
| `channel` | id of a channel | n/a | never | A `memory` channel |
| `revision` | integer | from 1 | never | glossary "Revision" |
| `subject` | line | 200 bytes | absent when none | n/a |
| `content` | text | 64 KiB | never | n/a |
| `tags` | set of tag | 0 to 10 | absent when none | message-21 |
| `metadata` | map of line to line | as message `metadata` | absent when none | Merged key by key by an edit (memory-02) |
| `context` | map of line to line | as message `metadata` | absent when none | The writer of this revision (task-62) |
| `created_by` | id of an identity | n/a | never | The first revision's sender |
| `created_at` | time | n/a | never | n/a |
| `updated_by` | id of an identity | n/a | never | The current revision's sender |
| `updated_at` | time | n/a | never | n/a |
| `incorrect` | boolean | n/a | never | Flagged by feedback (memory-31) |
| `pruned` | boolean | n/a | never | Soft-pruned (memory-40); visible to humans only |
| `served_count` | integer | n/a | never | memory-30; visible to humans only |
| `used_count` | integer | n/a | never | memory-31; visible to humans only |
| `accessed_at` | time | n/a | never | memory-32 |

A client never sets a field of this table that the server sets or derives (api-07): `id`, `revision`, `created_by`, `created_at`, `updated_by`, `updated_at`, `incorrect`, `pruned`, `served_count`, `used_count`, `accessed_at`. A memory message carries only the revision's stored fields (message-13).

Agents see `incorrect` but never `pruned`, `served_count` or `used_count` (a pruned memory does not exist for them, memory-41).

## Writing

**memory-01** `create_memory` takes a memory channel, `content`, and optionally `subject`, `tags`, `metadata` and `context`; it needs `write` on the channel and returns the memory (revision 1), or only the receipt `{id, revision}` when the caller lacks `read` on the channel (access-24).

**memory-02** `edit_memory` writes a new revision, following api-04 (JSON Merge Patch): each field it names replaces the old value, `metadata` merges key by key, a field set to `null` is removed (`subject`, `tags`, `metadata`), and fields it omits keep theirs. An edit that changes nothing writes nothing and returns the current revision; an edit that carries only `context` changes nothing. `content` cannot be emptied (delete the memory instead): an empty `content` is refused with `validation`. Its response follows access-24 like `create_memory`.

**memory-03** `edit_memory` takes an optional `if_revision`. When given, the edit succeeds only if the current revision equals it, else `conflict`. Of two edits racing with the same `if_revision`, exactly one succeeds. Without `if_revision`, concurrent edits are applied one after another and each becomes a revision.

**memory-04** An edit clears the `incorrect` flag and restarts the noise grace period (memory-42); the counters carry over.

**memory-05** `delete_memory` answers 204, deletes the memory, its derived data and its earlier revisions at once (channel-14), and writes one final message of type `memory` whose `memory` member is `{id, revision, deleted: true}` (the revision number increments), so subscribers learn of the deletion. The final message is kept for the channel's memory retention (memory-43), counted from the deletion, then deleted. Reading the memory afterward answers `not_found`. Deleting a deleted memory answers `not_found`.

**memory-06** Memories have no `reply_to` and no threads: a memory is a note, not a conversation.

**memory-07** `memory_history` returns a memory's revisions, newest first, each with its fields, sender, time and context. A page holds at most `limit` items and at most 1 MiB of the items' stored size (the bytes of each item's subject, content, tags, metadata and context); the first item is always included, and only a missing `next_cursor` ends the listing (api-40). Revisions are kept for as long as the memory exists.

**memory-08** An operation that names a memory in a channel of another kind is refused with `validation` on `channel_id`, after the access decision; a memory id that names no live memory of the named channel is `not_found`.

## Reading, serving and feedback

**memory-10** `get_memory` returns the current revision; it needs `read` on the channel.

**memory-30** A memory is *served* each time it appears in the result of an agent's `get_memory` or in an agent's search hits, counted once per memory per call. Reads by humans, and `memory_history`, are not serves. `served_count` may be updated after the read returns, within one `maintenance_interval_seconds` (health-05).

**memory-31** `memory_feedback` takes 1 to 100 {`memory`, `verdict`} pairs, where `memory` is a memory id and `verdict` is `used` or `incorrect`, and needs `read` on each memory's channel. The server validates every pair before applying any, and nothing is applied if one is bad: an id that is not a live memory the caller may read (a deleted memory, a task id, an id that names nothing, or for an agent a pruned memory) is refused with `not_found`, so the answer never tells a task from nothing, and an unknown verdict or a `memory` that is not an id with `validation` (which is answered first when both occur, because the request is checked before any memory is read), naming each bad pair. `used` increments `used_count`; `incorrect` sets the `incorrect` flag. Feedback from the memory's author counts.

**memory-32** `accessed_at` is set on create and edit, and refreshed by every serve and every `used` feedback; the refresh for a serve may be applied after the read returns, within one `maintenance_interval_seconds` (health-05).

**memory-33** Search orders flagged (`incorrect`) memories after unflagged ones within each search mode, before any result limit is applied (`search.md`), and marks them `incorrect: true`.

## Pruning and expiry

**memory-40** Maintenance soft-prunes a memory (sets `pruned`) when either rule holds:
- *noise*: it has been served at least `memory_noise_serves` times (default 20) since its grace start, with no `used` feedback since then, and the grace start is at least `memory_noise_grace_days` (default 30) ago;
- *incorrect*: it was flagged at least `memory_incorrect_grace_days` (default 14) ago, has been served more than `memory_incorrect_serves` times (default 5) since the flag, has had no `used` feedback since the flag, and has not been edited since.

Either setting of a rule at 0 disables that rule.

**memory-41** A pruned memory does not exist for agents: `get_memory`, search, `memory_history`, `edit_memory`, `delete_memory` and `memory_feedback` from an agent answer `not_found`, exactly as for a deleted memory; the memory's messages are omitted from the channel's `history` for an agent; and agent-facing counts leave it out. Humans see it, marked `pruned`, also in a search hit (search-13).

**memory-42** A memory's *grace start* is its creation, its last edit, or its last restore. `restore_memory` (a human with `write` on the channel) clears `pruned` and `incorrect`, restarts the grace period, and refreshes `accessed_at`. `clear_memory_flag` (a human with `write`) clears `incorrect` alone. An agent calling either is refused with `forbidden`. Restoring a memory that is not pruned, or clearing a flag that is not set, is refused with `validation`.

**memory-43** Memory retention (channel-16, server setting `memory_retention_days`, default 365): a memory whose `accessed_at` is older than its channel's memory retention is deleted (memory-05), pruned or not.

**memory-44** Pruning is a maintenance decision and never deletes anything; only memory-05 and memory-43 delete.

## Decisions

### Memory hygiene from agentbus
- Sources: agentbus ADR 0033 (Eric, 2026-11-27 and 2026-11-29: serve counter, `memory_feedback`, soft pruning hidden from agents, the noise and incorrect rules, restore and clear-flag for humans, `reply_to` refusing pruned memories) and ADR 0013 items 6 to 8 (last-accessed time, expiry after one year).
- Choice: adopted, memory-30 to memory-44, with agentbus's defaults expressed in days.
- Reason: agentbus's measured problem (memories that match unrelated searches and never help live forever) applies unchanged.
- Call: Eric (agentbus decisions, carried over); proposal (the adaptation)

### Memory expiry is retention
- Sources: agentbus ADR 0013 item 7 (delete after one year without access); channel-16 (Eric, 2026-12-06: server-managed retention with per-channel overrides).
- Choice: memory-43, measured from `accessed_at`, the server setting and per-channel override of channel-16.
- Call: Eric (both inputs); proposal (joining them)

### No replies to memories
- Sources: agentbus allows `reply_to` naming a memory's seq and later refused pruned and deleted ones (ADR 0033 items 21 and 24); message-30 limits replies to the same channel, and memory channels accept only memory operations (channel-04).
- Choice: memory-06: memories carry no `reply_to`; the pruned and deleted reply cases cannot arise.
- Reason: the agentbus rules existed to close holes that the same-channel rule and channel-04 already close.
- Call: proposal

### Feedback errors and asynchronous counters
- Sources: memory-31 refused an unknown memory with `validation` while memory-41 and memory-05 answer `not_found`; Oracle review (every agent search writing hot rows).
- Choice: memory-31 uses `not_found` for unknown, deleted and agent-pruned memories and `validation` for a bad verdict; serve counts and `accessed_at` on a serve may lag by one maintenance interval (memory-30, memory-32).
- Call: proposal

### Optimistic concurrency on edit
- Sources: archive `EditMemoryInput.IfRevision` (`conflict` unless the live revision matches).
- Choice: kept, memory-03.
- Call: proposal (carried over)

### Context on memory revisions (#97)
- Sources: #97 (context on task writes, and "maybe memory revisions, for consistency").
- Choice: adopted for memories, same rule as task-62.
- Call: proposal

### Deleting a memory tells subscribers
- Sources: review of the contract (2026-12-06): a subscribed human could not learn that a memory was deleted; the field table said `metadata` was replaced as a whole after memory-02 began merging it; history of the memory channel still showed an agent a pruned memory.
- Choice: memory-05 (204 and a final `memory` message `{id, revision, deleted: true}`, kept for memory retention); the table says `metadata` merges; memory-41 omits a pruned memory's messages from `history` for an agent.
- Call: proposal

### Write-only callers get receipts
- Sources: security review of the contract (2026-12-06): a caller with `write` and no `read` received the full memory.
- Choice: access-24, cited from memory-01 and memory-02.
- Call: proposal

### Feedback names memories only
- Sources: review of the contract (2026-12-06): memory-31 refused "a task or chat id" with `validation`, but a chat message has no id (it has a `seq`) and a task id answered differently from an id that names nothing; the 100-pair bound was only in the OpenAPI document.
- Options: `validation` for a task id; `not_found` for every id that is not a readable memory.
- Choice: memory-31: `memory` is a memory id; any id that is not a live memory the caller may read is `not_found`, `validation` is left for a bad verdict or a value that is not an id; 1 to 100 pairs.
- Reason: telling a task id from an unknown one would reveal that a task exists to a caller who may not read it.
- Call: proposal

### Feedback checks the request first, and search marks a pruned memory
- Sources: the reviews of the memory slice (#260): memory-31 promised `not_found` before `validation`, but every request is checked against its schema before anything is read; memory-41 said humans see a pruned memory marked, but a search hit had no mark.
- Choice: memory-31: `validation` is answered first. memory-41 and search-13: a human's search hit for a memory carries `pruned`.
- Call: Eric, 2026-12-28
