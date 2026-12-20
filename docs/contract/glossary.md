# Glossary and entity model

The entities of agentmesh, their fields and the rules every area shares.
Later areas define operations and behavior; this file defines what the
things are. Field types are wire types: `id` is a positive integer that never exceeds 2^53-1 (api-02)
assigned by the server, `seq` is a positive integer that never exceeds
2^53-1 (api-02), `time` is an RFC 3339 UTC timestamp with millisecond
precision, `name` and `line` follow the text rules below.

## Text rules

**glossary-01** Every string the server stores is valid UTF-8 and contains no NUL (U+0000). A request that violates this is refused with `validation`.

**glossary-02** A *line* is a one-line text field. Besides glossary-01, a line contains none of: C0 and C1 controls (U+0000 to U+001F, U+007F to U+009F), the line and paragraph separators (U+2028, U+2029), the bidi embeddings and overrides (U+202A to U+202E), the bidi isolates (U+2066 to U+2069), and the bidi marks (U+200E, U+200F, U+061C). Every other character, including the zero-width joiner of emoji sequences, is allowed. A violation is refused with `validation`, never cleaned.

**glossary-03** A *name* is an identifier chosen by a caller (identity names, channel name segments, scope names, group names). A name (a name component) is 1 to 63 bytes of lowercase ASCII letters, digits, `.`, `_` and `-`, starts with a letter or digit, and is compared byte for byte. Anything else is refused with `validation`.

**glossary-04** A *channel name* is one to four name components joined by `/` (for example `general`, `general/agentmesh`, `tasks/reset`), at most 256 bytes in all.

**glossary-05** A *text* field (message content, task description, memory body) is multi-line: glossary-01 applies, line breaks and tabs are allowed, and the other characters glossary-02 lists are allowed too.

**glossary-06** An optional string field that is absent and one that is the empty string mean the same thing: the server stores and returns neither, and a response never contains an optional string field whose value is empty. A required string field that is empty is refused with `validation`. A map entry whose value is empty is never stored: on create it is dropped, and on an update it removes the key (api-04). So no stored value is ever empty. An empty array is absent too (api-04, except an ACL, access-23): a response never contains one, except a list operation's `items`, the `entries` of an ACL and the `messages` of a batch (api-04).

**glossary-07** Bounds are stated in bytes of UTF-8. A value over its bound is refused with `validation`, never truncated.

## Identity and time rules

**glossary-08** Every entity that can be renamed or referenced from another entity has an immutable `id` assigned by the server. References between entities use the `id`; names are labels that may change where an area allows it.

**glossary-09** Every time the server records (created, updated, expires, set) is the database server's clock at the moment of the write (one clock for every replica). The times a client supplies in a request are `leased_until` and `deferred_until`; a server token's and an enrollment token's expiry are set by the server (ADR 0005 Decision 31). A client-supplied time is converted to UTC and truncated to milliseconds before it is stored (finer precision is accepted and truncated), and compared with the database clock. A message's `created_at` is taken after its `seq` is assigned and never decreases in seq order: the server takes the greater of the database clock and the previous message's `created_at`.

**glossary-10** An `id` is never reused, even after the entity is deleted.

**glossary-11** The names `everyone`, `admins`, `humans`, `visible_to_owner` (ADR 0005 Decision 29), `server`, `general` and `dm` are reserved: an identity or a scope with one of them is refused with `validation`. A human name derived from an email (identity-33) that is reserved gets the suffix rule of identity-33.

**glossary-12** Every stored string compares and orders by its bytes (byte order), never by a locale or collation. This covers names, `rank`, tie-breaks (api-41) and every list order.

**glossary-13** A *replica* is one running server process. Several replicas may serve one database at the same time.

## Entities

### Identity

