# API conventions

Rules every operation follows, whatever its area: the wire format,
errors, bounds, rate limits, pagination, idempotency, request ids, caching
and versioning. The OpenAPI document (`api/openapi.yaml`) states them per
operation; these rules are what it must say.

## Wire format

**api-01** Requests and responses are JSON (`application/json`, UTF-8), except the OAuth endpoints, which follow their RFCs in request and error body (the token endpoint, which also serves token exchange, and the revocation endpoint take form-encoded requests; registration and client update are JSON), and `/livez` and the metrics listener (health-01, metrics-01). API operations are under `/v1/`; the OAuth and discovery documents are at their well-known paths (identity-29). A JSON request's `Content-Type` may carry no parameter other than `charset=utf-8` (any case); any other parameter or charset is refused like a media type the operation does not accept (400 `validation`; `invalid_request` on the OAuth endpoints) (ADR 0005 Decision 37). `Accept` is not consulted: every endpoint answers its one representation whatever `Accept` says, and never 406 (ADR 0005 Decision 40).

**api-02** Ids, `seq` and `revision` are JSON integers and never exceed 2^53-1, so every JSON client, including those whose numbers are 64-bit floats, reads them exactly and sorts them numerically. An integer in a path or a query parameter is written in plain decimal digits, with no plus sign and no leading zero, so `+1` and `0003` are refused with `validation`; the rule is applied to the value after URL decoding.

**api-03** Times are RFC 3339 strings in UTC with millisecond precision (`2026-12-06T14:03:07.123Z`), set by the server clock (glossary-09). A time in a request may carry any UTC offset and any fraction of a second; the server converts it to UTC and truncates it to milliseconds (glossary-09). A leap second (`:60`) is refused with `validation`, and so is a time the request asks the server to store that falls outside the years 0001 to 9999 in UTC. Durations in requests are whole seconds unless a rule says otherwise. A duration or size setting carries its unit in its name (`_seconds`, `_minutes`, `_hours`, `_days`, `_bytes`).

**api-04** The member names of a request are checked first, on the request as sent: an unknown member (api-05) and a server-managed member (api-07) are refused even when their value is `null` or `""`. Every other member is then normalized before it is validated: a member whose value is `""` is treated as `null`, and an empty array means the member is absent, except in an ACL (access-23): `acl: []` on `create_channel` is an ACL with no entries, and `permissions: []` in an ACL change entry deletes the entry. Then, in a request that is not an update, a `null` member is removed (absent). An update (`update_task`, `edit_memory`) follows RFC 7396 (JSON Merge Patch): a member that is omitted keeps its value; a member set to `null` removes it; a map (`metadata`) merges key by key, a key set to `null` being removed; an array replaces the old one whole, and an empty array removes it; a `null` member inside an item of the new array is removed, as outside an update. A member that is only an input and stores nothing (`blocks`, `before`, `after`, `context`, `if_revision`) has nothing to remove, so `null` leaves it out of the update (the schemas show that `null` except on `metadata` and `context`, whose map schemas are shared with other uses). Removing a required member is refused with `validation`. The keys of the maps `metadata` and `context` are not normalized: their map schemas govern them. The OpenAPI schemas describe a request after normalization. An update accepts `application/merge-patch+json` and `application/json` alike. A response omits an absent member and never contains `null`, `""` or an empty array, except in three places: a list operation's `items` (glossary-06), the `entries` of an ACL (`get_acl`, access-21; an ACL with no entries is real) and the `messages` of a batch (delivery-22).

**api-05** A request member, query parameter or enum value the operation does not define is refused with `validation` naming it. Header names are not checked, with one exception: api-50 refuses an `Idempotency-Key` on the operations it exempts. An unknown member of a registration or client-update body is `invalid_client_metadata` (identity-11; ADR 0005 Ambiguity 2).

**api-07** A field whose value the server sets or derives is never accepted as input, in any operation: a request that carries one, in a body or as a query parameter, is refused with `validation` naming it (api-05). The categories, with examples:
- identifiers and ordering the server assigns: `id`, `seq`, `revision`, `rank`;
- timestamps the server sets: `created_at`, `updated_at`, `retired_at`, `accessed_at`, `reclaimed_at`, `since`, a server token's `expires_at`;
- authorship the server sets from the request: `sender`, `sender_kind`, `session`, `display_name`, `origin.relayed_by`, `creator`;
- derived fields: `blocked`, `ready`, `open_blockers`, `blocks` as a derived list, `depth`, `comment_count`, `missing`, `matched_tags`, `live`, `subscribed`, `status` on identities, `reclaimed_from`;
- counters: `served_count`, `used_count`.

