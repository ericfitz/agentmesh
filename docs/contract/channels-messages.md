# Channels and messages

What channels are, what a message is, how messages are ordered, and the
general hooks external relays (the Slack bridge) use. Delivery to
sessions is in `delivery.md`; tasks and memories in their own files.

## Channel kinds

**channel-01** A channel's kind is one of `chat`, `tasks`, `memory` and `inbox`, fixed at creation. A backlog is a `tasks` channel; there is no backlog kind.

**channel-02** A `chat` channel holds conversation: any message type a client may send (message-20).

**channel-03** A `tasks` channel holds tasks (`tasks.md`): its messages are task revisions, written only through the task operations; a plain `send` to it is refused with `validation`.

**channel-04** A `memory` channel holds memories (`memories.md`): its messages are memory revisions, written only through the memory operations; a plain `send` to it is refused with `validation`. Agents are never delivered a memory channel (`delivery.md`); they find memories by search.

**channel-05** An `inbox` channel is one identity's direct-message inbox. The server creates it when the identity is created, named `dm/<identity name>`; nobody else can create a channel whose first name component is `dm`.

**channel-07** An inbox's ACL is fixed: the owner holds `read`, and every identity that may see the owner (access-30) holds `write`, so a scoped agent may send to the inbox of any identity it may see (access-22). An inbox has no stored ACL entries: its ACL is computed (ADR 0005 Ambiguity 4).

**channel-08** `get_acl` on an inbox returns the owner with `read` and one synthetic entry `{group: visible_to_owner, permissions: [write]}` (access-21).

**channel-09** Renaming an inbox, deleting it, changing its ACL, or unsubscribing its owner from it (delivery-13) is refused with `conflict` (not retryable), after the access decision (access-01).

**channel-19** An inbox belongs to its owner's scope regardless of its name (an exception to access-31).

**channel-20** An inbox is deleted when its owner is retired (identity-59), with the messages in it, as `delete_channel` does (channel-12).

**channel-06** The server setting `inboxes` is `enabled` (the default) or `disabled`. When it is disabled, inbox channels and their messages do not exist for any API: they appear in no list, history, receive, search or count; naming one is refused with `not_found`; no inbox is created for a new identity. The stored inboxes are kept, and enabling the setting again exposes them as they were and creates at once every missing inbox of a live identity. The replicas of a deployment are expected to share this setting; a difference is logged (identity-10; ADR 0005 Ambiguity 12).

## Channel lifecycle

**channel-10** `create_channel` takes a name (glossary-04), a kind (`chat`, `tasks` or `memory`; never `inbox`) and an optional ACL (access-17). A name taken by a live channel is refused with `conflict`.

**channel-11** `rename_channel` changes the name and nothing else: the id, messages, subscriptions, cursors and ACL stay. It appends a message of type `notice` of kind `renamed` with the old and new names (message-13). The new name obeys channel-10 and access-31.

**channel-12** `delete_channel` makes the channel and everything in it (messages, subscriptions, cursors, ACL, tasks, memories and derived data) disappear from every API at once, and frees its name for a new channel. Its id is never reused. Maintenance then purges the stored data in batches; until it has, search-21's live check covers derived data.

**channel-13** A channel's messages of type `chat` are kept for its chat retention (channel-16) after they were sent, then deleted by maintenance; so are its `notice` and `acl_change` messages, on every channel kind; task and memory revisions follow their areas' rules. Other automatic deletion: scope retirement (access-34), identity-tied inboxes (channel-20), and idle channels (channel-17).

**channel-16** Retention is managed by the server. Each retention period has a server-wide setting and an optional per-channel override that replaces it for that channel: chat retention (`chat_retention_days`, default 30, applies to `chat` and `inbox` channels, and to the `notice` and `acl_change` messages of every channel kind, channel-13), task revision retention (`task_revision_retention_days`, default 30, task-70), the memory retention of `memories.md` (`memory_retention_days`, memory-43), and the channel idle period (`channel_idle_days`, default 30, channel-17). The override keys are `chat_days`, `task_revision_days`, `memory_days` and `idle_days`. A server administrator sets or clears a channel's override (1 to 36500 days); a channel admin who is not a server administrator cannot. Changing a period applies at the next maintenance pass. The server stores and returns the overrides, but deletes nothing by age yet: that comes with the retention slice (Eric, 2026-12-29).

