# Glossary and entity model

The entities of agentmesh, their fields and the rules every area shares.
Later areas define operations and behavior; this file defines what the
things are. Field types are wire types: `id` is a positive 64-bit integer
assigned by the server, `time` is an RFC 3339 UTC timestamp with
millisecond precision, `name` and `line` follow the text rules below.

## Text rules

**glossary-01** Every string the server stores is valid UTF-8 and contains no NUL (U+0000). A request that violates this is refused with `validation`.

**glossary-02** A *line* is a one-line text field. Besides glossary-01, a line contains none of: C0 and C1 controls (U+0000 to U+001F, U+007F to U+009F), the line and paragraph separators (U+2028, U+2029), the bidi embeddings and overrides (U+202A to U+202E), the bidi isolates (U+2066 to U+2069), and the bidi marks (U+200E, U+200F, U+061C). Every other character, including the zero-width joiner of emoji sequences, is allowed. A violation is refused with `validation`, never cleaned.

**glossary-03** A *name* is an identifier chosen by a caller (identity names, channel name segments, scope names, group names). A name (a name component) is 1 to 63 bytes of lowercase ASCII letters, digits, `.`, `_` and `-`, starts with a letter or digit, and is compared byte for byte. Anything else is refused with `validation`.

**glossary-04** A *channel name* is one to four name components joined by `/` (for example `general`, `general/agentmesh`, `tasks/reset`), at most 256 bytes in all.

**glossary-05** A *text* field (message content, task description, memory body) is multi-line: glossary-01 applies, line breaks and tabs are allowed, and the other characters glossary-02 lists are allowed too.

**glossary-06** An optional string field that is absent and one that is the empty string mean the same thing: the server stores and returns neither, and a response never contains an optional string field whose value is empty. A required string field that is empty is refused with `validation`.

**glossary-07** Bounds are stated in bytes of UTF-8 unless a field says characters. A value over its bound is refused with `validation`, never truncated.

## Identity and time rules

**glossary-08** Every entity that can be renamed or referenced from another entity has an immutable `id` assigned by the server. References between entities use the `id`; names are labels that may change where an area allows it.

**glossary-09** Every time the server records (created, updated, expires, set) is the server's own clock at the moment of the write, never a time the client supplied.

**glossary-10** An `id` is never reused, even after the entity is deleted.

## Entities

### Identity

A principal that authenticates: an agent or a human.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | Immutable identity id |
| `name` | name | glossary-03 | never | Unique among live identities |
| `kind` | enum | `agent`, `human` | never | Fixed at creation |
| `admin` | boolean | n/a | never | The administrator flag |
| `scope` | id of a scope | n/a | absent when unscoped | Only agents may be scoped |
| `email` | line | 254 bytes | absent for agents | A human's address, from sign-in |
| `created_at` | time | n/a | never | n/a |
| `retired_at` | time | n/a | absent while live | Set when retired; a retired identity cannot authenticate |

### Agent credential

A secret or public key set an agent proves possession of to obtain a server token. Defined in `identity.md`.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | n/a |
| `identity` | id of an identity | n/a | never | An agent |
| `kind` | enum | `client_secret_basic`, `private_key_jwt` | never | Defined in `identity.md` (identity-20) |
| `created_at` | time | n/a | never | n/a |
| `revoked_at` | time | n/a | absent while valid | n/a |

### Enrollment token

A one-time or limited-use secret that lets a new agent register when registration is not open.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | n/a |
| `identity_name` | name | glossary-03 | absent when any name may register | Binds the token to one name |
| `scope` | id of a scope | n/a | absent when unscoped | Registers the agent into the scope |
| `uses_left` | integer | 1 to 1000 | never | n/a |
| `expires_at` | time | n/a | never | n/a |
| `created_at` | time | n/a | never | n/a |

### Server token

