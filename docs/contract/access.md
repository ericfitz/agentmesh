# Access

Who may do what to which object. One decision procedure (access-01) and
one table (the access table) decide every operation of the contract;
nothing else in the server decides access.

## Principals and groups

**access-01** Every access decision runs these steps in order, and the first that denies decides:
1. **Authentication.** A request without a valid server token is refused with `unauthenticated`, except the open operations of the access table.
2. **Scope gate.** A scoped agent and an object outside its scope: refused with `not_found`, worded as if the object did not exist; the one exception is `send` to an inbox (access-22).
3. **Visibility.** An object the caller may not see (access-13 for channels, access-30 for identities, the session rule access-40): refused with `not_found`, worded as if the object did not exist.
4. **Permission.** A visible object and a missing permission or role: refused with `forbidden`, naming what is missing. Memory feedback is the exception: its ids name no channel the caller chose, so any id that is not a live memory the caller may read is `not_found`, never `forbidden` (memory-31).

**access-02** The groups an ACL entry may name are `everyone` (every live identity except `server`), `admins` (every live identity whose administrator flag is set) and `humans` (every live identity of kind `human`); a retired identity belongs to no group (identity-55). Membership is evaluated at the moment of each decision, never stored. The group names are reserved and can never be identity names (glossary-11). `humans` is accepted in an ACL and matches nobody while no human identity exists (ADR 0005 Ambiguity 14). A fourth group, `visible_to_owner` (every identity that may see an inbox's owner, channel-07), appears only in the ACL `get_acl` returns for an inbox; no request can name it, and an entry naming it is refused with `validation`.

**access-03** An identity's channel permissions are the union of the permissions of every ACL entry that applies to it: entries naming it, `everyone`, `admins` when it is an administrator, and `humans` when it is a human. A retired identity matches no entry (identity-55).

**access-04** Administrators and humans are never scoped. Making a scoped identity an administrator is refused with `validation`; creating a human with a scope is refused with `validation`.

## Channels

**access-10** A channel's permissions are `read` (history, receive, search, subscribe), `write` (send, and every task and memory write on the channel) `admin` (change the ACL, rename, delete, redact messages, set the catch-up bound) and `relay` (send on behalf of a human, access-50 to access-53). Each is independent: `admin` does not imply `read` or `write`.

**access-11** A server administrator holds `admin` on every channel implicitly, and nothing else: an administrator who needs to read or write a channel grants itself the permission through the ACL like anyone else.

**access-12** Every ACL change is appended to the channel as a message of type `acl_change` (message-13), sent by the identity that made it, whose `acl_change` member holds the entries before and after, so a self-grant by an administrator is visible to the channel's readers.

**access-13** A caller may *see* a channel (its name, kind and existence) when it is an administrator, or when at least one ACL entry on the channel applies to it (access-03). A channel the caller may not see answers every operation with `not_found`, except `unsubscribe` and the channel filter of `receive` and `watch` for a channel the identity holds a subscription to (access-15).

**access-14** A visible channel and a missing permission is `forbidden`, naming the missing permission.

**access-15** `unsubscribe`, and naming a channel in the channel filter of `receive` or `watch` (delivery-26), need the scope gate and, for a channel the caller may not see (access-13), a subscription of the identity to it; without one they answer `not_found`. An identity whose entries were revoked can therefore still unsubscribe, and no identity learns of a channel it has never subscribed to.

**access-16** Channel creation is allowed to every identity when the server setting `channel_creation` is `open` (the default), and only to administrators when it is `admins`. The replicas of a deployment are expected to share this setting; a difference is logged (identity-10; ADR 0005 Ambiguity 12).

**access-17** A channel created without an ACL gets the default ACL: `everyone` with `read` and `write`, the creator with `read`, `write` and `admin`, and `admins` with `admin`. A channel created with an ACL gets exactly that ACL; a creator who leaves itself out holds nothing on it. The default applies only when `acl` is omitted or `null`: `acl: []` creates a channel with no entries, on which nobody but server administrators, through access-11, may act (api-04).

**access-18** The creator is recorded and confers nothing beyond its ACL entries.

**access-19** *Protected entries.* An agent that is not an administrator, changing an ACL, may not remove any permission from an entry naming a human, an administrator, `admins`, `humans` or `everyone`; such a change is refused with `forbidden` and nothing changes. Deleting the channel is not covered.

**access-20** An ACL entry may name any identity the caller may see (access-30) or a group. Naming an identity the caller may not see is refused with `not_found`. An entry naming a scoped agent on a channel outside that agent's scope is accepted and has no effect (the scope gate runs first).

**access-21** `get_acl` returns a channel's current ACL entries (principal and permissions) to a caller holding `read` on the channel, or to a server administrator; anyone else gets `forbidden`, or `not_found` when it may not see the channel (access-13). It shows readers what `acl_change` messages already show them (access-12), without depending on those messages' retention. The entries are ordered groups first (`everyone`, `admins`, `humans`, `visible_to_owner`), then identities by name (glossary-12). For an inbox it returns the owner with `read` and one entry `{group: visible_to_owner, permissions: [write]}` (channel-08); the ACL of an inbox cannot be changed (channel-09).

**access-22** The scope gate (access-01 step 2) lets a scoped agent `send` to the inbox of any identity it may see (access-30: humans, administrators and its own scope's agents), though that inbox is outside its scope; the inbox's own ACL then decides (channel-07). Only `send`: the agent cannot read, subscribe to, get, list or search that inbox, and this opens no other channel outside its scope.

**access-23** *Changing an ACL.* A change names entries (`identity` or `group`, and `permissions`); each sets the named principal's permissions exactly, and principals it does not name are untouched. An entry with `permissions: []` deletes the principal's entry (api-04 makes this an exception to "an empty array is absent"); the other rules are access-19, access-20, access-25 and access-50. A change that leaves the ACL as it was succeeds and writes no message. `change_acl` answers 204 with no body for every caller, because the caller may hold `admin` without `read`; callers read the ACL with `get_acl` (access-21).

**access-24** *Receipts.* A mutation that returns a task or memory revision (`create_task`, `update_task`, `claim`, `release`, `defer`, `undefer`, `create_memory`, `edit_memory`, `restore_memory`, `clear_memory_flag`, including the update that changes nothing and returns the current revision, task-60) returns the full object only when the caller holds `read` on the channel. Otherwise it returns the receipt `{id, revision}`, so a caller that may only write receives no content it cannot read.

**access-25** A request that names an ACL (the `acl` of `create_channel`, the body of `change_acl`) names at most 100 entries, and a channel's ACL holds at most 1000 entries; a request over either bound, including a change that would leave more than 1000 entries, is refused with `validation`.

## Scopes

**access-30** A caller may see an identity when the caller is unscoped, or the identity is a human, an administrator, or in the caller's scope. A scoped agent listing identities sees exactly those.

**access-31** A scope owns the channel names whose first component is the scope's name: a channel of scope `pai` is named `pai/<rest>`, and no channel outside scope `pai` may have a name whose first component is `pai`. Creating or renaming against this rule is refused with `validation`.

**access-32** A channel created by a scoped agent takes the agent's scope. An unscoped creator may create a channel in a scope by naming it under that scope (access-31); the channel then takes that scope. A channel's scope never changes.

**access-33** Only administrators create scopes, mark them done and retire them. Creating a scope with a reserved name (glossary-11) is refused with `validation`, and one whose name is the first component of an existing channel outside that scope with `conflict`.

**access-34** A scope is `open`, then `done` (no new identities or channels may be created in it, refused with `conflict`; everything else works), then `retired`. Retiring a scope retires its agent identities (identity-51) and deletes its channels (channel-12). Only a `done` scope can be retired: retiring an `open` scope is `conflict`, not retryable (Eric, 2026-12-29). Marking a `done` scope done, or retiring a `retired` one, succeeds and changes nothing; marking a `retired` scope done is `conflict`, not retryable. A retired scope's name is never reused.

**access-35** The `general` channel, and every channel not named under a scope, is outside every scope.

## Sessions and identities

**access-40** A session is visible only to its own identity; another identity naming it is refused with `not_found`.

**access-41** An agent sets only its own status (`operations.md`), from its own session: the request names the session with the header `Agentmesh-Session` (delivery-08), and a missing header is `validation`. A human never sets a status. A violation is `forbidden`.

**access-42** Administrative operations (the access table's `administrator` rows) are allowed only to administrators; anyone else is refused with `forbidden`.

## Relaying for humans

**access-50** `relay` is a channel permission held only by agents: an ACL entry granting `relay` names one agent identity, never a group or a human, and only an administrator may add or remove it (anyone else is refused with `forbidden`).

**access-51** An agent holding `relay` on a channel may send a message on behalf of a human (`on_behalf_of`, a human identity id). The send is allowed only when that human may see the channel and holds `write` on it at the moment of the send; otherwise it is refused with `forbidden` naming the human. A retired human is never a valid `on_behalf_of`: the send is refused with `forbidden` (identity-55).

**access-52** A relayed message is stored with the human as `sender` and `sender_kind` `human`, and its `origin` names the relaying agent (`relayed_by`, always set by the server) and the external system and identifiers the relay supplied (`channels-messages.md`). `origin.relayed_by` is present on every relayed message and absent on every other, so a relayed message is never indistinguishable from one the human sent directly.

**access-53** A relay may not relay into a channel it cannot `read` and `write` itself.

## The access table

Each row is an operation, the object it acts on, what it requires after the scope gate and visibility steps, and its denial. Every operation of the contract has a row.

| Operation | Area | Object | Requires | Denial |
|---|---|---|---|---|
| server metadata (RFC 8414) | identity | server | open | none |
| `info` (`GET /v1/info`, api-71) | api | server | open | none |
| `register` | identity | server | open, by registration mode (identity-11) | OAuth errors |
| token endpoint | identity | server | open; the grant's own authentication | OAuth errors |
| token revocation | identity | server token | the token's holder: possession of the server token; any other value changes nothing (identity-26; ADR 0005 Decision 2) | OAuth errors |
| client update (RFC 7592) | identity | agent | a valid registration access token of the agent (identity-67, identity-72) | OAuth errors |
| `whoami` | identity | self | authenticated | `unauthenticated` |
| `list_identities` | identity | identities | authenticated; filtered by access-30 | none (filter) |
| `create_identity` | identity | server | administrator; not in a `done` scope (access-34) | `forbidden`, `conflict` |
| `retire_identity` | identity | identity | administrator | `forbidden` |
| `reset_credential` | identity | identity | administrator | `forbidden` |
| enrollment tokens create, list, revoke | identity | server | administrator | `forbidden` |
| `users` and `admins` add, remove, list | identity | server | administrator | `forbidden` |
| create channel | channel | server | access-16, access-25; not in a `done` scope (access-34) | `forbidden`, `conflict`, `validation` |
| `list_channels` (channel-18) | channel | channels | authenticated; filtered by access-13 | none (filter) |
| `get_channel` (channel-18) | channel | channel | see (access-13) | `not_found` |
| change ACL | channel | channel | `admin`; access-19, access-23, access-25; never an inbox (channel-09) | `forbidden`, `validation`, `conflict` |
| get ACL | channel | channel | `read`, or a server administrator (access-21) | `forbidden` |
| rename channel | channel | channel | `admin`; access-31 for the new name; never an inbox (channel-09) | `forbidden`, `validation`, `conflict` |
| set channel catch-up bound | delivery | channel | `admin` | `forbidden` |
| set channel retention override | channel | channel | administrator (channel-16) | `forbidden` |
| delete channel | channel | channel | `admin`; never an inbox (channel-09) | `forbidden`, `conflict` |
| redact message | message | channel | `admin` | `forbidden` |
| subscribe | delivery | channel | `read` and room for a new subscription (delivery-45) | `forbidden`, `conflict` |
| unsubscribe | delivery | channel | scope gate; a channel the caller may not see needs a subscription (access-15); never the identity's own inbox (channel-09, delivery-13) | `not_found`, `conflict` |
| send | message | channel | `write`; a reply target the sender may read or sent itself (message-30); on behalf of a human also `relay` (access-50), access-51 and access-53; a scoped agent sending to an inbox, access-22 | `forbidden` |
| history | message | channel | `read` | `forbidden` |
| receive | delivery | session | own session (access-40); delivers only channels it may `read`; a filter naming a channel it may not see needs a subscription (access-15) | `not_found`, `session_lapsed` |
| open or resume session | delivery | self | authenticated, subject to delivery-46 and delivery-47 | `unauthenticated`, `conflict` |
| close session | delivery | session | own session (access-40); a gone or lapsed session succeeds (delivery-07) | `not_found` |
| touch session | delivery | session | own session (access-40) | `not_found`, `session_lapsed` |
| peek | delivery | session | own session; counts only channels it may `read` | `not_found`, `session_lapsed` |
| watch | delivery | session | own session; wakes only for channels it may `read`; a filter as for receive (access-15) | `not_found`, `session_lapsed` |
| tag subscribe, tag unsubscribe, list tag subscriptions | delivery | self | authenticated | `unauthenticated` |
| create, update, claim, release, defer, undefer, delete task | task | task list | `write`; a cross-list reference also `read` on its target's list (task-21); `blocks` also `write` on each target's list | `forbidden`, `not_found` |
| get task, list tasks, list task comments, task history | task | task list | `read` | `forbidden` |
| create, edit, delete memory | memory | memory channel | `write`; for an agent, never a pruned memory (memory-41) | `forbidden`, `not_found` |
| get memory, memory history | memory | memory channel | `read`; for an agent, never a pruned memory | `forbidden`, `not_found` |
| memory feedback | memory | memory channel | `read` on each memory's channel; any id that is not a live memory the caller may read is `not_found` (memory-31) | `not_found`, `validation` |
| restore memory, clear memory flag | memory | memory channel | a human with `write` (memory-42) | `forbidden` |
| set status | status | own identity | an agent, from its own session (access-41, delivery-08) | `forbidden`, `validation`, `not_found`, `session_lapsed` |
| status history | status | identities | authenticated; only identities the caller may see (access-30); a human's history is empty (status-05) | `not_found` |
| health | health | server | none; detail by tier (health-02) | `unauthenticated` for an invalid token |
| liveness (`/livez`) | health | server | none | none |
| metrics (separate listener) | metrics | server | an OIDC token whose (issuer, subject) is in `metrics_readers` (metrics-05) | 401 |
| search | search | channels | authenticated; hits filtered by `read` | none (filter) |
| scope create, done, retire, list | access | server | administrator | `forbidden` |

## Decisions

### Denial codes made consistent
- Sources: the contract's own rules and the access table disagreed on several codes.
- Choice: a `done` scope refuses new identities and channels with `conflict` (access-34); unsubscribing the own inbox is `conflict` (delivery-13); `send` also needs the relay rules for a human (access-51, access-53); delivery rows list `session_lapsed`; the table gains `info`, `undefer`, `list_channels` and `get_channel` rows, and one `set status` row.
- Call: proposal

### Hidden channels answer not_found
- Sources: archive `decide.go`: `Read`, `Write` and `Admin` answer `forbidden` whatever the `List` rule says, so an unscoped caller with no entry learns that a channel exists; ADR 0011 decision 6 hides only out-of-scope objects.
- Options: keep `forbidden`; `not_found` for every channel the caller may not see.
- Choice: `not_found`, access-01 step 3 and access-13.
- Reason: the same rule hides existence from scoped and unscoped callers alike, and agrees with the `List` rule Eric chose on 2026-10-26.
- Call: proposal

### Administrators hold admin implicitly, and ACL changes are recorded
- Sources: ADR 0011 decision 14 and decision 20 (f) (Eric: the implicit right is the channel-admin set; no implicit `read` or `write`).
- Choice: kept (access-11); added access-12, an `acl_change` message on every ACL change.
- Reason: an administrator can always grant itself access; recording each change makes that visible instead of silent, at the cost of one message per change.
- Call: Eric (access-11, 2026-10-25); proposal (access-12)

### Scope names use the first name component
- Sources: ADR 0011 decision 19 (Eric: scoped channels are named `<scope>-<rest>`, with prefix-overlap rules between scopes).
- Options: keep `<scope>-`; use the first `/` component (glossary-04 allows up to four).
- Choice: the first component, access-31 and access-33.
- Reason: component boundaries make the overlap rules unnecessary (`job` and `job-2` can never collide), and the rule is one comparison.
- Call: proposal (changes the form of an Eric decision, not its intent)

### No human-only post action
- Sources: archive `decide.go` `Post` (a human with `write`, used for signed human messages and the bridge's allowed humans).
- Choice: dropped; sending needs `write` for everyone.
- Reason: signing is gone; the bridge decides its own allowed humans as a client (`channels-messages.md`).
- Call: proposal

### Bridged-channel ACL limits move to the bridge
- Sources: ADR 0009 decision 12 and the decision of 2026-10-27 (no `everyone` or `humans` entry on a bridged channel; only administrators change its ACL).
- Choice: not a server rule. The bridge, a separate client holding `admin` on the channels it bridges, refuses to bridge a channel whose ACL has a group entry and stops relaying when one appears.
- Reason: the server has no Slack concept (design); the protection stays where the risk is.
- Call: proposal

### Registration mode `closed`
- Sources: ADR 0009 decision 21 (Eric, 2026-10-23: `closed` removed; modes are `open` and `enrollment`); `identity.md` identity-10 and identity-11 (approved 2026-12-05) list `closed`.
- Options: keep `closed`; remove it as decided in October.
- Choice: removed; `identity.md` identity-10 and identity-11 are amended.
- Call: Eric, 2026-12-05

### Relayed human messages
- Sources: ADR 0009 decision 4 (a Slack human's message reaches the bus as that human, marked human); the design moved the bridge out of the server.
- Options: (1) a relay grant: an identity holding `relay` on a channel may send a message whose sender is a human who holds `write` there, stored with that human as sender, `sender_kind` `human`, and `origin` naming the relaying identity and the external system; (2) the relay sends as itself (`sender_kind` `agent`) and names the human only in `origin`, so agents never treat a relayed message as human steering; (3) no relaying of human identity at all.
- Choice: (1), access-50 to access-53. Only administrators grant `relay`, only to a named agent, and every relayed message carries `origin.relayed_by`.
- Reason: Eric chose to keep the human attribution of relayed messages; the limits bound what a compromised relay can do to the channels it was granted and the humans who can write there.
- Call: Eric (security), 2026-12-05 (the grant); proposal (administrator-only, `relayed_by`, access-53)

### Reading the ACL
- Sources: the contract could change an ACL but not read it; a client could only replay `acl_change` messages, which retention removes.
- Options: `get_acl` for `read` holders; for `admin` holders only; no read operation.
- Choice: access-21: `read` holders and server administrators.
- Reason: readers already see every change as an `acl_change` message; an agent can check who will see what it posts.
- Call: Eric, 2026-12-06

### Scoped agents send to inboxes; the inbox ACL is readable
- Sources: review of the contract (2026-12-06): channel-07 and access-30 let a scoped agent write to a human's inbox, while access-01 step 2 refused it every object outside its scope; `get_acl` had no form for the inbox's rule.
- Options: no scoped access to unscoped inboxes; send only; read as well.
- Choice: access-22 (send only, to any identity the agent may see); `get_acl` on an inbox shows the owner with `read` and the synthetic group `visible_to_owner` with `write` (access-02, access-21).
- Reason: reaching a human is the point of a direct message; nothing else outside the scope opens.
- Call: Eric (security), 2026-12-06

### ACL entries have an order
- Sources: oracle review of 2026-12-06 (an unordered read returns rows in different orders on the two engines).
- Choice: access-21: groups first (`everyone`, `admins`, `humans`, `visible_to_owner`), then identities by name.
- Call: proposal

### Retired identities hold nothing
- Sources: review of the contract (2026-12-06): access-02 counted every identity in `everyone` and `humans`, so a relay could send on behalf of a retired human wherever a group held `write`.
- Choice: access-02, access-03 and access-51 exclude retired identities; identity-55 states the whole rule.
- Call: Eric (security), 2026-12-06

### Empty ACLs, ACL changes and receipts
- Sources: security review of the contract (2026-12-06): `acl: []` read as absent gave the permissive default; a caller with only `write` received the full task or memory revision, including content it could not read.
- Choice: access-17 and access-23 (an empty ACL is an ACL; `permissions: []` deletes an entry; `change_acl` answers 204 with no body, so an administrator without `read` is told nothing it cannot read); access-24 (the full object only with `read`, else `{id, revision}`).
- Reason: the unsafe reading of an empty value is the permissive one; a write permission must not become a read.
- Call: proposal

### Hidden channels and unsubscribing
- Sources: review of the contract (2026-12-06): access-15 let `unsubscribe` and a `receive` channel filter name a channel after the scope gate alone, so a channel the caller may not see (access-13) could answer differently from one that does not exist.
- Options: the scope gate only (the first draft); `not_found` for every channel the caller may not see; `not_found` unless the identity holds a subscription to it.
- Choice: access-13 and access-15: `not_found` unless the identity holds a subscription, so a revoked subscriber can still unsubscribe; delivery-13 and delivery-26 follow, and `watch` takes the same filter.
- Reason: the one case that must still work is leaving a channel whose entries were revoked; everything else about a hidden channel stays hidden.
- Call: proposal

### ACL bounds
- Sources: review of the contract (2026-12-06): the OpenAPI document bounded an ACL request at 100 entries and an ACL at 1000, with the contract silent.
- Choice: access-25: at most 100 entries named per request (`create_channel`, `change_acl`) and at most 1000 per channel, both `validation`; the bootstrap file's channel `acl` follows the same 100 (identity-68).
- Call: proposal

### An administrator without read learns a little
- Sources: security review of the contract (2026-12-06): a server administrator holds `admin` on every channel and nothing else (access-11), yet two answers tell it something.
- Choice: accepted, recorded only. (1) A channel `admin` without `read` can change an ACL it cannot read: access-10 keeps the permissions independent, and `change_acl` answers 204, so it learns nothing back. (2) An administrator without `read` learns the message type from `redact_message`'s answer (`conflict` for a message that is not `chat`, message-34) and learns that an entry is protected from `change_acl`'s `forbidden` (access-19). Neither is content.
- Reason: refusing either would make the administrator permission depend on `read`, which access-10 and access-11 keep apart.
- Call: proposal

### Scope retirement has no bridge mode
- Sources: archive scopes: `scopes done -retire with_bridge|normal` (`with_bridge` retired the scope once its Slack channel was archived, and was `conflict` for a scope with no live bridge; ADR 0009 and the bridge design); the design's rule that server-side bridge behaviors are generalized or moved into the bridge.
- Options: keep a retirement mode on `done`; drop it and let the bridge act as a client.
- Choice: not adopted. A scope has one retirement, an administrator's (access-33, access-34); the server has no retirement mode and no Slack concept.
- Reason: the mode existed only to wait for an external system; an operator or the bridge's own tooling archives the Slack channel and then retires the scope, and `done` already stops new identities and channels (access-34).
- Call: proposal

### Memory feedback answers `not_found` only
- Sources: security review of the contract (2026-12-06): memory-31 answers `not_found` for every id that is not a readable live memory, but the access table still listed `forbidden`, which would tell a caller which ids are memories in channels it can see but not read.
- Choice: the memory feedback row drops `forbidden` and cites memory-31; access-01 step 4 states the exception; the OpenAPI operation declares no 403.
- Reason: the ids of `memory_feedback` name no channel the caller chose, so a permission refusal would reveal that an id is a memory.
- Call: proposal