A principal that authenticates: an agent or a human; the one exception is the reserved `server` identity, which never authenticates (identity-08).

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | Immutable identity id |
| `name` | name | glossary-03 | never | Unique among all identities, retired included (identity-02) |
| `kind` | enum | `agent`, `human`, `server` | never | Fixed at creation; `server` is reserved (identity-07) |
| `admin` | boolean | n/a | never | The administrator flag |
| `scope` | id of a scope | n/a | absent when unscoped | Only agents may be scoped |
| `email` | line | 254 bytes | absent for agents | A human's address: given by an administrator at creation, else from the first sign-in |
| `issuer` | line | 512 bytes | absent for agents and, for a human not created by an administrator, until first sign-in | The provider's issuer: given when an administrator creates the human (identity-50), else recorded at first sign-in (identity-05) |
| `subject` | line | 256 bytes | absent for agents and until first sign-in | The provider's stable subject, recorded at first sign-in (identity-34) |
| `created_at` | time | n/a | never | n/a |
| `retired_at` | time | n/a | absent while live | Set when retired; a retired identity cannot authenticate and belongs to no group (identity-55) |

### Agent credential

A secret or public key set an agent proves possession of to obtain a server token. Defined in `identity.md`.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | n/a |
| `identity` | id of an identity | n/a | never | An agent |
| `kind` | enum | `client_secret_basic`, `private_key_jwt` | never | Defined in `identity.md` (identity-20) |
| `created_at` | time | n/a | never | n/a |
| `revoked_at` | time | n/a | absent while valid | n/a |

### Registration access token

The RFC 7592 bearer an agent uses to manage its own registration. Defined in `identity.md` (identity-67). Only its hash is stored.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | n/a |
| `identity` | id of an identity | n/a | never | An agent; at most one current token per agent |
| `created_at` | time | n/a | never | n/a |
| `revoked_at` | time | n/a | absent while current | n/a |
| `grace_until` | time | n/a | absent unless the token authorized the agent's latest client update | Until when the token is still accepted for client update (identity-72) |

### Enrollment token

A one-time or limited-use secret that lets a new agent register when registration is not open.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | n/a |
| `label` | name | glossary-03 | absent when none given | Identifies the token to administrators and in the bootstrap file |
| `identity_name` | name | glossary-03 | absent when any name may register | Binds the token to one name |
| `scope` | id of a scope | n/a | absent when unscoped | Registers the agent into the scope |
| `uses_left` | integer | 0 to 1000 | never | Counts down to 0 (identity-13) |
| `expires_at` | time | n/a | never | n/a |
| `created_at` | time | n/a | never | n/a |
| `replaces` | boolean | n/a | absent on an ordinary token | `true` on a reset token (identity-52): registering with it replaces the credential of the agent named by `identity_name` instead of creating an identity |
| `revoked_at` | time | n/a | absent while not revoked | Set by revocation (identity-54) |

### Server token

The opaque bearer every request carries. Only its hash is stored.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | n/a |
| `identity` | id of an identity | n/a | never | n/a |
| `expires_at` | time | n/a | never | n/a |
| `created_at` | time | n/a | never | n/a |

### Scope

A boundary that confines scoped agents. Defined in `access.md`.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | n/a |
| `name` | name | glossary-03 | never | Unique |
| `state` | enum | `open`, `done`, `retired` | never | Lifecycle in `access.md` |
| `created_at` | time | n/a | never | n/a |
| `done_at` | time | n/a | absent until done | n/a |
| `retired_at` | time | n/a | absent until retired | n/a |

### Group

A named set of identities an ACL entry may name. The groups are fixed: `everyone`, `admins`, `humans`; a fourth, `visible_to_owner`, appears only in the ACL an inbox returns and cannot be named in a request (access-02). Membership is derived (`access.md`), never stored. The `server` identity and retired identities belong to none.

### Channel

A named, ordered stream of messages of one kind.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | at most 2^53-1 | never | Immutable channel id |
| `name` | channel name | glossary-04 | never | Unique among live channels; may change (rename) |
| `kind` | enum | `chat`, `tasks`, `memory`, `inbox` (channel-01) | never | Fixed at creation |
| `scope` | id of a scope | n/a | absent when unscoped | n/a |
| `creator` | id of an identity | n/a | absent when server-created (`general`, inboxes) | Recorded, confers nothing (`access.md`) |
| `catchup_max_messages` | integer | 1 to 10000 | absent when unset | The channel's catch-up bound (delivery-41) |
| `retention` | map of period to days | keys `chat_days`, `task_revision_days`, `memory_days`, `idle_days`; 1 to 36500 each | absent when no override | Per-channel retention overrides (channel-16) |
| `created_at` | time | n/a | never | n/a |

