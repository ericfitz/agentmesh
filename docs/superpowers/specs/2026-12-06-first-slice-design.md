# First server slice: design

Status: approved by Eric, 2026-12-06. Step 2 of the reset design
(`2026-12-05-agentmesh-reset-design.md`, "Order of work"). Decisions
marked "Eric" were made in the design conversation of 2026-12-06; those
marked "Eric, 2026-12-07" were made while part 1 was planned and built,
and replace the text they are attached to. Items marked "proposal" are
the controller's calls, open to correction.

## Intent and the why

The reset exists to make changes fast and confident: agree a contract,
implement it, have it just work, and run only the tests the change can
affect. Phase 1 produced the contract (`docs/contract/`) and the OpenAPI
document (`api/openapi.yaml`). This slice proves the loop on real code:
it builds the server's foundation on both databases and carries one
feature, agents talking in chat, from the contract through the server,
the generated client and an MCP server to a Claude Code session.

Success: a Claude Code session, through the new MCP server, registers an
agent, sends a chat message and receives another agent's message, against
the server on Postgres; the same server code passes the store
conformance suite on ADB; and a change to one area runs only that area's
tests.

## Goals

- The server foundation: generator, middleware, shared SQL layer, dialect
  seam, per-engine modules, schema tooling, test-database reset tool, the
  test-selection map and the repository's Done gate.
- Agent identity and authentication, sessions, and chat send, history,
  subscribe and receive, each implementing the contract's rules for the
  operations in scope.
- `agentmesh-client`: the Go client generated from a pinned version of
  this spec, profile and credential storage, token handling, and a
  minimal `agentmesh` CLI.
- An MCP repository: a stdio MCP server on `agentmesh-client` that Claude
  Code uses to register, send, receive and wait.
- The test ADB, provisioned by script, with provisioning notes.

## Non-goals

- Human sign-in (OIDC token exchange, the `users` and `admins` list
  operations): a later slice (Eric). Administrators in this slice are
  agents named in the bootstrap file's `admins` list (identity-42).
- Tasks, memories, search, scopes beyond what identity creation needs,
  ACL changes, statuses, health beyond `/livez`, write inspection,
  retention, redaction, tag subscriptions, peek.
- Harness integration in the MCP repository (install, hooks, park):
  agentbus v1 parity is the first release's goal, not this slice's.
- Codex and Grok harnesses; Windows clients; release workflows and
  signing.
- Migrations between released schema versions (there is no release yet).

## Anti-goals

- A foundation shaped by one engine and patched for the other: every
  store test runs on both engines from part 1.
- A placeholder that accepts input: an operation outside the slice
  answers `501` (`not_implemented`, below) and does nothing.
- Gate machinery that needs its own tests: the selection map is a few
  path patterns per row in the Makefile.
- Rules decided in code that the contract does not state: a gap found
  while building is a contract change, made in the contract first.

## Constraints

- The reset design's ground rules, server, store-layer, authentication
  and test-database sections apply unchanged.
- GitHub issue #2 (Oracle implementation notes) is required input. Every
  note that bears on a table or statement this slice writes is followed.
  The notes for tables outside the slice (tasks, memories, retention,
  ACL changes) move to a new issue when part 2 lands, and #2 closes then
  (proposal).
- The project memory's Oracle and Postgres facts (agentbus
  `memory/agentmesh`, "Oracle/Postgres implementation notes for the store
  layer") are required input: byte-order collation, the commit-order
  counter row, conditional UPDATE for races, unique-violation handling
  that is the same on both engines, lock rows instead of advisory locks
  or `DBMS_LOCK`, `FOR UPDATE WAIT n`, word analysis in Go, test schemas
  as Oracle users.
