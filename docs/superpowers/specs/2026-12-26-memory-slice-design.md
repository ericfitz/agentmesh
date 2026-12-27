# Memory slice: memories and text search

Status: draft for Eric's approval (#260). Rules are cited by number from `docs/contract/`; source references are to `main` at `e819ede`.

## Decisions made by Eric (2026-12-26)

1. **Text search covers all three kinds.** The slice builds `search` in `text` mode over chat messages, memories and tasks, not over memories alone.
2. **Each database's own text index.** `tsvector` with GIN on Postgres, an Oracle Text `CONTEXT` index on Oracle. A word table of our own was considered and declined.
3. **Oracle updates its index in the background** (`MAINTENANCE AUTO`), not during the commit. A new item is normally findable within 5 seconds there.

## Goal and non-goals

Goal (use case 1): a team keeps project memory, such as how to do certain tasks, so no agent repeats another's work. An agent writes a memory; another agent, on another machine, finds it by its words or tags and reads it. Today every memory operation and `search` answer 501, and a `memory` channel cannot be created. The contract has no way to list memories, so memories without search would not meet the goal.

Not in this slice; each keeps answering 501 or does not exist yet:

- `semantic` and `hybrid` search, embeddings and `semantic_pending`. The two modes stay 501 until embeddings are built; search-30's `unavailable` starts then.
- Tags on `send_message` (501 today). Until they are built only memories have tags, so a search with `tags` finds only memories.
- Memory expiry (memory-43) and the purge of final messages (memory-05). They belong to the retention slice, with the per-channel overrides of channel-16, which cannot be set yet. The default period is 365 days, so nothing is due before that slice.
- `delete_channel`, `change_acl`, `redact_message`, write inspection, the session default context, and a `memory` channel in the bootstrap file.

## Approaches considered

**Where the words live.** (1) A words column on `messages`, `tasks` and `memories`, with an index each: rejected, because Oracle weighs a word by how rare it is in one index, so scores from three indexes cannot be put in one order. (2) **Chosen: one table, `search_items`**, one row per searchable item, which the item's own row points to. (3) A row keyed by the message's `seq`: rejected, because `seq` is known only under the server-wide counter, and the insert would lengthen the time every other writer waits.

**When the words are written.** After the commit, by a queue: rejected, because it needs its own recovery after a crash. **Chosen: in the item's own transaction, before the counter is taken.** Postgres then finds the item at once; Oracle indexes the committed row in the background.

**Storing a memory.** The tasks slice's form: a head row, immutable revision rows, and a message that points at its revision. The reasons are in `2026-12-24-tasks-slice-design.md`, "Approaches considered".

## What was measured

Two throwaway store tests on the test ADB and local Postgres (2026-12-26, idle database, about 40 ms per round trip to the ADB):

| Oracle index update | Commit, 1 KB | Commit, 64 KB | Findable after |
|---|---|---|---|
| none | 41 ms | 41 ms | |
| `SYNC (ON COMMIT)` | 138 ms | 440 ms | 0.3 to 0.6 s |
| `MAINTENANCE AUTO` | 41 ms | 41 ms | 2.6 s median, 3.4 s at most |

A second writer waiting for a row locked by the committing transaction waits for the whole index update. Every write holds the `commit_order` row until it commits, so `SYNC (ON COMMIT)` would slow every writer on the server.

Also seen: a run owner without `CTXAPP` can create the index and use `CTXSYS.EMPTY_STOPLIST`, but cannot call `CTX_DDL`. The runtime user can search with a grant on the table alone. Encoded words of up to 225 bytes match as words, phrases and prefixes. A prefix that expands too far fails with ORA-29902.

Not measured: background updates under load, and how the index fragments over months.

## Schema

`0001_foundation.sql` is edited in place on both engines with matching statement sequences. Every new table gets the runtime grant.

