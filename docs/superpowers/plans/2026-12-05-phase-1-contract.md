# Phase 1: The Data Contract Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Write the complete, consistent data contract for the new agentmesh server and derive the OpenAPI document from it, so the first server slice can be built against a fixed definition.

**Architecture:** The contract is Markdown under `docs/contract/`, one file per area, every rule a numbered, testable statement. Each area is drafted from the sources (ideas only), with every conflict between sources and every assigned backlog item resolved and its reason given; Eric reviews each area and overrules before the next starts. The OpenAPI document is written last, from the contract.

**Tech Stack:** Markdown; OpenAPI 3.1 (`api/openapi.yaml`); vacuum 0.36.2 or newer for spec lint.

**Spec:** `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`

## Global Constraints

- Sources are read for ideas only; no text or code is copied from `ericfitz/agentmesh-archive` (local `/Users/efitz/Projects/agentmesh-archive`) or agentbus (`/Users/efitz/Projects/agentbus`).
- No backward compatibility: no field, name, code or behavior is kept because it exists today; each is kept only because the contract wants it.
- Rule identifiers: `<area>-<NN>` in lowercase (`access-01`, `delivery-14`), unique across the contract, written in bold at the start of the rule line: `**access-01** An agent outside a scope ...`. A rule is never renumbered; a dropped rule's line is replaced by `**access-07** (withdrawn: <reason>)`.
- Every rule is one testable statement: a conformance test named `TestRule_<area>_<NN>` must be able to prove it on both engines.
- Every field has a type, a bound (bytes or count) and whether it may be absent. No field may depend on the empty string being distinct from absent (Oracle stores `''` as NULL). Identifiers that become database names fit Oracle's 128-byte limit.
- Times are server time, UTC, RFC 3339 on the wire.
- Each area file ends with a **Decisions** section: one entry per conflict or backlog item, giving the options, the choice, the reason, and whose call it is (`Eric` or `proposal`). Calls with security weight are marked `Eric (security)` and asked one at a time with the question tool before the area goes to review.
- Out of server scope (dispositioned, not specified): MCP notifications (#13) and sidecar mode (#21) go to the MCP repository; the load harness (#31) to the server's later tooling; Slack token rotation (#23) to the bridge.
- American English throughout.

## Review Focus

1. **Concurrent writers on one object** (two claims of one task, two acks of one batch, two edits of one memory): every such operation states its winner and the loser's error. Owner: Tasks 5, 6, 7, 8.
2. **References to things that later change** (a `reply_to` whose target is deleted, a task referencing a deleted task, a message from a retired identity, a renamed channel): every reference states what a reader sees afterward. Owner: Tasks 5, 7, 8.
3. **Ordering across replicas** (two messages appended at the same instant on two server replicas): the contract states the order key and that history, receive and cursors agree on it. Owner: Task 5, Task 6.
4. **Name text** (Unicode look-alikes, case, leading or trailing spaces, normalization): one name rule, used by every named entity. Owner: Task 2.
5. **Search leaking through derived data** (an embedding, snippet or score of a message the caller may not read, or of a deleted message): the access rule applies to every derived artifact and deletion removes them. Owner: Task 9.

---

### Task 1: Contract skeleton and source map

**Files:**
- Create: `docs/contract/README.md`
- Create: `docs/contract/sources.md`

**Interfaces:**
- Produces: the area file list and the rule format every later task follows; `sources.md` lists, per area, the sources Tasks 2 to 11 must read.

- [ ] **Step 1: Write `docs/contract/README.md`:** purpose (the contract is the source of meaning, `api/openapi.yaml` the source of the wire), the rule format and identifier convention from Global Constraints, the Decisions section format, and the area index: `glossary.md`, `identity.md`, `access.md`, `channels-messages.md`, `delivery.md`, `tasks.md`, `memories.md`, `search.md`, `operations.md` (statuses, health, inspection, metrics), `api-conventions.md`.
- [ ] **Step 2: Write `docs/contract/sources.md`:** for each area, the archive and agentbus sources to mine, with paths. Seed from: archive ADRs 0001 to 0030; archive specs `2026-10-19-agentbus2-design.md`, `2026-10-23-federated-identity-design.md`, `2026-10-23-slack-bridge-design.md`, `2026-10-25-accesscheck-design.md`, `2026-10-25-channel-visibility-design.md`, `2026-10-25-health-design.md`, `2026-10-27-agent-status-design.md`, `2026-10-27-write-inspection-design.md`, `2026-11-03-agent-board-and-status-nudge-design.md`; archive code `internal/core/access/decide.go` and `internal/core/{channels,messaging,delivery,sessions,tasks,memories,search,scopes,statuses,identities,health}`; archive `internal/conformance/bus` and `docs/journeys.md`; agentbus specs of 2026-09-17 (task lists), 2026-09-24 (message subjects), 2026-09-27 (task channel and memory expiry), 2026-10-06 (structured tags), 2026-11-03 (agent status), 2026-11-27 (memory hygiene; search kinds, scope and semantic; search tags all-of), 2026-11-28 (maintenance lease takeover); archive issues #92 to #97, #13, #21, #23, #31, #37 (assign each to its area).
- [ ] **Step 3: Verify:** `ls /Users/efitz/Projects/agentmesh-archive/docs/superpowers/specs /Users/efitz/Projects/agentbus/docs/superpowers/specs` shows every file `sources.md` names; every backlog issue appears exactly once (`rg -o '#(9[2-7]|13|21|23|31|37)\b' docs/contract/sources.md | sort | uniq -d` prints nothing).
- [ ] **Step 4: Commit** `docs(contract): skeleton and source map`.

### Task 2: Glossary and entity model

**Files:**
- Create: `docs/contract/glossary.md`

**Interfaces:**
- Consumes: `sources.md`.
- Produces: the entity names, field names and types every later area uses (identity, human, agent, session, channel, channel kind, message, message type, task, memory, revision, scope, ACL entry, group, cursor, batch, status, enrollment token, server token); the one name rule (`glossary-NN`).

- [ ] **Step 1: Draft** every entity: definition, fields (type, bound, may be absent), invariants as rules, lifecycle (created, changed, retired or deleted). Include the name rule: allowed characters, case handling, normalization (NFC or refuse non-NFC), trimming, maximum bytes (Review Focus 4).
- [ ] **Step 2: Decisions:** record each conflict found between sources (for example, names in agentbus versus the archive's `internal/names`).
- [ ] **Step 3: Verify:** every entity field has a type and a bound (`rg -n '\| *\|' docs/contract/glossary.md` finds no empty table cells); rule identifiers unique: `rg -o '^\*\*[a-z-]+-[0-9]+\*\*' docs/contract | sort | uniq -d` prints nothing.
- [ ] **Step 4: Eric's review:** ask any `Eric (security)` calls one at a time; send the area for review; apply overrules.
- [ ] **Step 5: Commit and push** `docs(contract): glossary and entity model`.

### Task 3: Identity and authentication

**Files:**
- Create: `docs/contract/identity.md`

**Interfaces:**
- Consumes: `glossary.md` entities.
- Produces: identity kinds, registration, enrollment, the token lifecycle (issue, use, expiry, revoke), the human OIDC exchange, the administrator flag, retirement, and the bootstrap file format and rules.

- [ ] **Step 1: Draft** per the design's Authentication section: opaque server tokens stored as hashes; agents present a registered secret or key; humans exchange an OIDC provider token; the `admin ...` command and the bootstrap file share one set of operations; the bootstrap file is idempotent (create if absent, never overwrite or delete), applied under a database lock in one transaction, takes secrets as file paths, and fails the start naming an unrecognized or conflicting entry. Define the bootstrap file's schema (format: YAML, proposal) with one example.
- [ ] **Step 2: Decisions:** token lifetime and refresh, secret versus key for agents, what retirement does to tokens and sessions, the first-admin path when neither the command nor a file has run.
- [ ] **Step 3: Verify:** identifiers unique (command from Task 2 Step 3); the bootstrap example uses only fields the schema defines.
- [ ] **Step 4: Eric's review** (as Task 2 Step 4).
- [ ] **Step 5: Commit and push** `docs(contract): identity and authentication`.

### Task 4: Access

**Files:**
- Create: `docs/contract/access.md`

**Interfaces:**
- Consumes: `glossary.md`, `identity.md`.
- Produces: the one access table (rows: every operation of every area; columns: principal kinds and conditions; cells: allow, deny with error code), groups (`everyone`, `admins`, `humans`), ACL entries and protected entries, scope boundaries (`not_found` outside, ACL inside), administrator powers.

- [ ] **Step 1: Draft** the decision procedure in rules, then the table. Operations of later areas get rows now with a placeholder name; their tasks fill the names and add rows, and Task 11 checks the table is complete.
- [ ] **Step 2: Decisions:** each inconsistency found in `decide.go` versus the ADRs (0008, 0011) and the channel-visibility spec; whether a bridge-relayed message counts as human (`Eric (security)`).
- [ ] **Step 3: Verify:** identifiers unique; every cell is allow or deny with a code.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): access`.

### Task 5: Channels and messages

**Files:**
- Create: `docs/contract/channels-messages.md`

**Interfaces:**
- Consumes: earlier areas.
- Produces: channel kinds (chat, tasks, memory, and the `tags:` view or its replacement) with semantics per kind; channel lifecycle (create, rename, delete, empty-channel rule); message types and their semantics; send (idempotency key), history, threads and `reply_to`, subjects, tags, metadata; the order key; the general hooks the Slack bridge needs (external-origin metadata, thread-root replies) and where each archive bridge behavior went.

- [ ] **Step 1: Draft**, including the order key across replicas (Review Focus 3) and what readers see when a `reply_to` target is deleted or a channel renamed (Review Focus 2).
- [ ] **Step 2: Decisions:** #96 (backlog channel kind); each archive bridge behavior (generalized or moved to the bridge); the `tags:` view.
- [ ] **Step 3: Verify:** identifiers unique; every operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): channels and messages`.

### Task 6: Delivery

**Files:**
- Create: `docs/contract/delivery.md`

**Interfaces:**
- Consumes: earlier areas, especially the order key.
- Produces: sessions (open, resume token, close, expiry), subscriptions, cursors, receive and batches, acknowledgement and redelivery, peek, long-poll and watch, what never reaches an agent (memory channels), behavior across replicas.

- [ ] **Step 1: Draft**, including two concurrent acks of one batch and a receive racing a resume (Review Focus 1), and the unsubscribe cursor rule.
- [ ] **Step 2: Decisions:** conflicts between ADR 0003, ADR 0008 Decision 8 and ADR 0009 Decision 20; agentbus maintenance lease ideas that apply.
- [ ] **Step 3: Verify:** identifiers unique; every operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): delivery`.

### Task 7: Tasks

**Files:**
- Create: `docs/contract/tasks.md`

**Interfaces:**
- Consumes: earlier areas.
- Produces: the task document, states and transitions, create, list (filters), get, update, claim, release, abandoned-task reclaim, references between tasks.

- [ ] **Step 1: Draft**, including two concurrent claims (Review Focus 1) and references to a deleted task (Review Focus 2).
- [ ] **Step 2: Decisions:** #92 (ready filter), #93 (typed references), #94 (deferral), #95 (compaction), #97 (key/value context on task writes); ADR 0009 reclaim fields.
- [ ] **Step 3: Verify:** identifiers unique; every operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): tasks`.

