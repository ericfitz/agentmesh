# Part 2 inventory: identity, authentication and chat

Status: input to the part 2 implementation plan. Not a plan and not a design change. Written 2026-12-12 against main at 327be2b.

Sources read: `docs/superpowers/specs/2026-12-06-first-slice-design.md` (the spec; "Part 2" is lines 398-438), `docs/adr/0004-rulings-before-part-2.md`, every file of `docs/contract/`, `api/openapi.yaml`, the part 1 code under `internal/` and `cmd/`, the part 1 plan (`docs/superpowers/plans/2026-12-07-first-slice-part-1-foundation.md`), and GitHub issues #2 (body and eight comments), #4, #16, #29, #45 and #47.

How to read the buckets. Every one of the contract's 319 rule identifiers has exactly one bucket (Appendix A is the index, checked by script):

- **IN**: in the slice in full (116 rules).
- **PART**: in the slice, with a named clause that waits for a feature outside it (64 rules).
- **OUT**: out of the slice; waits for the named feature (135 rules).
- **PENDING**: the bucket depends on an open question of section 8 (4 rules).

A rule that only mentions an outside feature in passing stays IN: for example delivery-15 ("unless retention removed them"), delivery-39 ("that retention still holds"), api-41 (the order of lists the slice does not have) and api-72 (cycle checks, claim preconditions). PART is for a rule with a clause of its own that the slice cannot implement or reach.

"Part 1" beside a rule means part 1 already proves it with a `TestRule_` test; part 2 keeps it passing and, where noted, extends it.

## 1. Operations in scope

The spec lists 26 operationIds (spec lines 400-406). `api/openapi.yaml` holds 70 path operations and one webhook (`inspectWrite`); all 26 are present. `getLiveness` is implemented by part 1 (`internal/handlers/server.go:17-22`). The other 43 path operations keep answering `501` (spec line 412).

### 1.1 The 26 operations

Rule lists name every IN and PART rule that governs the operation. Cross-cutting rules that govern many operations (api, access-01, glossary, log) are in section 2 and are not repeated in every row.