The opaque bearer every request carries. Only its hash is stored.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | n/a |
| `identity` | id of an identity | n/a | never | n/a |
| `expires_at` | time | n/a | never | n/a |
| `created_at` | time | n/a | never | n/a |

### Scope

A boundary that confines scoped agents. Defined in `access.md`.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | n/a |
| `name` | name | glossary-03 | never | Unique |
| `state` | enum | `open`, `done`, `retired` | never | Lifecycle in `access.md` |
| `created_at` | time | n/a | never | n/a |
| `done_at` | time | n/a | absent until done | n/a |
| `retired_at` | time | n/a | absent until retired | n/a |

### Group

A named set of identities an ACL entry may name. The groups are fixed: `everyone`, `admins`, `humans`. Membership is derived (`access.md`), never stored.

### Channel

A named, ordered stream of messages of one kind.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | id | 64-bit | never | Immutable channel id |
| `name` | channel name | glossary-04 | never | Unique among live channels; may change (rename) |
| `kind` | enum | `chat`, `tasks`, `memory`, `inbox` (channel-01) | never | Fixed at creation |
| `scope` | id of a scope | n/a | absent when unscoped | n/a |
| `creator` | id of an identity | n/a | never | Recorded, confers nothing (`access.md`) |
| `catchup_max_messages` | integer | 1 to 10000 | absent when unset | The channel's catch-up bound (delivery-41) |
| `retention` | map of period to days | 1 to 36500 each | absent when no override | Per-channel retention overrides (channel-16) |
| `created_at` | time | n/a | never | n/a |

### ACL entry

A grant of permissions on one channel to one identity or group.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `channel` | id of a channel | n/a | never | n/a |
| `principal` | identity id or group name | n/a | never | n/a |
| `permissions` | set of enum | `read`, `write`, `admin`, `relay` | never; an entry with no permission is deleted | n/a |

### Session

One running instance of an identity (one agent process, one TUI window), with its own delivery state.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `id` | opaque string | 1024 bytes | never | Server-assigned |
| `identity` | id of an identity | n/a | never | n/a |
| `display_name` | line | 200 bytes | never | Unique among the identity's open sessions (`delivery.md`) |
| `hint` | name | glossary-03 | absent when none given | Suggests the display name |
| `opened_at` | time | n/a | never | n/a |
| `lease_expires_at` | time | n/a | never | Extended by activity (`delivery.md`) |
| `closed_at` | time | n/a | absent while open | n/a |

The resume token is a secret returned once; only its hash is stored.

### Subscription

An identity's standing interest in a channel; delivery to the identity's sessions follows it.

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
| `seq` | id | 64-bit | never | The order key (`channels-messages.md`) |
| `channel` | id of a channel | n/a | never | n/a |
| `sender` | id of an identity | n/a | never | n/a |
| `sender_kind` | enum | `agent`, `human` | never | From the authenticated sender (`identity.md`) |
| `session` | session id | 1024 bytes | absent when sent outside a session | n/a |
| `display_name` | line | 200 bytes | absent when sent outside a session | The sending session's display name at send time |
| `created_at` | time | n/a | never | n/a |
| `type` | enum | `chat`, `task`, `memory`, `acl_change`, `notice` | never | message-10 |
| `subject` | line | 200 bytes | absent when none | n/a |
| `content` | text | 64 KiB | never | n/a |
| `reply_to` | seq | 64-bit | absent when not a reply | n/a |
| `thread_root` | seq | 64-bit | never | message-31 |
| `redacted` | boolean | n/a | never | message-34 |
| `tags` | set of tag | 0 to 10 | absent when none | n/a |
| `metadata` | map of line to line | 32 keys; key 64 characters; value 1024 characters | absent when none | n/a |
| `origin` | object | `channels-messages.md` | absent for a message sent through the API directly | External origin, for bridges |

### Tag

A label on a message: 1 to 32 characters of `a-z`, `0-9` and `-`, with at most one `:` between other characters. Stored lowercase; a request may send uppercase, which is lowercased.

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
