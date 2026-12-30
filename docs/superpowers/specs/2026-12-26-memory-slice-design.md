# Memory slice: memories and text search

Status: approved by Eric 2026-12-26 (#260), after one complexity review and one security review. The contract and `api/openapi.yaml` changed in the same commit. Rules are cited by number from `docs/contract/`; source references are to `main` at `e819ede`.

## Decisions made by Eric (2026-12-26)

1. **Text search covers all three kinds.** The slice builds `search` in `text` mode over chat messages, memories and tasks, not over memories alone.
2. **Each database's own text index.** `tsvector` with GIN on Postgres, an Oracle Text `CONTEXT` index on Oracle. A word table of our own was considered and declined.
3. **Oracle updates its index in the background** (`MAINTENANCE AUTO`), not during the commit. A new or edited item is normally findable within 5 seconds there. **Replaced on 2026-12-29 (Eric):** the automatic maintenance stalled for about 20 minutes on the test ADB, so the index is `MAINTENANCE MANUAL TRANSACTIONAL SYNC (EVERY "FREQ=MINUTELY")`: an item is found at the commit, and a sync runs once a minute. The `COUNT` algorithm alone does not hold for a row that waits for the sync, so every term is also in `DEFINESCORE(..., OCCURRENCE)`. The reasons and measurements are in `docs/contract/search.md`, "Oracle finds an item at the commit". The rest of this document describes the design as first approved.

## Goal and non-goals

Goal (use case 1): a team keeps project memory, such as how to do certain tasks, so no agent repeats another's work. An agent writes a memory; another agent, on another machine, finds it by its words or tags and reads it. Today every memory operation and `search` answer 501, and a `memory` channel cannot be created. The contract has no way to list memories, so memories without search would not meet the goal.

Not in this slice; each keeps answering 501 or does not exist yet:

- `semantic` and `hybrid` search, embeddings and `semantic_pending`. The two modes stay 501 until embeddings are built; search-30's `unavailable` starts then.
- Tags on `send_message` (501 today). Until they are built only memories have tags, so a search with `tags` finds only memories.
- Memory expiry (memory-43) and the purge of final messages (memory-05). They belong to the retention slice, with the per-channel overrides of channel-16, which cannot be set yet. The default period is 365 days, so nothing is due before that slice.
- `delete_channel`, `change_acl`, `redact_message`, write inspection, the session default context, and a `memory` channel in the bootstrap file.

## Approaches considered

**Where the words live.** (1) A words column on `messages`, `tasks` and `memories`, with an index each: rejected, because it means three indexes to keep and to search on each engine. (2) **Chosen: one table, `search_items`**, one row per searchable item, which the item's own row points to. (3) A row keyed by the message's `seq`: rejected, because `seq` is known only under the server-wide counter, and the insert would lengthen the time every other writer waits.

**When the words are written.** After the commit, by a queue: rejected, because it needs its own recovery after a crash. **Chosen: in the item's own transaction, before the counter is taken.** Postgres then finds the item at once; Oracle indexes the committed row in the background.

**Storing a memory.** The tasks slice's form: a head row, immutable revision rows, and a message that points at its revision. The reasons are in `2026-12-24-tasks-slice-design.md`, "Approaches considered".

## What was measured

Three throwaway store tests on the test ADB and local Postgres (2026-12-26, idle database, about 40 ms per round trip to the ADB):

| Oracle index update | Commit, 1 KB | Commit, 64 KB | Findable after |
|---|---|---|---|
| none | 41 ms | 41 ms | |
| `SYNC (ON COMMIT)` | 138 ms | 440 ms | 0.3 to 0.6 s |
| `MAINTENANCE AUTO` | 41 ms | 41 ms | 2.6 s median, 3.4 s at most |

A second writer waiting for a row locked by the committing transaction waits for the whole index update. Every write holds the `commit_order` row until it commits, so `SYNC (ON COMMIT)` would slow every writer on the server.

Also seen on Oracle:

- **An edited row matches neither its old nor its new words** until the index catches up (2.5 s in the test).
- **The default score depends on other rows.** A word's score fell from 38 to 33 when another row used the same word. With the `COUNT` algorithm it stayed 5: it counts matches in the row alone.
- **The default limit on prefixes depends on other rows too:** a prefix of 60,000 distinct words was refused. With `WILDCARD_MAXTERMS` 0 the same search succeeded, in 1.3 to 3 s.
- Setting that limit calls `CTX_DDL`, which the schema owner may do only with the role `CTXAPP`. The runtime user needs nothing but its grant on the table.
- Encoded words of up to 225 bytes match as words, phrases and prefixes.

Not measured: background updates under load, and how the index fragments over months.

## Schema

`0001_foundation.sql` is edited in place on both engines with matching statement sequences. Every new table gets the runtime grant.

**`memories` (step 1), the head.** `id`; `channel_id` (FK); `revision`; `accessed_at`. `created_by` and `created_at` are those of revision 1's message, whose time is known only when it is numbered, after every other row is written. Step 2 adds `search_id`. Step 3 adds `pruned` (boolean NOT NULL), `served_count`, `used_count`, `used_at` (the last `used` feedback), `grace_start`, `grace_served`, `flagged_at` and `flagged_served`. `incorrect` is "`flagged_at` is set". The `grace_served` and `flagged_served` counts are the totals at that moment, so "served since then" is a subtraction and the totals carry over an edit (memory-04).

**`memory_revisions` (step 1).** Primary key (`memory_id`, `revision`), FK to `memories`; `subject` string(200); `content` text NOT NULL. (The size a page is cut by is the message's `size_bytes`; the revision stores none, #261.)

**`memory_revision_maps` (step 1).** As `task_revision_maps`: `metadata` and `context` entries.

**`memory_revision_tags` (step 1).** (`memory_id`, `revision`, `tag` string(32)), all three the primary key; FK to `memory_revisions`.

**`messages` (step 1).** New nullable `memory_id` and `memory_revision`, present exactly when `msg_type = 'memory'`, with a unique index, as for tasks. The message's `size_bytes` is the revision's plus its context; a deletion message stores 1.

**`search_items` (step 2).** `id`; `words`. `messages.search_id`, `tasks.search_id` and `memories.search_id` point to it (a unique foreign key, checked at commit so that a delete can remove the search row first). It is set on every chat message that is not redacted, and on every task, comment and memory head.

- `words` is `tsvector` on Postgres and a CLOB on Oracle: a new logical type `words` in both catalog readers; no schema header names it.
- Its index is GIN on Postgres, and on Oracle `CTXSYS.CONTEXT` with `STOPLIST CTXSYS.EMPTY_STOPLIST MAINTENANCE AUTO` and a wordlist preference that sets `WILDCARD_MAXTERMS` to 0. The schema applier creates the preference before the first file, so the Oracle owner needs `CTXAPP` (see "Deployment"). The catalog readers learn this index form. (Corrected 2026-12-27: this said that an index rebuilt without the limit fails the startup check. That check reads only the schema version, so the applier's test asserts the limit instead.) The Oracle reader leaves out the index's own `DR$` tables and indexes, which the catalog marks as secondary.
- **`words` is written when the item is created, and again only when its subject, description or content changes.** A claim, a release or a reclaim does not touch it; otherwise a task would vanish from search on Oracle for some seconds each time.

## Preparing words (search-14, search-16)

A pure package, `internal/words`, is used for stored text and for queries on both engines.

1. Normalize to NFC and lowercase by simple case mapping. A word is a maximal run of letters, digits and combining marks. A word over 64 bytes takes its place in the order but is not indexed.
2. **Encode each word as ASCII.** `a` to `y` and the digits stay, `z` becomes `zz`, and any other character becomes `z` and its six-digit hexadecimal code point. A prefix of a word encodes to a prefix of its encoding. Neither engine's own splitting, case or accent rules then apply. The longest result is 224 bytes.
3. Each word is stored twice: as written, marked `x`, and stemmed, marked `s`. Bare query words match the `s` form; phrases and prefixes match the `x` form.
4. The subject and the content are prepared apart, with a gap between them, so no phrase matches across the two.

On Postgres the package writes a `tsvector` literal with positions, so the server's parser is not used. On Oracle it writes the `x` words in order, a separator, then the `s` words.

The query is parsed once into words, phrases and prefixes, and one function per engine renders it as a bound `tsquery` or `CONTAINS` string made only of encoded words, so no operator of either engine can come from the caller. On Oracle every word and phrase is in braces, because a marked word can spell an operator (`s` and `yn` make `syn`), and a prefix, which cannot be in braces, always starts with `x`. A query that holds no word at all (only punctuation, say), or whose rendered form is too long for Oracle, is `validation`.

The stemmer is a Snowball English library, a new dependency pinned by version and hash; the plan names it. `golang.org/x/text` becomes a direct one. A fuzz test covers the package, the stemmer included.

- `shortcut:` Postgres keeps word positions only up to 16383, and at most 256 per word, so a phrase late in a very long item, or one with a very common word, is not found reliably. Upgrade when items that long matter.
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

**The statement.** One SELECT per requested kind over `search_items`, its owner row and the message of the current revision, joined with UNION ALL. Access, the plain filters, the order and the limit are applied once, outside. Because it starts from live rows, a deleted item cannot appear (search-21). The filters are conditions on it:

- `kinds`, `channels`, `sender`, `since` and `until` are plain conditions; sender and time are those of the current revision.
- `tags` is one EXISTS per pattern on the memory's current tags.
- Comments are left out unless `include_comments`.
- A task or comment is left out when it, or a task above it, is deferred (task-52): marked `deferred`, or with a `deferred_until` still in the future, so a passed deferral hides nothing. A comment can have 8 tasks above it, so this is a fixed chain of 8 primary key joins.

**Access (search-20).** The visibility condition of `list_channels` becomes one function in `internal/store/channels` that takes, as a required argument, whether to ask for visibility or for `read`: the scope gate, the ACL's `read` bit, and for an inbox its owner and the `inboxes` setting. In that form an administrator gets no shortcut (access-11) and the `admins` group counts. It selects rows before the order and the limit. Each channel on the page is then decided again with `access.MayRead`, the one decision point, and a hit it refuses is dropped. So the SQL can only narrow, and an error in it cannot show an unreadable item. A `channels` filter naming a channel the caller cannot read finds nothing and says nothing.

**Order (search-17, search-18).** Flagged memories come last, then by score or by time, then by `seq`. The score comes from the hit alone, never from other items: `ts_rank` on Postgres, `SCORE` with the `COUNT` algorithm on Oracle. It is comparable only within one answer.

- `newest` is `seq`, highest first: the server never lets `created_at` go back, so the two orders are the same. It pages with the existing cursor form: the flag and the `seq` of the last hit.
- `relevance` returns one page of at most 50 hits and no cursor. See "Contract changes", item 2.

**Snippets** are cut in Go from the text of the hits on the page, around the first match.

`search`, `get_memory` and `get_memory_history` join the operations that the per-identity limit on concurrent requests counts (api-30).

## Serving, feedback and pruning (step 3)

- **Serves (memory-30, memory-32).** After an agent's `get_memory` or `search` has its answer, one UPDATE raises `served_count` and sets `accessed_at` for those memories, once for each. It runs before the request gives up its place in the concurrency limit, with a short lock wait. If it fails, the failure is logged and the answer is still returned.
- **`memory_feedback`** resolves all its ids in one read and decides each channel, then applies every pair in one transaction. Every id that is not a live memory the caller may read is the same `not_found`. It writes no message. Feedback, a restore and a cleared flag are logged with the caller's and the memories' ids.
- **`restore_memory` and `clear_memory_flag`** are for humans with `write`. They change the head only: no revision and no message.
- **Pruning (memory-40)** is a second duty of the maintenance loop, after the task sweep and under the same lease: one UPDATE per rule, in batches of 100, that sets `pruned`. The settings are those of the contract.
- **A pruned memory does not exist for an agent (memory-41).** One condition, used by every memory read and write, by search, and by `get_history` on a memory channel.
- **Locks.** These updates lock memory heads only and take no counter. Two that name several of the same memories can deadlock; the store already retries that, and they run through its retrying transaction. An edit or a delete holds the channel row and one head.

| Again, overlapping, or after a failure | Result |
|---|---|
| Pruning pass | It selects memories that are not pruned: a second pass changes nothing, and two passes wait on the rows. A failed batch rolls back, and the next pass takes it up. |
| Serve update | A crash before it loses that count. Nothing else depends on it. |
| Feedback | One transaction. A retry with the same `Idempotency-Key` does not count twice; without a key it does. |

## Security notes

- Search is the first read that crosses channels. Its guard is the SQL condition and then `access.MayRead` for each channel. Tests cover a scoped agent, a revoked entry, another identity's inbox, `inboxes` disabled, and a deleted channel.
- The SQL condition alone decides the length of a page and whether there is another. The test that compares it with `access.MayRead` is therefore required, and includes an administrator without `read`.
- **One team's words never change another team's answer.** On Oracle the default score and the default prefix limit both would: by writing words of its own and searching, an agent could learn whether any other team, or a human's inbox, holds a given word. The `COUNT` score and the removed limit close this. A test writes the same words in a second team's channel and expects the same hits, scores and order.
- **Remaining risk, accepted by Eric (2026-12-26): timing.** On both engines a search takes slightly longer when unreadable items match, because each is found and then dropped. By repeating one search a few thousand times, at minutes per guess under the rate limit, an agent could in principle tell whether any other item on the server holds a given word. It learns nothing else: not where, whose or how often. Closing it needs an index per team.
- One identity can make the database work with broad prefixes. The concurrency limit holds it to two searches at a time, and a search is cancelled when its client leaves. No further cap is added (moratorium).
- An agent with only `read` can flag a memory or serve it often enough to have it pruned (memory-31, memory-40). Pruning deletes nothing, a human can restore the memory, and the log says who gave the feedback. Serves are not logged.
- The query is never logged, nor any engine error text that could repeat it.
- When `redact_message` is built, it must delete the message's search row in the same transaction. Retention and the channel purge must too: the schema cannot catch an orphan search row.
- The prepared words hold the text of items. They are deleted with the item in the same transaction, and never returned or logged. Oracle's own index tables may keep a deleted item's words until it cleans them up; only the database owner can read those.
- A secret written into a memory is removed with `delete_memory`, which exists from step 1.

## Contract changes

Made in one commit with `api/openapi.yaml`.

1. **search-37:** a committed item is normally found within 5 seconds, not 2 (Eric, decision 3). Still not gated.
2. **search-18:** `relevance` returns one page of at most 50 hits. Today the contract promises up to 1000 hits over a set fixed at the first page. Scores move as the index changes and the set does not fit in a cursor, so the server would have to store each search's result. An agent that needs more narrows its query or uses `newest`, which pages without limit.
3. **search-14:** `prefix_too_broad` goes. A prefix is never refused for matching too many words, because such a refusal tells one team about another team's words. If Oracle fails to expand one all the same, the answer is the ordinary server error. The decision "Search counts and prefixes are global" and the text in `api/openapi.yaml` change with it.
4. **api-30:** the stored-size charge and the limit on concurrent requests also cover the memory operations, and the latter covers `search`.
5. **memories.md:** an operation on a channel of another kind is `validation`; an edit that changes nothing writes nothing; a history page holds at most 1 MiB.
6. **task-52:** search no longer reports how many deferred tasks it left out; `list_tasks` still does, and `deferred_left_out` leaves the search response. The count needs a second pass over every match, and `include_deferred` shows them.

## Deployment

On Oracle the schema owner needs the role `CTXAPP`, granted once by the database administrator before the schema is applied. `docs/deployment.md` says so, and `admin schema apply` fails with a message naming the role when it is missing. The test runs' owners get it from `am_test_admin`, which can already grant it. Postgres needs nothing new.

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
- **`internal/words`:** a table of texts and queries (accents, decomposed input, Chinese, Japanese and Hindi text, `z`, words of 64 and 65 bytes, operator characters and reserved words of both engines), and the same table run through both engines, which must agree on what matches.
- **search-20, search-21:** the cases under "Security notes", and the SQL condition compared with `access.MayRead` over every combination of caller, ACL and channel kind in the fixture.
- **task-52:** a match under a deferred parent is left out, and so is a comment on a task 8 deep whose top task is deferred. A claim leaves the task's `words` row as it was.
- **memory-40, memory-41:** each rule on both sides of its limits, a setting of 0, and every agent operation on a pruned memory.
- Tests that search on Oracle poll until the item is found, for at most 30 seconds.

## Defaults I chose

1. Expiry (memory-43) waits for the retention slice.
2. Serves are written directly after each read, not collected in memory.
3. Restoring a memory and clearing its flag write no revision.
4. Feedback decides access inside its transaction without locking the channels: feedback racing with a lost permission counts as given just before.
5. The bootstrap file keeps refusing kind `memory`.
6. Prefix search (`word*`) stays. The complexity review proposed dropping it, which would store each word once instead of twice. It is how an agent finds a commit from its short hash.
