# agentmesh reset: design

Status: draft, 2026-12-05. The decisions marked "Eric" were made in the
design conversation of 2026-12-05. Items marked "proposal" are the
controller's calls, open to Eric's correction.

## Intent and the why

agentmesh began as "take agentbus and make it work over the network". It
then grew by addition and subtraction: a certificate hierarchy and signed
human messages, key-provider backends, a Slack bridge inside the server,
an MCP-only edition, a deploy tool, local CI on a Windows VM, CATS
fuzzing, and a gate that mutation-tests its own architecture rules. The
result, measured on 2026-12-05 at commit 3d011d0:

| | agentbus v1 | agentmesh |
|---|---|---|
| Product Go (hand-written) | 22k lines | 48k (+30k generated) |
| Tests | 38k | 142k |
| Gate and selftest shell | 0 | 13k lines, plus 7k lines of Go gate tooling |
| Project CLAUDE.md | 1 KB | 70 KB |

Changes now take many hours and test runs take hours. Everything about
creating and changing code is slow (Eric).

The reset rebuilds agentmesh as a small, API-first Linux server with a
formal data contract, and moves every other tool into its own repository
built on a client generated from the API. The goal is a tight loop: Eric
and the agent agree a contract for a change, the agent implements it, it
just works, and only the tests that the change can affect run.

## Ground rules (Eric)

1. **No backward compatibility, no migration path.** The current
   agentmesh was never productionized. This is a one-time clean reset:
   API, schema, names and formats are all open. Only the knowledge is
   preserved. API and schema inefficiencies get fixed, not carried over.
2. **Throwing away working code is fine.** Ideas are copied, never
   implementations.

## Goals

- A Linux-only Go server whose API is defined in OpenAPI; a code
  generator produces the skeleton and the handlers are filled in.
- Cross-cutting behavior (authentication, error shape, rate limits,
  request bounds, logging, request IDs) lives in middleware, once.
- A formal data contract: channel kinds and their semantics, message
  types and their semantics, and every rule, written down once and
  consistent. The server implements exactly the contract.
- Two databases, exactly: Postgres and Oracle Autonomous Database (ADB).
- Full-text and semantic search.
- Every other tool (MCP server and harness integration, TUI, Slack
  bridge) in its own repository, built around a client generated from
  the spec.
- Fast, change-scoped verification (see "Development loop").

## Non-goals

- No CA, no certificate hierarchy, no signed messages, no key-provider
  backends (Eric). The property that leaves with them: an agent can no
  longer verify cryptographically that a message came from a human; it
  trusts the server's authenticated sender kind instead (proposal).
- No SQLite, no in-process or local mode, no third database.
- No Windows or macOS server. (Tests may run natively on macOS: see
  "Development loop".)
- No local embedding model (Eric: possible in theory, not planned).
- No compatibility with agentmesh or agentbus data, wire or config.

## Anti-goals (what would make this a failure even if it works)

- A change to UI text, docs or tool-only code that runs server suites,
  CATS or any other unrelated test (Eric).
- Gate machinery that needs its own tests, or one script per
  architecture rule. Structure is enforced by repository boundaries and
  Go package visibility instead (proposal).
- Rules that grow one ruling at a time outside the contract, which is
  how the current inconsistencies arose.
- A project CLAUDE.md that records rulings instead of brief guidance.

## The data contract (Eric)

Nothing in today's feature set is dropped; it is formalized. The contract
covers:

- **Channel kinds:** chat, tasks, memory, and the `tags:` view (whether
  that view stays synthetic is a contract-phase question).
- **Messages:** send, receive, history, search, threads and `reply_to`,
  subjects, tags, metadata.
- **Tasks:** create, claim, release, update, reclaim of abandoned tasks.
- **Memories:** get, edit, revisions.
- **Delivery:** sessions, cursors, acknowledgement, resume tokens,
  long-poll and watch.
- **Access:** ACLs (with the `everyone`, `admins` and `humans` groups),
  the administrator flag, scopes.
- **Identity:** agents and humans, registration, enrollment tokens.
- **Also:** agent status board, tiered health, the write-inspection
  webhook.
- **Search (proposal for placement, accepted):** the contract defines
  search as a capability: input (query, channel filter, mode `fts` or
  `semantic`), output (ranked hits with score and snippet), and the
  access rule (a hit is never shown that the caller could not read). How
  each mode is computed is implementation. An embedding is derived data,
  always rebuildable, never a source of truth.
