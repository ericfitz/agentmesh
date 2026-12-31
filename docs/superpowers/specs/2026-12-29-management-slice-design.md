# Management slice: channels, ACLs, redaction and scopes

Status: design by the lead, 2026-12-29, inside the goal Eric set that day. Rules are cited by number from `docs/contract/`; source references are to `main` at `1ce09af`.

## Decisions made by Eric (2026-12-29)

1. **Retention overrides are stored, not enforced.** `set_channel_retention` saves and returns the overrides. The server still deletes nothing by age; the retention slice adds that. The API document and the deployment guide say so.
2. **A scope is retired only after it is `done`.** `retire_scope` on an `open` scope is `conflict` (not retryable), so one mistaken call cannot remove a working team.

## Goal and non-goals

Goal (use case 2): a controller creates channels and scopes, changes who may use them, and removes them when a project ends. Today it can create both and change neither.

The slice builds ten operations: `get_acl`, `change_acl`, `rename_channel`, `delete_channel`, `set_channel_catchup_bound`, `set_channel_retention`, `redact_message`, `list_scopes`, `mark_scope_done` and `retire_scope`; and the purge of deleted channels (channel-12).

Not in this slice:

- Deletion by age: chat, task revisions, memories, idle channels (channel-13, channel-17, task-70, memory-43).
- The `relay` permission. Naming it in `change_acl` answers 501, as in `create_channel`, until relayed sends exist.
- The `users` and `admins` lists, human identities, peek, tags, statuses and health.

## Schema

`0001_foundation.sql` is edited in place on both engines with matching statement sequences.

- **`channels`** gains `catchup_max_messages` (1 to 10000) and `chat_days`, `task_revision_days`, `memory_days`, `idle_days` (1 to 36500), all nullable.
- **`messages`** gains `detail`, a nullable text of at most 262144 bytes: the typed member of an `acl_change` or `notice` message (message-13), as the JSON the API returns. It is present exactly for those two types. An ACL of 1000 entries takes about 78 KB, and a message holds two. The server alone writes and reads it, whole; nothing queries inside it, so no child table is needed.

## Access

`internal/access` gains three requirements. Each keeps the order of access-01: scope gate, visibility (`not_found`), then permission (`forbidden`).

| Operation | Requirement |
|---|---|
| `change_acl`, `rename_channel`, `delete_channel`, `set_channel_catchup_bound`, `redact_message` | `admin` on the channel; a server administrator holds it (access-11) |
| `get_acl` | `read` on the channel, or a server administrator (access-21) |
| `set_channel_retention` | a server administrator, on a channel that exists |
| `list_scopes`, `mark_scope_done`, `retire_scope` | a server administrator |

Every mutation decides twice, before the transaction and again on the locked rows, as every existing handler does. An inbox is refused with `conflict` after the decision, for rename, delete and ACL change (channel-09).

## Operations

**`get_acl`.** Entries as `Store.ACL` orders them. An inbox answers its owner with `read` and `visible_to_owner` with `write` (channel-08).

**`change_acl`.** Locks the caller and the named identities in ascending id, then the channel. Reads the ACL, applies the entries, and compares.

- An identity the caller may not see is `not_found` (access-20), worded like a missing one. For a retired identity only removing its entry is allowed, else `validation`: its entry grants nothing (identity-55).
- access-19: an agent that is not an administrator may not take any permission from an entry naming a human, an administrator, `admins`, `humans` or `everyone`. The kinds and flags are read from the locked rows. One refused entry refuses the whole request.
- The same principal twice, or more than 1000 entries afterwards, is `validation`.
- A change that leaves the ACL as it was writes nothing. Otherwise the changed entries and one `acl_change` message with the entries before and after are written in the same transaction.
- The stored size of that message is charged to `rate_write_bytes_per_minute` in the transaction, so a refusal writes nothing: a one-entry change on a large ACL stores up to 156 KB. This follows Eric's ruling of 2026-12-25 on stored bytes.

**`rename_channel`.** Takes the namespace locks of `create_channel` (`LockScopes`) for the new name, then the caller, then the channel. The scope never changes (access-32): the new name must resolve to the channel's own scope, or to none for an unscoped channel, else `validation`. The lookup is split out of `scopeFor`, which itself refuses a `done` scope. A taken name is `conflict`. Writes a `renamed` notice. The same name again writes nothing. A `done` scope allows it (access-34).

**`delete_channel`.** Takes the `bootstrap` lock row, the caller, then the channel, and hides it (`Store.Hide`). `Hide` also removes the channel's bootstrap binding, in one place for every caller (identity-68, #102). The lock row keeps a starting replica from seeing a binding whose channel has just gone. No message is written: nobody could read it.

- A repeat, with or without the same idempotency key, answers `not_found`: the channel is gone, and a replay is authorized again (api-51).
- A task of another list that names a task of the deleted channel shows it as `missing`, and as a blocker it counts as resolved (task-23), from the moment of the delete and not only after the purge.