- Every commit: the security review (CLAUDE.md; one since Eric's ruling of 2026-12-12); every
  database-touching change: the `oracle-db-admin` review.
- Go toolchain: the local toolchain is 1.27; `go.mod` pins what part 1
  chooses.

## Approaches

The slice spans three repositories. Three ways were considered:

1. **Four parts, each landed before the next.** One design (this
   document); one plan and branch per part; each part passes its reviews
   and the Done gate on both engines before the next starts.
2. **One plan across all three repositories.** Fastest to a working MCP
   if nothing goes wrong; a foundation mistake surfaces only after the
   client and MCP server build on it, and reviews cover one very large
   change.
3. **Postgres end to end first, Oracle afterward.** Quickest visible
   loop and independent of the ADB; the seam is shaped by Postgres alone,
   against the both-engines rule.

Choice: 1 (Eric). The client loop runs through the MCP server, as the
reset design says (Eric chose this over a CLI-only or in-repo test
client).

## The four parts

### Part 1: server foundation

- **Contract change first (Eric):** a new api rule and error code
  `not_implemented` (HTTP 501, problem+json, not retryable): an operation
  the server does not implement answers it and changes nothing. A shared
  501 response is added to every operation in `api/openapi.yaml`. The
  rule also covers an input of an implemented operation that belongs to
  a feature the server does not implement (for example `createChannel`
  with kind `tasks`, `sendMessage` with `tags`): refused with
  `not_implemented` naming the member or value, nothing changed (Eric).
  Authentication and the request-count rate limits run before the 501
  check and are judged on headers alone (the byte charge and the failed
  client-id attempts are counted as the body is read or the attempt
  fails); a declared length over the request bound is
  refused at once, and any other body is bounded as it is read, after
  authentication, never buffered before it (Eric, 2026-12-07); the
  check runs before any resource lookup, and `detail` names
  the member or the enum value the spec defines, never echoing other
  input (proposal).
  The same change states that rate limits (api-30, api-32) are counted
  per replica, so with N replicas the effective limit is up to N times
  the setting, an accepted risk (Eric). It also adds a rule capping the
  server-token lookups each replica runs at once, below its database
  pool, so random bearers cannot spend the pool; a bearer that fails the
  prefix and length check never reaches the database, and nobody is
  locked out by address (Eric, 2026-12-07; this replaces a per-address
  limit on failed bearers). Made in the contract and spec
  before any server code, with the usual reviews.
- **Generator:** oapi-codegen (current major, which supports OpenAPI 3.1)
  strict server on `net/http` with the standard library router. The
  builder confirms it generates the whole spec cleanly and records the
  choice in an ADR; replacing it is the builder's call if it cannot.
- **Middleware**, once each: request ids, structured logging (`slog`,
  JSON), request bounds, problem+json errors (api conventions), bearer
  authentication (opaque token hash lookup, after a check of the token's
  prefix and length, so a malformed bearer costs no query), rate limits
  with `Retry-After` including the per-address limit on the
  authentication endpoints (api-32), and the access context. The in-memory limiter tables have a
  size bound and evict the oldest idle key (proposal). Unknown members refused, normalization and
  JSON Merge Patch follow `api-conventions.md`.
- **One access decision point** driven by the contract's access table,
  with the rows the slice's operations need.
- **Store:** `database/sql` with pgx (stdlib) and go-ora, `CGO_ENABLED=0`;
  the shared SQL layer, the dialect seam (placeholders, upsert,
  pagination, type names, error classification: unique violation, lock
  timeout, serialization failure, deadlock, lost connection, constraint
  class), and per-engine modules for what the slice needs. Full-text and
  vector modules come with search.
- **Locks:** two mechanisms, named apart. A transactional lock is
  `SELECT ... FOR UPDATE WAIT n` on Oracle (expiry is ORA-30006) and
  `SET LOCAL lock_timeout` on Postgres (55P03, which aborts the
  transaction, so a retry restarts it). A committed lease row (holder,
  expiry) is used only where work spans commits (the schema applier).
  Both engines use lock rows; no advisory locks or `DBMS_LOCK`.
- **Contended rows** (the commit-order counter, the watch counter, a
  lease) are taken with `FOR UPDATE WAIT n` (Postgres `lock_timeout`)
  before they are updated: a plain `UPDATE` of a held row waits forever
  on Oracle.
- **Wake:** each replica polls one cheap query at an interval of 500 ms
  or less (proposal), on a connection of its own outside the capped
  request pool: the commit-order counter plus a global watch counter on
  its own row, separate from the commit-order counter. Opening a watch
  bumps the global watch counter and its session's watch generation in
  the same transaction, so a watch opened on replica B ends replica A's
  earlier watch with `replaced` (delivery-32), which a message-only
  counter would never see. A lock timeout on the watch counter is
  answered as a retryable `unavailable` (api-73 keeps `conflict`
  non-retryable). Poll interval plus the
  2-second merge window (delivery-33)
  plus query time stays inside the 3-second bound of delivery-35; the
  plan states the arithmetic. One mechanism on both engines (proposal).
- **Tokens:** every request looks up the token hash in the database; no
  token cache, so revocation takes effect at once (proposal). The hash
  has a unique index and the same stored form on both engines.
- **Schema:** hand-written DDL per engine, forward-only numbered files,
  with a version table (proposal). **Who applies it (Eric):** the host
  command `agentmesh admin schema apply`, run by the operator as the
  schema-owner account before `serve`. `serve` connects as a runtime
  user with no DDL rights and refuses to start, naming both versions,
  when the schema version differs from the one it was built for. No DDL
  ever runs against live replicas' tables from a replica. Replicas are
  stopped while a schema version is applied (no rolling upgrades before
  the first release; proposal).
- **Runtime user and name resolution (proposal):** SQL is never
  schema-qualified. The store opens its pool through a wrapped
  `driver.Connector` that runs, on every new connection, `ALTER SESSION
  SET CURRENT_SCHEMA = <owner>` on Oracle and `SET search_path TO
  <owner>` on Postgres; one mechanism, no logon trigger or synonyms. The
  owner name cannot be bound, so the connector checks it at startup
  against `^[a-z][a-z0-9_]{0,29}$` and uses it quoted (uppercase on
  Oracle); a test proves a name outside the pattern is refused. The first ADB task
  confirms that go-ora exposes a `driver.Connector` (else the wrapper
  wraps `driver.Driver.Open`). The applier grants `SELECT`, `INSERT`,
  `UPDATE` and `DELETE` on each application table, listed by name in
  the schema files; on its own tables (the version table, its lease and
  progress records) the runtime role gets `SELECT` on the version table
  only, and nothing on the others, so `serve` cannot touch an upgrade.
  The applier's lease is a table of its own, apart from the runtime lock
  rows. A store test, run as the runtime user, proves both. It also
  grants `SELECT` (Oracle) or `USAGE` (Postgres) on any sequence
  used directly, and on Postgres `USAGE` on the owner's schema, to a
  runtime role held by the runtime user. When pgvector arrives with
  search, its extension is installed in the owner's schema or its schema
  is put on the path. `serve` refuses to start when its login owns the
  schema (proposal).
- **The applier:** Oracle commits implicitly at every DDL statement,
  which releases any row lock, so the applier serializes with a committed
  lease row, not a held `FOR UPDATE`. It creates the lock and version
  tables first, tolerating a concurrent creator (ORA-00955 and ORA-00001;
  Postgres 42P07 and 23505); takes the lease by conditional UPDATE, with
  expiry judged by the database clock (`SYS_EXTRACT_UTC(SYSTIMESTAMP)`,
  `now()`), never the host's; before each statement renews it with
  `UPDATE ... WHERE holder = :me AND expires_at > <database now>` and
  aborts when no row changes, so a holder whose lease expired cannot
  renew it (lease
  fencing); the lease is much longer than any statement. Progress is
  recorded per statement (file version and statement index), so a run
  that died resumes at the next statement. On resume, the one statement
  that was running may have been applied: its named already-exists error
  counts as done for that statement only, and only after the applier
  finds the statement's object (table, column with its type, index,
  constraint) as expected in the catalog before it advances progress
  (Oracle ORA-00955, 01430, 01408,
  02260, 02261, 02264, 02275, 01442; Postgres 42P07, 42701, 42710); a
  later `DROP` treats its not-found error the same way (ORA-00942, 00904;
  Postgres 42P01, 42703). `IF NOT EXISTS` on Oracle `ALTER TABLE ADD` is
  not relied on. Seed DML in a schema file commits in the same
  transaction as its progress record; on Postgres DDL and its progress
  record share a transaction too. A second run
  applies nothing; an overlapping run waits for the lease or fails naming
  the holder; a run that died leaves a lease that expires. A paused applier that
  resumes after its lease expired fails at its next renewal; the gap
  between a renewal and the statement it guards is accepted, because
  the operator runs one apply with the replicas stopped and takes over
  an expired lease only by `admin schema apply --take-over <holder>`,
  after confirming the old run has stopped (proposal); the take-over is a
  conditional UPDATE matching the named holder and an expired lease, and
  fails when no row changes, so it cannot take a live lease. DDL lock waits:
  Oracle `DDL_LOCK_TIMEOUT` and Postgres `lock_timeout` are set, so a
  blocked statement fails, naming the lock, instead of waiting forever;
  these are per-session settings, so the applier runs the whole apply on
  one pinned `*sql.Conn`.
  A store test compares both engines' catalogs after apply to catch DDL
  drift. Build versus adopt: goose and golang-migrate are checked in part
  1; one is adopted only if it works with go-ora without CGO and meets
  this paragraph, otherwise the applier is hand-written (it is small).
  Only the tables this slice uses (identities, credentials, tokens,
  enrollment tokens, registration access tokens, bootstrap bindings,
  channels and their ACL entries for inboxes and created channels,
  messages, the commit-order counter, sessions, subscriptions, cursors,
  batches, idempotency receipts, lock rows, and used client-assertion
  ids: a `jti` (required, non-empty, length-bounded, `NOT NULL`, since
  Oracle stores `''` as NULL and the engines disagree on NULLs in a
  composite unique key) is claimed by a unique insert keyed by client
  and `jti`, in a short transaction,
  kept until its `exp`, so a replay fails on every replica (identity-28),
  and rows past their `exp` are deleted in bounded batches;
  a test proves that concurrent submissions to two replicas issue at most
  one token. The per-replica rate-limit acceptance does not extend to
  replay protection).