### ACL entry

A grant of permissions on one channel to one identity or group.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `channel` | id of a channel | n/a | never | n/a |
| `principal` | identity id or group name | n/a | never | A group is `everyone`, `admins`, `humans` or, in an inbox's ACL only, `visible_to_owner` (access-02) |
| `permissions` | set of enum | `read`, `write`, `admin`, `relay` | never; an entry with no permission is deleted | n/a |

### Session

One running instance of an identity (one agent process, one TUI window), with its own delivery state. Each replica applies `max_sessions_per_identity` (default 10, range 1 to 100) to live sessions (delivery-47).

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | opaque string | 1024 bytes | never | Server-assigned |
| `identity` | id of an identity | n/a | never | n/a |
| `display_name` | line | 200 bytes | never | Unique among the identity's open and resumable sessions, not across identities (`delivery.md`) |
| `hint` | name | glossary-03 | absent when none given | Suggests the display name |
| `context` | map of line to line | as message `metadata` | absent when none | The session's default context for the revisions it writes (delivery-01) |
| `opened_at` | time | n/a | never | n/a |
| `lease_expires_at` | time | n/a | never | Extended by activity (`delivery.md`) |
| `closed_at` | time | n/a | absent while open | n/a |

The resume token is a secret returned once; only its hash is stored.

### Subscription

An identity's standing interest in a channel. Delivery to the identity's sessions follows it. Each replica applies `max_subscriptions_per_identity` (default 10, range 1 to 100) when adding subscriptions to live channels, excluding the identity's own inbox and the tag feed (delivery-45).

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `identity` | id of an identity | n/a | never | n/a |
| `channel` | id of a channel | n/a | never | n/a |
| `created_at` | time | n/a | never | n/a |

### Tag subscription

An identity's standing interest in messages carrying a set of tags on any channel it may read.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `identity` | id of an identity | n/a | never | n/a |
| `tags` | set of tag patterns | 1 to 10 | never | Matches a message carrying all of them |
| `created_at` | time | n/a | never | n/a |

### Cursor

How far one session has received on one channel (or on its tag feed). Defined in `delivery.md`.

### Message

An entry in a channel. Every write to a channel, including a task or memory revision, is a message.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `seq` | seq (integer) | 64-bit, at most 2^53-1 | never | The order key (`channels-messages.md`) |
| `channel` | id of a channel | n/a | never | n/a |
| `sender` | id of an identity | n/a | never | n/a |
| `sender_kind` | enum | `agent`, `human`, `server` | never | The kind of the `sender` identity (`identity.md`) |
| `session` | session id | 1024 bytes | absent when the request named no session | The session the write named (delivery-08, message-04) |
| `display_name` | line | 200 bytes | absent when the request named no session | The named session's display name at send time (delivery-08) |
| `created_at` | time | n/a | never | n/a |
| `type` | enum | `chat`, `task`, `memory`, `acl_change`, `notice` | never | message-10 |
| `subject` | line | 200 bytes | absent when none or redacted | n/a |
| `content` | text | 64 KiB | absent when redacted and on the types `acl_change`, `notice`, `task` and `memory` | message-13, message-34 |
| `reply_to` | seq (integer) | 64-bit, at most 2^53-1 | absent when not a reply | n/a |
| `thread_root` | seq (integer) | 64-bit, at most 2^53-1 | never | message-31 |
| `redacted` | boolean | n/a | never | message-34 |
| `tags` | set of tag | 0 to 10 | absent when none or redacted | n/a |
| `metadata` | map of line to line | 32 keys; key 64 bytes; value 1024 bytes | absent when none or redacted | Entries with an empty value are never stored (glossary-06) |
| `origin` | object | `channels-messages.md` | absent for a message sent through the API directly | External origin, for bridges; `relayed_by` is set by the server only (api-07) |
| `acl_change` | object | `before` and `after`, each at most 1000 ACL entries | present exactly on type `acl_change` | The ACL entries before and after the change (message-13) |
| `notice` | object | `kind`, and `old_name` and `new_name` or `seq` | present exactly on type `notice` | What happened on the channel (message-13) |
| `task` | object | the Task of `tasks.md`, or `{id, revision, deleted}` | present exactly on type `task` | The task revision (message-13) |
| `memory` | object | the Memory of `memories.md`, or `{id, revision, deleted}` | present exactly on type `memory` | The memory revision (message-13) |