- **Slack bridge hooks (Eric chose the bridge as a separate service):**
  the contract gains whatever the bridge needs in general form (for
  example external-origin metadata on a message, replies threaded by
  root), not Slack-specific rules. Today's server-side bridge behaviors
  (`reply_to` rewrite to the thread root, scope retirement `with_bridge`,
  the reserved `slack-bridge` identity counting as human, the bridge
  tables, the empty-channel survival rule of ADR 0009 Decision 20) are
  each either generalized or moved into the bridge.

### Contract inputs (Eric)

The contract phase mines, for ideas only:

- The original agentmesh, now `ericfitz/agentmesh-archive`: `api/openapi.yaml`, ADRs 0001 to 0030, the specs
  under `docs/superpowers/specs/`, `internal/core/access/decide.go` and
  the core aggregates, the Store and Bus conformance suites, and
  `docs/journeys.md`.
- Recent agentbus work (the agentbus repository), notably the
  specs of 2026-11: agent status, memory hygiene, search kinds, scope and
  semantic search (agentbus already has embeddings), tag all-of search,
  maintenance lease takeover, and the pre-1.23 fixes.
- The agentmesh-archive backlog's feature ideas: #92 (tasks `ready` filter), #93
  (typed task references replacing `parent` and `blocked_by`), #94 (task
  deferral), #95 (compaction of completed tasks), #96 (a backlog-shaped
  channel kind), #97 (key/value context on status reports and task
  writes), #13 (MCP server-initiated notifications), #37 (Prometheus
  metrics), #31 (load harness and seeding tool), #23 (Slack token
  rotation, now the bridge's concern), #21 (MCP sidecar mode). Each is
  adopted, adapted or declined in the contract, with the reason.

### What the contract document must contain

- Every entity, its fields, types, bounds and invariants.
- Every operation: who may call it (one access table), what it reads and
  writes, its errors, idempotency, and its effect on delivery.
- The rules as numbered statements, each with an identifier that a
  conformance test names. Rules that conflict in today's code are listed
  with the resolution chosen.
- The OpenAPI document is derived from the contract and kept consistent
  with it; the contract is the source of meaning, the spec the source of
  the wire.

## Architecture

### Repositories (Eric)

- **Server (`ericfitz/agentmesh`, Eric 2026-12-05):** this repository,
  re-initialized with fresh history, public, Apache 2.0. It holds the
  contract, the OpenAPI document, the server, the store
  layer, and a generated Go client published as a module from this
  repository (proposal: one module path under the server repository so
  the client version tracks the spec).
- **MCP:** the stdio MCP server and the harness integration (install,
  hooks, wait, park), on the generated client.
- **TUI:** the terminal UI, on the generated client.
- **Slack bridge:** a separate service, a pure API client with its own
  small store for the Slack mapping.
- The original code moved to `ericfitz/agentmesh-archive` (GitHub rename,
  so history, issues, wiki and Projects went with it; Eric 2026-12-05). It
  is frozen as a reference and is marked Archived on GitHub only after the
  contract phase has adopted or declined its backlog ideas. agentbus v1
  keeps serving day-to-day use until the new MCP reaches parity.

The names of the MCP, TUI and bridge repositories are left to the builder.

### Server

- OpenAPI first; a generator produces the server interface and models.
  The current choice, oapi-codegen strict server on `net/http` (ADR
  0007), is the default; the builder may confirm or replace it in the
  first slice.
- Middleware: authentication, problem+json errors, request bounds, rate
  limits with `Retry-After`, request IDs, structured logging, access
  context.
- One access decision point, as today's `internal/core/access` intends,
  driven by the contract's access table.
- Runs in a container; the database is always outside it.

### Authentication (proposal, accepted)

OAuth2/OIDC bearer tokens checked in one middleware. Agents use a
client-credentials style flow with a registered key or secret; humans
sign in through OIDC. Transport security is ordinary TLS with ordinary
PKI. No CA or signing code in any repository.

### Store layer (Eric chose the approach; supersedes ADR 0030 Decisions 4 and 5)

ADR 0030 (2026-12-03) chose one hand-written engine package per database
and no GORM. Eric reopened that on 2026-12-05 and chose:

- **One shared SQL layer** over `database/sql`, hand-written SQL.
- **A thin dialect seam** for what differs in syntax: placeholders,
  upsert (`ON CONFLICT` versus `MERGE`), pagination, type names, and
  similar.