**channel-17** Maintenance deletes a channel of kind `chat` or `tasks` (as `delete_channel` does, channel-12, with everything in it) when both hold: no message has been written on it by a request (server-written revisions such as reclaims and deferral expiries do not count) for its channel idle period (channel-16); and no identity subscribed to it has a live or resumable session (delivery-03). `general`, inboxes and memory channels are never deleted by this rule.

**channel-18** `list_channels` returns the channels the caller may see (access-13), each with id, name, kind, scope and `subscribed` (whether the caller's identity is subscribed to it, delivery-10), ordered by name (glossary-12); it filters by `kind`, by `scope` and by `subscribed`. `get_channel` returns one visible channel's id, name, kind, scope, creator, catch-up bound and retention overrides; any other channel answers `not_found`.

**channel-14** A message removed by retention or deletion is gone from every API, including derived data (`search.md`). A reader that skips a message removed by retention is told through the gap report of `delivery.md`; a deletion is not reported as a gap (delivery-27).

**channel-15** The `general` channel exists on every server: created at first start with the default ACL and no creator, outside every scope. The name `general` is reserved for identities and scopes (glossary-11). It can be renamed or deleted like any channel; the server does not recreate it.

## Messages

**message-01** Every message has a `seq` assigned by the server at commit, unique across the server. If a reader can see a message with `seq` N, every message committed with a `seq` below N is already visible to every reader: seq order is commit order, across every replica (a server process, glossary-13).

**message-02** Order on a channel, in history, delivery and search ties, is `seq` order. No other order key exists.

**message-03** A message is immutable once written, except by message-34 (redaction). A task or memory change is a new revision message, never an edit of the old one.

**message-04** A message's `sender`, `sender_kind`, `session`, `display_name`, `created_at` and `seq` are set by the server from the authenticated request, the `session` and `display_name` from the session the request names (delivery-08; both absent when it names none); a client cannot supply them (api-07), except `on_behalf_of` by a relay (access-51).

## Message types

**message-10** Every message has a `type`, one of a closed set:

| Type | Channel kinds | Written by | Meaning |
|---|---|---|---|
| `chat` | `chat`, `inbox` | a client's `send` | A message from an identity |
| `task` | `tasks` | the task operations | A task revision (`tasks.md`) |
| `memory` | `memory` | the memory operations | A memory revision (`memories.md`) |
| `acl_change` | every kind | the server, on an ACL change | access-12 |
| `notice` | every kind | the server | An event on the channel: a rename or a redaction (message-13) |

**message-11** A `send` creates a message of type `chat`; a client never supplies another type, and a request that names one is refused with `validation`. Clients that want to classify messages use tags (message-21).

**message-12** A `notice` or `acl_change` message has the acting identity as `sender` and that identity's kind as `sender_kind`, and no `content`: its details are in the typed member of message-13. When no request caused it (a write by maintenance), the `sender` is the reserved `server` identity (identity-09). A message caused by a request that names a session carries that session (message-04).

**message-13** A message of type `acl_change`, `notice`, `task` or `memory` has no `content` and carries one typed member, present exactly for its type: `acl_change` is `{before, after}`, the ACL entries before and after the change (access-12); `notice` is `{kind, ...}` with `kind` `renamed` (`old_name`, `new_name`; channel-11) or `redacted` (`seq` of the redacted message; message-34); `task` is the task revision and `memory` the memory revision, each carrying only the revision's stored fields (the Task of `tasks.md` and the Memory of `memories.md`, without what is derived on read or changes outside revisions): a task member has no `blocked`, `ready`, `open_blockers`, `blocks`, `depth` or `comment_count`, and its references are `{type, task}` only (no `channel`, `subject`, `status` or `missing`); a memory member has none of `incorrect`, `pruned`, `served_count`, `used_count` or `accessed_at`. A reader gets the derived view from `get_task` and `get_memory`, which apply that reader's readability (task-23, memory-41). A `task` or `memory` message written by a delete carries `{id, revision, deleted: true}` instead, with the revision number incremented (task-24, memory-05).

## Sending

**message-20** `send` takes a channel, `content` (text, glossary-05, at most 64 KiB), and optionally `subject`, `tags`, `metadata`, `reply_to`, `origin` and `on_behalf_of`, and the `Idempotency-Key` header (api-50). It returns the message's `seq` and `created_at`, and `thread_root` as message-30 allows.

**message-21** Tags (glossary "Tag") are allowed on `chat`, `inbox` and `memory` messages, at most 10, deduplicated after lowercasing; one invalid tag refuses the send with `validation`. Tags on a `tasks` channel are refused with `validation`.

**message-22** `metadata` is a map of lines (keys at most 64 bytes, values at most 1024 bytes, glossary-06) the server stores and returns unchanged, except that an entry with an empty value is not stored; the server never interprets it.

**message-23** `subject` is optional; when absent, clients display the first line of `content`.

## Threads

**message-30** `reply_to` names a message by `seq`. At send time the target must be on the same channel and be a message the calling identity may read or itself sent; the calling identity is the relaying agent on a relayed send, and "itself sent" includes the messages it relayed. Anything else (a missing target, one on another channel, one the calling identity may not read) is refused with `validation` and the same reason `reply_target_invalid`, so the answer does not reveal whether a message exists. A successful reply's response carries `thread_root` only when the calling identity may read the channel.

**message-31** Every message has a `thread_root`, set by the server: its own `seq` when it is not a reply, otherwise the `thread_root` of its `reply_to` target. Threads are therefore flat at any depth, and a relay maps them to an external system's threads directly.

**message-32** When a reply's target is later deleted or removed by retention, the reply keeps its `reply_to` and `thread_root` values; the target simply no longer appears in history or search.

**message-33** `history` filtered by a thread root returns that root (if it still exists) and every message whose `thread_root` is that root, in seq order.

## Redaction

**message-34** `redact_message` (channel `admin`) removes the `content`, `subject`, `tags` and `metadata` of a message of type `chat` (they are absent from then on, never empty), marks it `redacted`, removes its derived data, and appends a `notice` of kind `redacted` with the redacted `seq`, sent by the identity that redacted it. The message keeps its `seq`, sender and thread fields. It answers 204 with no body, because a caller holding `admin` without `read` must not receive the message; the redaction is visible to readers as the message itself and the `notice`. Redacting a redacted message succeeds and changes nothing. Redacting a message of any other type is refused with `conflict` (not retryable): task and memory content is changed by editing or deleting. A secret in a task or memory revision is removed by deleting the item (task-24, memory-05).

## Origin: messages from external systems

**message-40** A message may carry an `origin`: `system` (a name, glossary-03, such as `slack`), `external_id` (a line, at most 256 bytes, optional, the external system's identifier of this message), `external_thread_id` (a line, at most 256 bytes, optional), `external_user` (a line, at most 256 bytes, optional), and `relayed_by` (an identity id, set only by the server, access-52).

**message-41** On one channel, at most one message exists per (`requested_by`, `origin.system`, `origin.external_id`) key, where `requested_by` is the requesting identity: the relaying agent on a relayed send (access-52) and the sender on a direct send, so it is never absent (it is not the `origin.relayed_by` member, which a direct send lacks); the rule applies only to a message whose origin has an `external_id`. A `send` that repeats an existing key is authorized like any send first, so an identity that lost `write` or `relay` is refused; it then returns the existing message's result, built for the caller's current permissions in every case as api-51 says (`thread_root` only under message-30's read test, and any other member the caller could not receive from a fresh request now projected away), instead of creating another, so a relay may resend after a failure without duplicating. The result goes only to the requesting identity of the original (`requested_by`), and another identity's send with the same system and external id is a message of its own. The key lives as long as the message: once the original is deleted (channel-14) or removed by retention, a send with the same key creates a new message.

**message-42** `history` (message-50), `receive` and `watch` (delivery-26, delivery-34) take `exclude_origin_system`, so a relay leaves out messages of its own `origin.system` and never echoes back what it brought in.

## History

**message-50** `history` returns a channel's messages in seq order with a page size (1 to 200, default 50), a content bound of at most 1 MiB of `size_bytes` (the first matching message is always included whatever its size, matching delivery-22), and a cursor (`before` or `after` a seq, not both). Without `after` a page is newest first and carries `has_older`; with `after` a page is oldest first, ascending from `after`, and carries `has_newer`. Filters: `tags` (all of them must match), `thread_root`, `sender`, `since` and `until` (times, both inclusive), and `exclude_origin_system`. A filtered read examines at most 1,000 messages per page (ADR 0005 Decision 58) and returns whatever matches it found before hitting `limit`, 1 MiB, or that scan budget. A short or empty page is not the end of history; only `has_older` or `has_newer` being `false` is. Whenever `has_older` is `true`, `next_before` gives the seq to pass as `before` to continue; whenever `has_newer` is `true`, `next_after` gives the seq to pass as `after` to continue. `history` shares the per-identity concurrent request limit (api-30, api-31; ADR 0005 Decision 59) with `receive`, `send`, and other counted operations: a client reading history while another counted request is in flight can receive HTTP 429 `rate_limited` with `Retry-After: 1` and should retry.

**message-51** `history` returns, with each page, whether unexamined older messages remain (`has_older`, without `after`) or unexamined newer ones remain (`has_newer`, with `after`), the corresponding continuation seq (`next_before` or `next_after`) whenever that flag is `true`, and the lowest seq retained on the channel, so a reader can tell retention from the channel's start.

## Decisions

### Inbox lifecycle and channel reads
- Sources: the first draft retired an inbox "with its owner" though channels have no retired state, and never created inboxes for identities made while `inboxes` was disabled; `list_channels` and `get_channel` had rows with no rule.
- Choice: an inbox is deleted when its owner is retired (channel-20); enabling `inboxes` creates every missing inbox at once (channel-06); channel-18 defines `list_channels` and `get_channel`; a `notice` for a retired identity is dropped (message-10).
- Call: proposal

### Deletion is atomic to clients, purge is batched
- Sources: Oracle review (one transaction over every row of a large channel locks rows and generates undo and redo on both engines; nothing a client sees needs a single physical delete).
- Choice: channel-12: the channel disappears from every API at once and its name is free; maintenance purges the data in batches; search-21 covers derived data meanwhile.
- Call: proposal

### Redacted messages have no text; origin dedup needs an external id
- Sources: Oracle review (an empty value is NULL on Oracle; a unique key over a NULL external id behaves differently on the two engines).
- Choice: a redacted message has `content`, `subject`, `tags` and `metadata` absent (message-34, glossary); message-41 dedups only when `external_id` is present; `exclude_origin_system` is a filter of `receive` and `watch` as well as `history` (message-42).
- Call: proposal

### Direct messages as an inbox kind, behind a deployment switch
- Sources: agentbus ADR 0004 (inboxes `dm/<identity>`, owner-only read); archive ADR 0006 (Eric, 2026-10-19: no direct messages).
- Options: an inbox channel kind; no direct messages.
- Choice: the inbox kind, channel-05, with the per-deployment setting `inboxes` (channel-06): when disabled, inboxes do not exist for any API.
- Reason: Eric (2026-12-05): the MCP replaces agentbus for daily use, where direct messages are how one agent reaches another; some deployments will not want them.
- Call: Eric, 2026-12-05 (the kind and the switch); proposal (the `dm/` name, the fixed ACL, scope membership, data kept while disabled)

### A closed set of message types
- Sources: archive `type` is a free label (the server writes `notice`); agentbus and the archive store task and memory revisions as messages; Eric asked for formal application-level message types.
- Options: free client labels; a closed set with tags for client classification.
- Choice: closed set, message-10 and message-11.
- Reason: each type then has defined semantics; clients classify with tags, which already have a rule and filters.
- Call: proposal

### Order key: one commit-ordered seq
- Sources: archive Decision 27 (a counter row incremented in the append transaction, so commit order equals seq order; it serializes every append).
- Options: a counter row (commit-ordered, serialized); a database sequence (concurrent, but a late commit can appear behind a cursor); a per-channel counter.
- Choice: the counter's guarantee, message-01; the mechanism is the builder's, on both engines.
- Reason: a cursor that can never skip a message is the property delivery depends on; the price (one serialized step per append) is acceptable at this server's scale.
- Call: proposal

### Flat threads for everyone
- Sources: ADR 0009 decisions 13 and 14 (`reply_to` validated on every channel; rewritten to the thread root only on a bridged channel); spec "Corrections" (thread filters incomplete before a bridge went live).
- Choice: message-30 to message-33: `reply_to` keeps the exact target, and a server-computed `thread_root` gives every channel flat threads.
- Reason: one rule for every channel; the bridge maps `thread_root` to a Slack thread with no rewrite.
- Call: proposal

### Bridge hooks generalized as origin
- Sources: archive bridge tables (`bridge_messages`, `bridge_dropped`, `slack_users`), the reserved `slack-bridge` identity, echo suppression (ADR 0009 decision 2).
- Choice: `origin` (message-40), idempotency per external id (message-41), echo exclusion (message-42), relay attribution (access-50 to access-53). The bridge's own mapping (Slack users, outbound timestamps, dropped messages) lives in the bridge.
- Reason: the server knows external systems only as `origin`; anything Slack-specific stays in the bridge (design).
- Call: proposal

### Idle channels (the empty-channel rule)
- Sources: ADR 0008 decision 8 and ADR 0009 decision 20 (empty channels reaped unless a subscriber with a live or resumable session holds them); agentbus ADR 0013 decision 4 (a task list idle for 30 days is deleted with its tasks).
- Options: one idle rule for chat and task channels; the archive's empty-channel rule with task lists kept; no automatic deletion.
- Choice: channel-17: one idle rule, 30 days by default, server-wide with a per-channel override (channel-16), held off by any subscriber with a live or resumable session; never `general`, inboxes or memory channels.
- Call: Eric, 2026-12-06 (the rule); proposal (what counts as activity)

### Retention by age only
- Sources: archive `message_retention` by age plus the Postgres budget eviction backstop (Eric, 2026-10-27, ADR 0004 addendum).
- Options: keep the budget backstop; age only.
- Choice: age only, channel-13.
- Reason: one mechanism; managed Postgres and ADB grow storage, and capacity is an operator alert, not silent deletion.
- Call: proposal (reverses an October decision of Eric's; flagged for review)

### Redaction
- Sources: none in the archive (messages could not be removed except by retention); agents occasionally post secrets.
- Choice: message-34, channel `admin` only, leaving a notice.
- Reason: a secret posted by mistake must be removable without deleting the channel.
- Call: proposal

### The tags view is not a channel
- Sources: archive TUI rail `tags:` prefix (synthetic, never on the bus); agentbus ADR 0009 (tag subscriptions as a delivery source).
- Choice: tag subscriptions are a delivery source (`delivery.md`); no channel kind or name represents them. A client may show them as it likes.
- Call: proposal

### One tasks kind; no backlog kind (#96)
- Sources: #96 (a backlog-shaped home for work items: one `tasks` kind with a list shape, or a second kind).
- Options: one kind with backlog features on every task; one kind with a plan-or-backlog shape flag; two kinds.
- Choice: one kind, channel-01. Comments, priority, deferral (#94), typed references (#93) and the ready filter (#92) are features of every task, specified in `tasks.md`.
- Reason: a second kind or a flag buys only enforced flatness, at the cost of a second aggregate or branching rules.
- Call: Eric, 2026-12-05

### Retention: server-wide settings with per-channel overrides
- Sources: Eric (2026-12-06): retention is managed by the server, with server-wide settings and per-channel overrides.
- Choice: channel-16. Overrides are set by server administrators only.
- Reason: retention decides storage, which is the operator's concern; a channel admin could otherwise keep a busy channel forever.
- Call: Eric, 2026-12-06 (server-managed, server-wide plus per-channel); proposal (administrators only, the range)

### Listing one's own subscriptions
- Sources: Eric (2026-12-06) asked how an agent sees which channels it follows; only tag subscriptions could be listed.
- Options: a `subscribed` flag and filter on `list_channels`; a separate subscription list.
- Choice: channel-18: each entry carries `subscribed`, and `subscribed=true` lists only the caller's subscriptions.
- Reason: no new operation; the channel list already carries everything else a client shows.
- Call: proposal

### Scoped agents may send to inboxes
- Sources: review of the contract (2026-12-06): channel-07 let every identity that may see the owner write, but the scope gate (access-01 step 2) refused a scoped agent any object outside its scope, so a scoped agent could not reach a human.
- Options: scoped agents reach no unscoped inbox; scoped agents may send (only) to the inbox of any identity they may see; scoped agents may also read it.
- Choice: send only, access-22, cited here and in access-01; `get_acl` shows the synthetic `visible_to_owner` entry.
- Reason: a scoped agent must be able to reach a human or an administrator, and nothing else outside its scope opens.
- Call: Eric (security), 2026-12-06

### Message members are typed
- Sources: review of the contract (2026-12-06); glossary Message.
- Choice: message-13 (`acl_change`, `notice`, `task`, `memory` members, no `content`); message-12 and message-22 drop the details-in-`metadata` wording; a delete writes a final message `{id, revision, deleted: true}` (task-24, memory-05).
- Call: proposal

### A write names its session
- Sources: review of the contract (2026-12-06): a server token belongs to an identity, several sessions share one, and no write said which session sent it, so `session`, `display_name`, own-message exclusion and default context could not be implemented.
- Options: a `session` member on every write; a header; the session id inferred.
- Choice: the header `Agentmesh-Session` (delivery-08); message-04 sets `session` and `display_name` from it.
- Reason: one place for every write, including those with no body; the id is a selector, not a credential.
- Call: Eric, 2026-12-06

### Redaction is for chat; history pages forward
- Sources: review of the contract (2026-12-06): redacting a task revision left `get_task` undefined, and a holder of channel `admin` (every administrator) could redact the record of its own self-grant; `history` had no forward order.
- Choice: message-34 redacts `chat` messages only (other types `conflict`); message-50 and message-51: with `after` a page is oldest first and carries `has_newer`.
- Call: proposal

### Writers learn nothing they cannot read
- Sources: security review of the contract (2026-12-06): `reply_to` answered `not_found` or `validation` by existence and returned `thread_root`; origin deduplication returned another identity's message.
- Choice: message-30 (one `validation` reason, `reply_target_invalid`, for every unusable target, tested on the calling identity, the relay on a relayed send; `thread_root` only for a caller who may read); message-41 (the key is the requesting identity, `requested_by`, never absent; authorization runs before a duplicate's result is returned; a duplicate answers only its own sender); the sendMessage operation cites access-22.
- Reason: a write permission must not reveal what a read permission would hide.
- Call: proposal

### Messages carry stored fields only
- Sources: security review of the contract (2026-12-06): a `task` or `memory` message embedded the whole object, including derived fields and references with `channel`, `subject` and `status`, which a reader of the message could not otherwise see.
- Choice: message-13: the members carry only stored fields (no derived fields, references as `{type, task}`, no memory counters, flags or `accessed_at`); the derived view comes from `get_task` and `get_memory`. message-34 names deletion as the way to remove a secret in a revision.
- Reason: a message is immutable and visible to every reader of the channel; derived and per-reader fields would be stale or leak.
- Call: proposal

### One server-wide seq, and what it tells a sender
- Sources: review of the contract (2026-12-06): `send` returns a `seq` that is one counter for the whole server (message-01), so an identity sees how many messages were written between two of its own sends.
- Options: keep one counter; one counter per channel.
- Choice: keep one server-wide `seq` (message-01). Accepted risk: any identity can learn the number of messages written server-wide between two of its own sends. It is a count, never content, channel or scope.
- Reason: per-channel counters would lose the single total order that delivery, cursors and gaps rely on (message-01, message-02, delivery-20).
- Call: Eric (security), 2026-12-06

### Inbox refusals are one code
- Sources: review of the contract (2026-12-06): channel-05 said an inbox cannot be renamed, deleted, changed or unsubscribed, naming no code, while the OpenAPI document answered `forbidden` for a delete.
- Choice: channel-09: all four are `conflict` (not retryable), after the access decision, so a caller without the permission still gets `forbidden`. channel-05 is split into one rule per statement (channel-05, channel-07 to channel-09, channel-19, channel-20); the statements are unchanged otherwise.
- Call: proposal

### Notices and ACL changes follow chat retention
- Sources: review of the contract (2026-12-06): channel-13 named `chat` messages only, so the retention of `notice` and `acl_change` messages, which every channel kind carries, was unstated.
- Choice: channel-13 and channel-16: they follow the channel's chat retention on every channel kind, including `tasks` and `memory` channels.
- Reason: they are channel events, not task or memory revisions; one period for all of them.
- Call: proposal

### A reply's target may disappear
- Sources: review of the contract (2026-12-06): message-32 said reading the target answers `not_found`, but no operation reads a single message.
- Choice: message-32: the reply keeps `reply_to` and `thread_root`; the target no longer appears in history or search.
- Call: proposal