- **Test databases:** Postgres in the existing local Docker container;
  ADB (part 1 provisions it, below). One schema per test run named with a
  run id matching `[a-z][a-z0-9_]*`, short enough that every derived
  name (prefix, run id and suffix together) fits the 30-character owner
  pattern above, and so Oracle's 128-byte and Postgres's 63-byte limits
  (Postgres truncates silently). Each run gets an owner user, into
  which the applier installs the schema, and a runtime user holding the
  runtime role (on ADB these are Oracle users, stored in uppercase). The
  role is granted before the runtime pool opens its first connection,
  since an Oracle role takes effect only in sessions opened after the
  grant. The suites run as the runtime user, through the same connector
  as `serve`, so a missing grant or a resolution fault fails a test.
  Role names carry the run id too: roles are database-wide and survive
  `DROP USER CASCADE`, so the reset tool drops them by prefix and age as
  well; isolation between tests by unique data names, since
  rollback isolation cannot test commit-dependent behavior. Unique names
  do not isolate server-wide state (the commit-order counter, list-all
  operations, the bootstrap file and `admins`, the `server` identity,
  rate limits, server-wide lock rows): those tests run serially, and the
  applier's tests get their own users. Run users have generated
  passwords from a safe alphabet; a statement carrying one is never
  logged. A reset tool drops a run's schema and stale ones by a fixed,
  non-empty prefix (with `_` escaped in `LIKE`) and an age longer than
  the longest run, killing first on Oracle only the sessions of the
  users it drops. Before any destructive step it checks over its own
  connection that the database is the configured test database (Oracle
  database name; Postgres database and host), and it validates each
  catalog name, lowercased first (Oracle returns uppercase), against the
  run-id pattern before using it; a second
  run finds nothing to drop, and a run that failed midway is finished by
  the next. Test preflight checks the wallet and password and reads the
  ADB's lifecycle state with `oci db autonomous-database get`. A stopped
  ADB (Always Free ADBs stop after about 7 idle days) is started and
  waited for, then the tests run (Eric); a reclaimed one fails the gate
  and prints the provisioning script's command, whose run then stops
  with a manual step (Eric, 2026-12-07: create-once, below).
  Diagnostics name only
  non-secret inputs; no password, wallet content or token appears in a
  command argument, a trace, a log or a captured request or response
  body, and a test with sentinel credentials checks failure output and
  artifacts. The connection pool caps
  open connections below the Always Free session limit (about 30,
  unverified; the limit is for all pools together, the poll connection
  and the applier included) and sets idle and lifetime limits; a
  session-limit error is classified as transient. The existing `agentmesh-local-*` containers are leftovers of
  the archive and are not assumed reusable; the builder may reuse the
  Postgres image or replace it.