- **One small per-engine module** for what differs in kind: change
  notification (Postgres `LISTEN/NOTIFY` versus polling or an Oracle
  mechanism), locks (advisory locks versus `DBMS_LOCK`), full-text search
  (`tsvector` versus Oracle Text), vector search (pgvector versus Oracle
  `VECTOR`).
- **One schema designed to both databases' common ground:** unquoted
  snake_case identifiers within Oracle's length limit, no reliance on
  empty strings (Oracle stores `''` as NULL), explicit type mappings,
  UTC timestamps, isolation levels both support.
- **Pure-Go drivers:** pgx (through `database/sql`) and `go-ora`, so the
  server builds with `CGO_ENABLED=0`. GORM was considered and declined:
  Oracle's official GORM driver needs godror, CGO and the Instant Client,
  and no ORM hides Oracle's semantic differences.
- One conformance suite runs unchanged against both engines.

### Semantic search (Eric)

- Embeddings come from a hosted API behind a small LLM client interface.
- Configuration: endpoint, model name, API key, embedding parameters.
- Expected deployment: OpenAI's embedding model, possibly through a
  proxy.
- Proposal: embedding runs asynchronously after a write, so a slow or
  failing provider never blocks a send; semantic search reports when its
  index is behind; vectors live in the same database (pgvector, Oracle
  `VECTOR`) so access filtering stays in SQL.

## Development loop (Eric, with proposals marked)

### What a change feels like (Eric)

Eric and the agent discuss a change and agree its contract. The agent
then implements it quickly, with no unnecessary work, and with high
confidence that it just works.

### Test selection (Eric)

| Change | What runs |
|---|---|
| UI text, docs, tool-only code | That code's own unit tests only |
| Shared SQL layer or dialect seam | All data-layer tests, both engines |
| A middleware | The full API integration suite |
| The OpenAPI document or a handler | At least CATS against the affected endpoints, plus that handler's tests |
| Cutting a release | One kitchen-sink run of everything; only then |

Proposals for keeping it that way:

- Repository boundaries do most of the selection; within the server
  repository the table above is the whole selection map, a few path
  patterns per row in the Makefile. No gate selftests.
- Every contract rule has a conformance test named by the rule's
  identifier, so the cost of a change scales with the rules it touches.
- Tests run natively on macOS (the code is pure Go and OS-neutral); the
  release run adds a Linux pass.
- No Windows VM, no deploy end-to-end test and no CATS outside the
  OpenAPI/handler row, except in the release run.

### Test databases (Eric)

- **Postgres:** a long-lived container in local Docker Desktop. No
  durability: data and the container may be deleted or rebuilt at any
  time.
- **Oracle:** a long-lived ADB in OCI with credentials available
  locally. No durability: drop and recreate the schema at any time.
- Small, specific tools for test seeding and test database reset.
- Proposals: one schema per test run (DDL on a remote ADB is slow),
  isolation between tests by transaction rollback or truncation, a fresh
  schema only for tests that need DDL; schema names carry a run
  identifier so concurrent agent sessions never collide, and the reset
  tool drops stale ones.

## Order of work (Eric: approach C)

1. **Contract.** Write and review the whole contract before any server
   code, mining the inputs above; consistency needs the whole picture.
   Output: the contract document and the OpenAPI document derived from
   it.
2. **Server, first slice.** Repository bootstrap (generator, middleware,
   store layer and dialect seam on both engines, the test-selection map,
   the reset tool), then identity, authentication and chat send/receive
   end to end. The MCP repository talks to it through the generated
   client. This slice proves the loop.
3. **Further slices,** each against the contract: delivery details,
   tasks, memories, search (FTS then semantic), scopes and ACL
   management, statuses, health, write inspection; then the TUI
   repository and the Slack bridge service.
4. **Release** once the kitchen-sink run passes and the MCP reaches
   parity with agentbus v1 for day-to-day use.

## The agentmesh-archive repository

- Frozen as a reference (renamed 2026-12-05).
- Its backlog becomes moot (#111, #112, ADR 0030 plan 4, the Windows test
  waiting on Eric). Feature ideas feed the contract (listed above);
  closing or relabeling the rest happens only on Eric's word.

## Left to the builder

- Tool repository names and module paths.
- Generator confirmation (default oapi-codegen) and the router.
- The contract document's format, as long as rules are numbered and
  testable.
- The Oracle change-notification mechanism (polling, Advanced Queuing or
  another) and the lock mechanism, proven against ADB in the first slice.
- The exact Makefile mechanism for the selection map.
- Container and local-run tooling for the server (a compose file is
  enough; no deploy tool is planned).