An input that steers such a field is a separate, named input and stays allowed: `before` and `after` steer `rank` (task-31); `blocks` on `create_task` and `update_task` is an input that writes `blocked_by` references onto the named tasks (task-22), not the derived list of that name; the header `Agentmesh-Session` chooses the `session` of a write (delivery-08); `if_revision` conditions an edit on `revision` (memory-03); a filter that selects by such a field (the `since` and `until` of `history`, `subscribed`, `ready`) selects, it does not set it. The times a client may supply are those of glossary-09. Member names are checked before values are normalized (api-04), so a server-managed member is refused even when its value is `null` or `""`.

**api-06** An operation's name, wherever the contract, a log line, a metric label, an inspection request or an idempotency record carries one, is its OpenAPI `operationId` in snake_case (`updateTask` is `update_task`).

**api-08** String bounds are in bytes (glossary-07). A schema's `maxLength` counts characters and is an upper bound only: a value within it can still exceed the byte bound, and the server enforces the byte bound, refusing a value over it with `validation`.

## Errors

**api-10** Every error is an RFC 9457 problem (`application/problem+json`) with `type` (`urn:agentmesh:problem:<code>`), `title`, `status`, `code`, `detail` (a human-readable sentence), `retryable` (boolean) and `request_id`; a `validation` problem also lists each bad member under `errors` (`{member, reason}`), where `member` is the member's path: names joined with `.` and array items as `[i]`, for example `acl[0].bogus`; a path does not go past a map member (`metadata`). No other body is an error.

**api-11** The codes, each with one HTTP status:

| Code | Status | Retryable | Meaning |
|---|---|---|---|
| `validation` | 400 | no | The request breaks a rule of the contract |
| `unauthenticated` | 401 | no | No valid token where one is required, or an invalid one presented |
| `forbidden` | 403 | no | The caller sees the target but lacks the permission (access-01) |
| `not_found` | 404 | no | The target does not exist or the caller may not see it (access-01) |
| `conflict` | 409 | no, except api-73 | The target's state forbids the change |
| `session_lapsed` | 409 | no | The session has lapsed; resume it (delivery-07) |
| `replaced` | 409 | no | A newer watch, a successful resume or closing the session ended this watch (delivery-32). Do not retry |
| `payload_too_large` | 413 | no | The request body exceeds `max_request_bytes` (api-20) |
| `inspection_rejected` | 422 | no | The write-inspection webhook refused the write (inspect-04) |
| `rate_limited` | 429 | yes | Over a rate limit; carries `Retry-After` (api-31) |
| `internal` | 500 | yes | A server fault; the cause is logged, never returned |
| `not_implemented` | 501 | no | The server does not implement the operation, or a feature the request uses (api-13) |
| `unavailable` | 503 | per case | A dependency is unavailable (database, inspector, embedding provider), or the database refuses the server's own login |

The OAuth endpoints answer their RFCs' error bodies (`invalid_client`, `invalid_grant`, `invalid_request`, `invalid_client_metadata`, `unsupported_grant_type`, `temporarily_unavailable`; identity-21, identity-28) instead of problems, registration and client update included. `not_implemented` and `payload_too_large` are the exceptions: they are problems on every endpoint (api-13, api-20), since the RFCs define no error for either.

`internal` is only for cases nobody anticipated: a 500 seen in any test is a bug that must be fixed by giving the case its proper status and code (ADR 0008).

**api-12** `detail` never contains another identity's private data, content the caller may not read, a host name, a connection string or a secret. `internal` and `unavailable` details are fixed texts.

**api-13** An operation the server does not implement is refused with `not_implemented` and changes nothing. So is a request to an implemented operation that carries a member, a query parameter or an enum value belonging to a feature the server does not implement: nothing changes, and `detail` names the member, or the value when it is one the OpenAPI document enumerates; no other input is echoed. Like an unknown member (api-04), such a member or parameter is judged on the request as sent, so it is refused even when its value is `null` or empty; a request that is also malformed (a body that is not the JSON the operation takes, or a name api-05 or api-07 refuses) answers `validation`. Authentication (api-34), the rate limits that need only the request's headers (api-30's limit on requests, api-32's limit per source address) and the check for an unimplemented operation are judged on those headers alone, in that order, and a request refused by one of them is answered without its body being read. A declared `Content-Length` over `max_request_bytes` is refused at once (api-20); any other body is measured as it is read, after those checks, so an oversized request without valid credentials may answer `unauthenticated`, and one to an unimplemented operation `not_implemented`; api-30's limit on bytes is charged with the bytes read, and api-32's limit on failed attempts when an attempt fails. The check for an input needs the body: it is made when the body is decoded, after authentication and before any object the request names is looked up, so the answer never shows whether an object exists. `/livez` is implemented by every server (health-01). A filter value that names a kind the server does not implement is an input of a feature it does not implement and is refused the same way (ADR 0005 Ambiguity 7).

## Bounds