- **Test-selection map** in the Makefile, per the reset design's table,
  and **the Done gate (Eric):** `make check` runs lint (golangci-lint, and
  vacuum on the spec), the check that generated code is current, unit
  tests, and then the selection-map rows the changed paths hit (store
  suite on both engines, API integration suite on Postgres, CATS on
  touched endpoints from part 2, when there is something to fuzz;
  proposal). The selection map defines the gate; `make
  release-check` runs everything. Added to CLAUDE.md as `Done gate: make
  check`.
- **Server binary:** `serve` and the `admin` host command (part 1 only
  `admin schema apply`), configuration from a file and environment, and
  `/livez`. The bootstrap file and the identity `admin` commands share
  the identity code path and come in part 2 (proposal).
- **TLS (Eric, security):** the server terminates TLS from configured
  certificate and key files, TLS 1.2 or newer. Plain HTTP is allowed
  only on a listener bound to a loopback address, judged by the parsed
  IP, never a host name, or on a Unix socket (as identity-10 treats it);
  start fails otherwise.
- **Container:** a multi-stage Dockerfile producing a static Linux image,
  and a compose file running the server with the local Postgres.
- **Local TLS (Eric, security):** the compose setup runs the server with
  TLS in its container. A script generates a local CA and server
  certificate once (a second run keeps them; a missing or expired file is
  regenerated). Private keys go in `~/.keys/` at mode 0600 (Eric); the
  certificates, which are public, go in `.local/`. The CA certificate is
  name-constrained to the local names; only the one server key file is
  mounted into the container, read-only, never the `~/.keys/`
  directory, and its mode is not loosened for the container's user; the
  CA key never enters it; `.local/` is
  in `.dockerignore`. Docker publishes the port on 127.0.0.1 only;
  agentmesh-client trusts that CA through a profile setting, never the
  system trust store. The loopback rule has no exception. Every client
  shares Docker's gateway address, so the gateway is never added to
  `trusted_proxies`. This local CA is test tooling, not server code; it
  departs from the reset design's "no CA or signing code" for the
  server only in that sense (proposal).
