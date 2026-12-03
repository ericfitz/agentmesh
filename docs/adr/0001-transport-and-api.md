# ADR 0001: Transport and API

Status: Accepted (Eric, 2026-10-19)

Covers Decisions 1, 2, 3, 4, 9, 10, 11, 35, 42, 43, 45, 46 and 47 of
`HANDOFF.md`, all made by Eric on 2026-10-19, and Decisions 66, 67, 68
and 83 (Eric, 2026-10-20; see "Decisions of 2026-10-20" below).

## Context

agentbus v1 is a shared SQLite file: every process on a host (`agentbus mcp`
for each harness, hooks, `agentbus wait`, the TUI) opens the same database
and applies the rules itself in `internal/bus`. There is no server, so there
is no network endpoint, no authentication and no way to put the bus on
another machine or in a container. Waking an idle agent is a poll: v1
`internal/bus/wait.go` re-reads the database every `WaitPollInterval`
(one second, `internal/bus/bus.go:32`) until a message appears.

The headline feature of agentbus2 is a remote server. Eric's goal is simple,
clean code: one code path whether the bus is local or remote, and an API
that is defined once and generated from, not hand-maintained in two places.

## Decision

Eric decided:

1. **Two modes per host.** A host is configured either for a local shared
   database (today's model) or so that every agent on the host uses a
   server. The server can be a local process with a network endpoint, a
   Docker container or a real remote host. (Decision 1)
2. **The server encapsulates its data store.** The backends are SQLite and
   Postgres; ADR 0004 covers the storage contract. (Decision 2; the
   statement that clients never open the database is elaboration, not part
   of the decision.)
3. **A local stdio MCP server with an embedded API client, not a network
   MCP server.** Hooks, `wait`, the TUI and identity lookup all
   need a local binary anyway, so the MCP server stays a local
   `agentbus2` process that talks to the bus through the API client.
   (Decision 3)
4. **API-first.** The API is defined in an OpenAPI schema. Code generators
   produce the server framework and the client library; the local MCP
   server is built on that client library. (Decision 4)
5. **Local mode is the same code path.** Local mode uses the generated API
   client with an in-memory `http.RoundTripper` that calls the server
   handler (over SQLite) inside the same process. There is no daemon. When
   several processes share one local SQLite database, they poll for wakes.
   (Decision 35)
6. **Waiting is a server-side pub/sub subscription that works as a
   doorbell**, over long-poll. The wake tells the client that something
   arrived; the client then calls `receive` as before. (Decision 10)
7. **The long-poll watch endpoint** is
   `GET /v1/sessions/{session}/watch?after=<seq>&timeout=<s>`:
   - responses: `200 {seq,count,channels}` on wake, `204` at timeout,
     `409 replaced` when a newer watch starts on the same session;
   - the server caps the wait at about 50 s;
   - the pending batch (messages `receive` handed out but the agent has
     not acked) never wakes it, as in v1 ADR 0012;
   - an armed watch renews the session lease;
   - client exit codes stay as in v1: 0 woke, 1 timeout, 2 error,
     3 replaced, 4 harness gone. (Decision 42)
8. **Wake noise is merged.** `watch` merges wakes that arrive within a few
   seconds into one, and `include_own` defaults to false. (Decision 45)
9. **WebSocket later, not now.** A WebSocket endpoint behind a capability
   flag, with a separate AsyncAPI definition, is deferred. It is meant for
   Claude Code Monitor's `ws` source. (Decision 11)
10. **Discovery: both a well-known path and a versioned endpoint.**
    `/.well-known/agentbus2` points to the versioned, unauthenticated
    `GET /v1/discover`, which returns API versions, server version,
    capabilities (computed from what is actually available, not
    configured) and auth methods. Breaking changes get a new path version;
    additions get a capability. This is the version and capability
    exchange Decision 9 asked for. (Decisions 9, 43)
    Every JSON request body, and each object inside one, is closed
    (`additionalProperties: false`), so a new optional request member is
    gated by a capability a client checks first. (agent proposal
    2026-10-25 under issue #16, ratified by Eric 2026-10-25)
11. **Errors are RFC 9457 `application/problem+json`**, with `code` and
    `retryable` as extension members. Every mutating call takes an
    idempotency key; `send` and `edit_memory` gain one. (Decision 46)
12. **Generated types stay behind the `Bus` interfaces.** Consumers use
    domain types, the remote implementation wraps the generated client, and
    MCP tool schemas are hand-written. (Decision 47)

The OpenAPI code generator is not chosen here. HANDOFF names oapi-codegen
and ogen as the candidates and calls for a spike (strict server on
net/http, RFC 9457 errors, bearer and OIDC security schemes, long-poll).
The choice is ADR 0007: oapi-codegen v2.8.0 (Eric, 2026-10-20).

## Consequences

Positive:

- One code path. Local mode is the server handler called in-process; a
  bug fixed in the core is fixed for both modes, and the conformance suites
  of ADR 0004 cover both.
- The wire protocol is plain HTTP with long-poll, so any client that can
  issue a GET can wait for a wake; no WebSocket library is required for
  2.0.0.
- The `code` and `retryable` members carry v1's `bus.Error`
  (`internal/bus/errors.go`: `code`, `message`, `retryable`) into a
  standard envelope, so agents keep the retry hint they rely on today.
- Idempotency keys make retries after a lost response safe, which the
  remote server needs and the in-process bus never did.
- Capabilities computed from what is actually available (for example
  pgvector, ADR 0004) let a client adapt without a configuration contract.

Negative:

- Local mode with several processes on one SQLite file still polls for
  wakes (Decisions 35 and 52), so the doorbell is only server-side in
  server mode; that mode still polls, as v1 does.
- Long-poll holds a connection per armed watch for up to about 50 s; the
  client must re-arm after every response, and a watch replaced by a newer
  one (409) must not retry (as v1: a replaced waiter exits 3).
- A generated server and client add a generator dependency and a build
  step; the hand-written MCP tool schemas must be kept in step with the
  OpenAPI schema by hand.
- Breaking API changes cost a new path version (`/v2/...`), which the
  client has to discover and select.

## Alternatives considered

- **Redis as a backend** was considered and dropped; the backends are
  SQLite and Postgres (Decision 2).
- **A network MCP server** (agents connecting to a remote MCP endpoint
  directly) was rejected: hooks, `wait`, the TUI and identity lookup all
  need a local binary anyway, so a local stdio MCP server with an embedded
  client costs nothing extra and keeps one client code path (Decision 3).
- **A custom error schema** was the recommendation; Eric chose RFC 9457
  with extension members instead (Decision 46).
- **A single discovery endpoint** was the recommendation; Eric chose both
  the well-known path and the versioned endpoint (Decision 43).
- **MCP Events** (OpenAI; a draft spec, webhook-only, ChatGPT-only clients)
  was evaluated and rejected as a replacement for the v1 wake. Revisit if a
  supported harness ships stream-mode event subscription.
- **WebSocket now** was not rejected but deferred behind a capability flag
  and an AsyncAPI definition (Decision 11).

## Decisions of 2026-10-20 (Eric)

From Eric's answers to the design spec's section 12
(`.local/review-answers-2026-10-20.md`):

- **Decision 66.** The idempotency key is an `Idempotency-Key` request
  header on every mutating operation of the HTTP API; the MCP tools keep
  v1's `idempotency_key` body member, and the client maps the member to
  the header. (Question 3)
- **Decision 67.** Keys are scoped per identity and retained for a server
  setting ported from v1 `receipt_retention_minutes`. (Question 4)
- **Decision 68.** In local multi-process SQLite mode all cross-process
  state lives in the shared database: session rows with leases, a watch
  registration per session so the newer watch marks the older one
  `replaced`, a maintenance lease row (v1 `takeLease`), and migrations in
  an immediate transaction that re-reads `schema_version`. No pidfiles, no
  file locks. (Question 5; also ADR 0004)
- **Decision 83.** `receive` is non-blocking on the API; `watch` is the
  only server-side wait. The MCP `receive` tool may keep `wait_seconds`
  by calling `watch` then `receive` in the client. (Question 20)

Consequence: the "Negative" note above that local multi-process mode
still polls stands; what Decision 68 adds is that the `replaced` answer
comes from a row every process can see, so the process that armed the
older watch finds out on its next poll.

## Open questions for Eric

Both resolved on 2026-10-20:

1. Where cross-process session and watch state lives in local
   multi-process mode, and which process answers `replaced`: the shared
   SQLite database, and the older watch's own process when it sees the
   newer registration (Decision 68).
2. Idempotency key scope and retention: per identity, for the ported
   `receipt_retention_minutes` setting (Decision 67).

## Milestone 4 addendum (2026-10-21)

Choices the plan made where the spec delegated them (Milestone 4 plan,
"Choices this milestone makes"). Each is a choice of the plan, not a new
design decision. The items that were pending Eric proceeded on the
recommendation (A) with a `pending Eric: Milestone 4 item N` marker in the
source; Eric decided every one on 2026-10-21
(`docs/superpowers/specs/2026-10-21-gate-0-decisions.md`), and the markers
are removed as each decision lands (`rg -n 'pending Eric: Milestone 4'
internal/` then prints nothing).

- **Choice 1, the operation table.** `api/openapi.yaml` declared 33
  operations when this addendum was written. After the federated-identity
  work and the Slack bridge work (2026-10-23) it declares 52 (the 52nd is the `health` operation, 2026-10-25), counted from
  `operationId` and `security: []`: 44 protected and 8 open (the signing-key
  administration work of 2026-10-27 added two protected operations, so
  `api/openapi.yaml` then declared 54: 46 protected and 8 open; ADR 0012; the
  three agent-status operations of 2026-10-27, `setAgentStatus`,
  `listAgentStatuses` and `agentStatusHistory` (issue #10), are protected, so
  it now declares 57: 49 protected and 8 open; ADR 0014). `health` (issue
  #11) is counted as open (Eric, 2026-10-25, "Count as open"); it is the one
  open operation that answers 401, to a presented invalid bearer (ADR 0010
  decision 12) (the Slack bridge
  adds the scope, scoped-identity and bridge operations, all admin). There is one `operationId` per
  `Bus` method plus the authentication paths (delete and rename channel
  carry both the `channels` and `admin` tags and serve `Messaging` and
  `Admin`). Three (`wellKnown`, `openidConfiguration`, `discover`) declared
  `security: []` then; with `token`, `jwks`, `register` and
  `authorizationServerMetadata` (added by the federated-identity Task 7 work)
  seven do now, and the rest take the global requirement. Admin reset and
  reset-credential arrive with the Milestone 5 admin section; usage is
  Milestone 3 item 3 (Milestone 7, SQLite only: Decision (Eric,
  2026-10-21)); `peek` (read-only pending counts with the watch floor) is
  Milestone 6 item 2 (Decision (Eric, 2026-10-21), option B). These are
  deliberate deferrals. Since 2026-10-21 `unsubscribeTags` is
  `DELETE /v1/tag-subscriptions?pattern=<p>&pattern=<p>` (a required
  `query` parameter, `style: form`, `explode: true`, `minItems: 1`); the
  former path `/v1/tag-subscriptions/{patterns}` is gone (item 6 below).
- **Choice 2.** `Idempotency-Key` is an optional header on every mutating
  operation; absent or empty means no receipt, as `core.WithReceipt` treats
  an empty key. The remote `Bus` sends the header only for a non-empty key.
- **Choice 3.** `Problem.code` is the eleven codes of the `Bus` plus
  `unauthenticated` (`CodeUnauthenticated`, 401) (14 codes since issue #33,
  which adds `payload_too_large`, 413: see its addendum). `server.StatusFor` fixes
  the status per code; `Problem.type` is `urn:agentbus2:problem:<code>`.
- **Choice 4.** Handlers return `nil, err` for every failure and one hook
  (`server.ProblemFor`) writes the problem.
- **Choice 9.** The watch `timeout` is a JSON number of seconds, fractional
  allowed (item 4, Decision (Eric, 2026-10-21): as built; test `TestWatchTimeoutWire`); `after` defaults to
  0 and `include_own` to false.
- **Choice 10.** `receive` is a `POST` with a body and no `Idempotency-Key`.
- **Choice 11.** `limitBody` is the outermost middleware (order: `limitBody`,
  authentication, validator, mux). It reads the body ahead with its own
  limit and answers 413 `payload_too_large` (was `validation` before issue #33); it never uses `http.MaxBytesReader`.
- **Choice 13.** The remote `Bus` maps a problem+json body to a `*bus.Error`
  by struct literal (an unknown code is kept as received), a non-problem 5xx
  to `unavailable`, other non-problem statuses to `internal`, and a
  transport error to `ctx.Err()` or `unavailable` (since issue #33 the client
  decodes the problem body at any status and reads `Retry-After`: see its
  addendum).
- **Choice 15.** `http.Server`: `ReadHeaderTimeout` 10 s, `ReadTimeout` 30 s,
  `WriteTimeout` 0, `IdleTimeout` 120 s, graceful shutdown for 60 s.
  `ReadTimeout` does not end a long-poll (test `TestWatchLongPollSurvivesReadTimeout`
  over a real socket).
- **Choice 17, path parameters.** The generated client percent-encodes each
  path parameter once; `ServeMux` decodes once; the binder treats the value
  as already unescaped. The one shape no route matches is the empty segment
  (router 404 `not_found`, the code the core gives an empty name). The suite
  runs odd names (`TestChannelNameRoundTripsOnTheWire`, now including `Send`
  and `History`) under both transports.
- **Item 1** (`Idempotency-Key` optional on the wire; absent means no
  receipt; test `TestSendIdempotencyWire`), **item 2** (auth paths declared
  in Milestone 5; test `TestOpenIDConfigurationNamesMilestone5Paths`, renamed
  `TestAuthorizationServerMetadata` by the federated-identity Task 7 work),
  **item 3** (interim server flags until Milestone 5's configuration; test
  `TestRunFlags`) and **item 4** (the watch `timeout` is fractional seconds;
  test `TestWatchTimeoutWire`): Decision (Eric, 2026-10-21), each as built
  or as planned (option A), recorded in
  `docs/superpowers/specs/2026-10-21-gate-0-decisions.md`. Their ADR 0002
  and 0007 parts are in those addenda.
- **Idempotency-Key exemptions** (Decision (Eric, 2026-10-21); spec 3.4):
  `Open`, `Receive` and `Watch` (Milestone 3 item 12), `register`
  (Milestone 5 item 6) and `peek` (Milestone 6 item 2) take no
  `Idempotency-Key`; every other mutating operation does.
- **Former item 5 (withdrawn in the plan; client-side path-parameter rule).**
  The probe showed no client-side rule is needed for names containing `/`
  (Decision 80 stands for them): they travel as one escaped segment and the
  core judges them. The number 5 stays withdrawn.
- **Item 6 (the empty-name guards and the comma inside a pattern).**
  The plan's empty-name contingency (Task dependencies) fired: for three
  inputs the core answers `validation` while the wire's empty path segment is
  the router's 404 `not_found`, so the remote `Bus` judges exactly those
  inputs itself and sends nothing: `Send` with an empty channel
  (`internal/bus/remote/messages.go`), `Close` with an empty session id
  (`sessions.go`) and `UnsubscribeTags` with no pattern or one empty pattern
  (`channels.go`). Each is a departure from Decision 80 limited to the input
  that encodes to the empty segment. Tests:
  `TestSendEmptyChannelIsValidationWithoutARequest`,
  `TestUnsubscribeTagsEmptyPathSegment`, `TestSessionOddIdsOnRemote`,
  `TestEmptySessionIDAgreesAcrossTransports`. A related divergence existed
  while the patterns travelled as the simple-style `{patterns}` path
  segment: a comma inside one pattern was the array separator, so the remote
  `Bus`'s `["a,b"]` reached the core as `["a", "b"]` where the local `Bus`
  answered `validation`. Decision (Eric, 2026-10-21), options A plus C
  (`docs/superpowers/specs/2026-10-21-gate-0-decisions.md`): the three
  guards stay, and `unsubscribeTags` takes its patterns as a repeated
  `pattern` query parameter, `DELETE /v1/tag-subscriptions?pattern=<p>&pattern=<p>`
  (`style: form`, `explode: true`, required, `minItems: 1`), so a comma is
  an ordinary character again and the old path is gone. With no `pattern`
  at all the validator answers 400 `validation` (the guard still spares the
  request for the remote's empty-pattern inputs). Tests:
  `TestUnsubscribeTagsCommaAgrees` (the two transports agree:
  `validation` for `["a,b"]` on both) replaced
  `TestUnsubscribeTagsCommaSplitsOnTheWire`, and
  `TestUnsubscribeTagsCommaIsOnePattern` is new. The `pending Eric:
  Milestone 4 item 6` markers are removed.
- **Choice 14 limitation.** `agentbus2 server` uses `notify.NewMemory()`
  (Decision 52); two server processes over one SQLite file are unsupported
  (each misses the other's hints; a watch still ends at its timeout). The
  multi-process local mode of Decision 68 is the client with
  `notify.NewPolling`, exercised in `internal/server/cmd`
  (`replaced_test.go`).

## Milestone 6 addendum (2026-10-21)

- **The `peek` operation (Task 12; item 2, Decision (Eric, 2026-10-21),
  option B).** `GET /v1/sessions/{session}/peek` with an optional
  `include_own` query parameter (default false) answers the pending counts,
  total and per channel (`bus.Sessions.Peek`; only channels with a count
  above zero, sorted by name), computed with the watch floor
  `max(CursorSeq, PendingEndSeq)`. It writes nothing: no lease renewal, no
  cursor change, no watch row, and it takes no `Idempotency-Key` (spec 3.4's
  exemption list). It requires a live session and answers `session_lapsed`,
  `session_closed` and `not_found` as `receive` does; another identity's
  session is `not_found`. Tests: `TestPeekUsesWatchFloor`,
  `TestPeekWritesNothing` (both engines, both transports).
- **Choice 9, `watch` and `wait` over the long-poll (item 4, Decision (Eric,
  2026-10-21)).** `watch` arms `GET .../watch` with the server's cap in a
  loop and prints one line per wake; `wait` prints one JSON line
  `{"seq","count","channels"}` and exits 0 (`count` is omitted on a wake
  whose memory channels were filtered out, decision 20). Exit codes are spec 3.5's:
  0 woke (`wait` only), 1 timeout (`wait -timeout`), 2 error, 3 replaced by
  a newer watch (the 409) or ended by SIGINT, SIGTERM or SIGHUP, 4 harness
  gone (polled every 2 s). When the context is canceled the exit follows
  `context.Cause`, because a canceled remote `Watch` returns a wrapped
  transport error and not `context.Canceled`. `-channel` and `-filter` are
  not offered; the Milestone 8 TUI filters for display. Tests:
  `TestWatchFlags`, and `TestExitCodeTable` in `internal/e2e` (a cell per
  exit code and command, run against the built binary and a real server).
- **Choice 11 and item 3, `wait_seconds` (Decision (Eric, 2026-10-21)).**
  `receive` with `wait_seconds` above 0 on an empty result runs `Watch` and
  receives again; the tool description and the skill say this replaces an
  armed `agentbus2 wait` or `watch` for that session, which then exits 3. Test:
  `TestReceiveWaitSecondsReplacesWatch`.
- **Decision 35 as shipped.** A local profile composes the core, the HTTP
  handler and the in-process transport in each process over the shared
  SQLite file; the notifier is the polling one (default 1 s), because
  in-memory hints do not cross processes. The maintenance loop runs only in
  `agentbus2 mcp`; one-shot commands never run it. Test:
  `TestLocalWatchWakesAcrossConns`, whose replaced-notifier mutation is
  block `replaced-exit-code-ignored` of `scripts/check-gates-selftest.sh`.

## Milestone 7 addendum (2026-10-21)

- **Choice 8, replicas.** A watch is a plain long-poll that any replica
  serves, so a deployment needs no session affinity. Over one Postgres, a
  `send` through one replica wakes a watch armed on another within
  `watch_merge_seconds` plus 1 s (the `NOTIFY` inside the append
  transaction reaches the other replica's `LISTEN` connection; the hint only
  prompts the re-check of the store), and a watch armed on a second replica
  answers the first `409 replaced` within 1.5 s (Decision (Eric, 2026-10-21),
  Milestone 7 item 1: `RegisterWatch` sends the control payload `0:0`).
  Encoded in `TestReplicasWake` (`wake-crosses-servers`,
  `watch-replaced-across-servers`, Postgres only); block
  `notify-append-removed` of `scripts/check-gates-selftest.sh` breaks the
  first by turning the `NOTIFY` into a plain `SELECT`. Delivery crosses
  replicas through the shared database on both engines
  (`deliver-crosses-servers`). The limitation stands for SQLite: two
  `agentbus2 server` processes over one SQLite file share no hints
  (Milestone 4 choice 14), so the two cross-server leaves exist for Postgres
  only and Milestone 4's `TestWatchWakesAcrossProcesses` and
  `TestWatchReplacedAcrossProcesses` keep the SQLite behavior pinned; local
  multi-process mode relies on the client's polling (Milestone 6). The
  per-identity rate-limit buckets are per process: N replicas each grant the
  full rate.
- **Choice 9, the exit test.** `TestReplicasWake` starts two real `cmd.Run`
  commands over one database and has six leaves on Postgres and four on
  SQLite; `TestReplicasMaintenanceExclusive` starts two `cmd.Serve` instances
  with `Config.OnTick` and has two leaves on each engine (`one-holder`,
  `failover`). `scripts/m7-exit-checks.sh` counts them (`wake_postgres=6`,
  `wake_sqlite=4`, `maint_*=2`) and checks the import rule. Later additions
  it also counts: `trust_sqlite=3` and `trust_postgres=4` (`TestReplicasTrust`)
  and, for signed human messages (ADR 0019 spec 2), `human_sqlite=2` and
  `human_postgres=2` (`TestReplicasHumanMessages`).

## Access check addendum (2026-10-25; Eric's decision, ADR 0011)

- **`count` is no longer omitted for filtered memory channels.** The Milestone 6
  choice 9 sentence "`count` is omitted on a wake whose memory channels were
  filtered out, decision 20" is superseded: the server never wakes an agent for
  a memory channel (the `Deliver` action of `internal/core/access`), so a wake
  always carries a count of the channels it names. The JSON field keeps its
  `omitempty` tag; a count of zero does not occur.
- **The `force` member of the task update body is removed** (a request member
  removed without a version bump: `info.version` is `2.0.0-dev` and no release
  has shipped; ADR 0011; superseded: `info.version` is `1.0.0` from 2026-10-26). The request schema forbids additional properties, so
  a client that still sends `force` is answered `validation` (HTTP 400), not
  silently ignored.

## Protocol versioning addendum (Eric's decision 2026-10-26)

- `info.version` of `api/openapi.yaml` is the protocol version, decoupled from the build version, and its first stamped value is `1.0.0` (Eric's decision 2026-10-26 (4)). The major is the `/v1` path, the minor is bumped for each addition, the patch for a documentation-only change. `internal/version.Protocol` equals it, pinned by `TestProtocolMatchesOpenAPI`; the two change together.
- `GET /v1/discover` and `GET /v1/health` (probe tier) carry `protocol_version`, required in both schemas, beside the build `version`. The remote client maps a health response that lacks it (a server of an earlier draft) to `""` without an error.
- No new capability string: Decision 43's "additions get a capability" is superseded for additions. The existing `long_poll`, `semantic_search` and `health` stay, and a minor bump replaces the pending `channel_capabilities` name. Channel `capabilities` (a field of `Channel` and `ChannelInfo`, not a discovery capability) is part of `1.0.0`.

## Pre-release (Eric's decision 2026-10-27)

- "Protocol version will be 1.0.0, end of discussion." Until the first release, `info.version` of `api/openapi.yaml` and `internal/version.Protocol` stay `1.0.0`, and an addition ships in `1.0.0` without a bump. The minor-per-addition and patch-for-documentation rule of the addendum above applies after the first release.

## Protocol client checks addendum (Eric's decision, 2026-11-06; issue #29)

- Item 12 stands: the MCP tool schemas stay hand-written and the consumers use the domain types behind the `Bus`. The Consequences line "the hand-written MCP tool schemas must be kept in step with the OpenAPI schema by hand" is superseded by three checks:
  - The consumer import rule (`scripts/m6-exit-checks.sh`, consumer group `internal/mcpserver`, `internal/mcpcli`, `internal/cli`, `internal/tui`): none imports `internal/core/...`, `internal/server/...`, `internal/store/...`, `internal/gen/...` or `internal/bus/local`; a Bus comes from `internal/client`. It runs under `make verify` (`--deps-only`).
  - `TestWireRoundTrip` (`internal/server`): every generated wire type is paired with a domain type and round-trips through `internal/bus/remote` and `internal/server` with every member intact, the client's request builders returning `gen.<Op>RequestObject`; one exceptions table holds each intended gap with a reason, and a stale entry fails.
  - `TestToolCoverage` (`internal/mcpserver`): the literal table of the 26 tools' Bus methods and of every Bus member as used or hidden with a reason.
- Each check has a mutation in `scripts/check-gates-selftest.sh` (blocks 23, 33, 34 and 35).
- Tool shapes stay free: no schema is generated from the spec and no tool has to match the API.
- Implementation record (not a decision): the plan moved `TestAccessRuleSites` entries into the extracted wire converters. One count grew, an exception to the plan's "counts move, never grow": `internal/server/admin_auth.go AdminReset` went from 2 to 3 (`adminResetInput` holds 2, `AdminReset` 1, a pass-through of the converted scope to `identities.Service.Reset`).

## Error responses declared per operation (issue #33)

Decisions of Eric, 2026-11-06 (human-made):

1. Every 429 `rate_limited` answer carries `Retry-After`, whole seconds rounded up, taken from the limiter's known wait; the shared 429 response declares the header.
2. `default` is removed from every operation and each declares its error statuses explicitly (500 included); the spec is exhaustive, so response validation fails on any undeclared status.
3. `Problem.code` is narrowed per shared response in the spec only; Go keeps the single `Problem` type.

Plan and controller rulings (2026-11-07; Eric may overrule; not his decisions):

- `payload_too_large` is the 14th code, not retryable, and the only code on 413 (`limitBody` sent `validation`, which would have been that code's second status). Alternative: keep `validation` on 413 with a documented second status. This amends choice 3 (14 codes).
- 413 is declared on the 20 operations with a request body (`token` as `OAuthError`); 400 and 500 on every one of the 57 operations; 401, 403, 404, 409, 410, 422, 429 and 503 where the operation can answer them (`TestOperationErrorTable`).
- The 11 shared responses are `BadRequest`, `Unauthorized`, `Forbidden`, `NotFound`, `Conflict`, `Gone`, `PayloadTooLarge`, `UnprocessableEntity`, `TooManyRequests`, `InternalServerError` and `ServiceUnavailable`; `OAuthError` stays for `token`. Each narrows `code` with `allOf` plus `x-go-type: Problem` (ADR 0007 addendum).
- `Limiter.Check(identity, n, now)` returns `(ok bool, wait time.Duration)`; `core.RateLimited(wait, format, args...)` is the one constructor of a `rate_limited` error (`TestRateLimitedSites`); `bus.Error.RetryAfter` is `json:"-"`, so `Error()` text is unchanged. The header is `max(1, ceil(seconds))`, and `WriteProblem` floors any 429 to `Retry-After: 1`.
- Amends choice 13: the remote `Bus` (`errorOf`) decodes a problem body at any status and reads `Retry-After` (integer seconds, capped at 86400) into `bus.Error.RetryAfter`; a 429 without a problem body is a retryable `rate_limited`. It still never imports kin-openapi (decision 47).
- Checks: `TestStatusTable` (every code maps to one status; `bus.Codes()` lists the codes) and `TestOperationErrorTable` in `internal/server/status_table_test.go`. `internal/respcheck` validates every wire response against the embedded spec in tests only, never in production; it is wired into the inproc Bus suite (`TestInprocResponseCheckWired`; the limiter's wait reaching the header is pinned by `TestSendRateLimitedRetryAfterIsTheLimitersWait` in `internal/server`, and the Bus suite's `TestSendRateLimited` asserts a wait of at least 500 ms), `TestAuthEndToEnd`, the `internal/server` and `internal/server/cmd` tests (`TestMain` fails on `respcheck.Late()`) and the e2e validating proxy. The m4 rule (`check_deps` in `scripts/m4-exit-checks.sh`, run by `make verify` as `--deps-only`) forbids `.` and `./cmd/agentmesh-mcponly` importing it. Mutations: `scripts/check-gates-selftest.sh` block 36 (12).
- The protocol version stays `1.0.0` (pre-release rule).
- The answers are fuzzed by a CATS campaign (issue #30, ADR 0018), which records the transport-layer exception (the net/http 501 and 431 that run before any handler).

## Request bounds addendum (Eric's decision of 2026-11-06; issue #34)

Every request field of `api/openapi.yaml` carries the bound the server enforces, the validator refuses a request just over it and the core refuses it too, so the `local` transport agrees with the wire.

Decisions of Eric, 2026-11-06 (human-made), the rules for choosing a bound:

- (a) A field that is the same kind of thing as an existing Go limit reuses it (names follow `store.NameRule`, tags `rules.MaxTagLen`).
- (b) Otherwise: free-form short strings 256 code points, opaque tokens 1024 bytes, metadata 32 keys of 64 code points with values of 1024 code points, request arrays 256 items, page counts the existing server maximum else 1000, sequence numbers `int64` with `minimum: 0`.
- (c) Every new limit is a named Go constant, a row in `TestSpecBounds` (`internal/server/spec_bounds_test.go`) and a line here, each labeled "Eric's decision of 2026-11-06". Eric may tighten any value afterwards.

New limits, in three groups.

Group 1, values chosen under rule (b), each "Eric's decision of 2026-11-06":

- `rules.MaxLabelRunes` 256 code points (`type` and status tag fields; task status is an enum since Decision 53).
- `rules.MaxTokenBytes` 1024 bytes (session ids, `ack`, `Idempotency-Key`, `enrollment_token`).
- `rules.MaxMetadataKeys` 32, `rules.MaxMetadataKeyRunes` 64, `rules.MaxMetadataValueRunes` 1024.
- `rules.MaxArrayItems` 256 items (cursors, receive channels, ACL lists).
- `server.MaxOAuthFieldBytes` 1024 bytes (the token endpoint's non-JWT form fields).
- `int64` fields: `minimum: 0` (1 for `thread` and `if_revision`), `maximum: 9223372036854775807`.

Group 2, existing limits that only gained a Go name under rule (c); the value was already enforced, so this is not a new decision and not Eric's decision of 2026-11-06:

- `store.MaxNameBytes` 128 and `store.AllPermissions` (3 permissions).
- `tasks.MaxBlockers` 64 (was the unexported `maxBlockers`).
- `sessions.ResumeTokenLen` 43 and `sessions.ResumeTokenPattern`; `rules.MaxSearchCursorLen` 19 (the shapes of existing rules).
- `rules.MaxTagPatternLen` 33 (the shape of the tag pattern rule).
- `core.ReceiveCountCeiling` 10000, `core.WatchSecondsCeiling` 240 (derived from `bus.MaxWatchTimeout`), `core.MessageKiBCeiling` 1024 (the largest values of `receive_max_count`, `watch_max_seconds`, `max_message_kib`).
- `slackapi.MaxChannelNameLen` 80 and `slackapi.ChannelNamePattern`.

Group 3, plan rulings that pick a value outside rule (b); ruling; Eric may overrule (they are listed again in the rulings below):

- `assertion.MaxTokenBytes` 16384 bytes (JWT inputs of the token endpoint; ruling 8, rule (b) would say 1024).
- `rules.MaxQueryRunes` 1024 code points (`search` `q`; ruling 9, rule (b) would say 256).
- `keys.MaxJWKMembers` 16 (a registration key's member count; rule (b) has no number for it).
- `tasks.MaxSubjectRunes` 256 (the task subject counted in characters instead of bytes; ruling 3).

Units: names count bytes (they also name files) and the spec says `maxLength: 128` with "bytes" in the description; one-line text, labels, metadata values, the query and the task subject count code points; tags, patterns, the resume token, the cursor and Slack names are ASCII, so bytes equal code points; opaque tokens, JWTs, OAuth fields and content count bytes with the same number in `maxLength`. JSON Schema `maxLength` counts code points, so the validator never refuses what the core admits.

Plan and controller rulings (2026-11-07; Eric may overrule; not his decisions):

- Ruling 1: a clamp above the ceiling becomes a refusal. `bus.MaxWatchTimeout` is 240 s and `core.WatchSecondsCeiling` derives from it. A `count` above 10000 (`receive`, `history`), 1000 (`search`) or a watch `timeout` above 240 s answers `validation`; below the ceiling and above the configured setting the server still clamps. `agentmesh wait` and MCP `receive` `wait_seconds` clamp each watch call to `bus.MaxWatchTimeout` and their loops re-arm.
- Ruling 2: names stay bytes (`store.MaxNameBytes`).
- Ruling 3: the task subject is counted in characters (`tasks.MaxSubjectRunes`); "subject must be 1-256 characters".
- Ruling 4: array bounds count raw entries, not entries after deduplication.
- Ruling 5: core-owned enums (status tag, task status) stay strings with `maxLength: 256`; no spec `enum`, so the core's messages stand. **Changed by Decision 53 (ADR 0019) for task status** (Eric, 2026-11-19): task status is the shared `TaskStatus` spec `enum` (issue #47), `bus.TaskStatuses` its source, and its `maxLength` is gone. The status tag is also a spec `enum` (issue #30).
- Ruling 6: a negative id answers `validation` (`rules.NonNegative`), not `not_found`. Nothing can pass an integer above `int64` to the core; the strict decoder refuses it (`TestInt64OverflowRefused`).
- Ruling 7: the resume token and the search cursor get their real shapes (43 and 19 characters with patterns).
- Ruling 8: the token endpoint's JWT fields are bounded at 16384 bytes, the other form fields at 1024. The validator refuses an over-bound field first, with the generic RFC 6749 `invalid_request` body; the handler's own `checkTokenFormBounds` stays as defense in depth (`TestCheckTokenFormBounds`).
- Ruling 9: `search` `q` is 1024 code points.
- Ruling 10: content fields are bounded by the envelope in bytes (`maxLength: 1048576`); `limitBody` answers 413 first unless `max_message_kib` is at its ceiling.
- Ruling 11: metadata keys are bounded by the core only (OpenAPI 3.0.3 has no `propertyNames`).
- Ruling 12: response fields are out of scope; shared schemas carry their bounds into responses, which `internal/respcheck` validates.
- Ruling 13: over-long session ids, acks, Idempotency-Keys and enrollment tokens answer `validation`.
- Ruling 14: `rules.NormalizeLine` counts before trimming.
- Ruling 15: path parameters are bounded on their percent-encoded form at three times the byte bound (384 and 3072), because the validator checks the encoded segment (`TestValidatorCountsEncodedPath`).
- Ordering on the wire: the validator refuses an out-of-bound value before registration or a permission check, so an unregistered or forbidden caller who sends one gets `validation` where the `local` transport gives `not_registered`, `forbidden` or `not_found` (`internal/conformance/bus/history_test.go`).
- `ReceiveRequest.channels[]` names over 128 bytes answer `validation` from `delivery.Receive` (a by-name lookup, like the controller ruling below).
- Controller ruling: a name over 128 bytes answers `validation` at every by-name lookup (channel, scope, identity path; a bridge is addressed by its channel name), not `not_found`.
- `EditMemoryRequest.if_revision` says `minimum: 1` in the spec while the core treats 0 as "skip the check"; they differ only at an explicit 0, which the validator refuses.
- The `env:*,x` comma-no-split check of `internal/gen/openapi31_test.go` was dropped: the tag pattern now refuses a comma.
- The protocol version stays `1.0.0` (pre-release rule).
- Checks: `TestSpecBounds`, `TestValidatorRefusesOverBound`, `TestOverBoundRefused` and `TestAtBoundAccepted` (Bus suite, `local` transport); mutations: `scripts/check-gates-selftest.sh` block 37.

## Spec validation addendum (issue #32)

Eric's decisions (2026-11-06):

- Decision 1: response validation lives in the test suites only (`internal/respcheck`, issue #33); the production server validates requests and never its responses.
- Decision 2: `spec-lint` is part of `make verify`, fails fast with an install hint, CI installs a pinned vacuum, and the ruleset disables `info-license` and `info-contact`, citing issue #35.
- Decision 3: the journeys come from the `profile:journeys` skill and Eric tunes them by hand; the `openapi:arazzo` skill emits `arazzo.yaml`; a small test-only Go runner over kin-openapi runs them against the e2e server. It supports steps by operationId, runtime-expression parameters and bodies, success criteria on status and JSON pointer, and step outputs, refuses any other feature loudly and has its own tests.
- Decision 4 (2026-11-07): the bridges journey runs against a live bridge: a second e2e fixture starts the server wiring in the test process through `cmd.RunWith` with `internal/slackapi/slackfake` in `Config.Slack`; it replaces plan ruling 11.

Where things live: the ruleset is `api/vacuum-ruleset.yaml` (extends `all`, five rules off (seven at #32; issue #35 turned on `oas3-missing-example` and `oas3-api-servers`), each with its reason in the file); the gate is `make spec-lint` (`VACUUM_MIN_VERSION` 0.36.2 or newer: Eric 2026-11-09 replaced the exact pin, since a gate names a minimum unless other versions break its intent; `-n info`, so a finding of any severity fails; two failure texts: not installed, wrong version). `api/arazzo.yaml` and `docs/journeys.md` are written after Eric's hand-tuning of the journeys (the plan's controller steps C2 to C4); the runner is `internal/arazzotest`, test-only, kept out of both binaries by the m4 rule (`scripts/m4-exit-checks.sh`). The document holds fifteen workflows (issue #45 added the human journeys J12 to J14), run by `TestArazzoWorkflows` (`internal/e2e/workflows_test.go`): on fixture 1 (the binary's server, started with `signing_key_rotation_cooldown_seconds=1`) `register-and-login` (three identities), `send-receive-ack`, `memories`, `task-claim-complete`, `task-list-maintain`, `admin-bootstrap`, `search-history`, `agent-status`, `channel-access` and `signing-key-rotation`; on fixture 2 (the in-process server with the Slack fake) `register-and-login`, `admin-bootstrap`, `bridges`, `bridges-inbound-remove`, `human-sign-in`, `human-follow-bus` and `human-answer-agent`.

The route completeness test is two directions and says what it proves. `TestNoRoutesOutsideTheDocument` (`internal/server/routes_test.go`, go/ast) allows exactly one selector reference to `NewServeMux` and one to `HandlerWithOptions`, both in `server.go`, and fails on any other reference to `Handle`, `HandleFunc`, `ServeMux`, `HandlerFromMux` or `HandlerFromMuxWithBaseURL` and on a dot-import; `TestDeclaredMethodsRouted` and `TestUndeclaredMethodsRefused` probe every documented path through `server.New`. Stated limit: a 400 from the validator proves the router matched, not that the handler ran; the handler's presence is `var _ gen.StrictServerInterface = (*api)(nil)`, and `generate-check` keeps the generated router equal to the YAML. `TestOperationShape` (`internal/gen`) pins operationId, summary, one defined tag and a 2xx per operation.

The runner's supported surface (plan ruling 9) is steps by operationId; path, query and header parameters; JSON and form bodies; `$inputs`, `$steps`, `$statusCode`, `$response.body` and `$response.body#/pointer`; `==` and `!=` criteria; outputs; and `dependsOn` as a check. Every other Arazzo feature is refused by name with an `*UnsupportedError`, one fixture each (`TestRefusalCoverage`, `TestRefusalsTieToSource`).

Plan rulings (2026-11-07; Eric may overrule; not his decisions):

- Ruling 1: the ruleset extends `all`, not `recommended`, and the gate runs at `-n info`.
- Ruling 2: seven rules are off, each with a reason in the ruleset; everything else was fixed. Eric should see `oas3-missing-example` (issue #30 decides the examples). (issue #35 turned on `oas3-missing-example` and `oas3-api-servers`; five are off)
- Ruling 3: exact version pin, one variable (`VACUUM_VERSION`), two failure texts (superseded 2026-11-09 by Eric: a minimum, `VACUUM_MIN_VERSION`, with any newer release accepted); CI installs vacuum with `go install` in every job that reaches `spec-lint`.
- Ruling 4: the ruleset lives at `api/vacuum-ruleset.yaml`, the Arazzo document at `api/arazzo.yaml`, the journeys at `docs/journeys.md`; no `apis.yaml`.
- Ruling 5: `DELETE` and `PATCH /v1/channels/{channel}` are tagged `[channels]` only (their rule is the channel ACL's `Admin`, not the administrator flag).
- Ruling 6: summaries and descriptions are sourced from the Bus types and handlers, not invented.
- Ruling 7: the completeness test is a scan plus a probe, with the limit above.
- Ruling 8: `TestOperationShape` is the Go test for "operationId, summary, security, responses"; descriptions are vacuum's job.
- Ruling 9: the runner's supported surface, exactly as listed above.
- Ruling 10: the bearer travels as an Arazzo header parameter, never injected by the runner. Eric should see this one.
- Ruling 11: the bridges workflow asserts the documented 503 `unavailable` of a server with no Slack tokens. Superseded by decision 4.
- Ruling 12: admin bootstrap is split at the listener: host commands stay in Go, the workflow covers the API half.
- Ruling 13: runner fixtures are recorded request logs under `internal/arazzotest/testdata/`.
- Ruling 14: spec descriptions and `spec-lint` landed before the human gate.
- Ruling 15: **The Slack fixture is the server wiring in the test process, entered through `cmd.RunWith`, with the fake in `Config.Slack`.** `slackfake.Fake` is an in-process double (no HTTP: `internal/slackapi/slackfake/fake.go:1-4`), and the test must hold it to add the Slack user (`AddUser`), inject a message (`Say`) and read what the bridge posted (`Channel(id).Posts`). The three designs considered: (a) a test-only flag or build tag in the binary: the fake would live in the server process, so the test would also need a control endpoint for those three calls (a second protocol), the e2e build would need the tag while `make test` runs `go test` untagged, and a gate would have to keep the tag out of `release/build-archive.sh`; (b) a hand-built `cmd.Config` in the test, as `TestServeSlackBridge` does (`internal/server/cmd/serve_test.go:448`): that path has no issuer, signing keys or bearer verifier, so the test would duplicate the ~150 lines of `run`'s wiring (`cmd.go:56-230`) and drift from it; (c) chosen: export the seam that already exists. `run(ctx, args, environ, stdout, stderr, serve)` takes the serving function; `RunWith` is that function exported, `Run` is unchanged and stays the binary's only entry (`main.go:35`). The fixture passes `func(ctx, c) error { c.Slack = fake; ...; return cmd.Serve(ctx, c) }`, so flags, settings, the store, the issuer, the signing keys and the bearer verifier are exactly the binary's. Safety: `RunWith` is reachable from Go code of this module only; no flag, setting, variable or build tag selects another serving function, so the release binary ships no backdoor and no gate-script check is needed (the reviewer confirms `rg -n 'RunWith\(' --glob '!*_test.go' .` finds only the definition). Nothing new runs in production.
- Ruling 16: the bridges journey is two workflows (an Arazzo step is one request, and the Slack message can only be injected after `createBridge`): `bridges` (the named-only channel, `createBridge`, `listBridges`, `getBridge`, `sendMessage`: the outbound half) and `bridges-inbound-remove` (`history` for the inbound message, `removeBridge`), linked by `dependsOn`. Correction found while building the fixture: `removeBridge` deletes the bridge row (`internal/slackbridge/archive.go`, `Remove`), so a `getBridge` after it answers 404 `not_found` ("has no bridge"), not `archived`; the archived state is visible only in Slack (`Channel.Archived` on the fake).
- Ruling 17: **Fixture 2 is isolated, shares the validator, and the workflows that feed J9 run again against it.** Its own SQLite file, listener (`127.0.0.1:0`), `-registration enrollment` (explicit, since a loopback listener defaults to `open`), its own validating proxy over the same `respcheck.Checker` and violation log as fixture 1, so `runMain`'s two final checks cover both servers with one tally. Bearers do not cross fixtures and the runner's `dependsOn` check is per `Runner`, so Task 7 runs the register and admin-bootstrap workflows a second time against fixture 2 (a second `Runner`, identities and scope names of its own) before `bridges`. Selftest block 38 gains `slack-fixture-fires` (one more e2e package run, about 40 s) so the fixture's test is shown to depend on the bridge wiring.
- The token endpoint's 405 stays undeclared in the spec: OpenAPI cannot attach a response to a method that has no operation (ADR 0002 line 729 records the special case).
- A braced-only string such as `'{$x}'` yields a string; only a bare `$x` keeps the resolved value's type.
- `Load` refuses a step without `successCriteria`.
- Ruling 18 (found while running the document): `createBridge` is declared 200, so the document says 200, not 201; `send-receive-ack` creates and subscribes its own channel (a literal `general` would make the batch depend on every other test); `task-list-maintain` holds a session open, because a task in progress whose owner has no live session is reclaimed as abandoned on the next read; `signing-key-rotation` rotates plainly (the previous key retires and earlier bearers stay valid) and asserts an active and a retiring key, which needs the fixture's one-second rotation cooldown (the default is 3600 s).
- Mutations: `scripts/check-gates-selftest.sh` block 38 (nine mutations).

## Spec examples and descriptions addendum (issue #35)

Eric's decisions (2026-11-06):

- Decision 1: `info` carries no `contact` and no `license` (the ruleset keeps `info-contact` and `info-license` off, citing this decision).
- Decision 2: `servers` is the placeholder `http://localhost:8420`, so `oas3-api-servers` is on.

Where things live: every operation description has behavior, access, side effects, idempotency and a source citation; every tag, parameter, schema, property (a `$ref` member inherits the target's description), response and request body has a description; every component schema, inline media type and parameter has an example (a `$ref` media type inherits the schema's). `TestSpecDescriptions` and `TestSpecExamples` (`internal/gen/spec_docs_test.go`) fail on an undocumented element, a placeholder or a real host; they pin 9 tags, 57 operations, 72 schemas and 322 properties; kin validates every example (`TestDocumentIs31AndValidates`). `TestRequestExamples` (`internal/e2e/zz_examples_test.go`, the package's last file because `adminReset` wipes fixture 1's data and the rotation has a cooldown) replays every request example of the 57 operations as 58 rows (`openSession` has `default` and `resume`; 54 rows run on fixture 1 and 4 on fixture 2, the bridges, with the Slack fake): server-assigned values are substituted by JSON pointer, and each row checks the status, the schema (the validating proxy) and the shape (every member of the live body is in the example with the same JSON kind). `api/vacuum-ruleset.yaml` turns `oas3-missing-example` and `oas3-api-servers` on; five rules stay off: `info-contact` and `info-license` (Eric's decision above), `camel-case-properties` (the wire is snake_case; a rename is a protocol change), `description-duplication` (24 live findings, the bound texts and `created_at` descriptions repeat by design) and `openapi-tags-alphabetical` (tags follow spec section 3's order).

Plan rulings (2026-11-07; Eric may overrule; not his decisions):

- Ruling 1: examples live on component schemas, inline media types and parameters; a `$ref` media type inherits; a response example carries every member, a request example one valid request.
- Ruling 2: a request body may carry named `examples`; only `openSession` does (`default`, `resume`); a singular example counts as `default`.
- Ruling 3: the document tests landed green behind a literal deny-list keyed by element, each key naming the area task; a stale key fails; the list is empty now.
- Ruling 4: the operation description has five clauses in order (behavior, access, side effects, idempotency, source citation).
- Ruling 5: a `$ref`-only property inherits the target's description (kin does not expose the sibling); array `items` need none.
- Ruling 6: `description-duplication` stays off; `oas3-missing-example` and `oas3-api-servers` turn on.
- Ruling 7: the replay identity is the example identity `acme-coder-1`, registered by replaying `register`, made an administrator by the host command, so the example names are literally true.
- Ruling 8: the replay table is a slice in replay order with one row per operation and example name, with both-ways coverage.
- Ruling 9: the response check is status, schema and shape.
- Ruling 10: the replay file is `zz_examples_test.go`, `//go:build !windows`, so it runs last.
- Ruling 11: no example carries a placeholder; token-shaped members must contain `example` when decoded.
- Ruling 12: `bearerAuth` describes only what `Issuer.Verify` enforces, citing RFC 8725 for the algorithm allowlist, `typ` and audience.
- Ruling 13: response descriptions are completed, not rewritten.
- Ruling 14: the replay suffixes `Idempotency-Key` with the row number (receipts are keyed per identity and key).
- Ruling 15: `include_own` is `true` in the examples of `watch`, `peek` and `ReceiveRequest`, so one identity's replay wakes and receives.

Execution rulings (made while implementing; Eric may overrule):

- Component schema examples may combine members that no single stored object carries; operation-level examples must be producible.
- Repeated `seq` numbers across examples are accepted (each is producible alone; the replay substitutes live values).
- The `createTask` and `listTasks` replay rows use a `release-tasks` setup (a tasks channel) and a live `/path/channel` substitution.
- Response headers are not audited.
- The pinned counts are 9 tags, 57 operations, 72 schemas and 322 properties.
- The replay identity is an administrator, so no `forbidden` path is replayed.

Open for Eric:

- Item 1: `description-duplication` stays off (24 findings); the alternative is per-schema phrasing of the same fact.
- Item 2: no second `token` example for the RFC 8693 exchange (the e2e server has no OIDC issuer; `TestAuthEndToEnd` covers it).
- Item 3: the replay identity holds the administrator flag, so refusals are covered only by the ACL matrix and the exit-code table.
- Item 4 (candidate new issue): `claimTask` declares its request body required although the handler tolerates no body (`internal/server/tasks.go`); the validator refuses a bodyless POST first.
- Item 5 (candidate new issue): `resetCredential` declares a 404 it cannot reach (it answers 403 `not_registered`); dropping it is a wire change.

Mutations: `scripts/check-gates-selftest.sh` block 39 (twelve mutations).

## No-500 rule (Eric's decision, 2026-11-08)

Decision (Eric): the server keeps a path that answers 500 (`internal`), because it is the answer to cases nobody anticipated. A 500 seen in any test (unit, conformance, e2e, the validating proxy, a CATS campaign or a manual run) is always a must-fix bug: it means a scenario the code does not expect and does not handle. It is never accepted as a known answer, never suppressed by a false-positive rule, and never closed by documenting it; the fix is to handle the case with its proper status and code.

Scope: the status 500 itself. The documented 503 (`store unreachable`, `unavailable`) and the net/http transport answers that run before any handler (ADR 0018, issue #30 Open item 1) are outside it.