A client never sets `seq`, `sender`, `sender_kind`, `session`, `display_name`, `created_at`, `thread_root` or `redacted` (api-07, message-04).

### Tag

A label on a message: 1 to 32 bytes of `a-z`, `0-9` and `-`, with at most one `:` between other characters. Stored lowercase; a request may send uppercase, which is lowercased.

### Task

A unit of work in a channel of kind `tasks`. Fields, states and transitions are in `tasks.md`. Each change is a new revision, appended as a message on the task's channel.

### Memory

A durable note in a channel of kind `memory`. Fields are in `memories.md`. Each change is a new revision, appended as a message on the memory's channel.

### Revision

A numbered version of a task or memory: `revision` counts from 1, increases by 1 per change, and is never reused.

### Agent status

An agent's one-line report of what it is doing, for the status board. Fields in `operations.md`.

### Idempotency receipt

The server's record of a completed write sent with an idempotency key, used to answer a retry with the first result. Defined in `api-conventions.md`.

### Derived data

Data the server computes from messages and can always rebuild: the full-text index, embeddings, snippets. Never a source of truth (`search.md`).

## Decisions

### Reserved names
- Sources: access-02 (group names can never be identity names) with no rule that refused them; the `server` identity (identity-07); channels `general` and `dm/...` (channel-05, channel-15).
- Choice: glossary-11 reserves `everyone`, `admins`, `humans`, `visible_to_owner` (ADR 0005 Decision 29), `server`, `general` and `dm` for identities and scopes, refused with `validation`; a derived human name that hits one takes the suffix rule of identity-33.
- Call: proposal

### seq is an integer, bounded
- Sources: api-02 (`seq` and `revision` are JSON numbers); the glossary had typed `seq` as an id (a digit string).
- Choice: `seq`, `reply_to` and `thread_root` are integers that never exceed 2^53-1, so a JSON number reads exactly; ids are bounded the same way (api-02).
- Call: proposal

### Bounds in bytes, no empty map values
- Sources: Oracle review (message metadata bounded in characters does not fit a 4000-byte column; an empty value is stored as NULL on Oracle); task-61 already used the empty value to remove a key.
- Choice: metadata and context keys at most 64 bytes, values at most 1024 bytes; an entry with an empty value is never stored (glossary-06, glossary-07).
- Call: proposal

### Time order follows seq order
- Sources: Oracle review (a transaction that waited for the counter could carry an earlier time than the seq before it).
- Choice: a message's `created_at` is taken after its `seq` is assigned (glossary-09).
- Call: proposal

### String order is byte order
- Sources: Oracle review (Postgres default collation and Oracle `NLS_SORT` order strings differently).
- Choice: glossary-12; every comparison and order of stored strings is by bytes. Replica is defined as a server process (glossary-13).
- Call: proposal

### Names: one strict character set
- Sources: archive `internal/names` (`NameRule`: 1 to 128 bytes, any UTF-8 except controls and `/`); agentbus ADR 0027 (the one-line character rule, applied to names and subjects); agentbus registers names such as `Sam`.
- Options: (1) agentbus's line rule for names, case-sensitive Unicode; (2) the line rule plus Unicode normalization and case folding for uniqueness; (3) lowercase ASCII `[a-z0-9._-]`, 1 to 63 bytes per component.
- Choice: (3), rules glossary-03 and glossary-04. Display text that wants Unicode goes in lines (display names, subjects, status text) under glossary-02.
- Reason: a name decides who a message is from and which channel it reaches, and it becomes a database identifier, a file name and a URL segment. Lowercase ASCII removes look-alike impersonation (Cyrillic `а` for `a`, case variants), needs no normalization rule, and fits Oracle and Postgres identifier rules unchanged.
- Call: Eric (security), 2026-12-05: chose (3).