**`memories` (step 1), the head.** `id`; `channel_id` (FK); `revision`; `created_by` (FK `identities`) and `created_at`; `accessed_at`. Step 2 adds `search_id`. Step 3 adds `incorrect` and `pruned` (boolean NOT NULL), `served_count` and `used_count`, `grace_start`, `grace_served` and `grace_used`, `flagged_at`, `flagged_served` and `flagged_used`. The `grace_` and `flagged_` counts are the totals at that moment, so "since then" is a subtraction and the totals carry over an edit (memory-04).

**`memory_revisions` (step 1).** Primary key (`memory_id`, `revision`), FK to `memories`; `subject` string(200); `content` text NOT NULL; `size_bytes`: the bytes of subject, content, tags and metadata.

**`memory_revision_maps` (step 1).** As `task_revision_maps`: `metadata` and `context` entries.

**`memory_revision_tags` (step 1).** (`memory_id`, `revision`, `tag` string(32)), all three the primary key; FK to `memory_revisions`.

**`messages` (step 1).** New nullable `memory_id` and `memory_revision`, present exactly when `msg_type = 'memory'`, with a unique index, as for tasks. The message's `size_bytes` is the revision's plus its context; a deletion message stores 1.

**`search_items` (step 2).** `id`; `words`. `messages.search_id`, `tasks.search_id` and `memories.search_id` point to it (FK, unique). It is set exactly on chat messages that are not redacted, and on every task, comment and memory head.

- `words` is `tsvector` on Postgres and a CLOB on Oracle: a new logical type `words` in the schema headers and both catalog readers.
- Its index is GIN on Postgres, and on Oracle `CTXSYS.CONTEXT` with `STOPLIST CTXSYS.EMPTY_STOPLIST MAINTENANCE AUTO`. The catalog readers learn this index form. The Oracle reader leaves out the index's own `DR$` tables and indexes, which the catalog marks as secondary.

## Preparing words (search-14, search-16)

A pure package, `internal/words`, is used for stored text and for queries on both engines.

1. Normalize to NFC and lowercase by simple case mapping. A word is a maximal run of letters, digits and combining marks. A word over 64 bytes takes its place in the order but is not indexed.
2. **Encode each word as ASCII.** `a` to `y` and the digits stay, `z` becomes `zz`, and any other character becomes `z` and its six-digit hexadecimal code point. A prefix of a word encodes to a prefix of its encoding. Neither engine's own splitting, case or accent rules then apply. The longest result is 224 bytes.
3. Each word is stored twice: as written, marked `x`, and stemmed, marked `s`. Bare query words match the `s` form; phrases and prefixes match the `x` form.
4. The subject and the content are prepared apart, with a gap between them, so no phrase matches across the two.

On Postgres the package writes a `tsvector` literal with positions, so the server's parser is not used. On Oracle it writes the `x` words in order, a separator, then the `s` words.

The query is parsed once into words, phrases and prefixes, and one function per engine renders it as a bound `tsquery` or `CONTAINS` string made only of encoded words, so no operator of either engine can come from the caller. A query that holds no word at all (only punctuation, say) is `validation`.

The stemmer is a pinned Snowball English library (new dependency); `golang.org/x/text` becomes a direct one.

- `shortcut:` Postgres keeps word positions only up to 16383, so a phrase later in a very long item is not found reliably. Upgrade when items that long matter.
- `shortcut:` changing the stemmer or these rules needs every row prepared again. Until the first release the database is recreated; after it, add a rebuild.

## Memory operations