| # | operationId | Method and path | Access table row (`docs/contract/access.md`) | Governing rules in the slice | Waits (see sections 3 and 4) |
|---|---|---|---|---|---|
| 1 | `getAuthorizationServerMetadata` | GET `/.well-known/oauth-authorization-server` | server metadata: open | identity-29, api-01 | the token exchange grant (identity-29's last clause; Question 9) |
| 2 | `registerClient` | POST `/oauth/register` | `register`: open, by registration mode | identity-01, identity-02, identity-07, identity-10, identity-11, identity-12, identity-13, identity-14, identity-15, identity-20, identity-52 (redeeming a reset token), identity-67, channel-05, channel-06, delivery-14, access-34, glossary-03, glossary-11, api-01, api-32, api-50 | none |
| 3 | `updateClient` | PUT `/oauth/register/{client_id}` | client update: the registration access token | identity-25, identity-20, identity-67, identity-23, api-01, api-32, api-50 | none |
| 4 | `issueToken` | POST `/oauth/token` | token endpoint: open; the grant's own authentication | identity-03, identity-08, identity-21, identity-22, identity-24, identity-28, api-01, api-32, api-33, api-50 | token exchange: identity-30 to identity-35 and identity-56 (human sign-in); the human lifetime of identity-24 |
| 5 | `revokeToken` | POST `/oauth/revoke` | token revocation: the token's holder | identity-26, identity-23, identity-28, api-01, api-32, api-50 | Question 2 |
| 6 | `createEnrollmentToken` | POST `/v1/enrollment-tokens` | enrollment tokens create: administrator | identity-54, identity-15, identity-13, identity-14, access-42, access-34, glossary-09, delivery-08, api-50, log-05 | none |
| 7 | `listEnrollmentTokens` | GET `/v1/enrollment-tokens` | enrollment tokens list: administrator | identity-54, access-42, api-21, api-40, api-41 | none |
| 8 | `revokeEnrollmentToken` | POST `/v1/enrollment-tokens/{token_id}/revoke` | enrollment tokens revoke: administrator | identity-54, access-42, delivery-08, api-50, api-51, api-52, log-05 | none |
| 9 | `createIdentity` | POST `/v1/identities` | `create_identity`: administrator; not in a `done` scope | identity-01, identity-02, identity-07, identity-20, identity-50, identity-67, channel-05, channel-06, delivery-14, access-04, access-34, access-42, glossary-03, glossary-11, delivery-08, api-50, log-05 | the human half of identity-50; identity-05, identity-33 |
| 10 | `listIdentities` | GET `/v1/identities` | `list_identities`: authenticated; filtered by access-30 | identity-53, identity-08, access-30, delivery-03 (`live`), channel-06 (`inbox`), glossary-12, api-21, api-40, api-41 | the `status` member: status-04, status-05; `kind=human` |
| 11 | `resetCredential` | POST `/v1/identities/{identity_id}/reset-credential` | `reset_credential`: administrator | identity-52, identity-67, identity-23, access-42, delivery-08, api-50, log-05 | the human clause of identity-52 |
| 12 | `retireIdentity` | POST `/v1/identities/{identity_id}/retire` | `retire_identity`: administrator | identity-51, identity-55, identity-57, identity-58, identity-59, identity-69, identity-70, identity-43, identity-07, identity-67, channel-20, channel-12, delivery-05, access-42, delivery-08, api-50, api-51, api-52, log-05 | identity-71 (tasks); identity-56 (human sign-in) |
| 13 | `whoami` | GET `/v1/whoami` | `whoami`: authenticated | identity-27, identity-23, channel-06 | `email` (humans) |
| 14 | `getInfo` | GET `/v1/info` | `info`: open | api-71, api-70, identity-10, channel-06 | `semantic_search` is always false; no sign-in issuers |
| 15 | `createChannel` | POST `/v1/channels` | create channel: access-16, access-25; not in a `done` scope | channel-01, channel-05, channel-10, access-02, access-16, access-17, access-18, access-20, access-25, access-31, access-32, access-34, access-35, glossary-04, delivery-08, api-04, api-50, api-51, api-52 | kinds `tasks` and `memory`; access-50 (Question 3) |
| 16 | `listChannels` | GET `/v1/channels` | `list_channels`: authenticated; filtered by access-13 | channel-18, channel-06, channel-19, access-13, delivery-10 (`subscribed`), glossary-12, api-21, api-40, api-41 | filter values `tasks` and `memory` |
| 17 | `getChannel` | GET `/v1/channels/{channel_id}` | `get_channel`: see (access-13) | channel-18, channel-06, channel-19, access-13 | the catch-up bound and retention members are never set in the slice |
| 18 | `sendMessage` | POST `/v1/channels/{channel_id}/messages` | send: `write`; a scoped agent to an inbox, access-22 | message-01, message-02, message-03, message-04, message-10, message-11, message-20, message-22, message-23, message-30, message-31, channel-02, channel-06, channel-07, channel-19, access-10, access-14, access-22, glossary-05, glossary-09, delivery-08, api-30, api-50, api-51, api-52 | message-21 (`tags`); `on_behalf_of`: access-51, access-52, access-53; `origin`: message-40, message-41 (Question 3); channel-03, channel-04; inspect-01, inspect-04, inspect-05 |
| 19 | `getHistory` | GET `/v1/channels/{channel_id}/messages` | history: `read` | message-02, message-32, message-33, message-50, message-51, channel-06, channel-07, channel-14, access-10, access-14 | the `tags` filter; `exclude_origin_system`: message-42 (Question 3); retention's part of message-51 |
| 20 | `subscribe` | PUT `/v1/channels/{channel_id}/subscription` | subscribe: `read` | delivery-10, delivery-11, delivery-14, access-10, delivery-08, api-50, api-51, api-52 | delivery-12 (memory channels) |
| 21 | `unsubscribe` | DELETE `/v1/channels/{channel_id}/subscription` | unsubscribe: scope gate; access-15; never the own inbox | delivery-13, access-15, access-13, channel-09, delivery-08, api-50, api-51, api-52 | none |
| 22 | `openSession` | POST `/v1/sessions` | open or resume session: authenticated | identity-03, delivery-01, delivery-02, delivery-03, delivery-04, delivery-09, delivery-20, delivery-21, delivery-37, delivery-38, delivery-39, delivery-40, delivery-41, delivery-42, delivery-43, delivery-44, api-50 | `context` (Question 4); the tag-feed cursor; a channel's own catch-up bound (set by `setChannelCatchupBound`, 501); inspect-01 |
| 23 | `closeSession` | DELETE `/v1/sessions/{session_id}` | close session: own session; a gone or lapsed session succeeds | delivery-05, delivery-06, delivery-07, access-40, api-50, api-51, api-52 | none |
| 24 | `touchSession` | POST `/v1/sessions/{session_id}/touch` | touch session: own session | delivery-03, delivery-06, delivery-07, access-40, api-50 | none |
| 25 | `receive` | POST `/v1/sessions/{session_id}/receive` | receive: own session; delivers only channels it may `read`; filter per access-15 | delivery-03, delivery-06, delivery-07, delivery-09, delivery-10, delivery-15, delivery-20, delivery-21, delivery-22, delivery-23, delivery-24, delivery-25, delivery-26, delivery-27, channel-06, channel-14, message-01, message-02, access-15, access-40, api-04 (`messages` may be empty), api-50 | the tag feed (delivery-16 to delivery-19, delivery-28); `exclude_origin_system` (Question 3); retention gaps; redacted form |
| 26 | `watch` | GET `/v1/sessions/{session_id}/watch` | watch: own session; filter as for receive | delivery-03, delivery-06, delivery-07, delivery-25, delivery-26, delivery-31, delivery-32, delivery-33, delivery-34, delivery-35, delivery-36, access-15, access-40, api-11 (`replaced`), api-50 | `exclude_origin_system` (Question 3); what a held watch answers at shutdown (Question 5) and when its identity is retired (Ambiguity 15) |

### 1.2 Entry points in scope that are not API operations

The spec puts these in part 2 (lines 414-419, 428-435, and line 326-327).

| Entry point | Governing rules | Notes |
|---|---|---|
| First start: the `server` identity | identity-07, identity-08, glossary-11 | Nothing creates it today: `0001_foundation.sql` seeds only the two counters (`internal/store/schema/postgres/0001_foundation.sql:14-15`). Proposal: a seed statement in 0002. |
| First start: the `general` channel | channel-15, access-17, access-35 | Created once, behind a marker row committed with the channel (spec lines 414-419). A check by name is wrong: a deleted `general` is never recreated. |
| First start and every start: inboxes | channel-05, channel-06, delivery-14 | Enabling `inboxes` creates "at once every missing inbox of a live identity" (channel-06); the only place that can happen is the start. |
| Bootstrap file | identity-61, identity-62, identity-63, identity-64, identity-65, identity-66, identity-68, identity-06, identity-40, identity-41, identity-42, access-04, access-33, access-34, log-05 | In the slice: `version`, agent `identities`, `admins` entries naming an `{identity}`, `scopes`, `channels` with ACLs, `enrollment_tokens`. An entry for `users`, an issuer or group `admins` reference, a human identity, or a channel of kind `tasks` or `memory` fails the start, naming it (spec lines 428-432). |
| Host command `agentmesh-server admin ...` | identity-60, identity-43, identity-06, log-05 | Shares one code path with the bootstrap file (spec lines 433-435). Which subcommands part 2 ships is not stated anywhere: Question 6. |
| The start warning for no administrator | identity-66 | The log warning is in; the health warning waits for health (health-02, health-04). |

## 2. Cross-cutting rules in scope, mapped to operations

Operation groups used below:

- **OAuth four**: `registerClient`, `updateClient`, `issueToken`, `revokeToken` (`internal/opmeta/opmeta.go:56`, `authEndpointIDs`).
- **Bearer 20**: every in-scope operation except the OAuth four, `getAuthorizationServerMetadata` and `getInfo` (which declares `security: []`).
- **Session-header nine** (the operations whose OpenAPI declares the `Agentmesh-Session` header): `createEnrollmentToken`, `revokeEnrollmentToken`, `createIdentity`, `resetCredential`, `retireIdentity`, `createChannel`, `sendMessage`, `subscribe`, `unsubscribe`.
- **Key-accepting seven** (declare the `Idempotency-Key` header): `createChannel`, `sendMessage`, `subscribe`, `unsubscribe`, `closeSession`, `revokeEnrollmentToken`, `retireIdentity`.
- **Key-refusing eleven** (mutating, and exempt by api-50): `openSession`, `receive`, `watch`, `touchSession`, the OAuth four, `createIdentity`, `resetCredential`, `createEnrollmentToken`.
- **Paged three**: `listIdentities`, `listChannels`, `listEnrollmentTokens`.

### 2.1 api rules

| Rule | Part 1 | What part 2 adds | Operations |
|---|---|---|---|
| api-01 | chain for JSON | Form decoding for `issueToken` and `revokeToken`; JSON for `registerClient` and `updateClient`; RFC error bodies | all 26 |
| api-02 | n/a | Ids, `seq` never above 2^53-1 (identity columns already carry the maximum, `0001_foundation.sql:19`) | every response with an id or `seq` |
| api-03 | n/a | Millisecond UTC times; new settings carry their unit | every response with a time |
| api-04 | `TestRule_api_04` (request side) | Responses never carry `null`, `""` or `[]` except `items` and a batch's `messages`; `acl: []` is kept (`internal/middleware/validate.go:29-32`). The merge-patch clause waits (tasks, memories) | all with a body; `createChannel`; `receive` |
| api-05 | `TestRule_api_05` | The OAuth four are skipped by the chain's validator (`internal/middleware/validate.go:112`), so their handlers refuse unknown members themselves (Ambiguity 2) | all; OAuth four in handlers |
| api-06 | `TestRule_api_06` | The snake_case name in audit lines and idempotency records | all |
| api-07 | `TestRule_api_07` | none beyond the OAuth four | all with input |
| api-08 | `TestRule_api_08` | Byte bounds on the OAuth forms, in handlers | all with strings |
| api-10, api-12 | `TestRule_api_10`, `TestRule_api_12` | New details must stay within api-12 | all |
| api-11 | `TestRule_api_11` | First real use of `conflict`, `session_lapsed`, `replaced`. `inspection_rejected` waits | all |
| api-13 | `TestRule_api_13` (stub) | The real unsupported-input list (section 4) and the proof against real objects that part 1 left to part 2 (part 1 plan line 839) | all |
| api-20 | `TestRule_api_20` | The small bound for the OAuth four, if Eric chooses one (Question 1) | all with a body |
| api-21 | n/a | Default 50, at most 200 | paged three; `getHistory` and `receive` have their own bounds (message-50, delivery-22) |
| api-30, api-31 | `TestRule_api_30`, `TestRule_api_31` | none; `sendMessage` is the slice's only content write (`internal/opmeta/opmeta.go:58`). The inspection charge waits | bearer 20 |
| api-32 | `TestRule_api_32` (per address only, `internal/middleware/ratelimit.go:47-59`) | The failed-attempt limit per (`client_id`, source address) does not exist yet | OAuth four |
| api-33 | `TestRule_api_33` | Replay protection shared by every replica (the `jti` table) | `issueToken`, `revokeToken` |
| api-34 | `TestRule_api_34` | none | bearer 20 |
| api-40, api-41 | n/a | Opaque cursors bound to operation, caller and filters, expiring after one hour (Question 10); orders: identities and channels by name, enrollment tokens by id | paged three |
| api-50 | n/a | Accept the header on the key-accepting seven; refuse it with `validation` on the key-refusing eleven (Ambiguity 1 for the OAuth four) | 18 operations |
| api-51, api-52 | n/a | Receipts, replay built for current access, the 60-second release of an unfinished key. Task, memory and multi-object clauses wait | key-accepting seven |
| api-60 | `TestRule_api_60` | none | all |
| api-70, api-71 | n/a | `getInfo` | `getInfo` |
| api-72, api-73 | n/a | Every race named in sections 5 and 7. inspect-06's exception waits | every write |

### 2.2 access rules

| Rule | Part 1 | What part 2 adds | Operations |
|---|---|---|---|
| access-01 | `TestRule_access_01` (unit, `internal/access/decide.go:131-167`) | The same proofs through the API on both engines; Facts built by `internal/access` (section 6.2). The memory-feedback exception waits | all |
| access-02, access-03 | `TestRule_access_03` | ACL rows from the store; `humans` is empty in the slice; `visible_to_owner` is refused by the request schema's enum | `createChannel`, `sendMessage`, `getHistory`, `subscribe`, `receive`, `watch`, `listChannels`, `getChannel` |
| access-04 | n/a | A scoped identity as administrator is `validation` (bootstrap `admins`, host command). The human clause waits | bootstrap, host command, `createIdentity` |
| access-10, access-14 | `TestRule_access_14` | `read` and `write` through the API. `admin` and `relay` operations wait | `sendMessage`, `getHistory`, `subscribe`, `receive`, `watch` |
| access-11, access-13 | `TestRule_access_11`, `TestRule_access_13` | An administrator sees every channel and holds neither `read` nor `write` | `listChannels`, `getChannel`, and the five above |
| access-15 | `TestRule_access_15` | The per-channel filter predicate exported for `receive` and `watch` (#29) | `unsubscribe`, `receive`, `watch` |
| access-16, access-17, access-18, access-20, access-25, access-31, access-32, access-35 | `TestRule_access_16` | The setting `channel_creation`; default ACL; `acl: []`; at most 100 entries; scope naming | `createChannel` (and bootstrap `channels`) |
| access-22 | `TestRule_access_22` | A scoped agent's send to a visible identity's inbox | `sendMessage` |
| access-30 | `TestRule_access_30` | The list filter in SQL (#2 note 5: every filter in SQL, never on a fetched page) | `listIdentities`, `createChannel` (access-20), `sendMessage` (channel-07) |
| access-33, access-34 | n/a | Scopes exist only through the bootstrap file. No operation of the slice marks a scope `done` or retires one, so those branches are reachable only from store tests (Ambiguity 5) | bootstrap, `registerClient`, `createIdentity`, `createEnrollmentToken`, `createChannel` |
| access-40 | `TestRule_access_40` | Session lookups; the header check of delivery-08 | `closeSession`, `touchSession`, `receive`, `watch`, session-header nine |
| access-42 | `TestRule_access_42` | Administrator rows answer `forbidden` to a non-administrator, which reveals nothing (#29, last bullet: record this reading of access-01 step 3) | rows 6 to 9, 11 and 12 of section 1.1 |

### 2.3 delivery-08, glossary, log and health

| Rule | Part 1 | What part 2 adds | Operations |
|---|---|---|---|
| delivery-08 | n/a | One resolver for the `Agentmesh-Session` header: `not_found` for another identity's or a gone session, `session_lapsed` for a lapsed one, lease renewal for a live one. Stream A's operations use Stream B's resolver (section 7). The `set_status` and default-context clauses wait | session-header nine |
| glossary-01, glossary-02, glossary-05, glossary-06, glossary-07 | chain (`TestRule_api_08`) | The same for the OAuth forms; `""` is normalized to NULL in Go before binding (#2 note 3) | all with strings |
| glossary-03, glossary-04, glossary-11 | request schemas | Reserved names refused: `invalid_client_metadata` at `registerClient` (identity-12), `validation` elsewhere. The derived human name waits | `registerClient`, `createIdentity`, `createChannel`, `createEnrollmentToken`, bootstrap |
| glossary-08, glossary-10 | schema | Ids never reused; references by id | all |
| glossary-09 | n/a | The database clock everywhere; `created_at` monotonic in seq order (#2 note 1); the one client time in the slice is an enrollment token's `expires_at`, truncated to milliseconds. `leased_until` and `deferred_until` wait (tasks) | `sendMessage`, `createEnrollmentToken`, every write |
| glossary-12 | `TestSchema_ByteOrder` (part 1 plan line 560) | Byte order in every new list | paged three, `getHistory` |
| glossary-13 | n/a | Two-replica tests through `apitest.StartPair` (`internal/apitest/harness.go:90-94`) | retirement, revocation, `jti` replay, watch |
| log-01, log-02, log-03 | `TestRule_log_02`, `TestRule_log_03` | The `session` and `channel` fields of log-02 get their first values | all |
| log-05 | n/a | Audit lines for identity and credential changes, enrollment tokens issued and each bootstrap apply. List, scope, ACL and retention changes wait | rows 6, 8, 9, 11, 12; `registerClient`, `updateClient`; bootstrap; host command |
| health-01 | `TestRule_health_01` | none | `getLiveness` (part 1) |

## 3. Out-of-slice rules, by identifier

### 3.1 Rules wholly out of the slice (135)

| Rules | Waits for |
|---|---|
| identity-04, identity-05, identity-30, identity-31, identity-32, identity-33, identity-34, identity-35, identity-56 | Human sign-in: OIDC token exchange, human identities, the `users` list (spec non-goals, lines 43-45) |
| identity-09 | Server-written messages: task reclaims and deferral expiries (tasks), retirement revisions (identity-71), maintenance notices and `acl_change` messages. No message of the slice is written without a request |
| identity-71 | Tasks (spec lines 423-426) |
| access-12, access-19, access-21, access-23 | ACL changes and `get_acl` (`changeAcl`, `getAcl`) |
| access-24 | Tasks and memories (revision receipts) |
| access-41 | Statuses |
| access-51, access-52, access-53 | Relaying for humans: human identities and the bridge hooks |
| channel-03 | Tasks |
| channel-04 | Memories |
| channel-08 | `get_acl` |
| channel-11 | `renameChannel` |
| channel-13, channel-16 | Retention |
| channel-17 | Retention and maintenance (idle channels) |
| message-12, message-13 | Server-written and typed messages: ACL changes, rename, redaction, tasks, memories |
| message-21 | Message tags. The spec names `sendMessage` with `tags` as a 501 example (spec lines 115-117); the non-goals list only says "tag subscriptions" (Ambiguity 8) |
| message-34 | Redaction |
| delivery-12 | Memories (memory channels) |
| delivery-16, delivery-17, delivery-18, delivery-19, delivery-28 | Tag subscriptions |
| delivery-30 | Peek |
| task-10, task-11, task-12, task-13, task-14, task-15, task-16, task-17, task-20, task-21, task-22, task-23, task-24, task-30, task-31, task-32, task-33, task-34, task-35, task-40, task-41, task-42, task-50, task-51, task-52, task-60, task-61, task-62, task-63, task-64, task-70, task-71 | Tasks |
| memory-01, memory-02, memory-03, memory-04, memory-05, memory-06, memory-07, memory-10, memory-30, memory-31, memory-32, memory-33, memory-40, memory-41, memory-42, memory-43, memory-44 | Memories |
| search-01, search-02, search-10, search-11, search-12, search-13, search-14, search-15, search-16, search-17, search-18, search-20, search-21, search-22, search-30, search-31, search-32, search-33, search-34, search-35, search-36, search-37 | Search |
| status-01, status-02, status-03, status-04, status-05, status-06, status-07 | Statuses |
| health-02, health-03, health-04, health-05 | Health beyond `/livez`, and maintenance. Part 1 has `TestRule_health_03` for the optional-bearer path of the chain; `getHealth` itself stays 501 |
| inspect-01, inspect-02, inspect-03, inspect-04, inspect-05, inspect-06, inspect-07, inspect-08 | Write inspection |
| metrics-01, metrics-02, metrics-03, metrics-04, metrics-05, metrics-06 | The metrics listener. It needs OIDC providers (metrics-05 cites identity-30). The spec's non-goals do not name metrics (Ambiguity 9) |
| log-04 | OpenTelemetry export (with metrics-04) |

Issue #2's notes for tables outside the slice move to a new issue when part 2 lands, and #2 closes then (spec lines 70-74). Those notes are: merge patch (#2 note 3, except the `""` to NULL normalization), the status pointer of note 4, every `task-` note in the comments (task-11, task-15, task-16, task-21, task-22), identity-71's retirement sweep, memory-31, memory-41, the email expression index (identity-05), `acl_change` and `notice` storage, revision snapshots, access-24 receipts, access-25's cap under `change_acl`, and the chat-retention index.

### 3.2 Rules in the slice with a clause that waits (64)

| Rule | In the slice | Waiting clause | Waits for |
|---|---|---|---|
| glossary-09 | database clock, monotonic `created_at`, enrollment `expires_at` | `leased_until`, `deferred_until` | tasks |
| glossary-11 | reserved names for identities and scopes | the derived human name | human sign-in |
| identity-01 | kinds `agent` and `server` | kind `human` | human sign-in |
| identity-06 | the flag follows `admins` `{identity}` entries (bootstrap, host command) | the `admins` list operations | users and admins lists |
| identity-24 | `agent_token_lifetime_minutes` | `human_token_lifetime_hours` | human sign-in |
| identity-27 | every member but `email` | `email` | human sign-in |
| identity-29 | issuer, endpoints, `client_credentials`, both client authentication methods | "and the token exchange grant" (Question 9) | human sign-in |
| identity-40 | `{identity}` references in `admins`, from the bootstrap file and the host command | `users`; `{issuer, email}`, `{issuer, group}`, `{issuer, subject}` | human sign-in; issuer and group admins |
| identity-41 | an `{identity}` reference names an identity the file declares; a retired one is `conflict` | the `addAdmin` answers | users and admins lists |
| identity-42 | flag set or cleared in the reference's transaction | claim-based changes at the next sign-in | human sign-in |
| identity-43 | retiring the last live administrator is `conflict`; the host command is exempt | removal by list change; the sign-in exception of identity-35 | users and admins lists; human sign-in |
| identity-50 | agents | humans (`issuer`, `email`) | human sign-in |
| identity-52 | agents | "For a human: clears the recorded provider subject" | human sign-in |
| identity-53 | id, name, kind, admin, scope, `live`, `inbox`, order, `include_retired`, never `server` | `status`; `kind=human` | statuses; human sign-in |
| identity-55 | a retired identity belongs to no group and matches no ACL entry; its entries stay stored | `users` and `admins` references, `on_behalf_of`, `get_acl` | users and admins lists; relay; ACL changes |
| identity-60 | the host command for the slice's administrative operations (Question 6) | the operations of `access.md` and the lists | scopes, ACL changes, lists |
| identity-66 | the warning at every start | the health warning | health |
| identity-68 | identity and channel provenance; never adopt; `general` may not be declared | human entries; the rename and delete cases (no operation of the slice renames or deletes a created channel); the health warning | human sign-in; rename and delete channel; health |
| access-01 | all four steps | the memory-feedback exception | memories |
| access-02 | `everyone`, `admins`; `humans` (always empty) | `visible_to_owner` in `get_acl` | ACL changes |
| access-04 | a scoped identity is never an administrator | a human with a scope | human sign-in |
| access-10 | `read` and `write` | what `admin` and `relay` allow | ACL changes, rename, delete, redaction, relay |
| access-11 | an administrator sees every channel | the operations `admin` allows | ACL changes |
| access-20 | entries of `createChannel` | entries of `change_acl` | ACL changes |
| access-25 | at most 100 entries in a request | at most 1000 on a channel (unreachable without `change_acl`) | ACL changes |
| access-31 | creation | rename | rename channel |
| access-33 | scopes created by the bootstrap file: reserved names, the first-component conflict | the scope operations | scopes |
| access-34 | `open`; the `conflict` branches for `done` (store tests only) | marking done, retiring | scopes |
| channel-01 | `chat`, `inbox` | `tasks`, `memory` | tasks; memories |
| channel-09 | unsubscribing the own inbox is `conflict` | rename, delete, ACL change of an inbox | rename, delete, ACL changes |
| channel-10 | name, kind `chat`, ACL, the name conflict | kinds `tasks`, `memory` | tasks; memories |
| channel-12 | hiding a deleted channel from every API at once (the inbox of a retired identity, channel-20) | `delete_channel` itself; the batched purge | delete channel; maintenance |
| channel-14 | a deleted inbox's messages are gone from every API | removal by retention | retention |
| channel-18 | both operations | `kind` filter values `tasks`, `memory`; the catch-up bound and retention members | tasks; memories; catch-up bound; retention |
| message-03 | immutable once written | the redaction exception | redaction |
| message-04 | server-set members | `on_behalf_of` | relay |
| message-10 | type `chat` | every other type | tasks, memories, ACL changes, notices |
| message-20 | channel, `content`, `subject`, `metadata`, `reply_to`, the key header | `tags`, `on_behalf_of`; `origin` (Question 3) | tags; relay; bridge hooks |
| message-30 | reply targets | the relayed-send clauses | relay |
| message-32 | a reply keeps its values when its target's channel is deleted | removal by retention | retention |
| message-50 | page size, `before`, `after`, `thread_root`, `sender`, `since`, `until` | `tags`; `exclude_origin_system` (Question 3) | tags; bridge hooks |
| message-51 | `has_older`, `has_newer`, the lowest retained seq (the channel's first message) | retention | retention |
| delivery-01 | id, display name, resume token, lease, `hint`, resume | `context` (Question 4) | tasks; statuses |
| delivery-03 | open, receive, an armed watch, touch, a write naming the session | peek; "`operations.md` shows it offline" | peek; statuses |
| delivery-07 | every delivery operation of the slice | peek | peek |
| delivery-08 | the header on the session-header nine | `set_status`; the default context | statuses; tasks |
| delivery-20, delivery-21 | cursors and acked marks per subscribed channel | the tag feed | tag subscriptions |
| delivery-22, delivery-26, delivery-38 | channel subscriptions | the tag feed | tag subscriptions |
| delivery-24 | numbering, ack order, rebuild at each hand-out, the lost-`read` rules | the tag-feed sentence; the redacted form | tag subscriptions; redaction |
| delivery-27 | `catch_up` gaps | `retention` gaps; the task and memory tombstone clauses | retention; tasks; memories |
| delivery-34 | the channel filter | `exclude_origin_system` (Question 3) | bridge hooks |
| delivery-41, delivery-43 | the server setting `catchup_max_messages` | a channel's own value | set channel catch-up bound |
| api-04 | requests and responses | JSON Merge Patch | tasks; memories |
| api-11 | twelve codes | `inspection_rejected` | write inspection |
| api-30 | both limits | "a write refused by inspection is charged" | write inspection |
| api-51 | keys, comparison, replay for current access, `create_channel` and `send` projections | task and memory projections | tasks; memories |
| api-52 | completed results and stored errors | multi-object results | tasks |
| api-71 | version, `inboxes`, `registration` | `semantic_search` true; sign-in issuers | search; human sign-in |
| api-73 | api-51's retryable conflict | inspect-06 | write inspection |
| log-05 | identity and credential changes, enrollment tokens, bootstrap applies | list, scope, ACL and retention changes | lists; scopes; ACL changes; retention |

### 3.3 Rules whose bucket depends on an open question (4)

| Rule | Depends on | If in | If out |
|---|---|---|---|
| message-40, message-41, message-42 | Question 3 | `origin` stored and returned; one message per (`requested_by`, system, external id) on a channel; `exclude_origin_system` on `getHistory`, `receive`, `watch` | `origin` and `exclude_origin_system` answer 501; no origin columns |
| access-50 | Question 3 | a `relay` permission in a `createChannel` ACL is accepted from an administrator for one agent, and has no effect in the slice | `relay` in a create ACL answers 501 |

## 4. Inputs of in-scope operations that answer 501 (api-13)

api-13: a member, a query parameter or an enumerated value "belonging to a feature the server does not implement" is refused, judged on the request as sent, before any object is looked up. The spec repeats it for part 2 (line 412-413) and gives two examples: `createChannel` with kind `tasks`, `sendMessage` with `tags` (lines 115-117).

### 4.1 Settled by the spec's non-goals and its two examples (14 inputs)

Expressible in `handlers.Unsupported` as part 1 built it (a top-level body member, a query parameter, or a string value of either that the schema enumerates; `internal/middleware/unsupported.go:27-72`, `internal/opmeta/opmeta.go:172-180`):

| # | operationId | In | Input | Values | Feature it waits for |
|---|---|---|---|---|---|
| 1 | `createChannel` | body | `kind` | `tasks` | tasks |
| 2 | `createChannel` | body | `kind` | `memory` | memories |
| 3 | `listChannels` | query | `kind` | `tasks` | tasks (see Ambiguity 7) |
| 4 | `listChannels` | query | `kind` | `memory` | memories (see Ambiguity 7) |
| 5 | `sendMessage` | body | `tags` | any | message tags (spec's example) |
| 6 | `sendMessage` | body | `on_behalf_of` | any | relay for humans |
| 7 | `createIdentity` | body | `kind` | `human` | human sign-in (spec line 403: agents only) |
| 8 | `createIdentity` | body | `issuer` | any | human sign-in |
| 9 | `createIdentity` | body | `email` | any | human sign-in |
| 10 | `listIdentities` | query | `kind` | `human` | human sign-in (spec line 403: agents only; see Ambiguity 7) |
| 11 | `getHistory` | query | `tags` | any | message tags |

Not expressible in that mechanism. `middleware.NewUnsupported` refuses an entry for an OAuth endpoint (`internal/middleware/unsupported.go:40-42`), the chain's validator skips OAuth endpoints entirely (`internal/middleware/validate.go:112`), and the paragraph under api-11's table says `not_implemented` is a problem on every endpoint, the OAuth ones included. These three need a 501 check in the token handler or an extension of the mechanism to form bodies:

| # | operationId | In | Input | Values | Feature it waits for |
|---|---|---|---|---|---|
| 12 | `issueToken` | form | `grant_type` | `urn:ietf:params:oauth:grant-type:token-exchange` | human sign-in |
| 13 | `issueToken` | form | `subject_token` | any | human sign-in |
| 14 | `issueToken` | form | `subject_token_type` | any | human sign-in |

### 4.2 Not settled by the spec: section 8 decides (7 candidate inputs)

| operationId | In | Input | Question | Mechanism note |
|---|---|---|---|---|
| `sendMessage` | body | `origin` | 3 | top-level member: expressible today |
| `getHistory` | query | `exclude_origin_system` | 3 | expressible today |
| `receive` | body | `exclude_origin_system` | 3 | expressible today |
| `watch` | query | `exclude_origin_system` | 3 | expressible today |
| `createChannel` | body | `acl[].permissions` value `relay` | 3 | nested: `bodyMember` reads top-level members only (`internal/middleware/unsupported.go:74-87`), so this needs a nested path in the mechanism or a handler check |
| `openSession` | body | `context` | 4 | expressible today |
| `createChannel` | body | `acl[].group` value `humans` | Ambiguity 14 | nested, as `relay` above |

### 4.3 Bootstrap file entries that fail the start (the same decision, spec lines 430-432)

`users`; an `admins` reference with `issuer`, `email`, `group` or `subject`; an identity of `kind: human` (and so its `issuer` and `email`); a channel of `kind: tasks` or `kind: memory`. The same answer as Question 3 applies to `relay` in a bootstrap channel's `acl`.

### 4.4 What must change in part 1's tests when the list is filled

`TestUnsupported_PartOneEmpty` pins both `handlers.Unsupported` empty and `handlers.Implemented` equal to `getLiveness` alone (`internal/httpserver/validate_test.go:343-349`). Part 1's plan names its successor: `TestRule_api_13/input` in part 2's API suite, against real objects (part 1 plan line 839).

## 5. What the part 2 schema must hold

### 5.1 What part 1 already has

`0001_foundation.sql` (both engines; never edited):

- `lock_rows(name)`, with no rows seeded (`postgres/0001_foundation.sql:1-5`).
- `counters(name, value)`, seeded with `commit_order` and `watch` (lines 7-15). There is no `last_created_at` column.
- `identities(id, name, kind, admin, scope_id, created_at, retired_at)`, `name` unique (lines 17-29). `scope_id` has no foreign key. There are no human columns. No row is seeded, so the `server` identity does not exist.
- `server_tokens(id, token_hash, identity_id, expires_at, created_at)`, unique index on `token_hash`, index on `identity_id` (lines 31-45). Revocation is a `DELETE` (`internal/store/tokens/store.go:119-136`); there is no `revoked_at`, and the glossary's server token has none either.
- Grants of `SELECT, INSERT, UPDATE, DELETE` on each of the four to `${RUNTIME_ROLE}` (lines 47-57).
- The applier's own `schema_version`, `schema_lease`, `schema_progress` (`internal/store/schema/schema.go:412`), which no schema file may name.

Limits every 0002 statement meets:

- Statement kinds: table, column, not-null, null, index, constraint, seed, grant, drop-table, drop-column, drop-constraint (`internal/store/dialect/catalog.go:16-26`).
- Logical types: id, integer, boolean, `string(1..4000)`, time (`internal/store/schema/schema.go:467-477`; the mapping is in the part 1 plan, lines 104-112).
- Object names: `[a-z][a-z0-9_]{0,29}` and not a reserved word of either engine (`schema.go:235`, `reserved.go`). `session`, `group`, `user`, `comment`, `level`, `mode`, `size`, `start`, `end`, `position`, `offset` and `limit` are reserved; use `session_id`, `group_name` and the like. The 30-character limit also catches long constraint and index names.
- An index is a column list, optionally unique (`schema.go:276-285`, `dialect/catalog.go:96-100`). Expression indexes and partial indexes cannot be declared.
- `TestCatalogParity` requires equal catalogs on both engines, and `TestSchema_EveryForeignKeyIndexed` requires every foreign key's columns to lead some index (part 1 plan lines 559-562).
- A grant is the fixed form `GRANT ... ON <table> TO ${RUNTIME_ROLE}` (`schema.go:356`); every new table needs one.

### 5.2 Two loader and catalog gaps that Foundation 1 must settle first

**Gap 1: no type holds 64 KiB.** Message `content` is at most 64 KiB (message-20), and #2's comments say "64 KiB fields are CLOB on Oracle". `parseType` stops at `string(4000)`, and both catalog readers report any other column as `other:<engine type>` (`internal/store/ora/catalog.go:206-221`, `internal/store/pg/catalog.go:233-248`), which would differ between engines and fail `TestCatalogParity`. Foundation 1 therefore adds a logical large-text type to the loader and both catalogs (Postgres `text COLLATE "C"` with a byte check; Oracle `CLOB`, whose byte bound is enforced in Go because `LENGTHB` does not apply to a multi-byte CLOB). This is a change to part 1 code with its own `oracle-db-admin` review, and its first test should prove go-ora binds and reads back a 64 KiB multi-byte string. The same type serves the stored `errors` of an idempotency receipt (#2: "it can exceed 4000 bytes"; 32 errors at 128-byte names, `internal/middleware/validate.go:50-52`).

**Gap 2: #2 asks for CASE expression unique indexes; the loader cannot declare them.** #2's comments prescribe expression indexes for ACL group rows and for message-41's dedup key. Two ways forward, for Foundation 1 and the `oracle-db-admin` review to choose between:

- A. Extend the loader and both catalogs to describe an expression index (more part 1 code, and the catalog check must compare expression text across engines).
- B. Avoid expressions with derived key columns and split tables, which both engines treat alike: a single nullable column under a plain unique index (many NULLs allowed on both), and never a composite unique key with a nullable part (Oracle treats two rows with equal non-null parts as duplicates; Postgres does not; spec lines 259-261).

Recommendation: B. The table list below is written for B. It departs from the letter of #2's notes, so the review must confirm it.

Also from #2: hashes "as RAW(32)/bytea". Part 1 has no binary type and stores the token hash as 64 hex bytes in `string(64)` (`0001_foundation.sql:34`; part 1 plan line 114). Recommendation: keep `string(64)` hex for every hash, one form; the review confirms.

### 5.3 Changes to part 1's tables (in 0002)

| Change | Statements | Required by |
|---|---|---|
| `counters.last_created_at` | `column` (nullable), `seed` (set both rows), `not-null` | glossary-09; #2 note 1 (`created_at = GREATEST(db_now, last_created_at)` under the seq lock); #2 comment: seed it NOT NULL because `GREATEST` returns NULL on Oracle |
| `identities.scope_id` foreign key to `scopes(id)`, and an index on `scope_id` | `constraint ... foreign-key`, `index` | access-30, access-34; part 1 plan line 103 (the foreign key arrives in part 2); `TestSchema_EveryForeignKeyIndexed` |
| The `server` identity row | `seed` | identity-07 ("exists from the first start"), identity-08 |
| Lock rows | `seed` into `lock_rows`: `bootstrap`, `admins` | identity-63 (database-wide lock); identity-43 and api-72 (the last-administrator guard) |
| Optional: index on `server_tokens(expires_at)` | `index` | #23 (purge of expired tokens); see Question 12 |

Not added: the human columns `email`, `issuer`, `subject`. The part 1 plan says they arrive in part 2 (line 103), but the spec defers human sign-in (lines 43-45). Recommendation: leave them to the human sign-in slice's schema file (Ambiguity 6).

### 5.4 New tables (20 proposed, plus 1 optional and 2 that depend on questions)

Names are proposals, chosen to keep constraint names within 30 characters. Every table also gets its grant. "FK" means a foreign key with an index led by its columns.

**Identity and authentication**

| Table | Key columns | Uniqueness, foreign keys, indexes | Required by |
|---|---|---|---|
| `scopes` | `id`, `name string(63)`, `state string(8)` (`open`, `done`, `retired`), `created_at`, `done_at`, `retired_at` | unique `name` | glossary "Scope"; access-33, access-34; bootstrap `scopes`; identity-14, identity-50 |
| `credentials` | `id`, `identity_id`, `kind string(20)`, `secret_hash string(64)` (null for a key set), `created_at`, `revoked_at`, `live_identity_id` (the identity while valid, else null) | FK `identity_id`; unique `live_identity_id` (one valid credential per agent) | glossary "Agent credential"; identity-11, identity-20, identity-25, identity-52, identity-57 |
| `credential_keys` | `id`, `credential_id`, `ordinal`, `kty`, `crv`, `alg`, `kid string(128)`, `x string(128)`, `y string(128)` | FK `credential_id` | identity-20 (1 to 10 keys). Ten keys at the schema's maxima (`kid`, `x`, `y` at 128 each) exceed one 4000-byte column |
| `reg_tokens` | `id`, `identity_id`, `token_hash string(64)`, `created_at`, `revoked_at`, `live_identity_id` | unique `token_hash`; FK `identity_id`; unique `live_identity_id` (at most one valid per agent) | glossary "Registration access token"; identity-67, identity-25, identity-52, identity-57 |
| `enroll_tokens` | `id`, `token_hash string(64)`, `label string(63)`, `identity_name string(63)`, `identity_id` (set on a reset token), `scope_id`, `uses_left` (0 to 1000), `expires_at`, `created_at`, `replaces boolean`, `revoked_at` | unique `token_hash`; FK `scope_id`; FK `identity_id`; index `identity_name` | glossary "Enrollment token"; identity-13 (spent by conditional `UPDATE ... WHERE uses_left > 0`, row count checked), identity-14, identity-15, identity-52, identity-54, identity-57; #2 comments ("index that column"; "store the agent id on the token, not only its name") |
| `assertion_jtis` | `identity_id`, `jti string(n)`, `expires_at` | primary key (`identity_id`, `jti`), both NOT NULL; index `expires_at` | identity-28; api-33; spec lines 258-266 and 553-554. The contract gives `jti` no bound (Question 11) |
| `admin_refs` | `id`, `identity_id`, `created_at` | unique `identity_id`; FK | identity-40, identity-42 (`{identity}` references in `admins`); identity-55 (references stay stored); identity-62 (an entry identified by its reference) |
| `bootstrap_bindings` | `id`, `entry_kind string(20)`, `entry_name string(256)`, `object_id`, `created_at` | unique (`entry_kind`, `object_id`), both NOT NULL; index (`entry_kind`, `entry_name`); no foreign key (the row is removed by the delete transaction itself, #2) | identity-62, identity-68 (a record per identity and per channel, bound to the id) |
| `markers` | `name string(63)`, `created_at` | primary key `name` | spec lines 414-419: the `general` marker, where a unique violation means another replica did it (channel-15) |

**Channels and messages**

| Table | Key columns | Uniqueness, foreign keys, indexes | Required by |
|---|---|---|---|
| `channels` | `id`, `name string(256)`, `live_name string(256)` (the name while live, null once deleted), `kind string(8)`, `scope_id`, `creator_id`, `owner_id` (an inbox's owner), `catchup_max_messages`, `created_at`, `deleted_at` | unique `live_name` (channel-10: unique among live channels); unique `owner_id` (one inbox per identity); FK `scope_id`, `creator_id`, `owner_id` | glossary "Channel"; channel-01, channel-05, channel-10, channel-12, channel-19, channel-20; access-18, access-31, access-32; #2 ("hide now, purge in batches"). Retention override columns wait |
| `acl_identities` | `channel_id`, `identity_id`, `permissions` (bit set 1 to 15, the bits of `internal/access/decide.go:13-18`) | primary key (`channel_id`, `identity_id`); FK both; index `identity_id` | glossary "ACL entry"; access-03, access-17, access-20, access-25 |
| `acl_groups` | `channel_id`, `group_name string(16)` (`everyone`, `admins`, `humans`), `permissions` | primary key (`channel_id`, `group_name`); FK `channel_id` | access-02, access-17; #2 ("never store `visible_to_owner`"). An inbox's ACL is fixed and computed, never stored (channel-07; Ambiguity 4) |
| `messages` | `seq` (from the commit-order counter, not an identity column), `channel_id`, `sender_id`, `sender_kind string(8)`, `session_id` (no foreign key: sessions are discarded), `display_name string(200)`, `created_at`, `msg_type string(12)`, `subject string(200)`, `content` (large text), `reply_to`, `thread_root`, `redacted boolean` | primary key `seq`; FK `channel_id`, `sender_id`; index (`channel_id`, `seq`); index (`channel_id`, `thread_root`, `seq`); index (`sender_id`) | glossary "Message"; message-01, message-02, message-04, message-20, message-23, message-30, message-31, message-33, message-50; #2 ("not `seq`" as an identity column) |
| `message_metadata` | `seq`, `meta_key string(64)`, `meta_value string(1024)` | primary key (`seq`, `meta_key`); FK `seq` | message-22; glossary "Message" (32 keys); glossary-06 (no empty value stored) |

**Delivery**

| Table | Key columns | Uniqueness, foreign keys, indexes | Required by |
|---|---|---|---|
| `sessions` | `id`, `identity_id`, `display_name string(200)`, `hint string(63)`, `resume_hash string(64)`, `opened_at`, `lease_expires_at`, `closed_at`, `next_batch_no`, `last_acked_batch`, `pending_batch_no`, `watch_generation` | unique `resume_hash`; index (`identity_id`, `lease_expires_at`) | glossary "Session"; delivery-01 to delivery-07, delivery-24, delivery-32; #2 note 4 (`live` against a stored lease expiry); #2 comments (`next_batch_no` and `last_acked_batch` on the session row, never reset on resume). Display-name uniqueness (delivery-02) is not a constraint: "gone" is a matter of time, so `openSession` serializes on the identity row |
| `subscriptions` | `id` (never reused), `identity_id`, `channel_id`, `created_at`, `start_seq`, `acked_seq` | unique (`identity_id`, `channel_id`); index `channel_id`; FK both | glossary "Subscription"; delivery-10, delivery-11, delivery-13, delivery-21 (the acked mark); #2 note 5 and comment ("store per batch and channel the subscription row id") |
| `cursors` | `session_id`, `subscription_id`, `seq`, `gap_from_seq` (a pending catch-up gap) | primary key (`session_id`, `subscription_id`); FK both; index `subscription_id` | delivery-20, delivery-13, delivery-38, delivery-40 |
| `batch_items` | `session_id`, `seq`, `channel_id` | primary key (`session_id`, `seq`); FK `session_id` | delivery-22 ("the server keeps the batch as a list of message ids"), delivery-23 |
| `batch_channels` | `session_id`, `subscription_id`, `end_seq`, `held_below_seq`, `gap_from_seq`, `gap_to_seq`, `gap_reason string(12)` | primary key (`session_id`, `subscription_id`); FK `session_id` | delivery-24, delivery-27; #2 comments ("per batch and channel, the end seq and the lowest seq left out for lost `read`") |

**Cross-cutting**

| Table | Key columns | Uniqueness, foreign keys, indexes | Required by |
|---|---|---|---|
| `idem_receipts` | `id`, `identity_id`, `idem_key string(128)`, `operation string(40)`, `request_hash string(64)`, `started_at`, `completed_at`, `status`, `result_id`, `result_seq`, `result_time`, `problem_code string(32)`, `errors` (large text) | unique (`identity_id`, `idem_key`); index `completed_at`; no foreign key from results to objects (#2) | api-50, api-51, api-52; glossary "Idempotency receipt". The request hash covers operation, path, query, the session header and the body (api-51) |

That is 9 + 5 + 5 + 1 = 20 tables. One more is optional: `idem_errors`, needed only if the review prefers a child table to a large-text `errors` column. Two more depend on questions: `message_origins` or origin columns with a derived unique `origin_key` (Question 3), and `session_context` (Question 4). A `message_tags` table is not created (message-21 is out).

Every proposed table and column name above was checked by script against `internal/store/schema/reserved.go` and the name form of `schema.go:235`: none is reserved and none is over 30 characters. Constraint and index names are left to Foundation 1 and meet the same check.

### 5.5 Engine notes that bind the store code (from #2 and the spec)

- Timestamps: Postgres `clock_timestamp()`, Oracle `SYS_EXTRACT_UTC(SYSTIMESTAMP)`; return the stored value, never one computed in Go; every "now" comparison uses the database clock (#2 note 1; `Dialect.Now`, `internal/store/dialect/dialect.go:52-53`).
- The commit-order counter row is taken last, with few round trips after it (spec lines 539-543; `internal/store/counters/counters.go:1-4`). Its lock timeout is a retryable `unavailable`.
- Lock order, everywhere: lock rows, then the identity row, then the session row, then channel rows in ascending id, then counter rows (#2 comments: "identity row first, then channels in ascending id order"; "session, entities, counter"). Renew the session lease before the append transaction (#2).
- Oracle has no `FOR SHARE`: use `FOR UPDATE WAIT n` or a conditional `UPDATE` with a row count check (#2). The wait is the caller's argument and part 2 names one shared constant with its first caller (part 1 plan line 659); on Oracle a wait under 2 seconds can end early (`dialect.go:69-74`).
- Keyset paging without a row-value comparison: `Dialect.KeysetAfter` (`dialect.go:85-90`; #2 note 5). `subscribed` and `live` as `CASE WHEN EXISTS`.
- Own-message exclusion: `(session_id IS NULL OR session_id <> :s)` (#2; delivery-25).
- `has_newer`: fetch page size plus one (#2).
- The bootstrap transaction contains no DDL and locks a row of `lock_rows` (#2; identity-63).
- #2 note 2: identity values are cached per RAC instance on the ADB, so id order is not creation order. `listEnrollmentTokens` is "ordered by id" (identity-54), which holds; nothing may promise that this is creation order. Exception: the Oracle identity of `tasks.id` is declared `ORDER`, because task-42 lists comments by id, oldest first.
- #27 (not in this inventory's input list, but it says "fix before the first write handler (part 2)"): Postgres 23001, 23P01, 22003 and Oracle ORA-01407, ORA-01438 classify as `Other` and would answer 500.
- The index `sessions(identity_id, lease_expires_at)` that #2 note 4 asks for is rewritten by every lease renewal, and delivery-08's decision says every write naming a session renews with no throttle. A point for the `oracle-db-admin` review.

## 6. Shared interfaces to freeze before the streams split

### 6.1 Store packages and the seams between them

One package per area under `internal/store/`, each with its own `*_store_test.go` in an external test package (the part 1 convention, part 1 plan line 118) and its own selection row (6.5).

| Package (proposal) | Owner | Tables | Frozen surface |
|---|---|---|---|
| `store/tokens` (exists) | Stream A | `server_tokens` | Add `DeleteByIdentity(ctx, tx, identityID) (int64, error)`; bound the lifetime from above (#24: `Insert` accepts any lifetime from 1 ms, `store.go:47-53`) |
| `store/counters` (exists) | Foundation 2 | `counters` | A commit-order bump that also returns `created_at` from `last_created_at` (5.3). Today `Bump` returns the value only (`counters.go:35`) |
| `store/identities` | Stream A | `scopes`, `credentials`, `credential_keys`, `reg_tokens`, `enroll_tokens`, `assertion_jtis`, `admin_refs` | `Create`, `Retire`, `ResetCredential`, `RotateCredential`, `List`, `View(ctx, q, id) (access.IdentityView, error)`, `LockIdentity(ctx, tx, id, wait)` |
| `store/bootstrap` | Stream A | `bootstrap_bindings` | `Apply(ctx, file)`, under the `bootstrap` lock row. It creates channels through `store/channels` and never writes `markers` |
| `store/channels` | Stream B | `channels`, `acl_identities`, `acl_groups`, `markers` | `Create`, `Get`, `List`, `ACL(ctx, q, channelID) ([]access.Entry, error)`, `EnsureGeneral` (the only writer of `markers`), and the inbox seam below |
| `store/messages` | Stream B | `messages`, `message_metadata` | `Append(ctx, tx, NewMessage) (seq, createdAt, threadRoot)`, `History` |
| `store/delivery` | Stream B | `sessions`, `subscriptions`, `cursors`, `batch_items`, `batch_channels` | `Open`, `Resume`, `Close`, `Touch`, `Subscribe`, `Unsubscribe`, `Receive`, `ArmWatch`, and the session and retirement seams below |
| `store/idempotency` | Stream C | `idem_receipts` | `Begin(ctx, identityID, key, op, requestHash) (Outcome, error)`, `Complete(ctx, tx, Result)`; reached by handlers only through the idempotency seam below |

Six seams cross the streams. Each is a small interface in a leaf package, frozen in Foundation 2, so a stream compiles and unit-tests against a fake until the other lands:

| Seam | Implemented by | Called by | Signature (proposal) | Rules |
|---|---|---|---|---|
| Inbox provisioning | Stream B | Stream A, inside the identity-creation transaction; the start-time backfill | `ProvisionInbox(ctx, tx, identity IdentityView) error`: creates `dm/<name>` and the owner's subscription, or nothing when `inboxes` is disabled | channel-05, channel-06, channel-19, delivery-14 |
| Retirement | Stream B | Stream A, inside the retirement transaction | `OnRetire(ctx, tx, identityID int64) error` (the contract of section 7) | identity-58, identity-59, channel-20, delivery-05 |
| Session resolution | Stream B | Every mutating handler of both streams | `ResolveSession(ctx, q, identityID int64, sessionID string) (SessionView, error)`: `not_found`, `session_lapsed`, or the session, renewing its lease | delivery-06, delivery-07, delivery-08, access-40 |
| Identity facts | Stream A | Stream B (message authorship, inbox write, the `live` and `inbox` members are read the other way by `List`) | `View` above; and the frozen column names `sessions.identity_id`, `sessions.lease_expires_at`, `sessions.closed_at`, `channels.owner_id`, which `identities.List` and `whoami` join | access-30, channel-07, identity-27, identity-53; #2 note 4 |
| Idempotency | Stream C | The handlers of the key-accepting seven: five of Stream B, two of Stream A | `Run(ctx, p access.Principal, op, key string, fingerprint [32]byte, do func(tx *sql.Tx) (Result, error)) (Result, replayed bool, err error)`: runs `do` in the mutation's transaction, stores the receipt with it, and on a replay returns the stored result for the handler to project for current access. With no key it only runs `do`. Until Stream C lands, a pass-through implementation is used | api-50, api-51, api-52 |
| List cursors | Stream C | The paged three: two of Stream A, one of Stream B | `cursor.Encode(op string, p access.Principal, filters string, last Position) string` and `cursor.Decode(...) (Position, error)`, where a failed decode is `validation`. The signatures are frozen in Foundation 2 with a plain encoding; Question 10 decides whether Stream C adds a MAC behind them | api-40, api-41 |

### 6.2 The access Facts constructor (#29)

Today (`internal/access/decide.go:28-31`):

```go
type Facts struct {
	OutsideScope, Visible, OwnSession, HasSubscription, ChannelCreationAdminsOnly bool
	Held                                                                          Permissions
}
```

A handler builds it, `Decide` trusts it, and two fields allow at their zero value: `OutsideScope` and `ChannelCreationAdminsOnly` (#29). The operation name is passed separately to `OutsideScope` (`decide.go:117`) and to `Decide` (`decide.go:131`). Two rows are plain `reqOpen` although their handlers must authorize: `update_client` and `revoke_token` (`internal/access/table.go:28`, `:30`).

To freeze in Foundation 3 (proposal; every item traces to a bullet of #29):

- **Fail-closed polarity.** Facts fields mean "this check passed": `InScope`, `Visible`, `OwnSession`, `HasSubscription`, `CreationOpen`. The zero value denies every row except the open and authenticated ones.
- **Only `internal/access` builds Facts.** The fields are unexported; handlers call constructors that take store views, never booleans:
  - `ServerFacts(op string) Facts` for the open, authenticated and administrator rows.
  - `ChannelFacts(p Principal, op string, ch ChannelView, acl []Entry, subscribed bool, s Settings) Facts`: the scope gate (with access-22's inbox exception), visibility (access-13), held permissions (`Effective`, plus the computed inbox ACL of channel-07), the `inboxes` setting (channel-06).
  - `SessionFacts(p Principal, op string, sess SessionView) Facts` (access-40).
  - `CreationFacts(p Principal, s Settings) Facts` (access-16).
  - `CredentialFacts(op string, matched bool) Facts` for `update_client` (the registration access token matched) and `revoke_token` (the token's holder), with two new requirements replacing `reqOpen` on those rows.
- **One operation name.** Facts carry the operation they were built for; `Decide(p, op, f)` returns an error, never an allow, when they differ.
- **The channel filter predicate is exported** for `receive` and `watch`: `FilterChannel(p, ch, acl, subscribed) Decision` (the scope gate, then visible or subscribed, else `not_found`; access-15), and `MayRead(p, ch, acl) bool`, which delivery calls at every hand-out and includes the scope gate (delivery-24).
- **Order of use, stated for handlers:** administrator rows call `Decide` before any target lookup; own-session rows call it before the `session_lapsed` check.
- **Guards:** a test that fails when a file under `internal/handlers/` reads `Principal.Admin`, `Principal.ScopeID` or a permission bit, and a check that each handler calls `Decide` with its own operation name.
- **Listed for Stream A:** the identity listing query excludes the `server` identity (identity-08, identity-53).
- **Left over from the Task 20 re-reviews (#29 comment):** the scope gate on administrator rows is untested (`decide.go:145`); tests with empty Facts let a wrong requirement survive; the comments on the open rows must say `Allowed` is not authorization.

**`internal/access/table.go` needs no partition per stream.** It already holds a row for each of the 26 operations and `get_liveness` (`table.go:23-57`), written in part 1 from the contract's access table. The only edits part 2 makes are Foundation 3's: the two new requirements for `update_client` and `revoke_token`, and the corrected comments on the open rows. After Foundation 3 no stream edits the file, so there is nothing to compose and no merge conflict to design around. A later slice that adds operations adds rows in its own foundation step the same way.

#29 also refers to a list of 12 API tests in a review record that is not in the repository. The plan rebuilds the list from #29's bullets.

### 6.3 The test fixture

Part 1 has `storetest.SeedIdentity` and `storetest.SeedToken` (`internal/store/storetest/seed.go:16-52`). `SeedIdentity` is a raw `INSERT`, so an identity it makes has no inbox and no subscription to it (channel-05, delivery-14), and no credential. Part 1's rule tests keep using it; part 2 needs a fixture that mints through the store:

```go
// Agent is a live agent made through the identity store's create path.
type Agent struct {
	ID      int64
	Name    string
	Token   string // a raw server token, valid for an hour
	InboxID int64  // 0 when inboxes are disabled
}

func NewAgent(t *testing.T, env *Env, opts ...AgentOption) Agent // WithAdmin(), WithScope(id), WithName(n)
func NewScope(t *testing.T, env *Env, name string) int64
func NewChannel(t *testing.T, env *Env, creator Agent, acl ...access.Entry) int64
func OpenSession(t *testing.T, env *Env, a Agent) (sessionID string)
```

`NewAgent` needs the identity-creation path and the inbox seam, so Foundation 4 either builds both for real (about three inserts in one transaction) or the fixture's signatures are frozen first and its body is finished by the first tasks of Streams A and B. Recommendation: build both in Foundation 4; every later test depends on them.

`apitest` gains request helpers that take an `Agent`, and a real-server mode: today it hard-wires the stub (`internal/apitest/harness.go:105-109`). Both are Foundation work (Foundation 5 for the real-server mode), because Streams A and B need them from their first handler task. #24 still applies: `storetest` and every test-only hook stay out of the server binary (a depguard rule or a `go list -deps` test).

### 6.4 Handlers: composition without `init()`

Facts from code:

- `handlers.Server` embeds `Unimplemented` and overrides one method (`internal/handlers/server.go:12-22`); `Unimplemented` has one method per operation (`internal/handlers/unimplemented.go`, 370 lines).
- Go resolves an embedded method by depth, and names an embedded field by its unqualified type name. Two probes compiled for this inventory (Go 1.27) showed:
  - Per-stream structs embedded beside `Unimplemented` at the same depth do not compile (`ambiguous selector`). A base at depth 2 with the stream structs at depth 1 compiles and dispatches correctly.
  - Two stream structs that both define one operation fail to compile, which is the conflict check wanted.
  - Embedding `identity.Handlers` and `chat.Handlers` directly does not compile (`Handlers redeclared`). Local aliases with distinct names do, and so would distinct type names per package.

Layout to freeze in Foundation 5 (proposal):

```go
// internal/handlers/server.go
type unimplemented struct{ Unimplemented } // depth 2: every operation answers 501

type (
	identityHandlers = identity.Handlers // Stream A: internal/handlers/identity
	chatHandlers     = chat.Handlers     // Stream B: internal/handlers/chat
	deliveryHandlers = delivery.Handlers // Stream B: internal/handlers/delivery
)

type Server struct {
	unimplemented
	identityHandlers
	chatHandlers
	deliveryHandlers
}

func (Server) GetLiveness(...) // part 1's method, unchanged, at depth 0

func New(d Deps) Server

var Implemented = union([]string{"getLiveness"}, identity.Implemented, chat.Implemented, delivery.Implemented)
var Unsupported = concat(identity.Unsupported, chat.Unsupported, delivery.Unsupported)
```

- Ownership is by package: Stream A owns `internal/handlers/identity` (its 14 operations, `getInfo` and `getAuthorizationServerMetadata` included), Stream B owns `internal/handlers/chat` (channels and messages) and `internal/handlers/delivery` (subscriptions, sessions, receive, watch). `server.go` is written once in Foundation 5 and no stream edits it.
- `union` fails the start (and a unit test) when an operationId appears twice; composition is explicit, with no `init()` and no registry.
- Each stream package exports `Handlers`, `Implemented []string` and `Unsupported []opmeta.Input`, and never imports `internal/handlers`. `unimplemented.go` is not edited by any stream.
- A reflection test replaces the pinned ones: an operationId is in `Implemented` exactly when `Server`'s method for it is not `Unimplemented`'s.
- Part 1 code and tests that pin today's state and change in Foundation 5: `internal/handlers/unimplemented_test.go:54` (`len(Implemented) != 1`); `internal/httpserver/validate_test.go:343-349`; `internal/httpserver/notimpl_test.go:60` and `:75-77`; `cmd/agentmesh-server/serve_test.go:99-100`, `:143-144`, `:154`; `cmd/agentmesh-server/serve.go:47`, `:136`, `:160` (`handlers.Server{}` becomes `handlers.New(deps)`); `internal/apitest/harness.go:105-109`.
- Other files every stream would otherwise edit, to be laid out once in Foundation 5:
  - `internal/config/config.go:69-77`, the `keys` map. Settings the contract names and part 2 needs: `agent_token_lifetime_minutes` (identity-24), `inboxes` (channel-06), `channel_creation` (access-16), `session_lease_seconds` and `session_retention_hours` (delivery-03), `watch_max_seconds` (delivery-31), `catchup_max_age_hours` (delivery-38), `catchup_max_messages` (delivery-41), `idempotency_retention_hours` (api-51). Settings the contract needs but does not name: the registration mode (identity-10; `getInfo` calls the member `registration`), the bootstrap file's path (identity-61), and the server's issuer identifier (Question 7).
  - `cmd/agentmesh-server/serve.go:127-174`, the start sequence. Part 2 adds, before the listener: the bootstrap apply, `EnsureGeneral`, the inbox backfill, the no-administrator warning. Proposal: an explicit ordered list of start steps, one line per stream.
  - `internal/httpserver/server.go:169-190`, the chain. Part 2 inserts: credentials of the OAuth four into the request context (the generated request objects carry no `Authorization` header: `internal/api/api.gen.go`, `IssueTokenRequestObject`), the idempotency header check, and the small body bound (Question 1).
  - `internal/problem`: the codes exist (`problem.go:20-34`); the fixed details for new refusals are added in one place (api-12).

### 6.5 The Makefile selection map

Today the store row runs the whole store suite unless only `internal/store/tokens/` changed (`Makefile:44-46`), and #24 warns that this narrowing "is sound only while no other store package imports tokens"; `store/identities` will. The reset design's table says one aggregate's queries run "that aggregate's data-layer tests, both engines", and the spec's success criterion is that "a change to one area runs only that area's tests" (spec lines 23-24).

To freeze in Foundation 5 (proposal): one line per area in a marked block, each stream editing only its own line.

| Paths | Runs |
|---|---|
| `internal/store/identities/%`, `internal/store/tokens/%`, `internal/store/bootstrap/%` | `store-test-identity` (those packages and the packages that import them, listed explicitly) |
| `internal/store/channels/%`, `internal/store/messages/%` | `store-test-chat` |
| `internal/store/delivery/%` | `store-test-delivery` |
| `internal/store/idempotency/%` | `store-test-idempotency` |
| any other `internal/store/%` path (the seam, schema, applier, `storetest`) | `store-test` (everything), as now |
| `internal/handlers/<area>/%` | `api-test` and CATS against that area's paths |
| `api/%` | `api-test` and CATS against the paths of the changed operations, or all when that cannot be told |

ADR 0004 Decision 5 stays: a store path also selects `api-test`. The area targets reuse the `store-test` recipe with `STORE_PKGS`, as `store-test-tokens` does (`Makefile:189-190`). No gate machinery of its own: path patterns only (spec lines 61-62).

## 7. Proposed split of the work

### Before Foundation: contract changes

The spec's anti-goal (lines 63-64): a gap found while building is a contract change, made in the contract first. The answers to section 8 change `docs/contract/` and `api/openapi.yaml` (and the generated code), each with the security review. They land before any code that depends on them.

### Foundation (in order; nothing splits until it is merged)

| Step | Work | Database review |
|---|---|---|
| Foundation 1: schema | Close gaps 1 and 2 of 5.2 in the loader and catalogs. Write the one `0002` file pair of 5.3 and 5.4, with seeds and grants. Pass `TestCatalogParity`, `TestSchema_EveryForeignKeyIndexed`, `TestSchema_IDMax` on both engines. One file pair, not one per stream: `schema.Version()` is the last file's (`schema.go:59-65`), so two streams adding files would collide. After it merges, a stream that needs a schema change asks for a `0003` | yes |
| Foundation 2: store interfaces | Package skeletons, the views and the six seams of 6.1; the commit-order bump with `last_created_at`; the shared lock-wait constant; `tokens.DeleteByIdentity` and the lifetime bound (#24); the classifier gaps of #27 | yes |
| Foundation 3: access Facts | 6.2, with part 1's `TestRule_access_` tests moved to the constructors | no |
| Foundation 4: fixture | 6.3, with the identity-creation path and the inbox seam built for real | yes |
| Foundation 5: file layout | 6.4 and 6.5: handler composition, the composed `Implemented` and `Unsupported`, the settings, the start-step list, the chain's insertion points, the `apitest` real-server mode and its request helpers, the selection rows | no |

### Stream A: identity and authentication

Operations (14): `getAuthorizationServerMetadata`, `registerClient`, `updateClient`, `issueToken`, `revokeToken`, `createEnrollmentToken`, `listEnrollmentTokens`, `revokeEnrollmentToken`, `createIdentity`, `listIdentities`, `resetCredential`, `retireIdentity`, `whoami`, `getInfo`.

Also:

- The OAuth request layer: form and JSON decoding, RFC error bodies, the member, bound and name checks the chain skips for these endpoints (api-05, api-07, api-08), and the 501 for token exchange (4.1, rows 12 to 14).
- Both client authentication methods (identity-21, identity-28), the `jti` claim and its bounded purge, and the test that two replicas issue at most one token for one assertion (spec lines 264-266).
- api-32's failed-attempt limit per (`client_id`, source address).
- The bootstrap file and the host `admin` command on one code path (identity-60 to identity-68); the no-administrator warning.
- The last-administrator guard (identity-43) under the `admins` lock row.
- The retirement transaction (identity-51, identity-57), calling Stream B's seam.
- The Host check against DNS rebinding for open-mode registration on loopback, if Eric keeps it in the slice (Question 8; handed over by the part 1 plan, line 1199).
- Audit lines (log-05) for its operations.

### Stream B: channels, sessions, receive and watch

Operations (12): `createChannel`, `listChannels`, `getChannel`, `sendMessage`, `getHistory`, `subscribe`, `unsubscribe`, `openSession`, `closeSession`, `touchSession`, `receive`, `watch`.

Also:

- `EnsureGeneral` with its marker (channel-15) and the inbox backfill (channel-06).
- The three seams it implements: inbox provisioning, retirement, session resolution.
- The watch registry on the wake poller. From #16: `Subscribe` hands over no current values (`internal/store/wake/wake.go:137-152`), so a watch reads committed state after subscribing; subscriptions are not capped, so the registry bounds them (one armed watch per session, delivery-32) and always calls the cancel function. The watch generation is bumped with the `watch` counter in the transaction that arms a watch (spec lines 168-173; part 1 plan line 691). A lock timeout on the watch counter is a retryable `unavailable`.
- A fan-out that cannot exhaust the pool: every poller event may wake every held watch, each needing a query, and api-34 already reserves half the pool for token lookups (`internal/config/config.go:53`). The plan states the bound.
- The arithmetic of delivery-35 (poll interval, query, the 2-second merge window, inside 3 seconds), which `wake.go`'s package comment already gives as 2750 ms at the largest interval.
- A `Drain` on the watch registry for Stream C's shutdown work.

### Stream C: cross-cutting

- **#4**: the body bound of the OAuth four, per Question 1. `DeclaredLength` and `BodyRead` take one bound today (`internal/middleware/bounds.go:123`, `:140`).
- **#45**: the drain. `Run` gives `Shutdown` 10 seconds and returns an error when it times out (`cmd/agentmesh-server/listen.go:35`, `:263-271`), and `poller.Stop` can then wait up to `ConnectTimeout`, 10 seconds more (`cmd/agentmesh-server/serve.go:159`, `internal/store/wake/wake.go:50`, `:160`). With held watches every SIGTERM would exit 1. Design: end held watches first (Question 5 says with what), then `Shutdown`, then a bounded poller stop.
- **#47**: the bracketed host in URL query form (`internal/store/pg/check.go`); the unclear refusal for `host= sslmode=verify-full`; a `serve` test against a verify-full Postgres; the three copies of the hermetic `PG*` helpers; `-count=1` on the suites (the `gotestsum` recipes at `Makefile:183` and `:208`; #47 cites older line numbers); the `INT`/`TERM` trap in `scripts/generate-check.sh` (comment on #47). `PGREQUIREAUTH` stays with #30.
- **#16, the parts not in Stream B**: outage visibility (repeat the warn line; a health field waits for health); the slow-dial test; widening the Oracle read abort to the runtime pool, the applier and `store.Open`'s ping (#16 comments: on a silent ADB peer a token lookup outlives its 5-second timeout and holds its slot).
- **Idempotency** (api-50, api-51, api-52): the store package, the chain check that refuses the header on the key-refusing eleven, and the replay path for the key-accepting seven, behind the idempotency seam of 6.1.
- **List cursors** (api-40): the codec behind the cursor seam of 6.1, for the paged three (Question 10).
- **The API suite's cross-cutting tests** (the real-server mode itself is Foundation 5): two-replica helpers, `TestRule_api_13/input` against real objects, the access-15 API tests for `receive` and `watch` and the other tests #29 lists.
- **CATS**: not yet configured for this repository. Configure it, add a Makefile target that fuzzes the implemented operations on Postgres, and join it to the API row (spec lines 436-438; `Makefile:48-49`). CATS needs an administrator token and seed objects, which the fixture supplies.
- **The #29 guards** of 6.2.

### The contract between Stream A's retirement (identity-57) and Stream B's delivery (identity-58, identity-59)

The spec's part 2 paragraph names only identity-57 here: retirement revokes every credential, registration access token, server token and pending bound enrollment token (spec lines 420-423). The contract asks for more in the same act, and the cross-stream contract is the two rules together, with identity-59:

- identity-57 (Stream A): the revocations.
- identity-58 (Stream B): "Retiring an identity closes its sessions and deletes its subscriptions."
- identity-59 and channel-20 (Stream B): the inbox is deleted with its messages.

Retirement is one transaction (api-72: every rule holds after each commit; identity-51, identity-57, identity-58 and identity-59 all describe the state after it). Stream A owns the transaction; Stream B's `OnRetire` runs inside it.

| Step | Owner | What | Rules |
|---|---|---|---|
| 1 | A | Take the `admins` lock row, then the identity row (`FOR UPDATE WAIT`). A retired identity returns success with nothing changed | identity-70, api-72 |
| 2 | A | Refuse with `conflict` when this is the last live administrator (the host command is exempt) | identity-43 |
| 3 | A | Set `retired_at`, clear `admin` | identity-51 |
| 4 | A | Revoke every credential and registration access token, delete every server token of the identity, revoke every pending enrollment token bound to it | identity-57, identity-67 |
| 5 | B, `OnRetire` | Close every session of the identity: discard cursors and pending batches, bump each session's watch generation | identity-58, delivery-05 |
| 6 | B, `OnRetire` | Delete the identity's subscriptions (the acked marks go with them) | identity-58 |
| 7 | B, `OnRetire` | Hide the inbox: set `deleted_at`, clear `live_name`; its messages leave every API at once. No physical delete in this transaction (#2) | identity-59, channel-20, channel-12, channel-14 |
| 8 | B, `OnRetire` | Bump the global `watch` counter, last, so a held watch of the identity on any replica ends within 3 seconds (Ambiguity 15 for its answer) | identity-58, delivery-05, delivery-32 |
| 9 | A | Commit. No message is written, so the commit-order counter is not touched | identity-69 |

What each side may assume:

- **A promises B:** `OnRetire` is called exactly once per retirement, after step 4, with the identity row locked; A takes no channel, session or counter lock itself.
- **B promises A:** `OnRetire` takes its locks in the order of 5.5 (sessions, then channels by ascending id, then the counter), writes no message, and returns only store errors.
- **Already true:** a bearer of a retired identity fails at once on every replica, because `Lookup` tests `retired_at` (`internal/store/tokens/store.go:94-98`); deleting the tokens in step 4 is what identity-57 states, not what makes the bearer fail.
- **Requests that race the retirement (api-72).** A request authenticated before the retirement commits can commit after it. `tokens.Lookup` only protects requests that start later. So every Stream B write that creates or revives state for the caller re-checks, inside its own transaction and under the lock order above, that the caller is live: a conditional write on `retired_at IS NULL` or the identity row lock (#2 advises the same for task owners, and notes that Oracle has no `FOR SHARE`). This covers `subscribe`, `openSession` (new and resume), `receive`, `touchSession`, an armed `watch`, `sendMessage` and `createChannel`. The loser gets the answer its precondition gives after the winner commits (api-72): `unauthenticated`, since its token no longer exists (identity-23).
- **Tests the plan must contain, on two replicas** (`apitest.StartPair`; glossary-13):
  1. Revocation (spec lines 420-423; identity-57): after the retirement commits on replica A, the secret, the registration access token, a server token and a bound enrollment token all fail on replica B.
  2. A held watch (identity-58, delivery-05, delivery-32): a watch armed on replica B before the retirement ends within 3 seconds of the commit on replica A, and does not wake for a later message. What it answers is Ambiguity 15.
  3. `subscribe` racing the retirement (identity-58, api-72): run from replica B while replica A retires the identity, many times in both orders. Once the retirement has committed, no subscription row of the identity exists, whichever request reached the database first.
  4. `receive` racing the retirement (identity-58, delivery-05, api-72): the same shape. Afterwards the identity has no session, cursor, batch row or lease renewed after the commit.
  5. `openSession` with a resume token racing the retirement (identity-58, delivery-04, api-72): no resumed or new session of the identity survives.
  6. After each race: the inbox is hidden from `getChannel`, `listChannels` and `getHistory` on both replicas (identity-59, channel-20, channel-14), and the identity's other messages still show its name (identity-59).

The other direction, at creation: Stream A's create path calls `ProvisionInbox` inside its transaction (channel-05, delivery-14). `resetCredential` and `updateClient` revoke tokens but close no session (identity-52 and identity-25 name none); a watch armed before the revocation runs to its timeout, which identity-23 allows ("the next request that presents the token").

## 8. Open questions

### 8.1 Questions only Eric can answer

Each is a contract or design decision. The plan asks them one at a time.

**Question 1 (#4): the body bound of the token, revocation and registration endpoints.** These four read up to `max_request_bytes` (1 MiB by default) before the client is known, under api-32's limit of 30 attempts a minute per address and the 30-second read deadline (api-13, api-20). The largest legal bodies, from the OpenAPI maxima: a token request about 25 KiB (`client_assertion` 8192 plus `subject_token` 16384), a revocation about 9 KiB, a registration about 5 KiB (10 keys).
- A. A fixed 64 KiB for the four endpoints, the lower of it and `max_request_bytes`; `payload_too_large` as today. One sentence each in api-20 and api-32.
- B. A fixed 32 KiB (still above the largest legal body).
- C. No separate bound.
- D. A new setting.
- Recommendation: A. It is the figure #4 proposes, 2.5 times the largest legal body, and adds no setting.

**Question 2 (#29): an authenticated client presents another client's credential or registration access token to `revokeToken`.** #29 asks what "client A revoking client B's token" answers. Two cases hide in that, and only the second needs a ruling.

*Case 1, a server token: settled by the contract, no ruling needed.* identity-26: "A request that presents a server token needs no client authentication: possession is enough to revoke it." The OpenAPI document says the same (`api/openapi.yaml:270-275`) and declares the operation with optional client authentication (`security: [clientBasic, {}]`, lines 308-310). So whoever presents a valid server token revokes it and gets 200, whether the caller is its holder, another client, or nobody. Refusing an authenticated client A who presents B's server token would be empty, since A could resend without authenticating. The handler looks a server token up by its hash and never by the caller. (One side case is Ambiguity 16: client authentication that is presented and fails, beside a valid server token.)

*Case 2, a credential or a registration access token: needs Eric.* identity-26 goes on: "Revoking credentials or registration access tokens still needs client authentication." Nothing says what happens when the authenticated client is not the one the value belongs to. The same sentence also sits badly with the OpenAPI document, where `token` is "the server token to revoke" and `token_type_hint` lists only `access_token` (`RevocationRequest`), and no rule says what state an agent is in after revoking its own only credential (it could then authenticate nowhere until an administrator runs `resetCredential`).
- A. The endpoint revokes server tokens only. A value that is not a live server token, an agent secret (`amsec_`) or a registration access token (`amreg_`) included, answers 200 and changes nothing, from any caller. identity-26 drops the credential sentence; a credential is replaced by `updateClient` (identity-25) or `resetCredential` (identity-52). The cross-client case disappears.
- B. An authenticated client may revoke its own credential or registration access token. Another client's answers 200 and changes nothing (RFC 7009 section 2.1 has the server check that the token was issued to the client making the request; section 2.2 answers 200 for a token it will not revoke). The contract gains a sentence for the state after self-revocation.
- C. As B, but another client's value is refused with an OAuth error. This tells a caller whether a guessed or stolen value is someone's live secret.
- Recommendation: A. One meaning for the endpoint, no answer that depends on whose secret it is, and it matches the OpenAPI schema as written. If Eric wants self-revocation, B. Never C.
- In every option `revoke_token` gets a credential fact in the access table (6.2), and a test proves the answer is the same 200 for an unknown value, an expired token and another client's secret.

**Question 3: the bridge hooks. Are `origin`, its dedup and echo exclusion, and the `relay` permission in the slice?** Rules: message-40, message-41, message-42, access-50. The spec says an operation implements every rule that governs it unless the rule depends on a feature outside the slice (lines 408-411), and its non-goals do not name the bridge hooks. By that letter they are in. Nothing in parts 3 or 4 uses them, `origin.relayed_by` and `on_behalf_of` are out with human identities, and message-41 is the costliest single rule of `sendMessage` (a derived unique key, authorization before a duplicate's answer, a projected replay).
- A. In, as the spec's letter has it (without `relayed_by`).
- B. Out: `origin`, `exclude_origin_system` and `relay` in a create ACL answer 501 and land with relaying (access-51 to access-53). This is a change to the approved design and is recorded as one.
- Recommendation: B.

**Question 4: `openSession` with `context`.** delivery-01 defines it as the default context of the revisions a session writes (task-62) and of its statuses (status-03); inspect-01 sends it to the inspector. Tasks, statuses and inspection are all out, so nothing in the slice reads it.
- A. 501 naming `context`.
- B. Accept and store it.
- Recommendation: A. The spec's anti-goal is "a placeholder that accepts input" (lines 59-60), and B would store a value that later must have been inspected.

**Question 5 (#45): what a held watch answers when its replica shuts down.** delivery-31 gives three answers: a wake, a timeout, `replaced`. None fits a replica that is stopping.
- A. An early `timeout` (200). The client arms again and reaches another replica.
- B. `unavailable` (503, retryable).
- C. The connection is cut.
- Recommendation: A, with a sentence in delivery-31 that a timeout may come early. No error path for an ordinary restart.

**Question 6: which `admin` host subcommands part 2 ships.** identity-60 says the host command runs "the administrative operations of this file and of `access.md`"; the spec says only that the bootstrap file and the identity `admin` commands share one code path and come in part 2 (lines 326-327, 433-435). With `addAdmin` and human sign-in out, the bootstrap file and the host command are the only ways to make an administrator, and identity-66 names the host command as the recovery.
- A. The slice's administrative operations (identity create, retire, reset credential; enrollment token create, list, revoke) plus `admins add` and `admins remove` for an `{identity}`.
- B. The bootstrap file only; the host command waits.
- C. Everything identity-60 lists.
- Recommendation: A.

**Question 7: where the server's issuer identifier comes from.** identity-28 checks an assertion's `aud` against "the server's issuer identifier or token endpoint URL", and identity-29 publishes the issuer and endpoint URLs. No rule or setting says where the server learns its own public URL (the OpenAPI example is `http://localhost:8420`).
- A. A setting holding the public base URL, required unless every listener is loopback or a Unix socket, where it defaults to the listen address.
- B. Derived from each request's `Host` header.
- C. Derived from the listen address always.
- Recommendation: A. B lets a caller choose the audience an assertion is checked against; C is wrong behind a proxy.

**Question 8: the Host check against DNS rebinding.** The part 1 plan hands part 2 this note from the security review: "`registerClient` in `open` mode on loopback also needs a `Host` check against DNS rebinding" (line 1199). No contract rule states it.
- A. On a plain-HTTP loopback listener, every request whose `Host` is not a loopback literal, `localhost` or the configured issuer's host is refused; one rule, one place in the chain.
- B. The check on `registerClient` in `open` mode only.
- C. Accept the risk and record it.
- Recommendation: A.

**Question 9: does the metadata advertise the token exchange grant while it answers 501?** identity-29 says the document lists the grants the server supports "and the token exchange grant"; the OpenAPI example lists it.
- A. Omit it until human sign-in lands; identity-29 reads "the grants it supports".
- B. Advertise it as written.
- Recommendation: A. A client that reads the metadata should not be sent to a 501.

**Question 10: are list cursors protected against forgery (api-40)?** A cursor is "valid only for the same operation, caller and filters" and expires after one hour.
- A. An encoded, unsigned cursor. A forged one can only name a position in a list the caller may already page, since access is applied to every page; the expiry is then advisory.
- B. A cursor carrying a MAC under a key the replicas share (a new stored secret).
- Recommendation: A, recorded as an accepted limit, unless the expiry is meant as a hard guarantee.

**Question 11: the bound of a client assertion's `jti`.** The spec requires it "required, non-empty, length-bounded" (lines 259-260); identity-28 states no bound.
- A. 256 bytes, in identity-28; a longer one is `invalid_client`.
- B. 128 bytes.
- Recommendation: A.

**Question 12: what removes expired rows before maintenance exists.** Maintenance (health-05) is out of the slice. The spec requires expired `jti` rows to be deleted in bounded batches (lines 263-264). Expired server tokens (#23), idempotency receipts past `idempotency_retention_hours` (api-51), gone sessions (delivery-03) and hidden inboxes (channel-12) have no remover either. No read depends on removal: each tests time on the database clock.
- A. Remove `jti` rows in a bounded batch on the token endpoint's path; leave the other four to the maintenance slice, with an issue recording the growth.
- B. A small per-replica purge loop in part 2 for all five, under a lock row.
- Recommendation: A. B is maintenance by another name.

### 8.2 Contract ambiguities found, with a recommended reading

These need a contract sentence (the spec's anti-goal, lines 63-64) but each has an obvious reading; the plan can batch them into one confirmation.

| # | Ambiguity | Recommended reading |
|---|---|---|
| Ambiguity 1 | api-50 says the OAuth endpoints refuse an `Idempotency-Key` with `validation`; api-01 and api-11 say those endpoints answer RFC error bodies, with only `not_implemented` and `payload_too_large` as problems | `invalid_request` in an OAuth error body |
| Ambiguity 2 | api-05 refuses an unknown member; RFC 7591 section 2 has a server ignore registration metadata it does not understand; the request schemas say `additionalProperties: false` | Refuse with `invalid_client_metadata` (Eric's standing rule: reject unrecognized input) |
| Ambiguity 3 | identity-30 answers a token exchange with no provider configured as `invalid_request`; the slice answers 501 for token exchange (spec lines 412-413) | 501 while human sign-in is unimplemented; identity-30 applies from that slice on |
| Ambiguity 4 | The spec's table list says "channels and their ACL entries for inboxes" (line 256); channel-07 fixes an inbox's ACL by a visibility rule that cannot be rows, and #2 says never to store `visible_to_owner` | An inbox has no stored ACL rows; its ACL is computed |
| Ambiguity 5 | access-34's `done` and `retired` scope states cannot be reached in the slice: scopes come only from the bootstrap file, and no in-scope operation changes one | Implement the `conflict` branches and prove them in store tests that set the state directly |
| Ambiguity 6 | The part 1 plan (line 103) says the human columns of `identities` arrive in part 2; the spec defers human sign-in | Leave them to the human sign-in slice |
| Ambiguity 7 | A filter value that names an unimplemented kind (`listChannels` `kind=tasks` or `memory`, `listIdentities` `kind=human`): 501 by api-13's letter, or an empty page | 501 (section 4.1 rows 3, 4, 10) |
| Ambiguity 8 | Message tags: the spec's non-goals name "tag subscriptions" only, but its 501 example is `sendMessage` with `tags` | Tags are out; message-21 waits; `getHistory` `tags` is 501 with it |
| Ambiguity 9 | Metrics are not in the spec's non-goals, yet metrics-05 needs the OIDC providers of identity-30 | Out, with human sign-in |
| Ambiguity 10 | `Info.features.sign_in_issuers` is a required array in the OpenAPI document; with no provider it would be `[]`, which api-04 forbids in a response | Make it optional in the document; absent when there is none |
| Ambiguity 11 | `watch` `timeout`: the OpenAPI allows up to 3600 and says "at most the server's `watch_max_seconds`" (default 50), without saying what a larger value answers | `validation` naming `timeout` (glossary-07: never truncated) |
| Ambiguity 12 | `inboxes`, `channel_creation` and the registration mode are per-replica configuration; replicas configured differently would disagree, and identity-10's default depends on each replica's listen address | State that replicas of one deployment share these settings; the backfill of channel-06 runs at start under the `bootstrap` lock row |
| Ambiguity 13 | identity-12 keeps "a human" among the names `register` refuses, though no human can exist in the slice | The rule holds as written; only its agent and retired cases are testable now |
| Ambiguity 14 | `group: humans` in a `createChannel` ACL (and a bootstrap channel's): a value of the human sign-in feature, refused with 501 like `kind: human`, or a group that exists by access-02 and is merely empty | Accept and store it: access-02 defines the group by membership, it matches nobody while no human exists, and an ACL written now stays right when humans arrive. If Eric prefers the strict reading it becomes a fifteenth 501 input, nested like `relay` |
| Ambiguity 15 | What a held watch answers when its identity is retired. identity-58 says retirement "closes its sessions"; delivery-05 says a closed session's armed watch ends with `replaced`; no rule joins the two, and by then the watcher's token is revoked (identity-57) | `replaced`: retirement closes sessions as `close_session` does, so delivery-05 applies. One sentence in identity-58 |
| Ambiguity 16 | `revokeToken` with a valid server token and client authentication that is presented but fails. By identity-26's letter the failure is refused only "where it is required", and a server token requires none | `invalid_client`, nothing revoked, counted as a failed attempt (api-32): credentials that are presented are always checked (RFC 7009 section 2.1), and the token's holder can resend without them |

### 8.3 Inputs outside the six issues that the plan should not miss

- #27: classifier gaps, "fix before the first write handler (part 2)".
- #24: no upper bound on a token lifetime; the tokens-only selection row breaks when another store package imports `tokens`; keep `storetest` out of the binary.
- #23: expired server tokens are never purged (Question 12).
- #26: `internal/middleware/auth.go` imports `store/tokens`, pulling the drivers into middleware; move `WellFormed`, `Hash` and `ErrNotFound` to a leaf package before more packages import them.

## Appendix A. Rule ledger index

One bucket per rule identifier. Checked by script against `docs/contract/*.md`: 319 identifiers, each exactly once.

IN (116):
glossary-01, glossary-02, glossary-03, glossary-04, glossary-05, glossary-06, glossary-07, glossary-08, glossary-10, glossary-12, glossary-13,
identity-02, identity-03, identity-07, identity-08, identity-10, identity-11, identity-12, identity-13, identity-14, identity-15, identity-20, identity-21, identity-22, identity-23, identity-25, identity-26, identity-28, identity-51, identity-54, identity-57, identity-58, identity-59, identity-61, identity-62, identity-63, identity-64, identity-65, identity-67, identity-69, identity-70,
access-03, access-13, access-14, access-15, access-16, access-17, access-18, access-22, access-30, access-32, access-35, access-40, access-42,
channel-02, channel-05, channel-06, channel-07, channel-15, channel-19, channel-20,
message-01, message-02, message-11, message-22, message-23, message-31, message-33,
delivery-02, delivery-04, delivery-05, delivery-06, delivery-09, delivery-10, delivery-11, delivery-13, delivery-14, delivery-15, delivery-23, delivery-25, delivery-31, delivery-32, delivery-33, delivery-35, delivery-36, delivery-37, delivery-39, delivery-40, delivery-42, delivery-44,
api-01, api-02, api-03, api-05, api-06, api-07, api-08, api-10, api-12, api-13, api-20, api-21, api-31, api-32, api-33, api-34, api-40, api-41, api-50, api-60, api-70, api-72,
health-01,
log-01, log-02, log-03

PART (64):
glossary-09, glossary-11,
identity-01, identity-06, identity-24, identity-27, identity-29, identity-40, identity-41, identity-42, identity-43, identity-50, identity-52, identity-53, identity-55, identity-60, identity-66, identity-68,
access-01, access-02, access-04, access-10, access-11, access-20, access-25, access-31, access-33, access-34,
channel-01, channel-09, channel-10, channel-12, channel-14, channel-18,
message-03, message-04, message-10, message-20, message-30, message-32, message-50, message-51,
delivery-01, delivery-03, delivery-07, delivery-08, delivery-20, delivery-21, delivery-22, delivery-24, delivery-26, delivery-27, delivery-34, delivery-38, delivery-41, delivery-43,
api-04, api-11, api-30, api-51, api-52, api-71, api-73,
log-05

OUT (135):
identity-04, identity-05, identity-09, identity-30, identity-31, identity-32, identity-33, identity-34, identity-35, identity-56, identity-71,
access-12, access-19, access-21, access-23, access-24, access-41, access-51, access-52, access-53,
channel-03, channel-04, channel-08, channel-11, channel-13, channel-16, channel-17,
message-12, message-13, message-21, message-34,
delivery-12, delivery-16, delivery-17, delivery-18, delivery-19, delivery-28, delivery-30,
task-10, task-11, task-12, task-13, task-14, task-15, task-16, task-17, task-20, task-21, task-22, task-23, task-24, task-30, task-31, task-32, task-33, task-34, task-35, task-40, task-41, task-42, task-50, task-51, task-52, task-60, task-61, task-62, task-63, task-64, task-70, task-71,
memory-01, memory-02, memory-03, memory-04, memory-05, memory-06, memory-07, memory-10, memory-30, memory-31, memory-32, memory-33, memory-40, memory-41, memory-42, memory-43, memory-44,
search-01, search-02, search-10, search-11, search-12, search-13, search-14, search-15, search-16, search-17, search-18, search-20, search-21, search-22, search-30, search-31, search-32, search-33, search-34, search-35, search-36, search-37,
status-01, status-02, status-03, status-04, status-05, status-06, status-07,
health-02, health-03, health-04, health-05,
inspect-01, inspect-02, inspect-03, inspect-04, inspect-05, inspect-06, inspect-07, inspect-08,
metrics-01, metrics-02, metrics-03, metrics-04, metrics-05, metrics-06,
log-04

PENDING (4):
access-50, message-40, message-41, message-42

## Security review notes (2026-12-12, to resolve in the plan)

The security review of this inventory approved it with these notes. The plan resolves each one, or it goes to Eric.

1. Retirement and demotion races cover stream B only. Every stream A write (including `resetCredential` and `updateClient` racing the target's retirement, and writes by a just-retired or demoted administrator) re-checks in its transaction, with a two-replica test.
2. Until stream C's idempotency lands, refuse the `Idempotency-Key` header rather than accept and ignore it. Put replay re-authorization (api-51) in the seam, or add a guard test.
3. `CredentialFacts` must not take a boolean computed by the handler. Pass the looked-up view and compare inside `internal/access` (#29).
4. Unsigned cursors (Question 10) are safe only if:
   - the cursor holds a position only, strictly decoded and bound;
   - filters and the caller come from the request;
   - the access filter is in SQL on every page.
   This departs from api-40's letter, so it needs a contract sentence and an accepted-risk entry.
5. The `jti` purge (Question 12) runs only after the signature verifies. It deletes only rows expired by the database clock, and a purge failure never skips the replay check. An expired idempotency receipt must not block a new one under the unique (`identity_id`, `idem_key`) key. Record the unbounded growth of gone sessions and hidden inbox content.
6. Held watches need per-identity and per-replica caps with a retryable refusal. One armed watch per session bounds nothing, since sessions per identity are uncapped.
7. Bound the assertion `iat` in the same contract edit as the `jti` bound (Question 11).
8. A held watch using a stolen token survives a credential reset until `watch_max_seconds`. Either accept that explicitly or bump the watch generation on reset.
9. Replicas with mixed registration modes on one database: record the mode at start, and warn or refuse on a mismatch.
10. Fix a lock order between the `bootstrap` and `admins` lock rows.
11. OAuth credentials placed in the request context never reach logs, traces or problem details.