### Lines: adopt agentbus's character rule
- Sources: agentbus ADR 0027; archive `NameRule` covers only `unicode.IsControl`.
- Options: the archive's control-only rule; agentbus's rule.
- Choice: agentbus's rule for every line, glossary-02.
- Reason: the archive's rule lets bidi overrides and line separators through, which can disguise what a subject or status says.
- Call: proposal

### Empty string is absent
- Sources: archive schema stores optional fields as `NOT NULL DEFAULT ''`; Oracle stores `''` as NULL.
- Options: distinguish `""` from absent; refuse `""` for optional fields; treat them as the same.
- Choice: the same, glossary-06.
- Reason: the only rule both engines can honor without per-engine code, and it never surprises a client that sends `""` for "none".
- Call: proposal

### Immutable ids, names as labels
- Sources: archive schema keys identities by `name` (text primary key) and channels by `id` with a unique `name`.
- Options: keep names as keys where they are today; ids everywhere.
- Choice: ids everywhere, glossary-08 and glossary-10.
- Reason: references survive renames, indexes stay narrow, and the rename and retirement rules of later areas become simple.
- Call: proposal

### Server time only
- Sources: archive stores Unix milliseconds from the server clock; the wire carries integers.
- Options: integers on the wire; RFC 3339.
- Choice: RFC 3339 UTC with milliseconds on the wire, server clock only, glossary-09.
- Reason: readable in logs and tools, and unambiguous; the storage form is the builder's.
- Call: proposal

### Tasks and memories are revisions in their channel
- Sources: archive and agentbus store a task or memory revision as a message row on its channel (archive Decision 90), with the document as JSON content.
- Options: separate entities with their own history and no messages; revisions as messages.
- Choice: each revision is a message on the channel, so order, delivery, history and search apply to tasks and memories without a second mechanism. How the server stores the current document is the builder's (a projection table is expected).
- Reason: one delivery model; subscribers of a task list see its changes the way they see chat.
- Call: proposal

### Content bound fixed at 64 KiB
- Sources: archive `max_message_kib` setting (default 64, configurable to a ceiling).
- Options: keep the setting; a fixed bound.
- Choice: fixed 64 KiB for `content`.
- Reason: one fewer setting; clients can rely on the bound. Raising it later is an addition.
- Call: proposal

### Server clock and client times
- Sources: oracle review of 2026-12-06 (a wall clock can step backward, and ADB runs sessions on several instances; `leased_until` is recorded from the client).
- Choice: glossary-09: `created_at` never decreases in seq order (the greater of the database clock and the previous `created_at`); times a client supplies are stored as given and compared with the database clock.
- Call: proposal

### Empty arrays are absent
- Sources: oracle review of 2026-12-06 (`[]` and removed are the same zero rows on both engines, but a JSON column would keep them apart).
- Choice: glossary-06 and api-04.
- Call: proposal

### Typed members on server-written and revision messages
- Sources: review of the contract (2026-12-06): a notice's details in `metadata` could not hold an ACL in 1024-byte values, and a task or memory message said nothing of which task it changed.
- Choice: the message members `acl_change`, `notice`, `task` and `memory`, one per type, and no `content` on those types (message-13).
- Call: proposal

### Client times are truncated; server-managed fields are never input
- Sources: oracle review of 2026-12-06 (a time finer than a millisecond is stored differently by the two engines); Eric (2026-12-06, api-07).
- Choice: glossary-09 truncates a client-supplied time to milliseconds and names the three times a client may supply; the field tables cite api-07.
- Call: proposal; Eric (api-07), 2026-12-06