- **Test ADB (Eric):** provisioned by a script with the OCI CLI, whose
  profile, region and compartment come from `.local/` configuration
  (never from the repository), in a new compartment: an Always Free
  ADB on 23ai or later, mTLS wallet and generated admin password written
  to `~/.keys/`, and a test account that may create and drop users and
  grant run users `CREATE SESSION`, `CREATE TABLE`, `CREATE SEQUENCE`,
  `CREATE PROCEDURE`, `CTXAPP` and `QUOTA UNLIMITED ON DATA` (with admin
  option), create a role and grant it object privileges, read
  `ALL_USERS.CREATED` and `GV$SESSION`, and kill sessions. An acceptance
  step proves this with a throwaway owner and runtime user (a table, a
  `CONTEXT` index, a `VECTOR` column, `ALTER SESSION SET
  DDL_LOCK_TIMEOUT`, the runtime user reading the owner's table through
  `CURRENT_SCHEMA` and the role, a session kill, the drop) and records
  the real session limit; if it
  fails, running the reset tool as `ADMIN` is an explicit operator step,
  never routine, and the notes say so. All grants
  are made now, Oracle Text and `VECTOR` included, so provisioning runs
  once (proposal). The provisioning notes record whether HNSW indexes
  need `VECTOR_MEMORY_SIZE` (checked before the search slice) and confirm
  that go-ora connects with the mTLS wallet early (fallback: TLS without
  a wallet plus an IP access list). The script runs only after Eric's
  `Approve:` line. It checks the Always Free quota and the compartment
  first and fails naming what is missing; a second run finds the
  compartment and ADB and changes nothing. The script is create-once
  (Eric, 2026-12-07: create-once; recorded in
  `docs/adr/0002-create-once-test-database-provisioning.md`; this
  replaces "a run that failed midway is completed by the next" and "a
  reclaimed ADB is recreated and its wallet replaced"). It only ever
  creates: it never replaces or deletes a credential file, the binding
  or a database, adopts no existing database and resets no password.
  The one exception is the wallet, which is generated again, with its
  password, when its provenance does not hold; so a run that failed at
  the wallet step is completed by the next. In any state the script
  cannot settle unambiguously (the bound ADB gone, reclaimed or
  unreadable; a failed create, or one whose reply was lost; an ADB of
  the configured name with no binding; the binding without the admin
  password file, or the reverse) it stops and prints the exact manual
  step, saying what the run already did or that it changed nothing; it
  never creates a second ADB. The binding to the one ADB is a single
  machine-wide file in `~/.keys/`, shared by every checkout; `.local/`
  holds a copy, rewritten on each successful run. The admin and wallet
  passwords
  never appear as `oci` command arguments (they are passed through
  files the script creates at mode 0600). Provisioning notes go in
  `docs/` and carry no OCID, tenancy, ADB host name, wallet service
  name or access-list address.

### Part 2: identity, authentication and chat

Operations in scope (operationIds): `getAuthorizationServerMetadata`,
`registerClient`, `updateClient`, `issueToken`, `revokeToken`,
`createEnrollmentToken`, `listEnrollmentTokens`, `revokeEnrollmentToken`,
`createIdentity` and `listIdentities` (agents only), `resetCredential`,
`retireIdentity`, `whoami`, `getInfo`, `createChannel`, `listChannels`,
`getChannel`, `sendMessage`, `getHistory`, `subscribe`, `unsubscribe`,
`openSession`, `closeSession`, `touchSession`, `receive`, `watch`.

- Each operation in scope implements every contract rule that governs
  it, each proved by `TestRule_<area>_<NN>` on both engines, except rules
  that depend on a feature outside the slice; the plan lists those rules
  by identifier and they stay unimplemented until their slice.
- Every other operation answers `501` and does nothing; an in-scope
  operation given an out-of-scope input answers `501` naming it (Eric).
- The `general` channel is created at first start (channel-15), once:
  a marker row, committed in the same transaction as the channel,
  records that it was created, and a unique violation
  (ORA-00001, 23505) when replicas start together means it is already
  done. A check by name would be wrong, since a deleted `general` is
  never recreated. The bootstrap file's apply guards the same race.
- Retirement revokes every credential, registration access token, server
  token and pending bound enrollment token in its own transaction
  (identity-57, all in the slice); a test proves the revoked secrets fail
  on a second replica. Only the rules of `resetCredential` and
  `retireIdentity` that act on tasks, memories or statuses (identity-71,
  for example) wait for those features; the plan lists them by
  identifier. #2's notes for tasks (task-11, task-15, task-21) wait with
  them.
- The bootstrap file implements `version`, agent `identities`, `admins`
  entries naming an `{identity}`, `scopes` as identity creation needs
  them, `channels` with their ACLs, and enrollment tokens. An entry for a
  feature outside the slice (`users`, issuer or group `admins`, human
  identities) fails the start, naming it (Eric, from the 501 decision).
- Both agent authentication methods (`client_secret_basic` and
  `private_key_jwt`), enrollment, the registration access token, and
  the bootstrap file and `admin` host command sharing one code path.
- The API integration suite on Postgres covers the in-scope operations;
  CATS runs against them (reset design's table) and joins the Done gate
  here.
- Rulings of `docs/adr/0005-part-2-inventory-rulings.md` (Eric), which
  override the text above where they differ:
  - `origin`, `exclude_origin_system` and `relay` in a create ACL answer
    501 naming the input; message-40, message-41, message-42 and access-50
    land with relaying (ADR 0005 Decision 3). This changes the design
    above, which by its letter had them in.
  - `openSession` `context` answers 501 naming `context` (Decision 4).
  - access-34's `done` and `retired` branches are proved by store tests
    that set the state (Ambiguity 5).
  - The human columns of `identities` wait for human sign-in (Ambiguity 6).
  - Message tags are out of the slice; `getHistory` `tags` answers 501
    (Ambiguity 8).
  - Metrics wait for human sign-in (Ambiguity 9).
  - identity-12 holds as written (Ambiguity 13).

### Part 3: agentmesh-client

- New repository `ericfitz/agentmesh-client`, public, Apache 2.0, like
  this one (proposal; creating it is an outward action and waits for
  Eric's `Approve:` line).
- The Go client generated from a pinned version of `api/openapi.yaml`,
  pinned by the commit of this repository at which part 2 merged. Parts
  land in order, so nothing moves under the pin; no tag is needed before
  the first release (proposal).
- Profiles and config, token acquisition and refresh, session state
  (resume tokens), and both agent authentication methods.
- **Credential storage (Eric, security):** the profile
  (`~/.config/agentmesh/<profile>/`) holds no secret, only the paths of
  the files that do: the client secret or private key, the registration
  access token, server tokens and resume tokens. On this machine those
  paths point into `~/.keys/` (Eric). A registration with no path
  configured is refused before the server is called. The client creates
  a secret file with mode 0600 at creation (never a later `chmod`), in a
  directory of mode 0700 when it creates one, replaces it atomically,
  and refuses a file that is a symlink or has the wrong mode or owner,
  naming it. Because the profile names the server, the trusted CA and
  the secret paths, the client also refuses a profile file that is not
  owned by the user or is writable by group or others.
- The client refuses `http://` except to a loopback address, judged by
  the parsed IP. It sends credentials only to the configured server's
  origin: discovered OAuth endpoints must share it, redirects are not
  followed on credential-bearing requests, and TLS host names are
  verified (TLS 1.2 or newer).
- A minimal `agentmesh` CLI: register (with an enrollment token), whoami,
  channel create and list, send, history, subscribe, receive.
- Its own Done gate and tests, run against a server image built
  locally from a pinned commit of this repository (no published image
  exists until the first release; proposal).

### Part 4: MCP server

- New repository `ericfitz/agentmesh-mcp` (name is the builder's call;
  proposal), public, Apache 2.0, created after Eric's `Approve:` line.
- A stdio MCP server on `agentmesh-client`: tools to register, send,
  receive (with acknowledgement), subscribe, list channels, and a
  `wait` on `watch`, bounded below the harness's tool timeout, that
  returns when a message arrives or the bound passes (the agent calls it
  again).
- The `register` tool takes no secret as an argument and returns none:
  the enrollment token comes from a file the profile names, the client
  stores what the server returns, and the tool shows only the identity's
  non-secret details. Received messages are untrusted text from other
  agents, and the tool descriptions say so.
- Done when a Claude Code session on this machine uses it to exchange
  messages with a second agent through the server on Postgres.

## Order and gates

Each part: plan (writing-plans), subagent-driven execution, per-task
reviews, the security review before every commit, the
`oracle-db-admin` review for database-touching work, a whole-branch
review, the Done gate, then Eric decides on merge. The ADB script is
part 1's first task (Eric). Store tasks may be built and reviewed on
Postgres while it waits, but none counts as done, and part 1 cannot
finish, until its tests pass on ADB; the first ADB conformance run is a
gate before any further store task starts (Eric).

## Changes to the reset design

Recorded as decisions (proposal, from the `oracle-db-admin` review):

- Test isolation by unique data names, not transaction rollback or
  truncation: rollback cannot test commit-dependent behavior.
- Wake by polling on both engines, not Postgres `LISTEN/NOTIFY`: one
  mechanism, and the 3-second bound holds with a 500 ms poll.
- Lock rows on both engines, not advisory locks or `DBMS_LOCK`.
- The schema is applied by an admin command as the schema owner, never
  by `serve` (Eric); `serve` runs as a runtime user that reaches the
  owner's tables through the connector's session setting and a role
  (proposal).

## Left to the builder

- Package layout inside each repository.
- golangci-lint configuration (linters and settings).
- Lock-row and wake polling details within the contract's rules.
- MCP SDK choice for Go.
- The compose file's details and the local Postgres container's reuse.
- Whether rules that cannot be tested on one engine need an engine skip
  (each such skip is listed in the plan with its reason).

## Notes for the builder (security reviews)

- `go.sum` is verified, base images are pinned by digest, and
  `govulncheck` runs in `make check`.
- The accepted per-replica rate-limit risk is also recorded in
  `.local/ACCEPTED-RISKS.md`.

## Notes for the builder (oracle-db-admin review)

- A lost connection (ORA-03113, 03114, 12537, go-ora network errors,
  `driver.ErrBadConn`) is retried; during `COMMIT` it is retried only
  behind an idempotency receipt. Constraint-class errors (ORA-01400,
  02291, 02292, 12899) map to `validation` or `conflict`, never 500.
- The commit-order counter row is held until commit: take it last, with
  few round trips after it; on Postgres keep its update HOT (low
  fillfactor). Its lock timeout (ORA-30006, 55P03) is a retryable
  `unavailable`, as for the watch counter; on Postgres the retry restarts
  the transaction.
- Round 4 of the Oracle re-review of this design:
  - The "login owns the schema" check: on Postgres
    `pg_has_role(current_user, nspowner, 'MEMBER')` (changed from
    `'USAGE'` on 2026-12-07, the controller's call after the part 1
    plan's pre-flight scan and round 5 of the same review: `'USAGE'`
    misses a `NOINHERIT` member that can still `SET ROLE` to the
    owner; for Eric to confirm); on Oracle
    `SESSION_USER` against the uppercased owner. A login with ANY or DBA
    privileges escapes it; the deployment notes say so.
  - The purge of expired `jti` rows uses an index on `exp`, the database
    clock, and batch syntax through the dialect seam.
  - Each schema statement carries an expected-object descriptor for the
    catalog check (no DDL parsing). On Oracle, check `USER_*` views with
    uppercase names and `CHAR_USED='B'`. ORA-01451 and ORA-02443 join the
    codes that get the catalog check.
  - Reset on ADB (RAC): kill `'sid,serial#,@inst_id'` from `GV$SESSION`,
    and retry `DROP USER` on ORA-01940, with a bound. On Postgres:
    terminate backends, drop the schema, then `DROP OWNED` and
    `DROP ROLE`. The acceptance step records which `SYS_CONTEXT` value
    identifies the test ADB.
  - The runtime-user store test also expects privilege errors on the
    lease and progress tables and on writes to the version table
    (ORA-01031 or ORA-00942, Postgres 42501).
  - `expires_at` and the database clock are both UTC, of the same type.