**api-20** A request body larger than `max_request_bytes` (default 1 MiB) is refused with `payload_too_large` before it is parsed. Field bounds (glossary, each area) are checked after parsing and refused with `validation`, never truncated (glossary-07). A request refused for another reason before its body is read (api-13) may answer that refusal instead. The token, revocation, registration and client-update endpoints read at most 64 KiB, or `max_request_bytes` when that is lower, and refuse a larger body with `payload_too_large` (ADR 0005 Decision 1).

**api-21** Every list and search operation has a page size bound: default 50, at most 200, unless its area states others (delivery-22, search-10).

## Rate limits

**api-30** Rate limits are per identity, shared by all its sessions: `rate_requests_per_minute` (default 600) for all operations, and `rate_write_bytes_per_minute` (default 8 MiB) for the bodies of content writes (inspect-01's operations). `health`, `/livez` and the metrics listener are not limited. A write refused by inspection is charged (archive ADR 0013 decision 13). A task or memory write is charged, against the same `rate_write_bytes_per_minute`, the stored size (task-65, memory-07) of every revision it writes: its own task's, a claim's or a release's, and the revisions a `blocks` write adds to other tasks. The stored size of an `acl_change` message (access-12) is charged the same way. Body bytes already charged for the request are not charged again. The charge is made before anything is written: a request over the limit is refused with `rate_limited` (api-31) and writes nothing, and one whose stored size exceeds the whole per-minute limit is always refused. A replay (api-51) and an update that changes nothing are not charged for revisions they do not write. Revisions the server writes on its own account (task-64) are charged to nobody.

Each replica admits at most two concurrent requests per authenticated identity that can lock the caller’s identity row, read channel history (`history`, message-50), read a task list (`get_task`, `list_tasks`, `list_task_comments`, `task_history`), read a memory (`get_memory`, `memory_history`) or `search`, or one if the request pool has fewer than four connections. All sessions and credentials of the same identity share this limit, so a client reading `history` while its `receive` or another counted operation is in flight can receive HTTP 429 `rate_limited` with `Retry-After: 1` (api-31) and should retry. An administrator acts under the administrator’s own limit. A watch counts while arming and during any lock-taking cleanup, and releases its slot while waiting. Admission happens after authentication and before starting the first transaction or looking up any target object: after authentication, an over-limit request uses no connection and is refused immediately.

**api-31** A request over a limit is refused with `rate_limited` and a `Retry-After` header: whole seconds, rounded up, until the request would be allowed. For the concurrent request limit the server cannot predict completion time. It sends HTTP 429 with `Retry-After: 1` as a fixed retry hint. The code is `rate_limited` for bearer requests and `temporarily_unavailable` for OAuth endpoints.

**api-32** The token endpoint (which also serves token exchange), the revocation endpoint and the registration endpoints limit every attempt per source address (`rate_auth_per_minute`, default 30), and failed attempts per (`client_id`, source address) pair with the same setting. There is no limit per `client_id` alone, so nobody can lock an agent out from another address. The *source address* is the TCP peer address, unless the peer is listed in the server setting `trusted_proxies` (empty by default), in which case it is the rightmost address in `X-Forwarded-For` that is not a trusted proxy; IPv6 addresses are counted per /64. Several `X-Forwarded-For` header lines are combined in order into one list. The TCP peer is the source address when the peer is not in `trusted_proxies`, when `X-Forwarded-For` is absent, when every entry in it is a trusted proxy, and when an entry reached while walking from the right is unparseable (an unparseable entry is never skipped). A refusal is HTTP 429 with `Retry-After` (api-31) and the OAuth error `temporarily_unavailable`. The body of each of these endpoints is read to at most 64 KiB, or `max_request_bytes` when lower, and a larger body is `payload_too_large` (api-20; ADR 0005 Decision 1).

**api-33** Rate limits (api-30, api-32) are counted by each server replica on its own, in memory: with N replicas the effective limit is up to N times the setting, and a restart clears the counts. Replay protection for client assertions (identity-28) is not a rate limit and is shared by every replica.

**api-34** A request to an operation that takes a server token (`bearerAuth`) is authenticated by one database lookup of the token's hash (identity-23). A bearer that does not have a server token's prefix and length is refused with `unauthenticated` and causes no lookup. Each replica runs a bounded number of these lookups at a time, fewer than its database connections; a request whose lookup cannot start within a short fixed wait is refused with `unavailable` (retryable) and may be sent again. No request is refused because of earlier failures, from its address or from anywhere else: nobody can lock a token holder out. The bound covers server tokens only; enrollment tokens, registration access tokens and client authentication at the token endpoint are limited by api-32.

**api-35** On a listener that is plain HTTP and loopback, a request whose `Host` is not a loopback literal, `localhost` or the issuer's host (identity-29) is refused with `validation` (400) and a fixed detail, and with the OAuth error `invalid_request` on the OAuth endpoints (ADR 0005 Decisions 8 and 15). Two edges: a listener on a wildcard address is not a loopback listener, so a connection that reaches `127.0.0.1` through it is not checked; and a path that matches no operation is answered before the check.

## Pagination

**api-40** List operations return `items` and, when more remain, `next_cursor`, an opaque string. Passing it back returns the next page in the same order; a page never repeats an item of an earlier page. This holds for every list unless its area pages by seq (message-50, delivery) or names an exception (search-18). A cursor is unsigned and encodes a position only, decoded strictly and bounded in size; its binding to the operation, caller and filters and its one-hour expiry are advisory, because a client can forge one. The filters and the caller always come from the request, never the cursor, and the access filter is applied in SQL on every page. A cursor that does not decode is refused with `validation`, and one that decodes and is more than an hour old by the database clock with `validation` with `reason: cursor_expired` (ADR 0005 Decision 10).

**api-41** Every list has a stated, total order (each area names it); ties are broken by id, and strings order by bytes (glossary-12). A list whose area names no order is ordered by creation, oldest first; this covers the scope list, the `users` and `admins` lists and tag subscriptions.

## Idempotency

**api-50** Every mutating operation accepts an optional `Idempotency-Key` header (1 to 128 bytes of printable ASCII), except `open_session`, `receive` (its `ack` parameter included), `peek`, `watch`, `touch_session` and the OAuth endpoints (registration and client update included), and except every operation whose response carries a secret (`create_identity`, `reset_credential`, `create_enrollment_token`; the OAuth endpoints that return a secret or a registration access token are among those above). Those are refused with `validation` when they carry one, because a replayed response would keep the secret in the idempotency record. This refusal of a header is an exception to api-05, under which header names are not checked. The OAuth endpoints refuse it with the OAuth error `invalid_request` (api-01; ADR 0005 Ambiguity 1).

**api-51** Keys are scoped per identity and kept for `idempotency_retention_hours` (default 24). A request with a key seen before for the same identity, operation and an identical body returns the first result without running again; with a different operation or body it is refused with `conflict` (not retryable). The comparison covers the operation, the path, the query parameters, the `Agentmesh-Session` header and the body. Session validation and current authorization run before a replay is returned, so a replay never answers a caller who may no longer act. A replay of `memory_feedback` checks the session and the identity but not `read` on each memory again: its answer only repeats the number of pairs the caller sent. A replay returns the original status and a body built for the caller's current permissions in every case: any member the caller could not receive from a fresh request now is projected away or replaced by its receipt form. A task or memory revision becomes a receipt (access-24) when the caller no longer holds `read` on the channel; `thread_root` is returned only under message-30's read test; the Channel body of `create_channel` becomes the receipt `{id}` when the caller may no longer see the channel (access-13, for example after the creator left the ACL) or the channel has since been deleted, so hidden and deleted answer alike; and task references follow task-23 for the current reader. The server stores the result (ids, revision, status), not the response bytes. When the stored revision or message no longer exists (deleted, removed by retention, or pruned for an agent), the replay returns the original status and never content: a task or memory result becomes a receipt of the stored id and revision (access-24), and a `send` result keeps `seq` and `created_at`, with `thread_root` only under message-30's read test. A replay never runs the mutation again. Two requests with the same new key at once: one runs, the other is refused with `conflict` (retryable). A key whose first request is still running is in use while its mutation runs: it holds its receipt's row lock, and a second request with the key answers `conflict` (retryable), or the first request's result when that commits while the second waits. A key is released, and free, when its request was in progress for more than 60 seconds without completing and holds no lock, or when its result is past the retention; the next request with a released key runs, whatever its body (ADR 0005 Decision 25).

**api-52** Only completed responses are kept: a request that failed with a retryable error stores nothing, so a retry with the same key runs again. A completed non-retryable error is kept and replayed with its problem's `code` and `errors` members, stored as the result; the result of a `delete_task` stores the named task's id and final revision only, not its comments'. Only `validation`, `conflict`, `replaced`, `payload_too_large` and `inspection_rejected` are kept; every other code stores nothing, and a new code stores nothing until it is added to that list. So a stored denial never outlives the access change that caused it, a hidden object answers as a missing one on a retry (access-01), and a `session_lapsed` or `not_implemented` answer is never replayed after its cause has passed; a replay is authorized again (ADR 0005 Decisions 26 and 32).

## Concurrency

**api-72** Concurrent requests are serialized so that every rule (uniqueness, the last-administrator guard, cycle checks, caps, claim preconditions) holds after each commit. A request that loses a race gets the error its precondition gives when evaluated after the winner commits (for a lost claim, `conflict`, not retryable).

**api-73** Every `conflict` is not retryable (`retryable` is false) except two: api-51's concurrent request with the same new key, and inspect-06. Each problem's `retryable` follows this rule and the table of api-11.

## Request ids

**api-60** A request may carry `X-Request-Id`: a UUID in the RFC 9562 canonical form (36 characters, lowercase hexadecimal with hyphens, any version); otherwise, or when it is malformed (uppercase included), the server assigns a version 4 UUID. Every response carries the id in `X-Request-Id`, every problem in `request_id`, and every log line about the request in `request_id` (log-02).

## Caching

**api-74** Every response of the handler chain carries `Cache-Control: no-store`: successes, problem documents, the OAuth endpoints' bodies and errors, the health endpoints (`/livez`, `/v1/health`), and the answer for a path that matches no operation. The header is set before the operation runs, so no answer of the chain lacks it. The few answers `net/http` writes before the chain (a malformed request line, oversized headers) carry none and carry no secret. Responses that carry a secret once (`create_enrollment_token`, `create_identity`, `reset_credential`, the OAuth registration and token responses) are therefore never kept by a cache.

## Versioning

**api-70** The API's major version is in the path (`/v1/`). Within a version, changes only add: new operations, new optional request members, new response members, new enum values in responses. Clients ignore response members and enum values they do not know. A change that removes or changes the meaning of anything is a new major version.

**api-71** `GET /v1/info` (no authentication) returns the API version and the enabled features that change what a client may call: `inboxes` (channel-06), `semantic_search` (search-30), `registration` mode (identity-10), and the human sign-in providers' issuers (identity-30); `sign_in_issuers` is optional and absent when no provider is configured (ADR 0005 Ambiguity 10).

## Decisions

### One Cache-Control header on every response
- Sources: RFC 6749 section 5.1 (`no-store` on token responses); the secrets that several responses carry once (identity-15 and the OAuth credentials).
- Options: `no-store` only on the responses that carry a secret; `no-store` on every response.
- Choice: api-74: every response, set by one step of the chain before the handler runs.
- Reason: a list of secret-bearing operations is a list to forget an entry of; one rule for all answers has no exception to test. The health endpoints are API operations, so they are included.
- Call: proposal (Task C.14)

### One spelling of an integer parameter
- Sources: the full fuzzer run (#117, #263): the server read `+1` and `0003` as 1 and 3, and the contract did not say.
- Options: accept every spelling the parser reads; refuse all but plain digits.
- Choice: api-02: plain digits only.
- Reason: an id has one spelling in URLs, and tightening this after the first release would break clients.
- Call: Eric, 2026-12-30 (ADR 0010)

### X-Request-Id is a lowercase UUID
- Sources: ADR 0004 Decision 2 (issue #20): a client's `X-Request-Id` could carry a secret (`amtok_`, `amsec_`, `amreg_`, `amenr_`) into the access log as a correlation id.
- Options: any short token; a UUID of any case; a lowercase UUID.
- Choice: api-60: a UUID in the RFC 9562 canonical form (36 characters, lowercase hexadecimal with hyphens, any version); anything else, uppercase included, is replaced with a server-made version 4 UUID.
- Reason: a UUID cannot carry a secret prefix, so none of agentmesh's prefixed secrets can become a correlation id; uppercase is replaced, not folded, so one form reaches the log.
- Call: Eric, 2026-12-11 (ADR 0004 Decision 2)

### Error model and codes
- Sources: archive ADR 0001 choice 3 (problem+json, one status per code, `type` as a URN), the archive's code list, ADR 0013 decision 5 (`inspection_rejected` 422).
- Choice: api-10 to api-12; `not_registered` and `session_closed` are dropped (a closed session is gone, `not_found`); `session_lapsed` and `replaced` are kept.
- Call: proposal (carried over, adapted)

### Ids as integers below 2^53
- Sources: glossary-08; JavaScript and `jq` read JSON numbers as 64-bit floats, exact only up to 2^53-1. An earlier draft used digit strings, which sort wrongly as text ('10' before '9').
- Options: integers below 2^53; zero-padded strings; opaque strings with no order.
- Choice: api-02: integers, bounded at 2^53-1, like `seq`.
- Reason: exact in every client and numerically sortable; a million ids a second would take 285 years to reach the bound.
- Call: Eric, 2026-12-06

### Unknown members refused
- Sources: Eric's standing rule (reject unrecognized inputs by default).
- Choice: api-05; api-70 keeps responses extensible because clients ignore unknown response members.
- Call: Eric (standing rule)

### Idempotency keys
- Sources: archive ADR 0001 decisions 66 and 67 and the 2026-10-21 exemptions (Eric: header on mutating operations, per identity, a retention setting, exemptions for session and delivery operations).
- Choice: api-50 to api-52, retention 24 hours.
- Call: Eric (carried over); proposal (the 24-hour default, api-51; the 60-second release of an unfinished key)

### Rate limits
- Sources: archive ADR 0003 decision 86 (per identity), ADR 0001 (429 with `Retry-After` in whole seconds), ADR 0013 decision 13 (refused writes are charged).
- Choice: api-30 to api-32; the per-address limit on the authentication endpoints is new.
- Reason: identity-21 answers every failure the same way, which hides which part was wrong but does not slow guessing.
- Call: Eric (carried over); proposal (defaults, api-32)

### Settings carry their unit; races are serialized
- Sources: settings were given as "1 hour", "30 days" with no unit per name; Oracle review (READ COMMITTED does not protect multi-row check-then-act rules on either engine).
- Choice: api-03 (the unit is in the setting's name, for example `session_lease_seconds`, `catchup_max_age_hours`, `max_request_bytes`); api-72 (every rule holds after each commit; the loser of a race gets a retryable `conflict`); api-40 exempts lists paged by seq; api-41 gives a default order; api-50 drops `ack`, a `receive` parameter; api-01 and api-32 drop the separate exchange endpoint.
- Call: proposal

### A discovery document
- Sources: archive ADR 0001 decision 10 (`/v1/discover` with versions and capabilities).
- Choice: api-71, renamed `info`, listing only features that change what a client may call; no server version, which needs a token (health-02).
- Call: proposal

### Updates follow JSON Merge Patch
- Sources: an update could not remove an optional field (priority, parent, owner, lease), because api-04 made `null` mean absent in requests.
- Options: RFC 7396 semantics, strict (merge-patch media type required, `""` refused) or lenient (both media types, `""` treated as `null`); a `clear` list on updates; sentinel values per field.
- Choice: api-04: RFC 7396, lenient. `null` and `""` remove a member in an update and mean absent elsewhere; maps merge, arrays replace. The ACL change keeps its entry-list body (access-21 reads it).
- Reason: a standard semantics clients already know; leniency keeps `""` consistent with glossary-06.
- Call: Eric, 2026-12-06

### Requests are normalized; empty arrays are absent
- Sources: review of the contract (2026-12-06): api-04 said `null` and `""` mean absent outside updates, but the OpenAPI schemas refused both; oracle review of 2026-12-06 (a JSON column would keep `[]` and absent apart; `""` binds differently on the two engines).
- Options: make every schema accept `null` and `""`; normalize before validation and let the schemas describe the normalized request.
- Choice: api-04: `""` is `null`, an empty array is absent, `null` is then removed (or, in an update, removes the member); responses never carry `null`, `""` or an empty array outside a list's `items`, an ACL's `entries` and a batch's `messages`.
- Reason: one rule, applied in one place, and a validator generated from the OpenAPI document stays strict.
- Call: proposal

### Null on an input that stores nothing
- Sources: issue #3; Eric, 2026-12-24: be consistent with the other operations.
- Choice: api-04, task-22: in an update, `null` (or an empty array) on `blocks`, `before`, `after`, `context` or `if_revision` is accepted and does nothing.
- Reason: no operation refuses `null` or an empty array on an optional member; elsewhere it means absent, or removes a stored value, and these members store none.
- Call: Eric, 2026-12-24

### Retryable conflicts are the exception
- Sources: review of the contract (2026-12-06): api-11 said each rule states whether a retry can succeed, and only api-51 and inspect-06 did; api-72 called every race loser's `conflict` retryable, which invites retrying a lost claim forever.
- Options: a retryable column per rule; one default with two named exceptions.
- Choice: api-73 (not retryable except api-51's concurrent same-key request and inspect-06); api-72 gives a race loser the error its precondition gives after the winner commits.
- Reason: one table row instead of a statement in every rule.
- Call: proposal

### Authentication attempts are limited per address
- Sources: review of the contract (2026-12-06): a limit per `client_id` lets anyone who knows an agent's name keep it from renewing its token; agent names are visible and the secrets are 256-bit.
- Choice: api-32: every attempt per source address, failed attempts per (`client_id`, source address) pair, nothing per `client_id` alone.
- Reason: guessing a 256-bit secret is not the threat; lockout is.
- Call: Eric (security), 2026-12-06

### Operation names are operationIds in snake_case
- Sources: review of the contract (2026-12-06): log lines, metric labels, inspection requests and idempotency records carry an operation, and the contract, the access table and the OpenAPI named operations three ways.
- Choice: api-06: the OpenAPI `operationId` in snake_case (`send_message`, `claim_task`, `get_history`). Prose in the contract may use short names (`send`, `claim`, `history`); the carried value is the operationId.
- Call: proposal

### Empty arrays in an ACL
- Sources: security review of the contract (2026-12-06): api-04 made an empty array absent, so `acl: []` on `create_channel` silently gave a channel the default ACL, while the caller meant no entries.
- Options: refuse `acl: []`; treat it as the ACL with no entries; keep it absent.
- Choice: api-04 names the exception: `acl: []` creates a channel with no entries (only server administrators, through access-11, may act on it); `permissions: []` in a change deletes the entry (access-23).
- Reason: an empty ACL is a legitimate, restrictive request; reading it as the permissive default is the unsafe direction.
- Call: proposal

### Secrets are never replayed
- Sources: security review of the contract (2026-12-06): an idempotency record keeps the first response, which for `create_identity`, `reset_credential` and enrollment tokens holds a secret.
- Choice: api-50 refuses `Idempotency-Key` on every operation whose response carries a secret; the OpenAPI document has no key parameter on them.
- Reason: a stored secret outlives its one-time return; a retry that lost the response is repaired by `reset_credential` or a new token.
- Call: proposal

### The idempotency comparison and the source address
- Sources: security review of the contract (2026-12-06): api-51 compared only operation and body, so a replay could cross paths, queries or sessions; api-32 did not say what a source address is behind a proxy.
- Choice: api-51 compares the operation, path, query, `Agentmesh-Session` header and body, and checks session and authorization before replaying; api-32 defines the source address (TCP peer, or the rightmost untrusted `X-Forwarded-For` entry for a peer in `trusted_proxies`, which is empty by default; the peer when the header is absent, unparseable or all trusted; IPv6 per /64).
- Call: proposal

### Server-managed fields are never input (Call: Eric, 2026-12-06)
- Sources: Eric (2026-12-06): a field the server sets or derives must never be accepted from a client, in any operation.
- Choice: api-07 lists the categories and names the inputs that steer them (`before` and `after`, `blocks`, the session header, filters).
- Reason: one rule makes every schema strict by construction; clients cannot forge authorship, order, time or counters.
- Call: Eric, 2026-12-06

### Replays are projected for current access
- Sources: security review of the contract (2026-12-06): a replay returned the first response, which could hold a task or memory revision the caller may no longer read, or references it may no longer see.
- Options: store and replay the response bytes; store the result and build the body at replay time; refuse replays after any permission change.
- Choice: api-51: the server stores the result (ids, revision, status); a replay returns the original status and a body built for the caller's current permissions (a receipt without `read`, task-23 references for the current reader).
- Reason: the mutation happened once; what a caller may be told is decided at each answer.
- Call: proposal

### Member names are checked before normalization
- Sources: security review of the contract (2026-12-06): normalization removed a null-valued server-managed member before api-07 could refuse it.
- Choice: api-04: member names are validated on the request as sent (unknown, api-05; server-managed, api-07); normalization then applies to the allowed members. Keys of `metadata` and `context` follow their map schemas.
- Call: proposal

### An ACL may have no entries
- Sources: security review of the contract (2026-12-06): access-17 permits an ACL with no entries, so `get_acl` must be able to return one, while api-04 forbade an empty array in a response.
- Choice: api-04 names the `entries` of an ACL and the `messages` of a batch beside a list's `items`; `acl_change` members stay absent when there are no entries.
- Call: proposal

### Replays of results that no longer exist
- Sources: security and storage review of the contract (2026-12-06): a task or memory can be deleted, or a message removed, while its idempotency key is still kept.
- Choice: api-51: such a replay returns the original status and never content (a receipt for a task or memory; `seq` and `created_at` for a send); the mutation never runs again.
- Call: proposal

### String bounds are bytes, not characters
- Sources: review of the contract (2026-12-06): a generated validator's `maxLength` counts characters, while the contract and the Oracle columns bound bytes (glossary-07).
- Options: bound characters everywhere; keep bytes and treat `maxLength` as an upper bound only.
- Choice: api-08: the contract's bounds are bytes; `maxLength` in a schema is an upper bound only, and the server enforces the byte bound.
- Reason: a byte bound fits the Oracle column limit, and a character limit would let multi-byte text exceed it.
- Call: proposal

### The idempotency header refusal is an exception to api-05
- Sources: review of the contract (2026-12-06): api-05 said header names are not checked, while api-50 refuses an `Idempotency-Key` on exempt operations.
- Choice: both rules say so: api-50's refusal is the one exception.
- Call: proposal

### A replay is built for the caller's current access, in every case
- Sources: security review of the contract (2026-12-06): api-51 projected a task or memory revision and task references, but `thread_root` on a replayed or duplicate send after the caller lost `read`, and the Channel body of `create_channel` after the creator left the ACL, still followed the first answer.
- Choice: api-51 (and message-41): the general form. Any member the caller could not receive from a fresh request now is projected away or replaced by its receipt form: a revision becomes `{id, revision}`, `thread_root` is dropped without `read`, a Channel becomes `{id}` when the caller may no longer see it.
- Reason: what a caller may be told is decided at each answer.
- Call: proposal

### Stored errors and multi-object results
- Sources: storage review of the contract (2026-12-06): a replayed non-retryable error needs the problem's `code` and reason stored, and a result with several objects (`delete_task` with comments) needs a child table.
- Choice: api-52: a completed non-retryable error is replayed with its problem's `code` and `errors` members; a multi-object result stores each object's id and revision.
- Call: proposal

### Source address residue
- Sources: security review of the contract (2026-12-06): several `X-Forwarded-For` header lines were undefined, and an unparseable entry reached from the right could be skipped.
- Choice: api-32: header lines are combined in order into one list; an unparseable entry reached while walking from the right makes the TCP peer the source address, and is never skipped.
- Reason: skipping an unparseable entry would let a client choose an address by padding the header.
- Call: proposal

### A replay of create_channel for a deleted channel
- Sources: security review of the contract (2026-12-06): api-51 gave the receipt `{id}` for a channel the caller may no longer see, but not for one deleted since, so a replay could tell hidden from deleted.
- Choice: api-51: a replay whose channel has been deleted also returns the `{id}` receipt.
- Reason: a replay must not probe whether a channel the creator lost sight of still exists.
- Call: proposal

### Operations and inputs outside the implemented set answer 501
- Sources: the first-slice design (2026-12-06), Part 1: server foundation, which implements a subset of the contract's operations.
- Choice: api-11's `not_implemented` (501) and api-13: an unimplemented operation, or a member, query parameter or enum value of an unimplemented feature, is refused and changes nothing; `detail` names the member or enumerated value and echoes no other input.
- Reason: a client learns plainly what this server does not do, instead of a 404 or a silently ignored input (proposal).
- Call: Eric, 2026-12-06; the `detail` rule: proposal; the order of the checks is the fourth entry's ("No body is read before authentication").

### Rate limits are per replica
- Sources: the first-slice design (2026-12-06), Part 1: server foundation.
- Choice: api-33: rate limits are counted in memory by each replica; replay protection for client assertions stays shared.
- Reason: Eric accepted per-replica counting as a risk (2026-12-06). The cost: with N replicas the effective limit is up to N times the setting.
- Call: Eric, 2026-12-06, accepted risk

### Server-token lookups are bounded per replica, with no lockout
- Sources: the security review of the first-slice design, 2026-12-06: a random well-formed bearer costs a database query; the security reviews of this plan, 2026-12-07.
- Options: A, count failed bearers per source address and refuse every bearer from an address over the limit; B, cap the lookups a replica runs at once and refuse malformed bearers without one.
- Choice: B (api-34).
- Reason: under A one sender with no credential, at 30 requests a minute, locks out every client behind its address, which api-32 promises nobody can do; B protects the pool and locks nobody out.
- Call: Eric, 2026-12-07; the wait before `unavailable` and the size of the bound are the plan's, see "File structure and builder's decisions".

### No body is read before authentication
- Sources: the security reviews of the first-slice plan, 2026-12-07.
- Options: A, judge the body bound before authentication, which for a body of undeclared length means reading it first, and then cap the bodies a replica holds for requests it has not authenticated, at the price that enough stalled uploads refuse every request with a body; B, judge authentication, the header-only rate limits and the operation's 501 on headers alone, and bound a body only as it is read.
- Choice: B (api-13, api-20).
- Reason, from first principles: the order of A protects nothing, since a request refused at authentication never has its body read; the cost of B is that an oversized request without valid credentials answers `unauthenticated`.
- Call: Eric, 2026-12-07

### Only five problem codes are stored for replay
- Sources: PR #83 review; security-reviewer, seq 4212 (the first rule named the codes never stored, so every code added later would have been stored unless someone remembered to exclude it).
- Choice: api-52 names the codes that are kept: `validation`, `conflict`, `replaced`, `payload_too_large` and `inspection_rejected`. Every other code stores nothing.
- Reason: a stored answer outlives its cause; `session_lapsed` and `not_implemented` must not be stored, and neither must any code added later without a decision.
- Call: proposal

### Task reads share the concurrent request limit
- Sources: security review of the tasks slice design (2026-12-24): a task read can make the server write reclaims and returns up to 1 MiB, as `history` does, but was not counted.
- Choice: api-30 names `get_task`, `list_tasks`, `list_task_comments` and `task_history` beside `history`.
- Call: proposal

### Stored bytes are charged
- Sources: security re-review of the tasks slice design (2026-12-25): every task change stores a full copy of the task (up to about 99 KiB) while `rate_write_bytes_per_minute` counted only the request body, and a `blocks` write copies up to 32 other tasks, so one identity could store about 1 GiB a minute.
- Options: count stored bytes against the existing limit; a separate limit; store less.
- Choice: api-30 charges the stored size of every revision a task write writes to `rate_write_bytes_per_minute`, with no new setting; reclaims are charged to nobody.
- Call: Eric, 2026-12-25

### A replay of feedback does not check read again
- Sources: the reviews of the memory slice (#260): api-51 did not say what a replay of `memory_feedback`, which names up to 100 memories, authorizes.
- Choice: api-51: session and identity only; the answer repeats what the caller sent.
- Call: Eric, 2026-12-28