**`set_channel_catchup_bound`.** Stores or clears the value. `open_session` uses the lowest of the server setting, the channel's value and the session's request, per channel (delivery-41 to delivery-43).

**`set_channel_retention`.** Replaces all four values; an absent one is cleared. Accepted on every channel kind.

**`redact_message`.** The message must be on the named channel, else `not_found`. A type other than `chat` is `conflict`. In one transaction: subject and content become NULL, `redacted` is set, `size_bytes` becomes 1, the metadata and search rows are deleted, and a `redacted` notice is written. A redacted message again writes nothing. This is the only statement that updates a message (message-03); it lives in its own `redact.go`, which `messages_ast_test.go` skips by name.

**`list_scopes`.** By id, paged with the shared cursor (api-40, api-41).

**`mark_scope_done`.** Locks the scope row, then the caller. `open` becomes `done`. `done` succeeds and changes nothing; `retired` is `conflict`.

**`retire_scope`.** Its handler lives in `internal/handlers/identity`, beside `retire_identity`, whose seams and error mapping it uses. One transaction:

1. Read the scope. Missing is `not_found`; `retired` succeeds and changes nothing; `open` is `conflict`.
2. List its live agents. The list is complete: creators check the state under the scope's row lock, so none can appear once `done` is committed.
3. Lock in the global order: the `bootstrap` row, the `admins` row, each agent's bound enrollment tokens (`LockForRetire`), the scope row, then the caller and the agents in ascending id. Check the caller and the state again.
4. Hide the scope's live channels in ascending id, inboxes included.
5. Retire each agent with the existing `identities.Store.Retire`.
6. Mark the scope retired.

`shortcut:` the whole retirement is one transaction with a 60-second limit. Past it the request answers `unavailable` and nothing has changed. Retiring agents one by one first makes the last step small. Split it into batches when a real scope reaches the limit.

## Purge

A maintenance pass, after the task and memory passes, removes what a hidden channel left, inboxes of retired identities included: messages with their metadata and search rows, tasks and memories with their revisions, cursors, subscriptions and ACL entries, and last the channel row. Each transaction removes at most 500 parent rows. A task goes only when no other task names it as its parent, and the pass repeats until none is left. A second run, or one after a crash, continues with what is left, because the channel row goes last. Overlapping runs are excluded by the maintenance lease, and a lost lease only makes a statement find fewer rows. Only a channel with `deleted_at` set is ever chosen, and each delete repeats that condition.

## Messages

`history`, `receive` and `watch` already carry every message type. They gain the `acl_change` and `notice` members, read from `detail`. A session named by the request is recorded on the message (message-04). Both types are written under the channel's row lock with the counter taken last, like every message.

## Audit

`change_acl`, `set_channel_catchup_bound`, `set_channel_retention`, `mark_scope_done` and `retire_scope` write an audit line (log-05). `delete_channel` does too: the delete removes the channel's own record of itself. log-05 gains the delete and the catch-up bound.

## Accepted by default (from the security review of this design)

- A channel admin may rename or delete a channel the bootstrap file declares. After a rename, or a delete and a new channel of that name, the next start reports a conflict until the operator edits the file (identity-68). The operator gave that `admin` in the file.
- `get_acl` and `acl_change` show every entry by identity id, never by name, also one naming an identity a scoped reader may not see. A scoped agent cannot remove such an entry, even with `admin` on the channel; an administrator or an unscoped identity holding `admin` can.

## Contract changes

- access-34: retiring needs `done`; repeats; the `conflict` cases.
- access-23: a change that changes nothing writes no message.
- api-30: the stored size of an `acl_change` message is charged.
- channel-16: overrides are stored; deletion by age is not built yet.
- log-05: channel deletion.
- `api/openapi.yaml`: the same facts in the descriptions. No schema or status code changes.

## Tests

- A `TestRule_` test per rule above, in the store on both engines or in the API suite.
- Refusals tested, because accepting them would be a security hole or lose data: every requirement for a caller without it and for one who may not see the channel; access-19 for each protected principal; access-20; an inbox; retiring an open scope; a redacted message's text absent from history, receive and search; the purge leaving a live channel alone.
- One race on two connections: two ACL changes on one channel. The store tests already cover a create against a closing scope and a send against a hide.
- The curated CATS gate covers the ten operations.

## Work split

| Part | Content | Needs |
|---|---|---|
| 1 | Contract, schema, access requirements, `detail` on messages | none |
| 2 | `get_acl`, `change_acl` | 1 |
| 3 | `rename_channel`, `delete_channel`, catch-up bound, retention overrides | 1 |
| 4 | `redact_message` | 1 |
| 5 | `list_scopes`, `mark_scope_done`, `retire_scope` | 1 |
| 6 | Purge of deleted channels | 1 |

Each part is one branch, merged into `agentmesh/management`. That branch gets the reviews, `make check` and, since the schema and dialect SQL change, `make release-check` before it reaches `main`.