- **Packages.** `internal/store/memories` (the head, writes, reads, and in step 3 feedback and pruning), `internal/store/messages/memory.go` (revision rows, message rows and readers, as `task.go`), `internal/handlers/memories`, `internal/wire/memories.go`. What `task.go` and `memory.go` share is moved to one function, not copied.
- **Every operation** follows the task operations: principal; `Channels.Load`; `access.DecideChannel` under its own table row; the channel's kind; then the store. A memory id that is unknown, deleted or in another channel is one `not_found`. A memory operation on a channel of another kind is `validation` on `channel_id`.
- **Writes** run in `Idem.Run` with `kit.Authorizer`. The locks, in order: receipt, the caller's identity row, the channel row, then (after all other rows are written) `commit_order`. All writes to one channel's memories queue on its row, so `if_revision` (memory-03) is decided under it, and of two racing edits exactly one succeeds.
- **`edit_memory`** merges in Go under the lock, as `update_task` does, with `middleware.PatchNulls`. An edit that changes nothing writes nothing and returns the current revision.
- **`delete_memory`** removes the revisions, tags, maps, earlier messages, search row and head, and writes one final message.
- **`get_memory_history`** pages by revision number, newest first, cut at `limit` or 1 MiB. Its items carry the stored fields; the fields of the present (`incorrect`, `accessed_at` and the counters) are the head's.
- **Messages.** `get_history`, and `receive` and `watch` for a subscribed human, show the `memory` member with stored fields only (message-13). Agents still cannot subscribe (delivery-12).
- **Stored bytes** are charged as for tasks: an edit of one key stores the whole memory again, so it pays for what it stores beyond its body.

## Search

**The statement.** One SELECT per requested kind over `search_items`, its owner row and the message of the current revision, joined with UNION ALL, ordered and limited once. Because it starts from live rows, a deleted item cannot appear (search-21). The filters are conditions on it:

- `kinds`, `channels`, `sender`, `since` and `until` are plain conditions; sender and time are those of the current revision.
- `tags` is one EXISTS per pattern on the memory's current tags.
- Comments are left out unless `include_comments`.
- A task is left out when it, or a task above it, is deferred (task-52). The tree is at most 8 deep, so this is a fixed chain of primary key joins. `deferred_left_out` counts the readable matches left out.

**Access (search-20).** `internal/store/channels` gains one SQL condition, "the caller may read this channel now", next to the visibility condition of `list_channels`: the scope gate, the ACL's `read` bit, and for an inbox its owner and the `inboxes` setting. It selects rows before the order, the limit and the count. Each channel on the page is then decided again with `access.MayRead`, the one decision point, and a hit it refuses is dropped. So the SQL can only narrow, and an error in it cannot show an unreadable item. A `channels` filter naming a channel the caller cannot read finds nothing and says nothing.

**Order (search-17, search-18).** Flagged memories come last, then by score or by time, then by `seq`. The score is the engine's own (`ts_rank`, `SCORE`), comparable only within one answer.

- `newest` pages with the existing cursor form: the flag and the `seq` of the last hit.
- `relevance` returns one page of at most 50 hits and no cursor. See "Contract changes", item 2.

**Snippets** are cut in Go from the text of the hits on the page, around the first match.

`search`, `get_memory` and `get_memory_history` join the operations that the per-identity limit on concurrent requests counts (api-30).

## Serving, feedback and pruning (step 3)

- **Serves (memory-30, memory-32).** After an agent's `get_memory` or `search` has its answer, one UPDATE raises `served_count` and sets `accessed_at` for those memories. If it fails, the failure is logged and the answer is still returned.
- **`memory_feedback`** resolves all its ids in one read and decides each channel, then applies every pair in one transaction. Every id that is not a live memory the caller may read is the same `not_found`. It writes no message.
- **`restore_memory` and `clear_memory_flag`** are for humans with `write`. They change the head only: no revision and no message.
- **Pruning (memory-40)** is a second duty of the maintenance loop, after the task sweep and under the same lease: one UPDATE per rule, in batches of 100, that sets `pruned`. The settings are those of the contract.
- **A pruned memory does not exist for an agent (memory-41).** One condition, used by every memory read and write, by search, and by `get_history` on a memory channel.
- **Locks.** These updates lock memory heads only, in ascending id, and take no counter. An edit or a delete holds the channel row and one head, so no cycle of waits is possible.

| Again, overlapping, or after a failure | Result |
|---|---|
| Pruning pass | It selects memories that are not pruned: a second pass changes nothing, and two passes wait on the rows. A failed batch rolls back, and the next pass takes it up. |
| Serve update | A crash before it loses that count. Nothing else depends on it. |
| Feedback | One transaction. A retry with the same `Idempotency-Key` does not count twice; without a key it does. |

## Security notes