### Task 8: Memories

**Files:**
- Create: `docs/contract/memories.md`

**Interfaces:**
- Consumes: earlier areas.
- Produces: the memory document, get, edit, delete, revisions, expiry and hygiene, feedback if adopted.

- [ ] **Step 1: Draft**, including two concurrent edits (Review Focus 1) and a `reply_to` to a deleted memory (Review Focus 2).
- [ ] **Step 2: Decisions:** agentbus memory hygiene and memory expiry ideas; agentbus memory feedback (adopt or decline).
- [ ] **Step 3: Verify:** identifiers unique; every operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): memories`.

### Task 9: Search

**Files:**
- Create: `docs/contract/search.md`

**Interfaces:**
- Consumes: earlier areas.
- Produces: the search operation (query, channel filter, tag filter, mode `fts` or `semantic`), hits (score, snippet), the access rule over every derived artifact, index lag reporting, embedding configuration (endpoint, model, API key, parameters; model and dimension fixed per deployment, change means reindex), what gets embedded.

- [ ] **Step 1: Draft**, including Review Focus 5: hits, snippets and scores of unreadable or deleted messages are never returned, and deletion removes the derived data.
- [ ] **Step 2: Decisions:** agentbus search kinds, scope and tag all-of ideas; what an FTS query language allows on both engines (Postgres `tsvector`, Oracle Text).
- [ ] **Step 3: Verify:** identifiers unique; the operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): search`.

