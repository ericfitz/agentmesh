# API conventions

Rules every operation follows, whatever its area: the wire format,
errors, bounds, rate limits, pagination, idempotency, request ids and
versioning. The OpenAPI document (`api/openapi.yaml`) states them per
operation; these rules are what it must say.

## Wire format

**api-01** Requests and responses are JSON (`application/json`, UTF-8), except the OAuth endpoints, which follow their RFCs in request and error body (the token endpoint, which also serves token exchange, and the revocation endpoint take form-encoded requests; registration and client update are JSON), and `/livez` and the metrics listener (health-01, metrics-01). API operations are under `/v1/`; the OAuth and discovery documents are at their well-known paths (identity-29).

**api-02** Ids, `seq` and `revision` are JSON integers and never exceed 2^53-1, so every JSON client, including those whose numbers are 64-bit floats, reads them exactly and sorts them numerically.

**api-03** Times are RFC 3339 strings in UTC with millisecond precision (`2026-12-06T14:03:07.123Z`), set by the server clock (glossary-09). Durations in requests are whole seconds unless a rule says otherwise. A duration or size setting carries its unit in its name (`_seconds`, `_minutes`, `_hours`, `_days`, `_bytes`).

**api-04** A member that is absent is omitted from responses, never sent as `null` or `""` (glossary-06). Requests follow RFC 7396 (JSON Merge Patch) semantics. In an update (`update_task`, `edit_memory`), a member that is omitted keeps its value; a member set to `null` or `""` removes it; a map (`metadata`) merges key by key, a key set to `null` or `""` being removed; an array replaces the old one whole. Removing a required member is refused with `validation`. In every other request, `null` and `""` mean the member is absent. An update accepts `application/merge-patch+json` and `application/json` alike.

**api-05** A request member, query parameter or enum value the operation does not define is refused with `validation` naming it. Header names are not checked.

## Errors

**api-10** Every error is an RFC 9457 problem (`application/problem+json`) with `type` (`urn:agentmesh:problem:<code>`), `title`, `status`, `code`, `detail` (a human-readable sentence), `retryable` (boolean) and `request_id`; a `validation` problem also lists each bad member under `errors` (`{member, reason}`). No other body is an error.

**api-11** The codes, each with one HTTP status:

| Code | Status | Retryable | Meaning |
|---|---|---|---|
| `validation` | 400 | no | The request breaks a rule of the contract |
| `unauthenticated` | 401 | no | No valid token where one is required, or an invalid one presented |
| `forbidden` | 403 | no | The caller sees the target but lacks the permission (access-01) |
| `not_found` | 404 | no | The target does not exist or the caller may not see it (access-01) |
| `conflict` | 409 | per case | The target's state forbids the change (each rule says whether a retry can succeed) |
| `session_lapsed` | 409 | no | The session has lapsed; resume it (delivery-07) |
| `replaced` | 409 | no | A newer watch on the session ended this one (delivery-32); do not retry |
| `payload_too_large` | 413 | no | The request body exceeds `max_request_bytes` (api-20) |
| `inspection_rejected` | 422 | no | The write-inspection webhook refused the write (inspect-04) |
| `rate_limited` | 429 | yes | Over a rate limit; carries `Retry-After` (api-31) |
| `internal` | 500 | yes | A server fault; the cause is logged, never returned |
| `unavailable` | 503 | per case | A dependency is unavailable (database, inspector, embedding provider) |

The OAuth endpoints answer their RFCs' error bodies (`invalid_client`, `invalid_grant`, `invalid_request`, `invalid_client_metadata`, `temporarily_unavailable`; identity-21, identity-28) instead of problems, registration and client update included.

**api-12** `detail` never contains another identity's private data, content the caller may not read, a host name, a connection string or a secret. `internal` and `unavailable` details are fixed texts.

## Bounds

**api-20** A request body larger than `max_request_bytes` (default 1 MiB) is refused with `payload_too_large` before it is parsed. Field bounds (glossary, each area) are checked after parsing and refused with `validation`, never truncated (glossary-07).

**api-21** Every list and search operation has a page size bound: default 50, at most 200, unless its area states others (delivery-22, search-10).

## Rate limits

**api-30** Rate limits are per identity, shared by all its sessions: `rate_requests_per_minute` (default 600) for all operations, and `rate_write_bytes_per_minute` (default 8 MiB) for the bodies of content writes (inspect-01's operations). `health`, `/livez` and the metrics listener are not limited. A write refused by inspection is charged (archive ADR 0013 decision 13).

**api-31** A request over a limit is refused with `rate_limited` and a `Retry-After` header: whole seconds, rounded up, until the request would be allowed.

**api-32** The token endpoint (which also serves token exchange), the revocation endpoint and the registration endpoints are limited per source address and per `client_id`, with `rate_auth_per_minute` (default 30) each, whether the attempt succeeds or not. A refusal is HTTP 429 with `Retry-After` (api-31) and the OAuth error `temporarily_unavailable`.

## Pagination

**api-40** List operations return `items` and, when more remain, `next_cursor`, an opaque string. Passing it back returns the next page in the same order; a page never repeats an item of an earlier page. This holds for every list unless its area pages by seq (message-50, delivery). A cursor is valid only for the same operation, caller and filters; anything else is refused with `validation`. Cursors expire after one hour (`validation` with `reason: cursor_expired`).

**api-41** Every list has a stated, total order (each area names it); ties are broken by id, and strings order by bytes (glossary-12). A list whose area names no order is ordered by creation, oldest first; this covers the scope list, the `users` and `admins` lists and tag subscriptions.

## Idempotency

**api-50** Every mutating operation accepts an optional `Idempotency-Key` header (1 to 128 bytes of printable ASCII), except `open_session`, `receive` (its `ack` parameter included), `peek`, `watch`, `touch_session` and the OAuth endpoints, which are refused with `validation` when they carry one.

**api-51** Keys are scoped per identity and kept for `idempotency_retention_hours` (default 24). A request with a key seen before for the same identity, operation and an identical body returns the first response (status and body) without running again; with a different operation or body it is refused with `conflict` (not retryable). Two requests with the same new key at once: one runs, the other is refused with `conflict` (retryable). A key whose request has been in progress for more than 60 seconds without completing is released, and the next request with that key runs.

**api-52** Only completed responses are kept: a request that failed with a retryable error stores nothing, so a retry with the same key runs again.

## Concurrency

**api-72** Concurrent requests are serialized so that every rule (uniqueness, the last-administrator guard, cycle checks, caps, claim preconditions) holds after each commit. A request that loses a race gets `conflict` (retryable) where its precondition failed.

## Request ids

**api-60** A request may carry `X-Request-Id` (1 to 64 bytes of `[A-Za-z0-9._-]`); otherwise, or when it is malformed, the server assigns one. Every response carries the id in `X-Request-Id`, every problem in `request_id`, and every log line about the request in `request_id` (log-02).

## Versioning

**api-70** The API's major version is in the path (`/v1/`). Within a version, changes only add: new operations, new optional request members, new response members, new enum values in responses. Clients ignore response members and enum values they do not know. A change that removes or changes the meaning of anything is a new major version.

**api-71** `GET /v1/info` (no authentication) returns the API version and the enabled features that change what a client may call: `inboxes` (channel-06), `semantic_search` (search-30), `registration` mode (identity-10), and the human sign-in providers' issuers (identity-30).

## Decisions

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