- Search is the first read that crosses channels. Its guard is the SQL condition and then `access.MayRead` for each channel. Tests cover a scoped agent, a revoked entry, another identity's inbox, `inboxes` disabled, and a deleted channel.
- Counts and page lengths come only from readable items. `deferred_left_out` is counted under the same access condition.
- Oracle's score of a readable hit depends on how rare a word is in the whole index, unreadable items included. This is a weak signal about other teams' words. Accepted: the contract already calls scores comparable only within one answer.
- A prefix that Oracle cannot expand is refused for the whole index, as the contract already says.
- The prepared words hold the text of items. They are deleted with the item in the same transaction, and never returned or logged. Oracle's own index tables may keep a deleted item's words until it cleans them up; only the database owner can read those.
- A secret written into a memory is removed with `delete_memory`, which exists from step 1.

## Contract changes

Made in one commit with `api/openapi.yaml` after approval.

1. **search-37:** a committed item is normally found within 5 seconds, not 2 (Eric, decision 3). Still not gated.
2. **search-18:** `relevance` returns one page of at most 50 hits. Today the contract promises up to 1000 hits over a set fixed at the first page. Scores move as the index changes and the set does not fit in a cursor, so the server would have to store each search's result. An agent that needs more narrows its query or uses `newest`, which pages without limit.
3. **search-14:** `prefix_too_broad` is the answer when the engine cannot expand a prefix. The fixed limit of 5000 words on both engines goes: Postgres has no such limit and never cuts a result short, and Oracle's cannot be set without a further database privilege.
4. **api-30:** the stored-size charge and the limit on concurrent requests also cover the memory operations, and the latter covers `search`.
5. **memories.md:** an operation on a channel of another kind is `validation`; an edit that changes nothing writes nothing; a history page holds at most 1 MiB.

## The three steps

Each is planned, reviewed and merged on its own. What a later step adds answers 501 until then.

| Step | Builds | Rules |
|---|---|---|
| 1. Memories | kind `memory` on `create_channel` and `list_channels`; `create_memory`, `edit_memory`, `delete_memory`, `get_memory`, `get_memory_history`; `memory` messages | memory-01 to -07, -10, channel-04, message-13, access-24, api-30 |
| 2. Text search | `internal/words`, `search_items`, writing words for chat, tasks and memories, `search` in `text` mode | search-01, -02, -10 to -14, -16 to -18, -20, -21, -36, task-42, task-52 |
| 3. Serving and hygiene | serves, `memory_feedback`, the flag, pruning, `restore_memory`, `clear_memory_flag` | memory-04 (the flag), -30 to -33, -40 to -42, -44, search-22 |

Until step 3 `incorrect` is always false, and a human's answer leaves out `pruned`, `served_count` and `used_count`, which are optional in the API.

## Tests

One `TestRule_<area>_<NN>` per rule: store tests on both engines, API tests in `internal/apitest/memories` and `internal/apitest/search`. Races are held with `hook.Pause`. Those that need more than the obvious case:

- **memory-03:** two edits with the same `if_revision`, one held inside its transaction: one 200, one `conflict`.
- **`internal/words`:** a table of texts and queries (accents, decomposed input, Chinese, Japanese and Hindi text, `z`, words of 64 and 65 bytes, operator characters of both engines), and the same table run through both engines, which must agree on what matches.
- **search-20, search-21:** the cases under "Security notes", and the SQL condition compared with `access.MayRead` over every combination of caller, ACL and channel kind in the fixture.
- **task-52:** a match under a deferred parent is left out and counted.
- **memory-40, memory-41:** each rule on both sides of its limits, a setting of 0, and every agent operation on a pruned memory.
- Tests that search on Oracle poll until the item is found, for at most 30 seconds.

## Defaults I chose

1. Expiry (memory-43) waits for the retention slice.
2. Serves are written directly after each read, not collected in memory.
3. Restoring a memory and clearing its flag write no revision.
4. Feedback decides access inside its transaction without locking the channels: feedback racing with a lost permission counts as given just before.
5. The bootstrap file keeps refusing kind `memory`.