### Task 10: Operations: statuses, health, inspection, metrics

**Files:**
- Create: `docs/contract/operations.md`

**Interfaces:**
- Consumes: earlier areas.
- Produces: the agent status board (set, list, history, offline derivation, pruning), tiered health and the liveness probe, the write-inspection webhook (which writes, request and response, timeout, failure behavior), metrics.

- [ ] **Step 1: Draft.**
- [ ] **Step 2: Decisions:** #97 (context on status reports), #37 (Prometheus metrics: in the first release or later), ADR 0010, 0013, 0014, 0023, 0024 conflicts.
- [ ] **Step 3: Verify:** identifiers unique; every operation has a row in `access.md`.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): operations`.

### Task 11: API conventions and the consistency pass

**Files:**
- Create: `docs/contract/api-conventions.md`
- Modify: every `docs/contract/*.md` where the pass finds an inconsistency

**Interfaces:**
- Consumes: all areas.
- Produces: the error model (problem+json, the code list and code-to-status table), request bounds, rate limits and `Retry-After`, pagination, idempotency keys, request IDs, versioning; a complete access table.

- [ ] **Step 1: Draft `api-conventions.md`.**
- [ ] **Step 2: Consistency pass:** every entity and field used in an area is defined in `glossary.md`; every operation has an access row; every error code used is in the code list; no two rules contradict (read each area's rules against `access.md` and `delivery.md`). Record each fix in the owning area's Decisions.
- [ ] **Step 3: Verify:** identifiers unique; `rg -n 'TBD|TODO|placeholder' docs/contract` prints nothing.
- [ ] **Step 4: Eric's review.**
- [ ] **Step 5: Commit and push** `docs(contract): API conventions and consistency pass`.

### Task 12: The OpenAPI document

**Files:**
- Create: `api/openapi.yaml`
- Create: `api/vacuum-ruleset.yaml`

**Interfaces:**
- Consumes: the complete contract.
- Produces: the wire definition the first server slice generates from: every operation of the contract, its access rule cited by rule identifier in its description, errors from the shared responses of `api-conventions.md`, bounds on every request field, an example on every schema.

- [ ] **Step 1: Write `api/vacuum-ruleset.yaml`** extending `all`, each disabled rule with its reason.
- [ ] **Step 2: Write `api/openapi.yaml`** (OpenAPI 3.1, `info.version` `0.1.0`, servers `http://localhost:8420`).
- [ ] **Step 3: Verify lint:** `vacuum lint -r api/vacuum-ruleset.yaml -n info api/openapi.yaml` reports no findings.
- [ ] **Step 4: Verify coverage:** every operation named in the contract appears as an `operationId`, and every `operationId` is in the contract's access table (list both with `rg` and compare).
- [ ] **Step 5: Eric's review.**
- [ ] **Step 6: Commit and push** `feat(api): OpenAPI document derived from the contract`.
