# First Slice, Part 1: Server Foundation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the agentmesh server's foundation (contract change for `not_implemented`, generated API skeleton, middleware, store layer on Postgres and Oracle ADB, schema applier, test databases, Done gate, binary, container) so that part 2 only adds identity and chat on top of it.

**Architecture:** The OpenAPI document generates a strict `net/http` server (oapi-codegen) on the standard library router; one middleware chain around the router does request ids, logging, bounds, authentication, rate limits, the 501 check and request normalization, in that order. The store is one shared SQL layer over `database/sql` with a thin dialect seam and one small module per engine; every store test runs on both engines through the same session connector `serve` uses. The schema is hand-written DDL per engine, applied only by `agentmesh-server admin schema apply` as the schema owner; `serve` runs as a runtime user with no DDL rights.

**Tech Stack:** Go 1.27 (`CGO_ENABLED=0`); oapi-codegen v2 with kin-openapi; pgx v5 (stdlib) and go-ora v2; `log/slog`; GNU Make; Docker and Compose; OCI CLI; OpenSSL 3; vacuum; golangci-lint v2; govulncheck; shellcheck.

**Spec:** `docs/superpowers/specs/2026-12-06-first-slice-design.md` ("Part 1: server foundation", "Order and gates", "Changes to the reset design", "Left to the builder", both "Notes for the builder"). Also required reading for every implementer: `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md` (test selection, test databases), `docs/contract/api-conventions.md`, GitHub issue #2, the agentbus memory "Oracle/Postgres implementation notes for the store layer" (`memory/agentmesh`), and round 4 of `.superpowers/sdd/2026-12-06-first-slice/oracle-rereview.md`.

## Global Constraints

**Process**

- Branch `part-1-foundation`. Tasks are implemented by the `specialist-implementer` agent and reviewed by `specialist-task-reviewer`.
- Tasks run in number order, except where the ADB sync rule below lets a task that needs no database run early, and with one fixed exception: Task 15 runs before Task 14, because Task 14's `tokens.Lookup` and `storetest.SeedIdentity` use `access.Principal` and `access.Kind`, which Task 15 creates (pre-flight scan, 2026-12-07). Task 21, which builds the first binary, never moves ahead of Task 19: Tasks 15 to 18 leave a server whose token lookups are not yet bounded, which is acceptable only while no binary exists (security review of the pre-flight commit, note 6).
- Implementers never commit. Each task's last step hands the uncommitted change to the controller, who runs the two security reviews (`gpt-security-reviewer` over agentbus, and the `security-reviewer` agent), fixes blocking findings, and commits. A task marked **Database-touching: yes** also gets an `oracle-db-admin` review before it is called done.
- The design is frozen. A gap found while building is reported to the controller as a design or contract change; it is not decided in code.
- Done gate from Task 2 on: `make check`, shown in the task's report. Before Task 2: the task's own verification steps.
- A bug fix carries a regression test that fails without the fix; after a fix, search for the same pattern elsewhere and fix or list it.

**The ADB sync rule (Eric)**

1. A store task is *done* only when its tests pass on Postgres and on the ADB.
2. The ADB *exists* once Task 6's gate step has run (the database and its test account). Until then, store tasks may be implemented and reviewed on Postgres with `AGENTMESH_TEST_ENGINES=postgres`; they are marked *built*, not done. Prefer the tasks that need no database while waiting: 15, 16, 17, 20 and 22 (Tasks 16, 17 and 20 build on Task 15 and on no store task). Task 18 needs no database either, but its bearer middleware uses `tokens.WellFormed` and `tokens.Hash`, so it runs once Task 14 is built.
3. As soon as the ADB exists, Task 7 runs next (after the task in hand is handed over). No store task starts between the ADB's arrival and Task 7 passing. Task 7 runs every built store task on the ADB and fixes what fails.
4. After Task 7, every store task runs on both engines before it goes to review.
5. Part 1 cannot finish while any store task is only *built*.

**Code**

- Module `github.com/ericfitz/agentmesh`; `go 1.27` in `go.mod`; the server builds with `CGO_ENABLED=0 GOOS=linux`; tests run natively on macOS.
- Rule tests are named `TestRule_<area>_<NN>` (`TestRule_api_13`). A store test is written once and runs on both engines through `storetest.EachEngine`, giving `TestX/postgres` and `TestX/oracle`.
- Build tags separate the suites: none (unit), `store` (store suite, both engines), `apitest` (API integration suite, Postgres). Lint and vet run with `-tags store,apitest`.
- SQL is never schema-qualified and never built from request input. Identifiers that must be interpolated (owner, role, run names) are checked against their pattern first and written quoted.
- Every "now" in SQL is the database clock through `Dialect.Now()`: `(SELECT clock_timestamp())` on Postgres (issue #2: never `now()`; the scalar-subquery form, because a bare volatile call cannot be an index condition: on 18.6 `x > clock_timestamp()` scans the table and the subquery form uses the index, `oracle-db-admin` round 5), `SYS_EXTRACT_UTC(SYSTIMESTAMP)` on Oracle. "Now plus a duration" is `Dialect.NowPlusMillis`, also in SQL. Stored times are returned as stored, never computed in Go.
- A contended row (a counter, a lease) is locked with `FOR UPDATE WAIT n` (Postgres `SET LOCAL lock_timeout`) before it is updated. No advisory locks, no `DBMS_LOCK`, no `LISTEN/NOTIFY`.
- No placeholder accepts input: an operation outside the implemented set answers `not_implemented` and does nothing. Unknown configuration keys, flags, enum values and states are refused, naming the item.
- Logs are `slog` JSON on standard output (log-01, log-02) and never carry tokens, secrets, key material, connection strings or content (log-03). No password, wallet content or token appears in a command argument, a trace, a log line, a test artifact or a captured request or response.
- American English. Settings are flat snake_case keys with the unit in the name (api-03).

**Shell, tools and secrets**

- Anything beyond a one-liner is a bash script under `scripts/` with `set -euo pipefail` and absolute paths, checked by shellcheck. A script validates its own preconditions and fails fast, naming the offending item. Python, if any, runs through `uv`; Node comes from nvm.
- Tools on `PATH` are checked as "X or newer" by `scripts/check-tools.sh`, never pinned to one version and never downgraded: vacuum 0.36.2, golangci-lint 2.14.0 (built with Go 1.27 or newer), shellcheck 0.10.0, Docker Compose 2.24, OCI CLI 3.50, OpenSSL 3.0 (the OpenSSL project's build: LibreSSL, which macOS ships as `/usr/bin/openssl`, is refused by name), GNU Make 3.81. (Installed when this plan was written: vacuum 0.43.0, golangci-lint 2.14.0, shellcheck 0.12.0, Compose 5.8.1, OCI CLI 3.97.1, OpenSSL 4.1.1, Make 3.81. A minimum that turns out too low is raised; a tool is never downgraded to meet one.) The code generator, govulncheck and gotestsum are module dependencies of `tools.mod` (`go tool -modfile=tools.mod <name>`), verified by `tools.sum`: a generated-code check cannot use "X or newer".
- `go.sum` and `tools.sum` are verified (`go mod verify`, and again with `-modfile=tools.mod`, because the generator's output is compiled into the server); base images are pinned by digest; `govulncheck` runs in `make check` against the Linux build with the `store` and `apitest` tags.
- Secrets live only in `~/.keys/`, mode 0600, created by the scripts of this plan. No agent reads, prints or greps them. Sourceable files hold one line `export NAME='<value>'` and are loaded only by `scripts/with-keys.sh`. Machine-local, non-secret configuration lives in `.local/` (git-ignored). The repository, this plan and every document under `docs/` carry no OCI profile, region, compartment, OCID, tenancy, ADB host name, wallet service name or access-list address. `scripts/public-scan.sh` (Task 2, a step of `make lint`) checks every tracked and every untracked, unignored file for them.
- Stateful tooling (the applier, the reset tool, the provisioning script, the local TLS script, the compose scripts) states and tests three cases: a second run, overlapping runs, and a run that starts from a failed run's leftovers.
- Suites write `go test -json` output to `.local/test-out/<suite>.json` through gotestsum and print only a summary (run, passed, failed, failed test names).
- Local Docker Desktop work is pre-approved by Eric. Anything that reaches OCI waits for his `Approve:` line.

## Review Focus

1. **A request no operation defines** (an unknown path, a known path with another method, a trailing slash): a client expects a problem (api-10), not the router's plain-text 404 or 405. Owner: Task 15, `TestRule_api_10/unknown_route`.
2. **The database goes away after start:** authenticated requests answer a fixed `unavailable` (503, retryable), `/livez` stays 200 (health-01), and the wake poller reconnects without a restart. Owner: Task 19 `TestRule_api_12/store_outage`, Task 13 `TestWake_ReconnectsAfterKill`.
3. **A changed Go path that matches no selection-map row** (a new package): the gate must run everything, not nothing. Owner: Task 24, `make selected-print` check. Until Task 24 adds the catch-all row, a new package selects only `unit`; that staging is the pre-flight scan's ruling, taken by the controller (a matter of test selection, not an accepted risk; `make check` stays the gate), so reviewers of Tasks 15 to 23 do not cite this item.
4. **An applied schema file edited afterwards** (likely during part 2): the applier must fail naming the file, not skip it silently. Owner: Task 10, `TestApplier_ChangedFileRefused`.
5. **A client that stalls** (half a header, an idle connection held open): the listener closes it instead of holding a goroutine forever. Owner: Task 21, `TestServe_SlowHeaderClosed`.

---

## File structure and builder's decisions

These are the builder's calls the design leaves open. Later tasks depend on them.

```
api/openapi.yaml, api/vacuum-ruleset.yaml, api/oapi-codegen.yaml
cmd/agentmesh-server/          main: serve, admin schema apply
internal/api/                  generated strict server and models (api.gen.go)
internal/problem/              problem+json errors and the OAuth error body
internal/opmeta/               one table of operations, built from the embedded spec
internal/middleware/           requestid, logging, bounds, auth, ratelimit, notimpl, reqjson
internal/ratelimit/            the in-memory limiter and the source address
internal/access/               Principal, the access table rows, Decide
internal/handlers/             Unimplemented (every operation), Server (livez)
internal/httpserver/           assembles the chain around the router
internal/config/               configuration from a file and the environment
internal/secret/               a string type that never prints its value
internal/store/                Open, the session connector, InTx
internal/store/dialect/        the Dialect interface and error classes
internal/store/pg/, ora/       one module per engine: dialect, classifier, catalog
internal/store/schema/         postgres/NNNN_*.sql, oracle/NNNN_*.sql, the loader
internal/store/applier/        the schema applier
internal/store/locks/, counters/, wake/, tokens/
internal/store/storetest/      run ids, run users, EachEngine, fixtures, the test-admin operations
internal/apitest/              the API integration suite and its stub server
tools.mod, tools.sum           module-managed tools (go tool -modfile=tools.mod)
tools/dbreset/, tools/adbsetup/, tools/pgscram/  Go programs of the main module
scripts/                       bash scripts; scripts/tests/ holds their self-tests
deploy/Dockerfile, deploy/compose.yaml
docs/adr/, docs/test-databases.md, docs/deployment.md
```

- **Binary name:** `agentmesh-server` (identity-60). The design's `agentmesh admin schema apply` is read as shorthand; `agentmesh` is the client CLI of part 3.
- **Middleware chain,** outermost first: recover, request id, access log, operation lookup (no operation: `not_found`), the declared-length check (a `Content-Length` over the bound is 413 at once), bearer authentication (Task 18; api-34's bound on lookups, Task 19), the header-only rate limits (api-30 per identity, api-32 per address) and the 501 check for the operation, all judged on headers alone; then the body read (bounded, under a read deadline, Task 15), api-30's byte charge, request normalization and validation (with the 501 check for inputs, Task 17), then the generated wrapper and the handler. The chain wraps the router (the operation is found with `ServeMux.Handler`), so nothing the generator does runs before authentication.
- **An unimplemented operation answers 501 without its body being parsed or validated.** The implemented set is data passed to `httpserver.New`: production passes `getLiveness` only, tests pass a stub, and part 2 adds entries. The list of unsupported inputs of implemented operations (api-13's second sentence) is data passed the same way: empty in part 1's binary, because `getLiveness` takes no body and no query parameter; tests pass a list for the stub; part 2 fills it (the design's examples: `createChannel` with kind `tasks`, `sendMessage` with `tags`).
- **Server-token lookups (api-34; Eric, 2026-12-07; the numbers are the builder's call):** each replica runs at most `db_max_open_conns / 2` (rounded down) lookups at once, and `db_max_open_conns` is at least 2, so the bound is always below the pool and handlers keep the other half. A request waits up to 500 ms for a slot and then answers a retryable `unavailable` (`server busy`); a lookup runs for at most 5 seconds. There is no setting for any of the three, no count per address and no lockout.
- **Request bodies (Eric's ruling of 2026-12-07, from first principles: nothing is buffered before authentication).** Authentication, the request rate limit and the 501 check for the operation are judged on headers alone, and a request refused there is answered with its body unread. A declared `Content-Length` over `max_request_bytes` answers 413 at once. Any other body is read once, after those checks, through `http.MaxBytesReader` and under a 30-second read deadline that is cleared afterwards, and answers 413 when it overflows. So an oversized request without valid credentials answers 401, and api-13 now says so. Operations that take no bearer (the token and registration endpoints, part 2) read their bodies under the same bound and deadline, after api-32's limit. Probed while planning with Go 1.27.4: an answer sent with the body unread needs `Connection: close` on HTTP/1.1, otherwise the server reads on before it answers (in the probe the 401 to an endless upload came after 330 ms instead of at once); the read deadline and its clearing hold on HTTP/1.1 and HTTP/2. Two earlier drafts, reading every body before authentication and then capping the bodies so held, are gone.
- **Request validation** is done once, in the chain, with kin-openapi's `openapi3filter` against the embedded spec, after normalization (api-04's Decision: "a validator generated from the OpenAPI document stays strict"). The OAuth endpoints are excluded: their handlers answer RFC error bodies (part 2).
- **Part 1's schema** holds only what part 1's code and tests need: the applier's own tables (`schema_version`, `schema_lease`, `schema_progress`), `lock_rows`, `counters` (rows `commit_order` and `watch`), and for bearer authentication `identities` (id, name, kind, admin, scope_id, created_at, retired_at) and `server_tokens`. Every other table of the slice (credentials, enrollment tokens, channels, messages, sessions and so on), the human columns of `identities` and the `scope_id` foreign key arrive in part 2's own numbered schema files.
- **Type mapping,** used by every schema file:

  | Logical type | Postgres | Oracle |
  |---|---|---|
  | id | `bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991)` | `NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991)` |
  | integer | `bigint` | `NUMBER(16)` |
  | boolean | `boolean` | `NUMBER(1)` with `CHECK (c IN (0,1))` |
  | string of n bytes | `text COLLATE "C"` with `CHECK (octet_length(c) <= n)` | `VARCHAR2(n BYTE)` |
  | time (UTC, milliseconds) | `timestamptz(3)` | `TIMESTAMP(3)` |

- **Token form:** a server token is `amtok_` followed by 43 base64url characters (32 random bytes), 49 bytes in all. Its stored hash is the lowercase hex SHA-256 of the whole token, a string of 64 bytes, on both engines.
- **Test names in the databases:** prefix `amtest_` (a fixed literal), run id `r` + 7 base36 digits of the creation time in seconds + 4 random base36 digits (12 bytes, matches `[a-z][a-z0-9_]*`), then `_` and a suffix of at most 5 bytes (`o` owner, `u` runtime user, `g` runtime role, `a<n>o` with n from 1 to 99, written without a leading zero, for extra owners; `ParseRunName` accepts these four forms and no other). The longest name is 25 bytes, inside the 30-byte owner pattern. The run id carries the creation time because Postgres records none for a schema or a role and Oracle none for a role; one rule for both engines.
- **Local ports:** the archive's leftover containers hold 127.0.0.1:8420 and 127.0.0.1:55432. This plan uses 127.0.0.1:8421 (server, TLS) and 127.0.0.1:55433 (Postgres), compose project `agentmesh-dev`, and does not touch the leftovers.
- **Engine skips:** no rule test is skipped on an engine. Four store tests differ by engine, each for a stated reason (two unit tests, `TestNow_Form` and `TestPgAdmin_RefusesNonLoopbackHost`, are about Postgres alone): `TestApplier_ResumeAfterDeath` has a branch (Postgres rolls the statement back with its progress record, so there is no already-exists path to take); `TestApplier_ResumeEachKind` has one too (a statement whose second execution raises no error on an engine, `not-null` and `null` on Postgres, takes no already-exists path there); `TestSchema_CountersFillfactor` asserts on Postgres only (Oracle has no fill factor); `TestCatalog_OwnerSession` asserts a refusal on Oracle and an equal snapshot on Postgres (only Oracle's catalog views depend on the session's user). One class has no live store test: `SessionLimit` is proved by the unit subtest `TestClassify_Codes/session_limit` with constructed driver errors, the same on both engines (provoking it live would exhaust the shared ADB's sessions). `TestCatalogParity` compares the two engines with each other and is not a rule test: when only one engine is selected it is skipped, printing the reason; with both selected it never skips.
- **Test packages:** `storetest` imports `store`, and from Tasks 11 and 14 on `schema`, `applier`, `access` and `tokens`, so a test file that imports `storetest` cannot sit inside one of those packages. Every `*_store_test.go` under `internal/store/`, outside `storetest` itself, is therefore an external test package (`store_test`, `applier_test`, `tokens_test` and so on; `locks`, `counters` and `wake` follow the same rule, for one convention). The hooks such tests need (Task 5's kill between `fn` and the commit, the hooks of Tasks 10 and 13) reach them through an `export_test.go` in the package under test. A unit test without the tag may stay inside its package.

### Task 1: Contract change: `not_implemented`, per-replica limits, bounded token lookups

**Database-touching:** no.

**Files:**
- Modify: `docs/contract/api-conventions.md` (the sections of api-11 to api-13 and api-30 to api-34, and Decisions)
- Modify: `api/openapi.yaml`

**Interfaces:**
- Produces: rules `api-13`, `api-33`, `api-34`; the error code `not_implemented` (501); the shared response `#/components/responses/NotImplemented` on 69 of the 70 operations (every one but `getLiveness`, which every server implements, health-01); a 413 response on `issueToken`, `revokeToken`, `openSession` and `receive`. Tasks 15 to 19 implement them.

- [ ] **Step 1: Add the rules to `api-conventions.md`,** with this text.
  - In the table of api-11, after `internal`, a row with the code `not_implemented`, the status 501, retryable "no" and the meaning "The server does not implement the operation, or a feature the request uses (api-13)". In the sentence after the table, add: "`not_implemented` is the exception: it is a problem on every endpoint (api-13)."
  - After api-12: "**api-13** An operation the server does not implement is refused with `not_implemented` and changes nothing. So is a request to an implemented operation that carries a member, a query parameter or an enum value belonging to a feature the server does not implement: nothing changes, and `detail` names the member, or the value when it is one the OpenAPI document enumerates; no other input is echoed. Like an unknown member (api-04), such a member or parameter is judged on the request as sent, so it is refused even when its value is `null` or empty; a request that is also malformed (a body that is not the JSON the operation takes, or a name api-05 or api-07 refuses) answers `validation`. Authentication (api-34), the rate limits that need only the request's headers (api-30's limit on requests, api-32's limit per source address) and the check for an unimplemented operation are judged on those headers alone, in that order, and a request refused by one of them is answered without its body being read. A declared `Content-Length` over `max_request_bytes` is refused at once (api-20); any other body is measured as it is read, after those checks, so an oversized request without valid credentials may answer `unauthenticated`, and one to an unimplemented operation `not_implemented`; api-30's limit on bytes is charged with the bytes read, and api-32's limit on failed attempts when an attempt fails. The check for an input needs the body: it is made when the body is decoded, after authentication and before any object the request names is looked up, so the answer never shows whether an object exists. `/livez` is implemented by every server (health-01)."
  - At the end of api-20, add: "A request refused for another reason before its body is read (api-13) may answer that refusal instead." (security review of this plan, round 4, note 1.)
  - After api-32: "**api-33** Rate limits (api-30, api-32) are counted by each server replica on its own, in memory: with N replicas the effective limit is up to N times the setting, and a restart clears the counts. Replay protection for client assertions (identity-28) is not a rate limit and is shared by every replica."
  - Then (Eric's ruling of 2026-12-07; it replaces the per-address refusal of an earlier draft): "**api-34** A request to an operation that takes a server token (`bearerAuth`) is authenticated by one database lookup of the token's hash (identity-23). A bearer that does not have a server token's prefix and length is refused with `unauthenticated` and causes no lookup. Each replica runs a bounded number of these lookups at a time, fewer than its database connections; a request whose lookup cannot start within a short fixed wait is refused with `unavailable` (retryable) and may be sent again. No request is refused because of earlier failures, from its address or from anywhere else: nobody can lock a token holder out. The bound covers server tokens only; enrollment tokens, registration access tokens and client authentication at the token endpoint are limited by api-32."
- [ ] **Step 2: Add four Decisions entries** in the file's format (Sources, Options where there were any, Choice, Reason, Call): "Operations and inputs outside the implemented set answer 501" (Call: Eric, 2026-12-06; the `detail` rule: proposal; the order of the checks is the fourth entry's); "Rate limits are per replica" (Call: Eric, 2026-12-06, accepted risk); "Server-token lookups are bounded per replica, with no lockout" (Sources: the security review of the first-slice design, 2026-12-06, a random well-formed bearer costs a database query; the security reviews of this plan, 2026-12-07. Options: A, count failed bearers per source address and refuse every bearer from an address over the limit; B, cap the lookups a replica runs at once and refuse malformed bearers without one. Choice: B. Reason: under A one sender with no credential, at 30 requests a minute, locks out every client behind its address, which api-32 promises nobody can do; B protects the pool and locks nobody out. Call: Eric, 2026-12-07; the wait before `unavailable` and the size of the bound are the plan's, see "File structure and builder's decisions"); "No body is read before authentication" (Sources: the security reviews of the first-slice plan, 2026-12-07. Options: A, judge the body bound before authentication, which for a body of undeclared length means reading it first, and then cap the bodies a replica holds for requests it has not authenticated, at the price that enough stalled uploads refuse every request with a body; B, judge authentication, the header-only rate limits and the operation's 501 on headers alone, and bound a body only as it is read. Choice: B. Reason, from first principles: the order of A protects nothing, since a request refused at authentication never has its body read; the cost of B is that an oversized request without valid credentials answers `unauthenticated`. Call: Eric, 2026-12-07).
- [ ] **Step 3: Change `api/openapi.yaml`.** Back the file up first and delete the backup when Step 4 passes. Add `not_implemented` to the `code` enum of `Problem`. Add the component response `NotImplemented` beside `InternalError`, in the same shape (header `X-Request-Id`, `application/problem+json`, an example with `status: 501`, `code: not_implemented`, `detail: The operation create_task is not implemented.`, `retryable: false`). Add `'501': {$ref: '#/components/responses/NotImplemented'}` to every path operation except `getLiveness` (69 operations; after `'500'` where there is one; the webhook is not a server operation; `/livez` answers only 200, health-01, controller's call resolving gap 2). Add the existing 413 response (the one other body-taking operations use) to `issueToken`, `revokeToken`, `openSession` and `receive`, as api-20 covers every body (controller's call resolving gap 6). Set `info.version` to `0.2.0` and add one sentence on api-13 to `info.description`. Edit the text in place; do not re-serialize the document.
- [ ] **Step 4: Verify.**
  - `vacuum lint -r api/vacuum-ruleset.yaml -n info api/openapi.yaml` reports no findings.
  - `yq -o=json '.paths' api/openapi.yaml | jq -r 'to_entries[] | .value | to_entries[] | select(.key|test("^(get|post|put|patch|delete)$")) | select(.value.operationId != "getLiveness") | select(.value.responses["501"]["$ref"] != "#/components/responses/NotImplemented") | .value.operationId'` prints nothing; the same query without the last `select` counts 69; `getLiveness` has no 501; each of the four operations above has a 413.
  - `rg -o '^\*\*[a-z-]+-[0-9]+\*\*' docs/contract | sort | uniq -d` prints nothing.
  - Every operation that takes `bearerAuth` declares a 503, so api-34 adds no response: the same `jq` walk, selecting operations whose `security` (or the document's default) names `bearerAuth` and that have no `'503'`, prints nothing (checked while planning: 63 operations, none without it; `getHealth` declares 401 and 503 and stays "not rate limited").
  - `git diff --stat` shows only the two files.
- [ ] **Step 5: Hand to the controller:** the two security reviews, Eric's review of the rule texts (api-13, api-33 and api-34; a contract change), then commit `docs(contract): not_implemented (501), per-replica limits, bounded token lookups`. api-34 is Eric's ruling; its wording, and api-13's sentence on a member sent as `null`, are for him to read. The accepted per-replica risk is already recorded in `.local/ACCEPTED-RISKS.md`; the controller confirms the entry is there.

### Task 2: Repository skeleton, generator and the Done gate

**Database-touching:** no.

**Files:**
- Create: `go.mod`, `go.sum`, `tools.mod`, `tools.sum`, `api/oapi-codegen.yaml`, `internal/api/generate.go`, `internal/api/api.gen.go` (generated), `internal/api/spec_test.go`
- Create: `Makefile`, `.golangci.yml`, `.dockerignore`, `scripts/check-tools.sh`, `scripts/with-keys.sh`, `scripts/tests/with-keys.test.sh`, `scripts/public-scan.sh`, `scripts/tests/public-scan.test.sh`
- Create: `docs/adr/0001-api-generator.md`
- Modify: `.gitignore` (add `/bin/`), `CLAUDE.md` (replace "Done gate: none yet (the first slice defines it)." with "Done gate: `make check`")

**Interfaces:**
- Produces: package `api` with `StrictServerInterface` (70 methods, one per path operation, named by the operationId with its first letter in upper case), `NewStrictHandlerWithOptions`, `HandlerWithOptions`, `StrictHTTPServerOptions{RequestErrorHandlerFunc, ResponseErrorHandlerFunc}`, `StdHTTPServerOptions{BaseRouter, ErrorHandlerFunc}`, `GetSwagger() (*openapi3.T, error)`.
- Produces: `make` targets `check`, `lint`, `generate`, `generate-check`, `unit`, `vuln`, `scripts-test`, `selected`, `selected-print`; `scripts/with-keys.sh [--scan <dir>] NAME... -- command...`; `scripts/public-scan.sh`.

- [ ] **Step 1: Write the failing tests** in `internal/api/spec_test.go`: `TestSpecLoads` (`GetSwagger()` succeeds and `doc.Validate(ctx)` returns nil) and `TestEveryOperationGenerated` (for every path operation of the document, `reflect.TypeFor[StrictServerInterface]()` has a method named by the operationId with its first letter in upper case; the count is 70).
- [ ] **Step 2: Create the modules and generate.** `go.mod` with `go 1.27`. `tools.mod` (an alternate module file in the repository root, so `tools/` stays part of the main module) with `tool` directives for `github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen` (v2.9.0 or newer at the time of writing; the version `tools.mod` records is the one used), `golang.org/x/vuln/cmd/govulncheck` and `gotest.tools/gotestsum`. `api/oapi-codegen.yaml`: `package: api`, `generate: {std-http-server: true, strict-server: true, models: true, embedded-spec: true}`, `output: internal/api/api.gen.go`. `internal/api/generate.go` holds the `//go:generate go tool -modfile=../../tools.mod oapi-codegen -config ../../api/oapi-codegen.yaml ../../api/openapi.yaml` line.
- [ ] **Step 3: Check the generator against the whole spec** and record it in `docs/adr/0001-api-generator.md`. Checked while planning with oapi-codegen v2.9.0, kin-openapi v0.153.0 and Go 1.27.4: all 70 operations generate, the output compiles and vets clean, kin-openapi validates the 3.1 document, and `openapi3filter` refuses an unknown member of `createChannel`. Confirm each of these on the spec as changed by Task 1. The ADR states: the choice (oapi-codegen strict server, `net/http`, the standard library router); what was checked; what the generator does not do (it does not refuse unknown members, normalize, or validate bounds: Task 17 does; it does not generate the webhook); and the rule for replacing it. **Decision rule:** keep it if all 70 operations generate, compile and vet clean with no hand edit of generated code; if not, stop and report to the controller (replacing the generator changes this plan).
- [ ] **Step 4: Write the three scripts and their self-tests.**
  - `scripts/check-tools.sh`: the minimums of Global Constraints; a missing or older tool fails naming the tool, the version found and the minimum; an `openssl` whose version line does not begin with `OpenSSL ` (LibreSSL) fails naming it.
  - `scripts/with-keys.sh`: the keys directory must have mode 700 and be owned by the caller; each NAME must match `^[A-Z][A-Z0-9_]*$` (so it holds no path part), and `~/.keys/NAME` must exist, be a regular file, not a symlink, mode 600 and owned by the caller, else fail naming the item; source it; `exec` the command; never print a value; `AGENTMESH_KEYS_DIR` overrides the directory for self-tests only. With `--scan <dir>` the command is run, not replaced, and afterwards every regular file under `<dir>` is searched for each loaded value as a fixed string; a hit fails the run naming the file and the NAME, never the value, and the value reaches the matcher on a file descriptor, never as an argument.
  - Self-test `scripts/tests/with-keys.test.sh` in a temporary directory (one line per case and a count, 10 cases; in every case the value never appears in the script's output):
    1. A good file exports the variable to the command.
    2. A missing file fails naming the file.
    3. A file of mode 644 fails naming the file.
    4. A symlink fails naming the file.
    5. The name `../x` is refused.
    6. The name `a/b` is refused.
    7. The name `lower` is refused.
    8. A keys directory of mode 755 is refused.
    9. `--scan` passes on a clean directory.
    10. `--scan` fails, naming file and NAME, on a directory that holds the value.
  - `scripts/public-scan.sh` (security review of this plan, note 10): over every tracked file and every untracked, unignored file (`git ls-files` and `git ls-files --others --exclude-standard`), it fails naming the file and the line for: the OCID prefix (`ocid1` and a dot), the Oracle cloud host suffix, an OCI region identifier (two letters, a word and a digit joined by hyphens), a home directory path (the macOS and the Linux prefix), and, when `.local/test-adb.json` exists, the values of its keys `oci_region`, `compartment_name`, `adb_display_name` and `adb_db_name`, matched as whole words (fixed strings on a file descriptor; the file and line are printed, never the value). `oci_profile` is not compared, since it is often the CLI's default name, and a value shorter than 8 characters is skipped with a line naming its key, and so is a value equal to the repository directory's name or to the last element of the module path, so an ordinary word or the project's own name cannot fail the gate. The binding's ids in `.local/test-db.json` are covered by the first pattern. The script and its self-test hold the patterns and are the only exempt paths; a false positive is fixed by rewording the file. That is why this plan names the patterns in words. Run on the tree as this plan was revised, the five fixed patterns (the home directory path counts as two) matched only two lines of this plan, which now use the script instead.
  - Self-test `scripts/tests/public-scan.test.sh` in a temporary repository (one line per case and a count, 10 cases):
    1. A clean tree passes.
    2. A tracked file holding the OCID prefix fails, naming the file and the line.
    3. One holding the Oracle cloud host suffix fails the same way.
    4. One holding an OCI region identifier fails the same way.
    5. One holding a macOS home directory path fails the same way.
    6. One holding a Linux home directory path fails the same way.
    7. A value of a fixture `test-adb.json` in an untracked file fails without being printed.
    8. A fixture value equal to the temporary repository's own name, present in many files, is skipped with a line naming its key, and the run passes.
    9. A fixture value shorter than 8 characters, present in a file, is skipped with a line naming its key, and the run passes.
    10. An ignored file holding a pattern is not read, and the run passes.
- [ ] **Step 5: Write the `Makefile`.**
  - `lint`: `scripts/check-tools.sh`; `golangci-lint run --build-tags store,apitest ./...`; `vacuum lint -r api/vacuum-ruleset.yaml -n info api/openapi.yaml`; `shellcheck scripts/*.sh scripts/tests/*.sh`; `scripts/public-scan.sh`.
  - `generate`: `go generate ./internal/api/...`. `generate-check`: `generate`, then `git diff --exit-code -- internal/api/api.gen.go`.
  - `unit`: `go mod verify`; `go mod verify -modfile=tools.mod` (checked while planning: it reports `all modules verified`); `CGO_ENABLED=0 GOOS=linux go build ./...`; `go vet -tags store,apitest ./...`; `go test ./...` through gotestsum.
  - `vuln`: `go build -modfile=tools.mod -o bin/govulncheck golang.org/x/vuln/cmd/govulncheck` (a native build), then `GOOS=linux bin/govulncheck -tags store,apitest ./...` (the server is Linux-only, and the default run on macOS would analyze the darwin build and skip the tagged files). Checked while planning: this form works, and `GOOS=linux go tool ... govulncheck` does not, because it builds the tool itself for Linux (`exec format error`). `scripts-test`: every `scripts/tests/*.test.sh`.
  - `CHANGED`: the sorted union of `git diff --name-only $(git merge-base HEAD origin/main)`, `git diff --name-only HEAD` and `git ls-files --others --exclude-standard`; it may be overridden on the command line.
  - `selected`: one `$(filter ...)` line per selection-map row. This task adds the row `scripts/% Makefile` → `scripts-test`. Tasks 4, 14, 19 and 24 add the others. `selected-print` prints the suites `selected` would run and runs nothing.
  - `check`: `lint generate-check unit vuln selected`.
- [ ] **Step 6: Write `.golangci.yml`** (version 2 format): the default linters plus `errorlint`, `gosec`, `bodyclose`, `sqlclosecheck`, `rowserrcheck`, `noctx`, `misspell` (locale US), `revive`, and `depguard` denying `math/rand` and `math/rand/v2` outside `_test.go` files (tokens and passwords come from `crypto/rand` only); generated files excluded by their header. Write `.dockerignore`: `.git/`, `.local/`, `.superpowers/`, `.claude/`, `docs/`, `bin/`, `HANDOFF.md`.
- [ ] **Step 7: Verify:** `make check` passes; `bash scripts/tests/with-keys.test.sh` prints `10 run, 10 passed, 0 failed` and `bash scripts/tests/public-scan.test.sh` prints `10 run, 10 passed, 0 failed`; a non-test file importing `math/rand` fails `make lint`; `make generate-check` fails after `echo >> internal/api/api.gen.go` and passes again after `make generate`; `make selected-print CHANGED=scripts/with-keys.sh` prints `scripts-test`; `make selected-print CHANGED=README.md` prints nothing.
- [ ] **Step 8: Hand to the controller** for the reviews and the commit `feat: repository skeleton, generated API and the Done gate`.

### Task 3: The test ADB provisioning script (OCI)

**Database-touching:** yes (it creates the test database).

**Files:**
- Create: `scripts/provision-test-adb.sh`, `scripts/tests/provision-test-adb.test.sh`, `scripts/tests/fake-oci`, `scripts/tests/oci-shapes/`
- Create: `docs/test-databases.md`
- Machine-local, never committed: `.local/test-adb.json` (input), `.local/test-db.json` (output)

**Interfaces:**
- Consumes: `.local/test-adb.json` with the keys `oci_profile`, `oci_region`, `compartment_name`, `adb_display_name`, `adb_db_name`. The controller writes it: the first three from the values Eric recorded in `.local/ACCEPTED-RISKS.md`, and the two ADB names of its own choosing, shown to Eric with the `Approve:` request. The values appear nowhere else (the wallet's service names derive from the database name).
- Produces: `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW`, `~/.keys/AGENTMESH_TEST_ADB_WALLET_PW` (sourceable, 0600), `~/.keys/agentmesh-test-adb-wallet/` (0700, files 0600); `.local/test-db.json` key `oracle` with `tenancy_ocid`, `compartment_ocid`, `adb_ocid` (these three are the *binding*: the one database this checkout provisioned or adopted), `wallet_dir`, `connect`, and the wallet's provenance `wallet_adb_ocid` and `wallet_sha256`. Task 6 adds the account phase and more keys.
- The binding rule (GPT review of this plan, finding 2): a display name never selects a database to change. With a binding, the first cloud calls are the check that the profile resolves to `tenancy_ocid` and the read of the compartment by its stored id; nothing is found or created by name before both pass (GPT review, round 2, note 5). The script then reads the database by `adb_ocid` and, before any update, start, wallet generation or account phase, checks that the profile resolves to `tenancy_ocid`, that the database's compartment is `compartment_ocid` and that its display name and database name are the configured ones; a difference fails naming the item (never an id) and changes nothing. Without a binding, or when the bound database is gone, it creates one only if no database of that display name exists in the compartment; if one or more exist it stops, naming the display name and the count. `--adopt` binds to exactly one existing match and is refused for several. `--reset-admin-password` is the only path that changes the `ADMIN` password of a database that already exists. No Makefile target and no other script passes either flag, and each run with one needs its own `Approve:` line from Eric (Step 8).

- [ ] **Step 1: Take the command shapes from the installed CLI, offline.** For each subcommand the script will call (compartment list and create, the limits query, the database version list, ADB list, get, create, update, start and generate-wallet), record its flag names from `oci <command> --help` and the key names of its input from `--generate-full-command-json-input` into `scripts/tests/oci-shapes/` (one small file per subcommand, names only: the help prose carries example identifiers and is not copied; these calls contact nothing). `generate-wallet` takes `--generate-type` with the value `SINGLE` (seen in the installed CLI 3.97.1, offline), which the script uses so the wallet serves the one database. The list includes a call that tells the profile's tenancy; the script never reads the CLI's own configuration file, so if this step finds no such call, stop and report to the controller. The Always Free limit's name comes from the OCI documentation; if the real run reports it unknown, the script fails naming the limit.
- [ ] **Step 2: Write `scripts/tests/fake-oci`:** a bash stand-in for `oci`, put first on `PATH` by the self-test. It rejects any subcommand or flag that `oci-shapes/` does not list, naming it. It keeps its state (compartments, ADBs and their lifecycle states, the free-tier limit) in a directory given by `FAKE_OCI_STATE`, appends every invocation's arguments to `$FAKE_OCI_STATE/argv.log`, fails on a subcommand it does not know (naming it), fails once at the subcommand named in `FAKE_OCI_FAIL_AT`, and for `FAKE_OCI_FAIL_AFTER` lets the subcommand take effect and then exits nonzero (a create the service accepted while the caller died). Its ids have the form `fake_<kind>_<n>`, never the shape of a real OCID, so the fixtures pass `scripts/public-scan.sh`.
- [ ] **Step 3: Write the failing self-test `scripts/tests/provision-test-adb.test.sh`** (temporary `AGENTMESH_KEYS_DIR` and `AGENTMESH_LOCAL_DIR`; it prints one line per case and a count). Cases and assertions:
  1. First run: one `iam compartment create`, one `db autonomous-database create` with the free-tier flag and a version of 23 or later, one `generate-wallet`; both key files exist with mode 600 and the form `export NAME='...'`; the wallet directory has mode 700; `.local/test-db.json` has the seven `oracle` keys, the binding and the wallet's provenance among them.
  2. Second run: no `create`, `update` or `generate-wallet` call in `argv.log`; key files and wallet are byte-identical.
  3. A run that failed at `db autonomous-database create`: the next run creates exactly one ADB (the log holds one successful create) and completes.
  4. A run that failed at `generate-wallet`: the next run creates no ADB and writes the wallet.
  5. A reclaimed ADB (the bound id is terminated or unknown, no database of the display name exists, key files and wallet exist): one create; the admin password file, the wallet, its provenance and the binding are replaced.
  6. No free-tier quota: exit status not zero, the message names the Always Free ADB limit, no create call.
  7. The bound ADB exists while the admin password file is missing: without `--reset-admin-password` the run fails naming the file and the flag, with no `update`; with it, one `update` that sets a new password, a new key file, no create.
  8. Missing `.local/test-adb.json`, and one with `compartment_name` empty: each fails naming the file and the key, with no `oci` call.
  9. Overlapping runs: a second run started while the first holds the lock fails naming the lock directory and makes no `oci` call.
  10. Secrets: neither `argv.log` nor the script's output contains the value of either key file; after every case, a killed one included (`FAKE_OCI_FAIL_AT` at `generate-wallet`), no file made by the script exists outside the keys directory, and no input file or wallet zip is left in it.
  11. No binding and an unrelated database of the same display name: exit status not zero, the message names the display name and `--adopt`; `argv.log` holds no create, update, start or `generate-wallet`, and the account phase did not run.
  12. No binding and two databases of the same display name, with and without `--adopt`: refused naming the count; the same zero calls.
  13. A binding that does not hold: the bound id reports another compartment; it reports another database name; the profile resolves to another tenancy; the profile resolves to another tenancy in which no compartment of the configured name exists. Each is refused naming the item, with the same zero calls and no `iam compartment create`.
  14. `--adopt` with exactly one match: the binding is written and the run completes with no create and no `update`; with the admin password file missing it stops as in case 7.
  15. The window between a create and its binding (`FAKE_OCI_FAIL_AFTER` at the create): the next plain run finds one database of the name and no binding and stops as in case 11, creating no second one; with `--adopt` it completes, using the password file written before the create.
  16. A wallet that is not the bound database's (`wallet_adb_ocid` differs from the binding; `tnsnames.ora` changed since it was recorded): the script generates the wallet again from the bound id and records its provenance before the account phase, which never runs with the old one.
- [ ] **Step 4: Write `scripts/provision-test-adb.sh`.** Preconditions first: `oci`, `jq`, `openssl`, `unzip`; the five configuration keys; `~/.keys/` with mode 700; only the flags `--oci-only`, `--adopt` and `--reset-admin-password` (any other is refused by name). One run at a time (`mkdir` lock under `.local/`, removed by a trap). Then: the binding rule above, in its order (with a binding: tenancy, the compartment by its id, the database by its id; without one: the compartment found by name or created, then the search by display name), before anything else touches a database (a stopped bound database is started and waited for only after the rule passed); the quota check before a create; the admin password generated (24 characters of `[A-Za-z0-9]` with one of each class) and written to its key file under `umask 077` before the create; the newest database version of 23 or later; an Always Free, transaction-processing ADB with mTLS required; the binding written (a temporary file and `mv`) as soon as the create returns its id, before the wait for the database; the wallet generated for the bound id with `--generate-type SINGLE` and unpacked, then its provenance recorded: `wallet_adb_ocid`, and `wallet_sha256`, one SHA-256 over `cwallet.sso` and `tnsnames.ora`; `connect` is read from that `tnsnames.ora`, and its service name must be among the connection strings `get` returns for the bound id (if `get` returns none at the real run, stop and report). A wallet whose provenance does not hold is generated again, never used. Every password reaches `oci` only through a 0600 `--from-json file://` input; that input and the wallet zip are made with `mktemp` inside the keys directory, never under `/tmp`, and a trap deletes them, the zip also right after unpacking. It prints the names of what it created or kept and no id. `--oci-only` stops here; Task 6 adds the account phase.
- [ ] **Step 5: Run the self-test and the gate:** `bash scripts/tests/provision-test-adb.test.sh` prints `16 run, 16 passed, 0 failed`, and `make check` passes (the Done gate from Task 2 on; its `scripts-test` uses the fake `oci` and reaches no cloud service).
- [ ] **Step 6: Write `docs/test-databases.md`:** what the two test databases are, the provisioning command and what a second run, an overlapping run and a failed run do, where the secrets and the local configuration live (file names only), the binding rule and the two flags that need Eric's own approval, and the idle stop and reclaim of an Always Free ADB. Verify it is clean: `bash scripts/public-scan.sh` passes.
- [ ] **Step 7: Hand to the controller** for the two security reviews, the `oracle-db-admin` review and the commit `feat(scripts): test ADB provisioning`.
- [ ] **Step 8: GATE (Eric).** The controller shows Eric the self-test command and its result and asks for this line: `Approve: run scripts/provision-test-adb.sh (creates one compartment, one Always Free ADB and its test account in the tenancy named in .local/test-adb.json)`. Only after it: `bash scripts/provision-test-adb.sh --oci-only`. Expected: exit 0 and a summary naming the compartment, the ADB and the key files. That line covers creation only. If the run stops under the binding rule, the controller reports it to Eric and asks for a separate line before any flag is used: `Approve: run scripts/provision-test-adb.sh --adopt (binds this checkout to the existing database of the configured name)` or `Approve: run scripts/provision-test-adb.sh --reset-admin-password (sets a new ADMIN password on the bound test database)`. While an approval is pending, work continues under the ADB sync rule.

### Task 4: Store core, the session connector and the test-database harness

**Database-touching:** yes. First store task: built on Postgres if the ADB does not exist yet, done at Task 7.

**Files:**
- Create: `internal/store/store.go`, `internal/store/connector.go`, `internal/store/dialect/dialect.go`, `internal/store/pg/pg.go`, `internal/store/pg/scram.go`, `internal/store/ora/ora.go`, `internal/secret/secret.go`, `tools/pgscram/main.go`
- Create: `internal/store/storetest/config.go`, `runid.go`, `password.go`, `run.go`, `fixture.go`, `pgadmin.go`, `oraadmin.go`
- Create: `deploy/compose.yaml` (the `postgres` service), `scripts/dev-db.sh`, `scripts/tests/dev-db.test.sh`
- Test: `internal/secret/secret_test.go`, `internal/store/pg/scram_test.go`, `internal/store/connector_test.go`, `internal/store/storetest/runid_test.go`, `internal/store/storetest/password_test.go`, `internal/store/storetest/run_test.go`, `internal/store/storetest/pgadmin_test.go`, `internal/store/storetest/admin_store_test.go` (tag `store`), `internal/store/store_store_test.go` (tag `store`)
- Modify: `Makefile` (`store-test`, the store row of `selected`)

**Interfaces:**
- Produces, package `dialect`: `type Engine string` (`Postgres`, `Oracle`); `type Dialect interface { Engine() Engine; Placeholder(n int) string; Now() string; SessionSetup(owner string) string }` (Tasks 5 and 9 add methods).
- Produces, package `secret`: `type String struct{ ... }`; `func New(v string) String`; `func (String) Reveal() string`. `String`, `GoString`, `LogValue`, `MarshalJSON` and `MarshalText` all give `[redacted]`. Every password held in a struct is a `secret.String` (`store.Config`, `storetest.RunNames`, `config.Config`).
- Produces: `func pg.ScramVerifier(password string) (string, error)` (a SCRAM-SHA-256 verifier with 4096 iterations and a 16-byte salt from `crypto/rand`; PBKDF2 from the standard library's `crypto/pbkdf2`); `go run ./tools/pgscram NAME`, which reads the password from the environment variable NAME and prints only the verifier. Every Postgres role password of this plan, in the scripts and in `CreateRun`, is sent as a verifier, so a role statement that fails and is written to the server's log (`log_min_error_statement`) carries no password.
- Produces, package `store`:
  - `type Config struct { Engine dialect.Engine; Connect, User, WalletDir, Owner string; Password secret.String; MaxOpenConns, MaxIdleConns int; ConnMaxLifetime, ConnMaxIdleTime time.Duration }`
  - `func ValidOwner(name string) bool` (the pattern `^[a-z][a-z0-9_]{0,29}$`)
  - `func Open(ctx context.Context, cfg Config) (*DB, error)` (its initial ping runs under a 10 s connect deadline derived from `ctx`, so a stalled first dial fails, naming the store, instead of hanging; `TestOpen_StalledDialTimesOut` against a listener that accepts and never answers, GPT review of this plan, round 6); `func (*DB) SQL() *sql.DB`; `func (*DB) Dialect() dialect.Dialect`; `func (*DB) Close() error`
- Produces, package `storetest`:
  - `func Main(m *testing.M, opts Options)` with `Options{ExtraOwners int}`: one run per engine for the package, torn down at the end; on every selected engine it calls `Admin.CheckIdentity` before `CreateRun` and creates nothing when the check fails; `ExtraOwners` above 99 is refused
  - `func EachEngine(t *testing.T, fn func(t *testing.T, env *Env))`
  - `type Env struct { Engine dialect.Engine; DB *store.DB; Owner *sql.DB; Config store.Config; RunID, OwnerName, RuntimeUser, RuntimeRole string }`; `func (*Env) Unique(prefix string) string`; `func (*Env) SecondPool(t *testing.T) *store.DB`; `func (*Env) Admin() Admin`; `type ExtraOwner struct { Name string; Owner *sql.DB; Config store.Config }`; `func (*Env) ExtraOwner(t *testing.T, i int) ExtraOwner` (`i` from 1 to `Options.ExtraOwners`, any other value fails the test; `Owner` is logged in as that extra owner, and `Config` is the run's runtime user with that owner as its `Owner`)
  - `type Admin interface { CreateRun(ctx, names RunNames) error; DropRun(ctx, names RunNames) error; KillSessions(ctx, user string) error; CheckIdentity(ctx) error }` (`RunNames` holds the owner, runtime user and role names, the extra owners' names and each user's password as a `secret.String`; `DropRun` skips a name left empty, so it can finish a partial run). `CheckIdentity` proves, before anything is created, dropped or killed, that the connection is to the test database. On Postgres the configured `host` must parse as a loopback IP literal, checked before dialing, and `current_database()` must equal the configured `database`. On Oracle it returns an error naming Task 6 and dials nothing, until Task 6 wires it to `storetest.CheckTarget`: the Oracle harness creates nothing before the target check exists. An `Admin` works on one pinned `*sql.Conn` of its own and never on a pool (GPT review of the pre-flight commit, blocking): `CheckIdentity` takes that connection and runs its queries on it, and `CreateRun`, `DropRun`, `KillSessions` and Task 8's `ListRunNames` run on that connection alone, so no statement that creates, drops or kills reaches a session whose identity was not checked. Before a passed `CheckIdentity` they return `var ErrNotChecked error` and send nothing. When the pinned session is lost (class `LostConnection`, or `sql.ErrConnDone`) the call in hand returns the error and is not sent again; the admin is unchecked from then on, and only its next `CheckIdentity` takes a new session, on which the identity queries are the first statements. The harness teardown and `Reset` call `CheckIdentity` first, so a session that idled out during a long package run costs one more check and not a failed teardown. The rule covers the logins that can create or drop users: `am_test_admin` on both engines and, in Task 6, `ADMIN`. The run's own users (the owner's `*sql.DB`, the runtime pool) are outside it: they can create no user. `Env.Admin()` is the harness's one admin, whose calls run one at a time; `func (*Env) NewAdmin(t *testing.T) Admin` gives a test a second admin with a pinned connection of its own, unchecked until its `CheckIdentity`.
  - `func NewRunID(now time.Time) string`; `func NewPassword() (secret.String, error)`; `func ParseRunName(name string) (runID, suffix string, created time.Time, ok bool)`
- Produces: `.local/test-db.json` key `postgres` (`host`, `port`, `database`, `admin_user`); `~/.keys/AGENTMESH_TEST_PG_PW`; `make store-test`.

- [ ] **Step 1: Write the failing unit tests.**
  - `TestValidOwner`: accepts `a`, `agentmesh_owner` and a 30-byte name; refuses the empty name, `A`, `1a`, `a-b`, `a b`, `a"b`, `a;b`, `a,b` and a 31-byte name.
  - `TestOpen_RefusesBadOwner`: `Open` with `Owner: "a\"; drop"` returns an error naming `db_owner` and dials nothing.
  - `TestNewPassword`: 10000 results are each 24 bytes of `[A-Za-z0-9]` holding an upper-case letter, a lower-case letter and a digit, and no two are equal.
  - `TestRunID`: `ParseRunName("amtest_"+NewRunID(t0)+"_o")` returns the same second and the suffix `o`; the id matches `^r[0-9a-z]{11}$`; `ParseRunName` refuses `amtest_admin`, `AMTEST_R...` before lowercasing, a 6-byte suffix and a name with another prefix. It accepts the suffixes `u`, `g`, `a1o` and `a99o`, and refuses `a0o`, `a01o` (a leading zero), `a100o`, `ao` and `x`.
  - `TestSecret_Masked`: a struct holding `secret.New("SENTINEL-pw-7f3a")` printed with `%v`, `%+v`, `%#v` and `%s`, logged through `slog` (text and JSON handlers) and passed to `json.Marshal` never shows the sentinel; `Reveal` returns it.
  - `TestScramVerifier_Form`: the result matches `^SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$`, two calls differ (the salt), and neither holds the password. That a login works with it is proved by every store test (the run's users log in with passwords set this way).
  - `TestOpen_StalledDialTimesOut` (`connector_test.go`, a test inside package `store`, so it can shorten the connect deadline to 200 ms through an unexported variable): against a local listener that accepts and never answers, `Open` returns within 2 seconds, for each engine's connector, an error that names the store and holds no connect string.
  - `TestPgAdmin_RefusesNonLoopbackHost` (`pgadmin_test.go`, no database): with the configured `host` set to `192.0.2.10`, `localhost` or the empty string, `CheckIdentity` returns an error naming `host` before it dials; `127.0.0.1` and `::1` pass this check. (On Postgres "host" in the design's target check means this: `inet_server_addr()` is the container's own address and proves nothing.)
  - `TestRun_ChecksIdentityBeforeCreate` (`run_test.go`, a fake `Admin` that records its calls): when `CheckIdentity` fails, the run setup returns that error and `CreateRun` was never called; when it passes, `CreateRun` follows it.
  - `TestOraAdmin_CheckIdentity` (`run_test.go`): the Oracle admin's `CheckIdentity` returns an error naming Task 6 and its dialer was never called. Task 6 replaces this test's body when it wires `CheckTarget`.
  - `TestAdmin_PinnedConnection` (`run_test.go`; the Postgres admin over a recording `driver.Connector` that numbers its sessions): before `CheckIdentity`, each of `CreateRun`, `DropRun` and `KillSessions` returns `ErrNotChecked` and no session saw a statement; after it, every statement of `CreateRun` went to session 1; when the connector breaks session 1 after the check, `CreateRun` returns an error, session 2, if it was dialed at all, saw no statement, and the admin answers `ErrNotChecked` until a new `CheckIdentity`, whose identity queries are the first statements session 2 sees.
  - `TestDropRun_DoneCodes` (`run_test.go`, constructed driver errors): the codes that count as "already gone" are exactly ORA-01918, ORA-01919 and ORA-00030 on Oracle and 3F000 and 42704 on Postgres; any other code fails the drop.
- [ ] **Step 2: Write `scripts/dev-db.sh` and `deploy/compose.yaml`.** The compose project is `agentmesh-dev`; the `postgres` service uses the official Postgres 18 image pinned by digest, published on 127.0.0.1:55433 only, with a health check and a named volume. Its superuser password is generated into `~/.keys/AGENTMESH_DEV_PG_SUPER_PW` if the file is missing and reaches the container as a compose secret read through `POSTGRES_PASSWORD_FILE`; `compose.yaml` holds no password literal and never sets `POSTGRES_HOST_AUTH_METHOD` (no `trust`). The script runs every `docker compose` call through `scripts/with-keys.sh`. `scripts/dev-db.sh up` starts the service, waits for health, and then, idempotently and from inside the container over its local socket, creates the database `agentmesh_test` and the role `am_test_admin` (login, `CREATEROLE`, `CREATE` on the database, member of `pg_signal_backend`; not a superuser), and on every run sets `ALTER ROLE am_test_admin SET createrole_self_grant = 'set, inherit'`. Since Postgres 16 a `CREATEROLE` role gets only the admin option on the roles it creates, so without that setting it can neither create a run's schema ("must be able to SET ROLE") nor drop it; with it, each role it creates is granted to it with `SET` and `INHERIT` (`oracle-db-admin` round 5, blocking 1; probed while planning on 18.6: create role, create schema with that owner, drop schema cascade, drop owned and drop role all succeed with the setting, and the create schema fails without it). One setting in one place was chosen over a grant in `CreateRun` and another in `Reset`. It generates `~/.keys/AGENTMESH_TEST_PG_PW` if the file is missing and sets the role's password on every run from the verifier `tools/pgscram` prints; the statement goes to `psql` on standard input, and neither the password nor the verifier is a command argument. It writes the `postgres` key of `.local/test-db.json`. Self-test `scripts/tests/dev-db.test.sh` (7 cases): a second `up` exits 0 and leaves the key files unchanged; after `docker compose stop`, `up` brings it back; two `up` at once both exit 0; a TCP login as `postgres` with no password and with a wrong one fails; a TCP login as `am_test_admin` with the key's password succeeds, and in that session `SHOW createrole_self_grant` is `set, inherit` and the sequence create role, create schema with that owner, drop schema cascade, drop owned, drop role succeeds; `compose.yaml` holds neither `POSTGRES_PASSWORD:` nor `POSTGRES_HOST_AUTH_METHOD`; the `postgres` container's log, written to `.local/test-out/dev-db/`, passes `with-keys.sh --scan` for both keys.
- [ ] **Step 3: Write the harness.** `storetest` reads `.local/test-db.json` (found by walking up to `.local/`) and the passwords from the environment variables `AGENTMESH_TEST_PG_PW` and `AGENTMESH_TEST_ADB_PW`. `AGENTMESH_TEST_ENGINES` selects engines (default `postgres,oracle`); a selected engine with a missing key or variable fails the package naming it, and is never skipped. `CreateRun` makes, as the test admin, the owner user (on Postgres a login role and a schema of the same name), the runtime role and then the runtime user holding the role, in that order, so the role is granted before the runtime pool opens its first connection. With `Options{ExtraOwners: n}` it also makes n more owner users (suffixes `a1o` to `a<n>o`; on Postgres each is a login role with a schema of its own name, like the owner), each empty, which `Env.ExtraOwner` hands to the tests that apply a schema of their own. On Oracle every owner, the run's and each extra one, is created with `DEFAULT TABLESPACE DATA QUOTA UNLIMITED ON DATA` in its `CREATE USER` statement; the runtime user owns nothing and gets no quota. A quota is not a privilege: by the list of system privileges in the SQL Language Reference (`GRANT`), `CREATE USER` lets the creator assign quotas and set the default tablespace, so the account needs, and holds, no `ALTER USER`, which could change any user's password, `ADMIN`'s included (`oracle-db-admin`, review of the pre-flight commit, blocking). Passwords come from one generator, `storetest.NewPassword`: 24 characters of `[A-Za-z0-9]` from `crypto/rand`, always with at least one upper-case letter, one lower-case letter and one digit, as the `ADMIN` password has, because the ADB's password rules are expected to ask for all three and a random draw lacks a digit about once in 70 (`oracle-db-admin` round 5, blocking 2). On Oracle the statement always quotes it, `IDENTIFIED BY "<pw>"`, since an unquoted password may not begin with a digit. On Postgres the harness's precondition check reads `createrole_self_grant` in its admin session and fails naming `scripts/dev-db.sh up` when it is not `set, inherit`. On Postgres the statement carries the verifier, on Oracle the password itself, and on neither engine is a statement carrying one logged or put in an error. The fixture (`fixture.go`, a statement list per engine, run as the owner) creates `probe_parent(id, name)` and `probe(id, name unique, n, flag, at, parent_id references probe_parent)` with the plan's type mapping and grants `SELECT, INSERT, UPDATE, DELETE` on both to the role (on Postgres also `USAGE` on the schema). `Env.DB` is opened with `store.Open` as the runtime user, with a pool cap of 4 (Task 7 lowers it if two suites at once pass the ADB's session limit). `DropRun` is written complete in this task, for both engines, because Task 6's acceptance step is its first caller on the ADB. Oracle: kill each named user's sessions as `'sid,serial#,@inst_id'` from `GV$SESSION` (the ADB is RAC), then `DROP USER ... CASCADE` for the owner, every extra owner and the runtime user, retrying ORA-01940 up to 10 times one second apart, then `DROP ROLE`. Postgres: `pg_terminate_backend` for the run's roles, then `DROP SCHEMA ... CASCADE` and `DROP OWNED BY` for the owner and for every extra owner (each has a schema of its own), then `DROP ROLE` for each login and for the runtime role. "Already gone" counts as done by these codes and no other: ORA-01918 (no such user), ORA-01919 (no such role) and ORA-00030 (the session ended between the read and the kill); 3F000 (no such schema) and 42704 (no such role). Any other code fails the drop. It is the one drop path: the harness teardown, Task 6's `adbsetup` and Task 8's `Reset` all call it, and none copies it.
- [ ] **Step 4: Write the failing store tests** (`store_store_test.go`, each inside `EachEngine`).
  - `TestConnector_ResolvesOwnerTables`: with `MaxOpenConns: 4` and `ConnMaxLifetime: time.Millisecond`, 12 sequential `SELECT count(*) FROM probe` (unqualified) all succeed, so every new connection got the session setting.
  - `TestConnector_CurrentSchema`: the session's current schema is exactly the owner (Postgres `SHOW search_path` is the quoted owner alone, so `public` is not searched; Oracle `SYS_CONTEXT('USERENV','CURRENT_SCHEMA')` is the owner in upper case).
  - `TestRuntimeUser_NoDDL`: `CREATE TABLE t (c int)` as the runtime user fails.
  - `TestPool_Limits`: `SQL().Stats().MaxOpenConnections` equals the configured cap; a zero cap in `Config` is refused by `Open`.
  - `TestTimeRoundTrip`: a row inserted with `at = Dialect.Now()` reads back as a `time.Time` in UTC, equal to the millisecond with the database's own rendering of the column.
  - `TestNoSecretInOutput`: `Open` with the password `SENTINEL-pw-7f3a` and a wrong user fails, and neither the error text nor the captured log holds the sentinel or the connect string.
  - `TestCreateRun_NoSecretOnFailure`: `CreateRun` with the injected password `SENTINEL-pw-7f3a` for names that already exist fails on both engines, and neither the error text nor the captured log holds the sentinel or the statement.
  - `TestAdmin_LostSessionFailsClosed` (in `storetest/admin_store_test.go`, inside package `storetest`, so that its helper stays unexported): after the first admin's `CheckIdentity`, a second admin (`Env.NewAdmin`) kills the first one's pinned session. The helper that does it lives in that `_test.go` file, takes the `Admin` whose pinned session is to end and can kill no other session; `storetest` exports nothing that kills a session by its id. Then the first admin's `CreateRun` of fresh names returns an error, none of those names exists afterwards (read by the second admin), and after a new `CheckIdentity` the same `CreateRun` succeeds. So no DDL reaches a session that was not checked.
- [ ] **Step 5: Implement `store.Open`.** One mechanism for both engines: a `driver.Connector` wrapper whose `Connect` runs `Dialect.SessionSetup(owner)` on every new connection (`SET search_path TO "<owner>"`; `ALTER SESSION SET CURRENT_SCHEMA = "<OWNER>"`). The inner connectors are `stdlib.GetConnector(pgx.ConnConfig)` and `go_ora.NewConnector(connString)` (both exist: pgx v5.13.0, go-ora v2.9.0; if go-ora's connector does not work against the ADB, Task 7 switches the wrapper to `driver.Driver.Open`, as the design allows). `Open` refuses an owner outside the pattern, sets the pool cap, the idle cap, and the lifetime and idle limits, and pings.
- [ ] **Step 6: Add `make store-test`:** `scripts/dev-db.sh up`, then `scripts/with-keys.sh AGENTMESH_TEST_PG_PW AGENTMESH_TEST_ADB_PW -- go test -tags store -p 1 $(STORE_PKGS)` through gotestsum, where the variable `STORE_PKGS` defaults to `./internal/store/... ./tools/...` (one recipe; Task 14's `store-test-tokens` is the same recipe with another package list). With `AGENTMESH_TEST_ENGINES=postgres` the ADB key is not loaded. The run goes through `with-keys.sh --scan .local/test-out`, so it fails if any test artifact holds the real value of a loaded key; the target also fails if any file there holds the sentinel `SENTINEL-pw-7f3a` (the design's check of test artifacts). Add the row to `selected`: `internal/store/% internal/secret/% tools/dbreset/% tools/adbsetup/% tools/pgscram/% deploy/compose.yaml scripts/dev-db.sh go.mod go.sum` → `store-test` (both engines).
- [ ] **Step 7: Run:** `make store-test` (Postgres only while the ADB does not exist) and `make check`. Expected: all pass; `.local/test-out/store.json` exists and the terminal shows only the summary.
- [ ] **Step 8: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): session connector, pool and the test-database harness`.

### Task 5: The dialect seam and error classification

**Database-touching:** yes. Built on Postgres if the ADB does not exist yet, done at Task 7.

**Files:**
- Modify: `internal/store/dialect/dialect.go`, `internal/store/store.go`, `internal/store/connector.go` (only if `TestPool_DiscardsDeadConnection` shows the need), `internal/store/pg/pg.go`, `internal/store/ora/ora.go` (each engine's dialect type and its Task 4 methods move to `dialect.go`; `pg.go` and `ora.go` keep only the engine wiring: the inner connector and the connection settings)
- Create: `internal/store/pg/dialect.go`, `internal/store/pg/classify.go`, `internal/store/ora/dialect.go`, `internal/store/ora/classify.go`
- Test: `internal/store/pg/classify_test.go`, `internal/store/pg/dialect_test.go`, `internal/store/ora/classify_test.go`, `internal/store/dialect_store_test.go` (tag `store`)

**Interfaces:**
- Produces, added to `dialect.Dialect`:
  - `Bool(b bool) any` (`true`; `1`)
  - `NowPlusMillis(placeholder string) string` (the database clock plus a bound number of milliseconds: `(SELECT clock_timestamp()) + $n::double precision * interval '1 millisecond'`; `SYS_EXTRACT_UTC(SYSTIMESTAMP) + NUMTODSINTERVAL(:n / 1000, 'SECOND')`). The lease (Task 10) and token expiry (Task 14) use it.
  - `ForUpdate(wait time.Duration) (setup, suffix, reset string, err error)` (Postgres: `SET LOCAL lock_timeout = '<ms>ms'`, ` FOR UPDATE`, and `SET LOCAL lock_timeout = DEFAULT` to run once the lock is held; Oracle: no setup, ` FOR UPDATE WAIT <whole seconds, at least 1>` and no reset). The reset matters: Oracle's `WAIT n` covers one statement, while a Postgres `SET LOCAL` would otherwise last to the end of the transaction and time out later row waits that Oracle lets wait. A `wait` of zero or less returns `var dialect.ErrBadWait error` and no SQL: on Postgres `lock_timeout = '0ms'` means wait forever, while Oracle would round it up to `WAIT 1`, so one call would behave in two ways (`oracle-db-admin`, review of the pre-flight commit, note 6). A wait under a second is one second on Oracle, so a test of such a wait asserts the class and not the time.
  - `Upsert(table string, keyCols, setCols []string) string` (`INSERT ... ON CONFLICT (...) DO UPDATE`; `MERGE INTO ... USING dual`), always executed through `func store.ExecUpsert(ctx context.Context, q dialect.Execer, d dialect.Dialect, stmt string, args ...any) (sql.Result, error)`: two Oracle sessions merging one new key can leave the second with ORA-00001, so `ExecUpsert` runs the statement once more on `UniqueViolation` (the second try finds the row). Postgres needs no second try and never gets one.
  - `Limit(placeholder string) string` (` LIMIT $n`; ` FETCH FIRST :n ROWS ONLY`)
  - `KeysetAfter(c1, c2, p1, p2 string) string` (`c1 >= p1 AND (c1 > p1 OR c2 > p2)`, issue #2: no row-value comparison)
  - `InsertReturningID(ctx context.Context, q Execer, insert string, args ...any) (int64, error)` (`RETURNING id` scanned; `RETURNING id INTO` with an out bind)
  - `Classify(err error) Class`
- Produces, package `dialect`: `type Queryer interface { QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error); QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row }` and `type Execer interface { Queryer; ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) }` (`*sql.DB`, `*sql.Tx` and `*sql.Conn` satisfy both).
- Produces, package `dialect`: `type Class int` with `Other, UniqueViolation, LockTimeout, Serialization, Deadlock, LostConnection, Constraint, SessionLimit, Privilege, TxAborted`.
- Produces: `func (*DB) InTx(ctx context.Context, fn func(tx *sql.Tx) error) error`; `var ErrCommitUnknown error`; `func (*DB) Class(err error) dialect.Class`.

The codes, which the unit tests assert one by one:

| Class | Oracle | Postgres |
|---|---|---|
| `UniqueViolation` | ORA-00001 | 23505 |
| `LockTimeout` | ORA-30006, ORA-00054 | 55P03 |
| `Serialization` | ORA-08177 | 40001 |
| `Deadlock` | ORA-00060 | 40P01 |
| `LostConnection` | ORA-00028 (the first error after a kill), ORA-01012, ORA-03113, ORA-03114, ORA-12537, go-ora network errors, `driver.ErrBadConn`, `io.EOF`, a `net.Error` | SQLSTATE class 08, 57P01, the same Go errors |
| `Constraint` | ORA-01400, ORA-02291, ORA-02292, ORA-12899, ORA-02290 | 23502, 23503, 23514, 22001 |
| `SessionLimit` | ORA-00018, ORA-12516, ORA-12520, ORA-02391 | 53300 |
| `Privilege` | ORA-01031, ORA-00942 | 42501 |
| `TxAborted` | none | 25P02 |

- [ ] **Step 1: Write the failing unit tests** `TestClassify_Codes` in each engine package: a table of constructed driver errors (`network.NewOracleError(code)`, `&pgconn.PgError{Code: ...}`), one row per code above, wrapped once with `fmt.Errorf("%w")`; plus `driver.ErrBadConn`, `io.EOF` and `nil` (→ `Other`). The `SessionLimit` rows run as the named subtest `TestClassify_Codes/session_limit`: it is that class's only proof (see "Engine skips"), so it has a name a reviewer can find, and no separate test repeats those rows. `TestForUpdate_RefusesNonPositiveWait` (unit, both dialects): 0 and -1 second return `ErrBadWait` and three empty strings; 300 ms gives `WAIT 1` on Oracle and `'300ms'` on Postgres.
- [ ] **Step 2: Write the failing store tests** on the fixture tables, each inside `EachEngine`.
  - `TestClassify_Unique`, `_NotNull`, `_ForeignKeyParent`, `_ForeignKeyChild`, `_TooLong` (64 bytes into `probe.name`), `_Privilege` (DDL as the runtime user): each real error has the expected class.
  - `TestClassify_LockTimeout`: transaction A locks a `probe` row; transaction B, using `ForUpdate(time.Second)`, gets `LockTimeout` in under 4 seconds; on Postgres B's next statement is `TxAborted`.
  - `TestClassify_Deadlock`: two transactions update two rows in opposite order with plain `UPDATE`; exactly one gets `Deadlock` within 15 seconds.
  - `TestClassify_Serialization`: two serializable transactions update one row; the second to write gets `Serialization`.
  - `TestClassify_LostConnection`: the admin kills the runtime session mid-transaction (`Admin.KillSessions`); the next statement is `LostConnection`. A code the kill returns that the table lacks is added to the table, to the unit test and to the task report.
  - `TestUpsert`: the same key written twice leaves one row with the second values; two pools upserting one new key at once through `ExecUpsert`, 20 times with fresh keys, leave one row each time and no error on either engine.
  - `TestNowPlus`: one statement selecting `Now()` and `NowPlusMillis` with 1500 returns two times between 1500 and 1510 ms apart on both engines (the two clock readings are separate); `TestNow_Form` (unit): the Postgres dialect's `Now()` is the scalar-subquery form.
  - `TestForUpdate_TimeoutEndsWithTheLock`: in one transaction, after a row is locked with `ForUpdate(time.Second)` and the reset has run, a plain `UPDATE` of another row that a second session holds still waits after 2.5 seconds on both engines, and completes when that session commits.
  - `TestPool_DiscardsDeadConnection`: with a pool capped at one connection, after `Admin.KillSessions` at most one statement fails, with class `LostConnection`, and the next succeeds on a new session, on both engines (a driver that notices the dead connection by itself may fail none).
  - `TestKeysetPaging`: 25 `probe` rows, of which 10 share one `n`, paged by `(n, id)` with `Limit` 7 return every row once, in order (go-ora's handling of the reused placeholder is confirmed here, issue #2).
  - `TestInsertReturningID`: two inserts return distinct ids equal to the stored ones; `TestBool`: `flag` round-trips `true` and `false`.
  - `TestInTx_RetriesDeadlock` (the loser of the deadlock above is retried and commits; `fn` ran twice; the other session is never left blocked and commits within 5 seconds); `TestInTx_LockTimeoutNotRetried` (`fn` ran once); `TestInTx_CommitUnknown` (the session is killed between `fn` returning and the commit: the error is `ErrCommitUnknown`, `fn` ran once).
- [ ] **Step 3: Implement** the dialects, the classifiers, `ExecUpsert` and `InTx`. A dead connection must leave the pool: `database/sql` drops one only on `driver.ErrBadConn` or when the connection reports itself invalid, so run `TestPool_DiscardsDeadConnection` first, and if an engine's driver hands back the killed session, make the connector's connection (Task 4) implement `driver.Validator` and `driver.SessionResetter` and report itself bad after an error of class `LostConnection`. `InTx`: at most 3 attempts; a failed attempt is rolled back explicitly before the next begins (ORA-00060 undoes only the victim's statement and its locks stay until the rollback), each attempt in a fresh transaction, for `Serialization`, `Deadlock` and a `LostConnection` raised before the commit is sent; a failure of the commit itself is never retried and returns `ErrCommitUnknown` (the design: retried only behind an idempotency receipt, which is part 2).
- [ ] **Step 4: Run:** `make store-test` and `make check`. Expected: all pass on every selected engine.
- [ ] **Step 5: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): dialect seam and error classification`.

### Task 6: The ADB test account, its acceptance step, and test preflight

**Database-touching:** yes.

**Files:**
- Create: `tools/adbsetup/main.go`, `tools/adbsetup/setup.go`, `tools/adbsetup/setup_test.go`, `internal/store/storetest/oratarget.go`, `internal/store/storetest/oratarget_test.go` (no tag)
- Create: `scripts/test-preflight.sh`, `scripts/tests/test-preflight.test.sh`
- Modify: `scripts/provision-test-adb.sh` (the account phase), `scripts/tests/provision-test-adb.test.sh`, `Makefile` (`preflight`; `store-test` runs it first), `docs/test-databases.md`, `internal/store/storetest/oraadmin.go` (`CheckIdentity` becomes `CheckTarget`), `internal/store/storetest/run_test.go` (`TestOraAdmin_CheckIdentity`)

**Interfaces:**
- Consumes: Task 3's key files and `.local/test-db.json`; `store.Open`; `storetest.Admin` for Oracle.
- Produces: the database account `am_test_admin` and `~/.keys/AGENTMESH_TEST_ADB_PW`; in `.local/test-db.json` under `oracle`: `admin_user`, `session_limit`, `identity_attr`, `identity_value`, `reset_as_admin` (boolean), `cloud_identity_checked` (boolean), `hnsw_needs_vector_memory` (boolean), `connector` (`connector` or `driver-open`).
- Produces, package `storetest` (`oratarget.go`): `type OracleTarget struct { AdbOCID, WalletAdbOCID, WalletSHA256, WalletDir, Connect, DBName, IdentityAttr, IdentityValue string }` (the `oracle` keys of `.local/test-db.json`, but for `DBName`, which is `adb_db_name` of `.local/test-adb.json`: only `adbsetup` fills it, and it is read only while `IdentityAttr` is empty, on the account's first run; with both empty the target is refused); `type Dialer func(ctx context.Context, connect string) (*sql.DB, error)`; `type TargetCheck struct { Conn *sql.Conn; Close func() error; IdentityAttr, IdentityValue string; CloudIDChecked bool }`; `func CheckTarget(ctx context.Context, t OracleTarget, connect string, dial Dialer) (TargetCheck, error)`. `connect` is the string the caller is about to dial and is refused unless it equals `t.Connect`. `dial` is called at most once, and only after every check that needs no connection has passed. `CheckTarget` caps the dialed pool at one connection, takes one `*sql.Conn` from it and runs the identity queries on that connection as its first statements. On success `Conn` is that pinned session, and the caller sends every privileged statement on it and on nothing else; the pool itself is never handed out, and `Close` closes both. On a refusal whatever was opened is closed and nothing is returned. A lost `Conn` is never replaced in place: the caller fails the call in hand and comes back through a whole new `CheckTarget`, its checks before dialing included (GPT review of the pre-flight commit, blocking: a pool could hand privileged DDL to a session whose identity was never queried). Nothing dials again under a pinned connection: `database/sql` never redials inside a `*sql.Conn`, and go-ora from v2.7.0 on refuses its `FAILOVER` option and has no reconnect inside a driver connection (read in v2.9.0: `configurations/connect_config.go` answers `FAILOVER` with an error, and `restore` in `connection.go` is commented out; `oracle-db-admin`, second review of the pre-flight commit). So `go.mod` requires go-ora v2.7.0 or newer and is never lowered below it, and `TestAdmin_LostSessionFailsClosed` stays as the proof on a real session. The caller's `Dialer` holds the user and the password, which `CheckTarget` never sees. The test's fake is a `Dialer` over a recording `driver.Connector`.
- Produces: `scripts/test-preflight.sh`; `make preflight`.

- [ ] **Step 1: Write the failing unit tests** in `setup_test.go` (no database).
  - `TestGrantStatements`: the statement list equals the golden list built from the design, plus one addition of this plan, marked below: `CREATE USER` and `DROP USER`; `CREATE SESSION`, `CREATE TABLE`, `CREATE SEQUENCE`, `CREATE PROCEDURE` and the role `CTXAPP`, each with admin option; create and drop roles; read `GV$SESSION`; `SELECT` on `V_$PDBS` (the addition, not in the design's list: so `CheckTarget` can read the cloud id as `am_test_admin` and not only as `ADMIN`); kill sessions. No statement carries a password. The test also asserts three absences: no `ALTER USER`, no `UNLIMITED TABLESPACE` and no quota statement. The design's `QUOTA UNLIMITED ON DATA` "with admin option" is read as a quota given in each owner's `CREATE USER` (Task 4), since a quota is not a privilege and cannot be granted (gap 21).
  - `TestAccountStatement_NeverLogged`: with the password `SENTINEL-pw-7f3a`, a failed `CREATE USER` returns an error and log output without the sentinel.
  - `TestIdentityAttr`: given candidate `SYS_CONTEXT('USERENV', ...)` values for `CON_NAME`, `DB_UNIQUE_NAME` and `DB_NAME`, the first whose value equals `adb_db_name` or ends with `_` and it (case ignored) is chosen; a value that merely contains the name (`<name>2`, `x<name>`) is not; none is an error naming the three attributes.
  - `TestCheckTarget` (in `oratarget_test.go`; a fake dialer and a fake connection that record every call). Before dialing: no binding; a `wallet_adb_ocid` other than `adb_ocid`; a `tnsnames.ora` or `cwallet.sso` changed since `wallet_sha256` was recorded; a `connect` other than the recorded one. Each is refused and the dialer was never called, so no credential was offered. After connecting: a cloud id told by SQL that differs from `adb_ocid`; a recorded `identity_value` that differs. Each is refused and the connection saw only the identity queries: no `CREATE`, `ALTER`, `GRANT`, `DROP` or kill. The same-name case of the review (GPT, round 2, finding 2): the SQL cloud id unavailable, the identity attribute matching by name, the wallet's provenance not holding: refused before dialing, zero statements. With the cloud id unavailable and the provenance holding, it passes. The pinned session (GPT review of the pre-flight commit): the fake connector numbers its sessions. After a passing check, every statement the caller sends through `Conn` reaches session 1. When the fake breaks session 1 before the caller's first `CREATE USER`, that statement fails; session 2 was never dialed, or, if the pool dialed it, saw no statement; and only a new `CheckTarget`, whose identity queries come first on its new session, makes a further statement possible.
  - `TestLeftoverNames`: of `amtest_r0000000aaaa_o`, `amtest_zz`, `am_test_admin` and `AMTEST_X`, only the first (a name `ParseRunName` accepts) is listed for dropping.
  - `TestOraAdmin_CheckIdentity` (`run_test.go`, replacing Task 4's body): with no binding in the configuration, the Oracle admin's `CheckIdentity` returns `CheckTarget`'s refusal and its dialer was never called. The same with the binding present, the wallet's provenance holding and `identity_attr` empty, as it is before the account phase has run: refused, the dialer never called, because the harness and `dbreset` never take the first-run path that matches by name (only `adbsetup` passes `DBName`). And `TestOraAdmin_OnlyCheckTargetDials`: given a dialer that counts, `CheckIdentity`, `CreateRun`, `KillSessions` and `DropRun` in a row dial once, inside `CheckTarget`, and every statement went over the connection it returned.
- [ ] **Step 2: Implement `tools/adbsetup`.** It reads both passwords from the environment and connects as `ADMIN` with the mTLS wallet through go-ora, checking its target with `storetest.CheckTarget` on both sides of the dial; that is the one function `adbsetup`, `dbreset` and the store harness's Oracle admin all use. As `ADMIN` and as `am_test_admin` alike, every statement that creates, alters, grants, drops or kills goes over the pinned connection of that login's own `CheckTarget`, and over no other. Before dialing, so that no credential is offered to another database: the binding of Task 3 exists, `wallet_adb_ocid` equals `adb_ocid`, the wallet's digest equals `wallet_sha256`, and the connect string is the recorded `connect` (no flag or variable replaces it). After connecting and before any other statement: where the database tells its own cloud id to SQL, that id equals the bound `adb_ocid`; and the identity attribute matches as `TestIdentityAttr` says on the first run and equals the recorded `identity_value` afterwards. A database name never suffices by itself: the connection is tied to the bound id by the wallet generated from that id, and by the cloud id where SQL has it. A provenance that does not hold is repaired by running the provisioning script, which generates the wallet again. (The cloud id comes from `V$PDBS.CLOUD_IDENTITY`, a JSON value read with `JSON_VALUE(cloud_identity, '$.DATABASE_OCID')`; `oracle-db-admin` confirmed the source in round 5. The acceptance step still reports whether it is readable on this database, as `ADMIN` and as `am_test_admin`, and `cloud_identity_checked` records whether `am_test_admin` can read it. Whether `ADMIN` may grant `SELECT` on `V_$PDBS` on an ADB is not verified: a refused grant does not fail the account phase; it is reported, `cloud_identity_checked` is false, and `CheckTarget` as `am_test_admin` then rests on the wallet's provenance.) It then creates the account if absent, its password quoted (`IDENTIFIED BY "<pw>"`) like every other in this plan (changing it only with `--set-password`, which the script passes when it has just generated the key file), issues the grants (re-issuing is harmless), reads the session limit, and runs the acceptance step as `am_test_admin`: a throwaway owner, runtime user and role under the `amtest_` naming, with passwords from `storetest.NewPassword`, quoted; the owner created with `DEFAULT TABLESPACE DATA QUOTA UNLIMITED ON DATA`; as the owner a table (which proves the quota given at creation; if the ADB refuses that `CREATE USER` under these grants the item is `FAILED` and goes to the controller, and no `ALTER USER` is granted as a way around it), a `CONTEXT` index, a `VECTOR` column and `ALTER SESSION SET DDL_LOCK_TIMEOUT = 30`; a grant to the role; the runtime user reading the owner's table unqualified through `store.Open`; the owner's `ALL_USERS.CREATED`; the runtime session found in `GV$SESSION` and killed as `'sid,serial#,@inst_id'`; both users and the role dropped through the Oracle admin's `DropRun` (Task 4: the one drop path, with its kill by instance and its bounded retry; `adbsetup` has no drop code of its own); an HNSW index attempt whose outcome sets `hnsw_needs_vector_memory`; and, as `ADMIN` on its own pinned connection, one read of `DBA_ROLES`, which prints `ok` or `FAILED: ADMIN reads DBA_ROLES` (Task 8's role listing with `--as-admin` depends on it). Each acceptance item prints `ok` or `FAILED: <item>`. If the kill or the drop is refused, it sets `reset_as_admin: true` and says that resetting as `ADMIN` is an explicit operator step. Exit status: 0 all ok; 3 the wallet connection failed (the design's fallback, TLS without a wallet plus an access list, needs Eric, because it publishes an address); 4 any other acceptance failure. A second run changes no password, re-runs the acceptance and first drops, through the same `DropRun`, the throwaway users a failed run left: only names `ParseRunName` accepts, never another. The store harness is wired in this step too: `oraadmin.go`'s `CheckIdentity` builds the `OracleTarget` from `.local/test-db.json` and calls `CheckTarget` as `am_test_admin`; the admin keeps the pinned connection that `CheckTarget` returned as its only connection and dials nowhere else. So from this task on `storetest.Main`, which calls `CheckIdentity` before `CreateRun` (Task 4), creates no run on a database that fails the target check.
- [ ] **Step 3: Add the account phase to `scripts/provision-test-adb.sh`:** generate `~/.keys/AGENTMESH_TEST_ADB_PW` if missing (by the rule of the `ADMIN` password: one character of each class), then `scripts/with-keys.sh AGENTMESH_TEST_ADB_ADMIN_PW AGENTMESH_TEST_ADB_PW -- go run ./tools/adbsetup`. Extend the self-test with four cases, 20 in all (`ADBSETUP_CMD` points at a stub that records its arguments and the names, never the values, of the password variables it was given):
  17. After a first run the phase ran once, with `--set-password` (the key file was just created), with both password variables set and no password among its arguments.
  18. After a second run it ran once more, without `--set-password`, and the key file is byte-identical.
  19. After a run that failed at `generate-wallet` and the run that completes it, the phase ran once, in the completing run.
  20. It did not run in the refusals of Task 3's cases 7 and 11 to 13, nor with `--oci-only`.
- [ ] **Step 4: Write `scripts/test-preflight.sh` and its failing self-test** (the fake `oci`). It checks the wallet directory and the key files by name and mode (never their content), then reads the ADB's lifecycle state with `oci db autonomous-database get` on the bound `adb_ocid` (never by name) and checks its compartment against the binding before any `start`; it never passes `--adopt` or `--reset-admin-password`. When those checks pass it runs the local database step, `scripts/dev-db.sh up`. The variable `DEV_DB_CMD` replaces that command in the self-test, as `ADBSETUP_CMD` does in Step 3, so the self-test starts no container. The self-test prints one line per case and a count, 11 cases; in every case that exits 0 the `DEV_DB_CMD` stub was called once with `up`, and in cases 1, 2 and 6 to 9 never:
  1. No binding: exit 1 naming the item, no `start`.
  2. A bound database in another compartment: exit 1 naming the item, no `start`.
  3. `AVAILABLE`: exit 0 and no `start` call.
  4. `STOPPED`: one `start`, a wait for `AVAILABLE` (bounded at 10 minutes), exit 0.
  5. `STARTING` (another preflight began it): a wait, no `start`, exit 0.
  6. No such ADB: exit 1 printing `bash scripts/provision-test-adb.sh`.
  7. `TERMINATED`: the same.
  8. A missing wallet directory: exit 1 naming it, no `oci` call.
  9. A key file of mode 644: exit 1 naming it, no `oci` call.
  10. `AGENTMESH_TEST_ENGINES=postgres`: no `oci` call, exit 0.
  11. A `DEV_DB_CMD` stub that exits 1: exit 1 naming the local database step.
- [ ] **Step 5: Run the self-tests and the gate:** `bash scripts/tests/provision-test-adb.test.sh` prints `20 run, 20 passed, 0 failed`, `bash scripts/tests/test-preflight.test.sh` prints `11 run, 11 passed, 0 failed`, and `make check` passes. Its `unit` step runs `setup_test.go`, `oratarget_test.go` and `run_test.go`; while the ADB does not exist it is run with `AGENTMESH_TEST_ENGINES=postgres`, so its `store-test` reaches no cloud service.
- [ ] **Step 6: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(tools): ADB test account, acceptance step and preflight`.
- [ ] **Step 7: GATE (needs the ADB of Task 3 Step 8; covered by the same `Approve:` line).** Run `bash scripts/provision-test-adb.sh`. Expected: the OCI phase changes nothing, every acceptance item prints `ok`, exit 0. Record in `docs/test-databases.md`, with no identifying value: the grants made, the measured session limit, whether HNSW needs `VECTOR_MEMORY_SIZE`, that go-ora connects with the wallet, and whether reset must run as `ADMIN`. Any `FAILED` item goes to the controller before Task 7.

### Task 7: ADB sync point: the first conformance run on the ADB

**Database-touching:** yes. This is the gate of the ADB sync rule: no further store task starts until it passes.

**Files:**
- Modify: whatever the run shows to be wrong in Tasks 4 to 6, each fix with its regression test
- Modify: `docs/test-databases.md`

**Interfaces:**
- Consumes: the ADB, `make preflight`, `make store-test`.
- Produces: Tasks 4 and 5 (and any other store task built on Postgres meanwhile) *done*; the pool and session figures later tasks use.

- [ ] **Step 1: Run** `make preflight`, then `make store-test` with both engines. Expected: every `TestX/oracle` subtest passes beside its `TestX/postgres`. One is named here because it must not be left to Postgres alone: `TestAdmin_LostSessionFailsClosed/oracle`, the proof on the ADB that no DDL reaches a session that was not checked.
- [ ] **Step 2: Fix what fails,** one failure at a time: a regression test that fails first where the existing tests did not already show it, the fix, and a search for the same pattern on the other engine. If go-ora's `driver.Connector` cannot carry the session setting, switch the wrapper to `driver.Driver.Open` and set `connector` accordingly.
- [ ] **Step 3: Measure sessions:** while the suite runs, the peak count of `GV$SESSION` rows for the run's users and `am_test_admin`. Record the peak and the measured limit in `docs/test-databases.md` and confirm that two suites at once stay under the limit; if not, lower the harness pool cap (4) until they do. Also record the time of one new connection (the mTLS handshake) and the round trip of a one-row primary-key `SELECT` on `probe`. `counters.Read` does not exist yet (Tasks 9 and 12), so Task 13 measures that one itself.
- [ ] **Step 4: Run** `make store-test` twice more in a row, then `make check`. Expected: both pass, and after them no `amtest_` user or role is left (`Admin` lists none for the finished runs).
- [ ] **Step 5: Hand to the controller:** the `oracle-db-admin` review of Tasks 4 to 6 as fixed, the two security reviews of any change, and the commit `fix(store): first ADB conformance run`. The controller marks Tasks 4 and 5 done.

### Task 8: The test-database reset tool

**Database-touching:** yes.

**Files:**
- Create: `tools/dbreset/main.go`, `internal/store/storetest/reset.go`
- Modify: `internal/store/storetest/pgadmin.go`, `oraadmin.go` (`ListRunNames`), `run.go` (teardown calls `Reset`), `Makefile` (`db-reset`; `store-test` sweeps stale runs first), `docs/test-databases.md`
- Test: `internal/store/storetest/reset_store_test.go` (tag `store`), `internal/store/storetest/reset_test.go` (no tag), `tools/dbreset/main_test.go`

**Interfaces:**
- Consumes: `storetest.Admin` with its `CheckIdentity` (Task 4 for Postgres, Task 6 for Oracle) and `DropRun` (Task 4), `ParseRunName`, `.local/test-db.json` (`identity_attr`, `identity_value` for Oracle; `host`, `database` for Postgres).
- Produces: `const Prefix = "amtest_"`; `const StaleAfter = 4 * time.Hour` (longer than the longest run); `func Reset(ctx context.Context, a Admin, o ResetOptions) (ResetResult, error)` with `ResetOptions{RunID string; Stale bool; Now time.Time}` and `ResetResult{Users, Roles, Schemas []string}`; added to `Admin`: `ListRunNames(ctx) (users, roles []string, err error)`.
- Produces: `go run ./tools/dbreset --engine <postgres|oracle> (--run <run id> | --stale) [--as-admin]`; `make db-reset` (`dbreset --stale` on each selected engine; `make db-reset RUN=<run id>` passes `--run` instead).

- [ ] **Step 1: Write the failing tests** (each inside `EachEngine`; each creates its own extra run names with `Admin.CreateRun`).
  - `TestReset_DropsRun`: a run whose runtime user holds an open session with an uncommitted update is dropped: owner, runtime user and role are gone; another run made by the test is untouched.
  - `TestReset_SecondRunFindsNothing`: the same call again returns an empty `ResetResult` and no error.
  - `TestReset_FinishesPartialRun`: leftovers of a failed reset (a role with no users; a runtime user with no owner; an extra owner alone, on Postgres with its schema) are all removed by the next call.
  - `TestReset_Overlapping`: two `Reset` of one run at once, each through an admin of its own (`Env.NewAdmin`, so the two really overlap), both return nil and the run is gone.
  - `TestReset_StaleByAge`: with `Stale`, a run whose id encodes a time 5 hours before `Now` is dropped and one of 1 hour before is kept.
  - `TestReset_RefusesWrongDatabase`: with a wrong expected identity value (Oracle) or database name (Postgres), `Reset` returns an error naming the expected and the found value before any `DROP`, and the run still exists.
  - `TestReset_IgnoresOtherNames`: a user or role named `amtest_zz` (prefix, no valid run id) is never dropped; `am_test_admin` is never listed (`_` is escaped in the `LIKE`).
  - `TestReset_KillsOnlyRunSessions`: a second session of `am_test_admin` survives a reset.
  - `TestReset_UsesDropRun` (`reset_test.go`, a fake `Admin` that records its calls): for two listed runs `Reset` calls `CheckIdentity` once, then `ListRunNames`, then `DropRun` once per run with that run's names, and sends no statement of its own; when `CheckIdentity` fails it calls nothing else.
  - `TestDbreset_Flags` (unit): no mode, both modes, an unknown flag and an unknown engine each exit 2 naming the item; `--as-admin` is refused unless `.local/test-db.json` has `reset_as_admin: true`.
- [ ] **Step 2: Implement.** `Reset` first calls `Admin.CheckIdentity`, which checks the admin's pinned connection: the Postgres check of Task 4 (a loopback IP literal as host, and `current_database()` equal to `database`) and, on Oracle, Task 6's `CheckTarget`, as `am_test_admin` and with `--as-admin` alike, so no drop or kill is sent over a connection whose wallet is not the bound database's. It then calls `ListRunNames`, which lists names by the fixed prefix with `_` escaped; on Oracle the pattern itself is upper case (`'AMTEST\_%' ESCAPE '\'`), because the names are stored so, and only the results are lowercased; on Oracle the users come from `ALL_USERS` and the roles from `USER_ROLE_PRIVS` (the creator of a role holds it with admin option, so it is listed there; `am_test_admin` is not expected to read `DBA_ROLES`, and without this a leftover role with no users would never be found on the ADB; with `--as-admin` the roles come from `DBA_ROLES`; Task 6's acceptance item `ADMIN reads DBA_ROLES` proves on the ADB that `ADMIN` can read it); and keeps only those `ParseRunName` accepts. `Reset` groups them by run id and calls `Admin.DropRun` once for each run it is to drop, with the names found for it (a partial run leaves the others empty; the extra owners' names, suffix `a<n>o`, are grouped under their run like the others). It sends no `DROP` and no kill of its own: the drop logic, its codes for "already gone" included, is Task 4's `DropRun` alone, shared with the harness teardown and with `adbsetup`. `ResetResult` holds the names handed to `DropRun`. `--as-admin` connects as `ADMIN`; the Makefile never passes it.
- [ ] **Step 3: Wire it:** the harness teardown calls `Reset` for its run; `make store-test` first runs `dbreset --stale` on each selected engine, so a run that died is finished by the next. Describe the tool, its three state cases and the `ADMIN` operator step in `docs/test-databases.md`.
- [ ] **Step 4: Run** `make store-test` and `make check` on both engines. Expected: all pass; no `amtest_` name is left afterwards.
- [ ] **Step 5: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(tools): test-database reset tool`.

### Task 9: Schema files, their loader and the catalog check

**Database-touching:** yes.

**Files:**
- Create: `internal/store/schema/schema.go`, `internal/store/schema/postgres/0001_foundation.sql`, `internal/store/schema/oracle/0001_foundation.sql`
- Create: `internal/store/dialect/catalog.go`, `internal/store/pg/catalog.go`, `internal/store/ora/catalog.go`
- Modify: `internal/store/dialect/dialect.go` (`Catalog(owner string)`)
- Create: `docs/adr/0002-schema-applier.md`
- Test: `internal/store/schema/schema_test.go` (with `testdata/`), `internal/store/schema_store_test.go` (tag `store`)

**Interfaces:**
- Produces, package `schema`:
  - `type Statement struct { Index int; Kind dialect.Kind; Object dialect.Object; SQL string }`
  - `type File struct { Version int; Name, Checksum string; Statements []Statement }` (`Checksum` is the hex SHA-256 of the file)
  - `func Load(e dialect.Engine) ([]File, error)`; `func LoadFS(fsys fs.FS, e dialect.Engine) ([]File, error)`; `func Version() int`; `const RoleToken = "${RUNTIME_ROLE}"`
- Produces, package `dialect` (so `schema` imports `dialect` and never the reverse): `type Kind string` (the eleven header kinds); `type Object struct { Table, Column, Index, Constraint, ConstraintKind, RefTable, Type string; Columns, RefColumns []string; Unique bool }`; `type Catalog interface { Has(ctx context.Context, q Queryer, k Kind, o Object) (bool, error); Snapshot(ctx context.Context, q Queryer) (Snapshot, error) }`, where `Snapshot` lists tables, their columns (logical type, nullable), indexes (columns, unique) and the named primary-key, unique and foreign-key constraints (name, kind, columns, target) in a form that is equal on both engines. Check constraints are left out of the snapshot and nullability is only a column property: Postgres carries the inline byte-length checks, Oracle the boolean checks and a system-named check for every `NOT NULL`, so those lists can never be equal. For a constraint, `Has` compares the name, the kind, the columns in order and, for a foreign key, the referenced table and columns, so another constraint under the same name is a mismatch. A check's predicate text is not compared: each engine stores its own rewriting of it and no common form was verified. So the applier never counts an existing `constraint ... check` as done on resume (Task 10). Residual, named for the reviewers: the checks written inline in a `table` statement (the type mapping's boolean and byte-length checks, a `kind` list) are not compared either; they come into being with their table in one DDL statement on both engines, so a table found at the resume point with the header's columns but other inline checks was made by someone holding DDL rights on the owner's schema. For a drop kind, `Has` reports whether the object is gone.
- Produces, added to `dialect.Dialect`: `Catalog(owner string) Catalog` (the engine's catalog reader for one owner's schema, implemented in `pg/catalog.go` and `ora/catalog.go`); `var dialect.ErrNotOwnerSession error`. It is the one constructor: the store tests, the applier's callers and `admin schema apply` take their `Catalog` from the dialect they already hold. Oracle's `USER_*` views answer for the session's user and not for `CURRENT_SCHEMA`, so through a runtime user's connection they would give an empty snapshot and no error: the Oracle catalog first checks that `SYS_CONTEXT('USERENV','SESSION_USER')` is the owner in upper case and returns `ErrNotOwnerSession` otherwise. The Postgres catalog filters every query by the owner's schema name, as a bound value, and never through `search_path`. Every `Has` and `Snapshot` of this plan runs on an owner's connection: `Env.Owner`, `ExtraOwner.Owner` or the applier's pinned session (`oracle-db-admin`, review of the pre-flight commit, note 5).
- Produces: the statement header format. Each statement starts with one header line and runs to the next header; it has no trailing semicolon; `${RUNTIME_ROLE}` is the only substitution.

  ```
  -- +stmt table <table>(<column>,...)
  -- +stmt column <table>.<column> <id|integer|boolean|string(<n>)|time>
  -- +stmt not-null <table>.<column>          -- +stmt null <table>.<column>
  -- +stmt index <index> <table>(<column>,...) [unique]
  -- +stmt constraint <table>.<constraint> <primary-key|unique|check>(<column>,...)
  -- +stmt constraint <table>.<constraint> foreign-key(<column>,...) <table>(<column>,...)
  -- +stmt seed                               -- +stmt grant
  -- +stmt drop-table <table>   -- +stmt drop-column <table>.<column>   -- +stmt drop-constraint <table>.<constraint>
  ```

- [ ] **Step 1: Build versus adopt, before anything else.** Check goose and golang-migrate in their current documentation (Context7) and a scratch module, and record the result in `docs/adr/0002-schema-applier.md`. **Decision rule:** adopt a tool only if it meets all five: (a) it runs against go-ora with `CGO_ENABLED=0`; (b) a committed lease with fencing on the database clock and a named take-over; (c) progress per statement, with resume and a catalog check of the one statement that may have been applied; (d) one pinned session with DDL lock timeouts; (e) no reliance on DDL parsing or on `IF NOT EXISTS`. The expected result is that neither meets (a) and (c), so Tasks 10 and 11 are written for the hand-written applier. If one meets all five, stop and report: the plan is amended. The ADR also records the design's "Changes to the reset design".
- [ ] **Step 2: Write the failing unit tests** in `schema_test.go`.
  - `TestLoad_Product`: both engines load; one file, version 1; the two engines have the same header sequence (kind and object), statement by statement; `Version() == 1`.
  - `TestLoad_Rejects` (fixtures under `testdata/`): an unknown kind; text before the first header; an empty statement; a file name outside `^[0-9]{4}_[a-z0-9_]+\.sql$`; a gap in the numbering; a file present for one engine only; header sequences that differ; a `constraint` header with no kind or an unknown one; an object name outside `^[a-z][a-z0-9_]{0,29}$`. Each error names the file and the line.
  - `TestChecksum`: equal bytes give equal checksums; one changed byte changes it.
- [ ] **Step 3: Write `0001_foundation.sql` for both engines,** with the plan's type mapping. Every primary-key, unique and foreign-key constraint is named in the DDL, inline in its `table` statement (as in `CONSTRAINT server_tokens_identity_fk REFERENCES identities (id)`): a constraint left to the engine gets a system name on Oracle and another on Postgres, and `Snapshot` parity would fail on the name. The names are `lock_rows_pk`, `counters_pk`, `identities_pk`, `identities_name_uq`, `server_tokens_pk` and `server_tokens_identity_fk`; checks are outside the snapshot and need no common name. The tables:
  - `lock_rows(name string(63) primary key)`
  - `counters(name string(30) primary key, value integer not null)`, on Postgres `WITH (fillfactor = 50)`; one `seed` statement inserting `commit_order` and `watch` with value 0
  - `identities(id, name string(63) not null unique, kind string(8) not null check in ('agent','human','server'), admin boolean not null, scope_id integer null, created_at time not null, retired_at time null)`
  - `server_tokens(id, token_hash string(64) not null, identity_id integer not null references identities, expires_at time not null, created_at time not null)`, the unique index `server_tokens_hash_uq(token_hash)` and the index `server_tokens_identity_ix(identity_id)` (without an index on the foreign key, Oracle locks the whole of `server_tokens` when an identity's key is deleted or changed)
  - one `grant` statement per table: `SELECT, INSERT, UPDATE, DELETE` to `${RUNTIME_ROLE}`. No sequence is used directly (an identity column needs only the table's `INSERT`), so no sequence grant exists yet.
- [ ] **Step 4: Write the failing store tests** (inside `EachEngine`; the test runs the file's statements as an extra owner of the run, in order, with the role substituted).
  - `TestCatalog_Descriptors`: `Has` is true for every statement of `0001` that names an object, and false for a wrong column list, `string(63)` where the column is `string(64)`, a non-unique index declared unique, a missing constraint, and a constraint of the right name with another kind, with other columns, or (a foreign key) with another referenced table. Oracle reads the `USER_*` views with upper-case names and requires `CHAR_USED = 'B'`.
  - `TestCatalog_OwnerSession`: on Oracle, `Has` and `Snapshot` through the runtime user's connection return `ErrNotOwnerSession`, not an empty answer; on Postgres, a `Snapshot` taken on an owner's connection whose `search_path` was set to `public` equals the one taken with the session setting in place.
  - `TestCatalogParity`: the two engines' `Snapshot` values are equal (the test compares the Postgres and the Oracle snapshot of the same run. When `AGENTMESH_TEST_ENGINES` selects both engines it runs and never skips: a snapshot it cannot take is a failure. When one engine is selected, as under the ADB sync rule before Task 7, it is skipped with the printed reason `needs both engines`; it is a parity check and not a rule test).
  - `TestSchema_ByteOrder`: rows of `identities` named `a`, `B0` and `b` come back from `ORDER BY name` in byte order (`B0`, `a`, `b`) on both engines (glossary-12).
  - `TestSchema_ByteBound`: a 63-byte name of multi-byte characters is stored and a 64-byte one is refused with class `Constraint`, on both engines.
  - `TestSchema_EveryForeignKeyIndexed`: in each engine's `Snapshot` of the extra owner that holds only the schema files' tables (the harness's `probe` fixture is not product schema and is not read), every foreign key's columns are the leading columns of some index on its table. It is a catalog test and not a loader check, because an inline `REFERENCES` appears in no header; part 2's files meet the same test.
  - `TestSchema_IDMax`: the identity columns' maximum is 9007199254740991 in both catalogs.
  - `TestSchema_CountersFillfactor`: on Postgres `counters` has `fillfactor=50` (a Postgres-only assertion: Oracle has no such setting).
- [ ] **Step 5: Implement** the loader and the two catalogs. Run `go test ./internal/store/schema/...`, `make store-test` and `make check`. Expected: all pass on both engines.
- [ ] **Step 6: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): schema files, loader and catalog check`.

### Task 10: The schema applier

**Database-touching:** yes.

**Files:**
- Create: `internal/store/applier/applier.go`, `lease.go`, `progress.go`, `codes.go`
- Test: `internal/store/applier/codes_test.go`, `internal/store/applier/applier_store_test.go` (tag `store`, with fixture schema files under `testdata/`)

**Interfaces:**
- Consumes: `schema.File`, `dialect.Dialect`, `dialect.Catalog` (from `Dialect.Catalog(owner)`, Task 9), `storetest` with `Options{ExtraOwners: n}` (the applier's tests use owners of their own, through `Env.ExtraOwner`).
- Produces:
  - `type Options struct { Owner, RuntimeRole, Holder, TakeOver string; Lease, LockWait time.Duration; Files []schema.File; Log *slog.Logger }` (a zero `Lease` or `LockWait` takes its default, 10 minutes and 30 seconds, before anything else; a negative one is refused before any statement, as `ForUpdate` refuses a wait of zero or less)
  - `func Apply(ctx context.Context, db *sql.DB, d dialect.Dialect, c dialect.Catalog, o Options) (Result, error)`; `type Result struct { FromVersion, ToVersion, Statements int }`
  - `func NewHolder() string` (matches `^[a-z0-9-]{1,64}$`)
  - `type LeaseHeldError struct { Holder string; ExpiresAt time.Time; Expired bool }`; `type CatalogMismatchError struct { File string; Statement int }`; `type ChangedFileError struct { File string }`; `type UnverifiedCheckError struct { File string; Statement int; Constraint string }`; `var ErrLeaseLost, ErrTakeOverRefused error`
- Produces: the applier's own tables, created by the applier and not by a schema file, in the plan's type mapping and with named primary keys, the same on both engines so that Task 11's parity check holds: `schema_version(id integer, version integer not null)` with one row, key `schema_version_pk(id)`; `schema_lease(id integer, holder string(64) null, expires_at time not null)` with one row, apart from `lock_rows`, created free (`holder` `NULL`, `expires_at` the database's now), key `schema_lease_pk(id)`; `schema_progress(file_version integer, checksum string(64) not null, statements_done integer not null, completed boolean not null)`, key `schema_progress_pk(file_version)`. `id` here is the logical `integer` with the fixed value 1, not an identity column.

Fixed behavior, from the design:

- The whole apply runs on one pinned `*sql.Conn`, with `ALTER SESSION SET DDL_LOCK_TIMEOUT` (Oracle) or `SET lock_timeout` (Postgres) set to `LockWait`.
- It creates its three tables first, tolerating a concurrent creator (ORA-00955 and ORA-00001; 42P07 and 23505).
- The lease row is a contended row: every take, renewal and take-over first locks it with `ForUpdate(LockWait)` in a short transaction of its own, then updates it and commits, so a held row gives class `LockTimeout` and never an endless wait.
- The lease is free when `holder` is `NULL` (the one free marker on both engines: Oracle reads `''` as `NULL`). A plain run takes only a free lease, with `UPDATE ... SET holder = :me, expires_at = <database now> + lease WHERE holder IS NULL`. A held lease, live or expired, is `*LeaseHeldError` (`Expired` by the database clock) and the run changes nothing: the lease a dead run left is taken only through `TakeOver`, after the operator has confirmed that the old run stopped (the design; GPT review of this plan, finding 1). Before each statement the run renews with `UPDATE ... WHERE holder = :me AND expires_at > <database now>` and stops with `ErrLeaseLost` when no row changes.
- Every return of `Apply`, success or error, releases the lease with `UPDATE ... SET holder = NULL WHERE holder = :me`, on a context of its own (5 seconds), so only a run that died leaves it held. After `ErrLeaseLost` there is no release: the row is another run's.
- Progress is recorded per statement. On Postgres a statement and its progress record share a transaction; on both engines a `seed` statement does.
- Only the one statement at which a run resumes may answer "already exists" (or, for a drop, "not found"), and it counts as done only after `Catalog.Has` confirms it. The codes go by class of kind, and each list applies to every kind of its class. Creations and changes (`table`, `column`, `not-null`, `null`, `index`, `constraint`): ORA-00955, 01430, 01408, 02260, 02261, 02264, 02275, 01442, 01451 and 42P07, 42701, 42710. Drops (`drop-table`, `drop-column`, `drop-constraint`): ORA-00942, 00904, 02443 and 42P01, 42703, 42704. `seed` and `grant` tolerate no code. These are the design's lists with one addition of this plan: 42704, which Postgres answers for a constraint that is already gone and which `drop-constraint` needs. `IF NOT EXISTS` is not used.
- The exception (GPT review, round 2, note 4): a resumed `constraint ... check` statement that answers "already exists" is never counted as done, because its predicate cannot be verified. The run stops with `*UnverifiedCheckError` and progress unchanged, and the message gives the manual step: compare the constraint with the file, drop it, and run again (with `--take-over` when the lease is held). On Oracle, where DDL commits by itself, this also stops a run that was killed just after it created its own correct check; that is the price of not guessing.
- `TakeOver` is a conditional `UPDATE ... WHERE holder = :named AND expires_at <= <database now>`; no row changed (a live lease, another holder, a free lease) is `ErrTakeOverRefused`.
- It grants, in its own phase and on every run, `SELECT` on `schema_version` to the runtime role and, on Postgres, `USAGE` on the owner's schema. The role gets nothing on `schema_lease` and `schema_progress`.
- A file whose checksum differs from the one recorded when it was applied stops the run with `ChangedFileError` before any statement (Review Focus 4).

- [ ] **Step 1: Write the failing unit test** `TestCodes`: for each of the eleven kinds and each engine, the tolerated codes are exactly its class's list above; `seed` and `grant` tolerate nothing, and neither does an unknown kind.
- [ ] **Step 2: Write the failing store tests** (each inside `EachEngine`, each on an extra owner).
  - `TestApplier_FreshApply`: `ToVersion == schema.Version()`; `Catalog.Has` holds for every statement; the seed rows exist once.
  - `TestApplier_SecondRunAppliesNothing`: `Statements == 0` and an equal `Snapshot`.
  - `TestApplier_OverlappingRunNamesHolder`: with a live lease of holder `h1`, `Apply` returns `*LeaseHeldError` with `Holder == "h1"` and `Expired == false`, and has run no statement.
  - `TestApplier_ExpiredHeldLeaseRefused`: with an expired lease of `h1`, a plain `Apply` returns `*LeaseHeldError{Holder: "h1", Expired: true}`; the lease row, `schema_progress` and `schema_version` are equal before and after, and no statement ran.
  - `TestApplier_ReleasesLease`: after a run that succeeded, and after one a hook failed at statement 2, `holder` is `NULL`, and the next plain run proceeds and finishes the failed one.
  - `TestApplier_ConcurrentFirstRuns`: two `Apply` on an empty owner at once: one succeeds, the other returns nil or `*LeaseHeldError`, and a third run afterwards applies nothing.
  - `TestApplier_ResumeAfterDeath`: a test hook ends the run after statement 3 of a 5-statement fixture (not a check constraint) has executed and before its progress is recorded, without the release, as a killed process would; the lease is then expired through SQL; a plain run is refused, and the next run with `TakeOver` set to the dead run's holder finishes with version 1. On Oracle statement 3 took the already-exists path; on Postgres it had been rolled back and is applied again.
  - `TestApplier_ResumeEachKind`: for each kind but `seed` and a check constraint, the fixture statement is first run by hand, then resumed: it counts as done and progress advances. Where the second execution raises no error (`grant` on both engines; `not-null` and `null` on Postgres) the statement simply runs again and progress advances, with no already-exists path taken; the test asserts that too. `seed` is left out: it shares a transaction with its progress record on both engines, so it cannot be found half-applied (`TestApplier_SeedAtomic`), and a seed run by hand and then resumed fails on its key, which no list tolerates.
  - `TestApplier_ResumeCheckRefused` (both engines): at the resume point a check of the statement's name exists on the same column, once with another predicate and once with the very same one: each time `*UnverifiedCheckError` naming the file, statement and constraint, with progress unchanged; after the test drops the constraint, the next run applies the statement and finishes.
  - `TestApplier_ResumeCatalogMismatch`: the resumed statement's table exists with another column list, and, in a second case, the resumed constraint's name exists with another definition (another kind; other columns; another referenced table): `*CatalogMismatchError` naming the file and statement, progress unchanged, on both engines.
  - `TestApplier_AlreadyExistsElsewhereFails`: an already-exists answer at a statement that is not the resume point is an error.
  - `TestApplier_LeaseFencing`: the lease row's holder is changed through SQL mid-run (hook): the next renewal returns `ErrLeaseLost`, no later statement has run, and the row still names the other holder (no release).
  - `TestApplier_ExpiredLeaseCannotRenew`: `expires_at` set into the past mid-run, same holder: `ErrLeaseLost`.
  - `TestApplier_TakeOver`: an expired lease of `h1` is taken with `TakeOver: "h1"`; a live lease of `h1`, an expired lease of `h2` and a free lease each give `ErrTakeOverRefused`.
  - `TestApplier_SeedAtomic`: a hook fails between a seed statement and its commit: neither the rows nor the progress record exist, and the next run leaves each seed row once.
  - `TestApplier_DDLLockTimeout`: another session holds an uncommitted change on a table; an `ALTER` of it fails within `LockWait` (2 seconds in the test) plus 3 seconds, naming the statement, instead of waiting.
  - `TestApplier_HeldLeaseRowTimesOut`: another session holds the lease row locked and uncommitted; `Apply` with `LockWait` of 1 second returns an error of class `LockTimeout` in under 4 seconds, on both engines.
  - `TestApplier_OneSession`: a hook records the session id at every statement; all are equal.
  - `TestApplier_ChangedFileRefused`: after an apply, the same file with one byte changed gives `*ChangedFileError` naming it, and nothing runs.
  - `TestApplier_UnknownRole`: a runtime role that does not exist fails naming the role; `TestApplier_BadRoleName`: a role outside the owner pattern is refused before any statement; `TestApplier_NegativeWait`: a negative `LockWait` or `Lease` is refused before any statement, and a zero one runs with its default.
- [ ] **Step 3: Implement** the applier. Lease expiry and every comparison use `Dialect.Now()` and `NowPlusMillis`, never the host clock; the lease columns are the plan's `time` type on both engines.
- [ ] **Step 4: Run** `make store-test` and `make check` on both engines. Expected: all pass.
- [ ] **Step 5: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): schema applier`.

### Task 11: Runtime grants, start checks, and the harness through the applier

**Database-touching:** yes.

**Files:**
- Create: `internal/store/startup.go`
- Modify: `internal/store/storetest/run.go` (the product schema is installed by `applier.Apply`; the fixture tables are added after it), `internal/store/schema_store_test.go` (`TestCatalog_Descriptors` and `TestCatalogParity` read the applied schema, Step 3)
- Test: `internal/store/startup_store_test.go`, `internal/store/grants_store_test.go` (tag `store`)

**Interfaces:**
- Consumes: `applier.Apply`, `schema.Load`, `schema.Version`.
- Produces: `func CheckStartup(ctx context.Context, db *DB) error`; `type VersionMismatchError struct { Have, Want int }` (its text names both: `schema version 0, this server needs 1: run agentmesh-server admin schema apply`); `var ErrLoginOwnsSchema error`.
- Produces: from here on every `storetest` run holds the product schema applied by the applier, and the suites run as the runtime user.

- [ ] **Step 1: Write the failing tests** (inside `EachEngine`).
  - `TestRuntimeGrants`: as the runtime user, `SELECT`, `INSERT`, `UPDATE` and `DELETE` work on `lock_rows`, `counters`, `identities` and `server_tokens`; `SELECT` works on `schema_version`; `INSERT`, `UPDATE` and `DELETE` on `schema_version`, and any statement on `schema_lease` and `schema_progress`, fail with class `Privilege` (ORA-01031 or ORA-00942; 42501).
  - `TestStartup_Passes`: `CheckStartup` is nil on a fresh run.
  - `TestStartup_VersionMismatch`: after the owner sets `schema_version.version` one lower, `CheckStartup` returns `*VersionMismatchError{Have: Want - 1}`.
  - `TestStartup_SchemaNotApplied`: on an extra owner with nothing applied, `*VersionMismatchError{Have: 0}`.
  - `TestStartup_RefusesOwnerLogin`: a pool opened with the owner's login returns `ErrLoginOwnsSchema`; on Postgres so does a login that is a member of the owner role, with `INHERIT` and with `NOINHERIT`.
- [ ] **Step 2: Implement `CheckStartup`.** The ownership check is `pg_has_role(current_user, nspowner, 'MEMBER')` on the owner's schema (Postgres; `'USAGE'` would miss a `NOINHERIT` member that can still `SET ROLE` to the owner: probed on 18.6, it answers false where `'MEMBER'` answers true; the design's line was amended to `'MEMBER'` on 2026-12-07, gap 20) and `SYS_CONTEXT('USERENV','SESSION_USER')` against the owner in upper case (Oracle).
- [ ] **Step 3: Switch the harness** to `applier.Apply` with the run's role, then add the fixture tables. `TestCatalog_Descriptors` and `TestCatalogParity` now read the schema the applier installed, its own three tables included. Run `make store-test` and `make check`. Expected: every earlier store test still passes on both engines, now on the applied schema.
- [ ] **Step 4: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): runtime grants and start checks`.

### Task 12: Locks, contended rows and the counters

**Database-touching:** yes.

**Files:**
- Create: `internal/store/locks/locks.go`, `internal/store/counters/counters.go`
- Test: `internal/store/locks/locks_store_test.go`, `internal/store/counters/counters_store_test.go` (tag `store`)

**Interfaces:**
- Consumes: `Dialect.ForUpdate`, `store.DB.InTx`, the tables `lock_rows` and `counters`.
- The wait on a contended row is always the caller's argument. The design gives no number for it and part 1 has no caller outside the tests, so no shared constant is defined here (gap 22); part 2 names one with its first handler that bumps a counter.
- Produces, package `locks`: `func Acquire(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) error`; `var ErrNoLockRow error`. The transactional lock; it is released at commit or rollback. (The committed lease is the applier's alone.)
- Produces, package `counters`: `const CommitOrder, Watch = "commit_order", "watch"`; `func Bump(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) (int64, error)`; `func Read(ctx context.Context, q dialect.Queryer, d dialect.Dialect) (commitOrder, watch int64, err error)` (one query); `var ErrUnknownCounter error`. A caller bumps a counter last in its transaction, with as few round trips after it as it can, because the row stays locked until the commit.

- [ ] **Step 1: Write the failing tests** (inside `EachEngine`; the counters are server-wide state, so these tests do not run in parallel).
  - `TestLocks_Serialize`: transaction B's `Acquire` of a name A holds returns only after A commits.
  - `TestLocks_Timeout`: with A holding, B's `Acquire(wait: time.Second)` returns class `LockTimeout` in under 4 seconds.
  - `TestLocks_NoRow`: an unknown name is `ErrNoLockRow`.
  - `TestCounters_BumpGapless`: two pools, 50 bumps each at once, of `watch`: the 100 values are distinct and consecutive.
  - `TestCounters_HeldRowTimesOut`: with A holding the `commit_order` row uncommitted, B's `Bump(wait: time.Second)` returns class `LockTimeout` in under 4 seconds on both engines (a plain `UPDATE` would wait forever on Oracle).
  - `TestCounters_Unknown`: `Bump` of another name is `ErrUnknownCounter` and changes nothing.
  - `TestLocks_BadWait`: `Acquire` and `Bump` with a wait of 0 return `dialect.ErrBadWait` and lock nothing: a second transaction locks the same row at once.
  - `TestCounters_Read`: `Read` returns both values after known bumps.
- [ ] **Step 2: Implement.** `Bump` and `Acquire` lock the row with `ForUpdate(wait)` and run its reset as soon as the lock is held; `Bump` then updates the row and returns the new value. `ForUpdate`'s `ErrBadWait` is returned as it is, before any statement. No statement updates a contended row without that lock.
- [ ] **Step 3: Run** `make store-test` and `make check` on both engines. Expected: all pass.
- [ ] **Step 4: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): lock rows and counters`.

### Task 13: The wake poller

**Database-touching:** yes.

**Files:**
- Create: `internal/store/wake/wake.go`
- Modify: `docs/test-databases.md` (the measured round trip of `counters.Read`)
- Test: `internal/store/wake/wake_store_test.go` (tag `store`)

**Interfaces:**
- Consumes: `store.Open`, `counters.Read`, `counters.Bump`.
- Produces: `type Event struct { CommitOrder, Watch int64 }`; `func Start(ctx context.Context, cfg store.Config, interval time.Duration, log *slog.Logger) (*Poller, error)`; `func (*Poller) Subscribe() (events <-chan Event, cancel func())`; `func (*Poller) Stop()`; `const DefaultInterval = 250 * time.Millisecond`; `const MaxInterval = 500 * time.Millisecond`; `const QueryTimeout = 250 * time.Millisecond`; `const ConnectTimeout = 10 * time.Second`.

The arithmetic the design asks for (delivery-35, delivery-32: 3 seconds from commit to answer): the worst case is a commit just after a poll, so detection takes one interval plus one query; then the 2-second merge window (delivery-33); then the answer is written. At the cap, 500 ms + 250 ms + 2000 ms = 2750 ms, leaving 250 ms to write the answer. At the default, 250 + 250 + 2000 = 2500 ms. An interval above 500 ms is refused.

What waits for part 2: a session's watch generation, bumped with the `watch` counter in the transaction that opens a watch, the `replaced` answer and the merge window all need the sessions table. Part 1 delivers the poller, both counters and the lock-timeout class that part 2 answers as a retryable `unavailable`.

- [ ] **Step 1: Write the failing tests** (inside `EachEngine`).
  - `TestWake_SeesBumpFromAnotherPool`: 20 times, a `Bump` of `watch` committed on a second pool reaches a subscriber with a larger `Watch`; the longest delay is at most the interval plus `QueryTimeout`. The same for `commit_order`.
  - `TestWake_QuietWithoutChange`: no event in 4 intervals without a bump.
  - `TestWake_OwnConnection`: with every connection of the runtime pool checked out and held, a bump from another pool still reaches the subscriber in time.
  - `TestWake_IntervalBound`: `Start` with 501 ms, and with 0, returns an error naming `wake_poll_interval_milliseconds`.
  - `TestWake_ReconnectsAfterKill`: after `Admin.KillSessions` ends the poller's session, a bump reaches the subscriber within 3 seconds, with no restart.
  - `TestWake_NoOverlap`: with a poll that a test hook makes last 2 intervals, no second poll starts before it returns, and the tick it covered is skipped.
  - `TestWake_SlowConnect`: with a dial that a test hook delays by 400 ms (longer than `QueryTimeout`), the poller still connects and delivers; the timeout never cuts a connection attempt.
  - `TestWake_SlowSubscriber`: a subscriber that does not read does not block the poller or other subscribers, and later reads the latest values.
- [ ] **Step 2: Implement.** The poller opens a pool of its own through `store.Open`, capped at one connection, outside the request pool. It takes a pinned `*sql.Conn` from that pool under `ConnectTimeout` (`database/sql` dials under the context of whatever asks for the connection, so a query context would cut the dial too) and runs each tick's `counters.Read` on that connection under `QueryTimeout`; after an error of class `LostConnection` it closes the connection and takes a new one the same way. The two bounds are separate because a new mTLS session to the ADB can take longer than 250 ms and a timeout that cut it would loop through connect and cancel forever. A tick that arrives while a poll is still running is skipped. Measure the round trip of `counters.Read` on the ADB in this task (Task 7 could not: the counters did not exist yet): 20 reads on the pinned connection, with the median and the maximum recorded in `docs/test-databases.md`. If the maximum is not well under `QueryTimeout`, report it to the controller before this task is called done; a failed or timed-out poll is logged once per outage, retried at the next tick, and never ends the poller.
- [ ] **Step 3: Run** `make store-test` and `make check` on both engines. Expected: all pass.
- [ ] **Step 4: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): wake poller`.

### Task 14: Server tokens

**Database-touching:** yes.

**Files:**
- Create: `internal/store/tokens/token.go`, `internal/store/tokens/store.go`, `internal/store/storetest/seed.go`
- Test: `internal/store/tokens/token_test.go`, `internal/store/tokens/store_store_test.go` (tag `store`)
- Modify: `Makefile` (the aggregate row of `selected`)

**Interfaces:**
- Consumes: `access.Principal` and `access.Kind` (Task 15, which therefore runs before this task; see Global Constraints), `Dialect.NowPlusMillis`, `store.DB`.
- Produces, package `tokens`:
  - `const Prefix = "amtok_"`; `const Length = 49`; `func New() (raw, hash string, err error)`; `func WellFormed(raw string) bool`; `func Hash(raw string) string`
  - `func NewStore(db *store.DB) *Store`
  - `func (*Store) Insert(ctx context.Context, tx *sql.Tx, identityID int64, hash string, lifetime time.Duration) (id int64, expiresAt time.Time, err error)`
  - `func (*Store) Lookup(ctx context.Context, hash string) (access.Principal, error)`; `var ErrNotFound error` (unknown, expired by the database clock, or the identity is retired)
  - `func (*Store) Delete(ctx context.Context, tx *sql.Tx, hash string) (deleted bool, err error)`
- Produces, package `storetest`: `func SeedIdentity(t *testing.T, env *Env, name string, kind access.Kind, admin bool) int64`; `func SeedToken(t *testing.T, env *Env, identityID int64, lifetime time.Duration) (raw string)`. Part 2 reuses both.
- Produces: `make store-test-tokens`, which is `store-test` with `STORE_PKGS=./internal/store/tokens/...`: one recipe, so the stale-run sweep, the preflight, `--scan` and the sentinel check are written once.

- [ ] **Step 1: Write the failing unit tests.** `TestTokenForm`: `New` returns 49 bytes, the prefix, then 43 characters of `[A-Za-z0-9_-]`, and 1000 calls give 1000 values (a check of form; the next test is the one about the source); `WellFormed` refuses 48 and 50 bytes, another prefix, the characters `+`, `/`, `=`, a space, and the empty string. `TestHash`: 64 lowercase hex characters, equal to the SHA-256 of the whole token. `TestTokenNew_ReaderFailure`: the unexported constructor that `New` calls with `crypto/rand.Reader`, given a reader that fails and one that ends after 31 bytes, returns an error and an empty `raw` and `hash`.
- [ ] **Step 2: Write the failing store tests** (inside `EachEngine`).
  - `TestRule_identity_22`: after `Insert`, no column of the row holds the raw token; a second `Insert` of the same hash has class `UniqueViolation` on both engines.
  - `TestRule_identity_23`: `Lookup` returns the seeded principal (name, kind, admin flag, `TokenExpiresAt` equal to the stored `expires_at`); an unknown hash is `ErrNotFound`; a token of lifetime 1 second is `ErrNotFound` 1.5 seconds later though the host never compared a time; after `Delete` commits on one pool, `Lookup` on a second pool is `ErrNotFound` at once; after the identity's `retired_at` is set, `ErrNotFound`.
  - `TestTokens_DeleteUnknown`: `deleted` is false and the error nil.
- [ ] **Step 3: Implement.** `New` takes its 32 bytes from `crypto/rand` through `io.ReadFull`; there is no other source and no fallback (identity-22), and Task 2's lint refuses `math/rand` here. `expires_at` is computed in SQL from the database clock with `NowPlusMillis`; `Lookup` is one statement joining `identities`, with the expiry and retirement tests in its `WHERE`; nothing is cached.
- [ ] **Step 4: Add the aggregate row** to `selected`: when the only changed store paths are under `internal/store/tokens/`, run `store-test-tokens` (the `store-test` recipe with `STORE_PKGS=./internal/store/tokens/...`) on both engines instead of the whole store suite. In the same step add `internal/access/%` to the store row: `tokens` and `storetest/seed.go` import `access`, so a change to `principal.go` must run the store suite. Verify with `make selected-print CHANGED=internal/store/tokens/store.go` (prints `store-test-tokens`), `CHANGED=internal/store/store.go` (prints `store-test`) and `CHANGED=internal/access/principal.go` (prints `store-test`).
- [ ] **Step 5: Run** `make store-test` and `make check` on both engines. Expected: all pass.
- [ ] **Step 6: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(store): server tokens`.

### Task 15: HTTP core: problems, request ids, logging, the operation table, the body bound, `/livez`

**Database-touching:** no.

**Files:**
- Create: `internal/problem/problem.go`, `internal/middleware/recover.go`, `requestid.go`, `logging.go`, `operation.go`, `bounds.go`, `internal/opmeta/opmeta.go`
- Create: `internal/access/principal.go`, `internal/access/context.go`
- Create: `internal/handlers/unimplemented.go`, `internal/handlers/server.go`, `internal/handlers/handlerstest/stub.go`, `internal/httpserver/server.go`
- Test: `internal/problem/problem_test.go`, `internal/opmeta/opmeta_test.go`, `internal/access/context_test.go`, `internal/handlers/unimplemented_test.go`, `internal/httpserver/core_test.go`, `internal/httpserver/helper_test.go` (the shared test server)

**Interfaces:**
- Consumes: `api.StrictServerInterface`, `api.HandlerWithOptions`, `api.GetSwagger` (Task 2). Nothing of Tasks 3 to 14: this task runs before Task 14.
- Produces, package `opmeta`:
  - `type Bearer int` (`BearerNone`, `BearerOptional`, `BearerRequired`)
  - `type Op struct { ID, Name, Method, Path string; Bearer Bearer; OAuth, AuthEndpoint, ContentWrite, RateExempt, MergePatch bool; Spec *openapi3.Operation }` (`Name` is the operationId in snake_case, api-06)
  - `func Load(doc *openapi3.T) (*Table, error)`; `func (*Table) All() []*Op`; `func (*Table) ByID(id string) (*Op, bool)`; `func SnakeName(operationID string) string`
- `Bearer` comes from the operation's `security`: it names `bearerAuth` → required, unless `{}` is also listed → optional; otherwise none. The other flags are lists by operationId in `opmeta`: `AuthEndpoint` and `OAuth` are `registerClient`, `updateClient`, `issueToken`, `revokeToken` (`OAuth` also `getAuthorizationServerMetadata`); `ContentWrite` is `sendMessage`, `createMemory`, `editMemory`, `createTask`, `updateTask` (inspect-01); `RateExempt` is `getLiveness`, `getHealth` (api-30).
- Produces, package `access` (moved here from Tasks 14 and 19 by the pre-flight scan, so that the stub's `Whoami`, Task 14 and Task 20 all find them): `type Kind string` (`Agent`, `Human`, `Server`); `type Principal struct { IdentityID int64; Name string; Kind Kind; Admin bool; ScopeID *int64; TokenExpiresAt time.Time }`; `func WithPrincipal(ctx context.Context, p Principal) context.Context`; `func PrincipalFrom(ctx context.Context) (Principal, bool)`. Nothing sets a principal before Task 18's bearer middleware.
- Produces, package `problem`:
  - `type Code string` with the 13 codes of api-11 (`NotImplemented` included); `func Status(c Code) int`
  - `type Error struct { Code Code; Detail string; Retryable bool; Errors []MemberError; RetryAfter time.Duration }`; `type MemberError struct { Member, Reason string }`
  - `func New(c Code, detail string) *Error`; `func Validation(errs ...MemberError) *Error`; `func NotImplementedOperation(name string) *Error` (detail `The operation <name> is not implemented.`); `func NotImplementedInput(member, value string) *Error`; `func From(err error) *Error` (a `*Error` passes through; anything else is `internal`)
  - `func Write(w http.ResponseWriter, r *http.Request, e *Error)`; `func WriteOAuth(w http.ResponseWriter, r *http.Request, status int, code string, retryAfter time.Duration)`
  - Fixed details (api-12): `internal` is `An internal error occurred.`; a store outage is `unavailable` with `store unreachable`.
- Produces, package `handlers`: `type Unimplemented struct{}` implementing all 70 methods of `api.StrictServerInterface`, each returning `problem.NotImplementedOperation(opmeta.SnakeName(<its operationId>))`, so the snake_case name comes from that one function and is written by hand nowhere; `type Server struct{ Unimplemented }` with `GetLiveness`; `var Implemented = map[string]bool{"getLiveness": true}`.
- Produces, package `handlerstest`: `type Stub struct { handlers.Unimplemented; Calls map[string][]any }` overriding `GetLiveness`, `CreateChannel`, `ListChannels`, `UpdateTask`, `SendMessage` and `Whoami` (each records the request it was given and answers a fixed success; `Whoami` answers the principal's name from `access.PrincipalFrom`, and `unauthenticated` when the context holds none); `var Implemented map[string]bool` naming those six.
- Produces, package `httpserver`: `type Deps struct { Log *slog.Logger; Impl api.StrictServerInterface; Implemented map[string]bool; MaxRequestBytes int64; BodyReadTimeout time.Duration; Now func() time.Time }` (Tasks 16 to 19 add fields; a zero `BodyReadTimeout` means `middleware.DefaultBodyReadTimeout`); `func New(d Deps) (http.Handler, error)`. `New` loads the operation table from `api.GetSwagger` and fails, naming the entry, when `Implemented` holds a name that is no operationId.
- Produces, package `middleware`: `func RequestIDFrom(ctx context.Context) string`; `func OpFrom(ctx context.Context) *opmeta.Op`; `func BodyBytes(ctx context.Context) int64` (the bytes of the body as read; the write-bytes limit of Task 18 charges this); `const DefaultBodyReadTimeout = 30 * time.Second`.
- Produces, for the HTTP tests of Tasks 15 to 19 (`helper_test.go`): `newTestServer(t, mods ...func(*httpserver.Deps))`, which builds `Deps` around the stub and gives the handler, an `httptest` server for either protocol, the captured log and a request builder that puts `Authorization: Bearer <validToken>` on every request unless the test asks for none (`validToken` is one fixed well-formed token). Until Task 18 nothing reads the header. Task 18 gives the helper the fake authenticator that knows `validToken`, and Task 19 its `AuthLookups`, so the tests of Tasks 15 to 17 are written once and still pass when authentication arrives (pre-flight scan).

- [ ] **Step 1: Write `handlers.Unimplemented`** (one method per operation, written once; a one-off script may produce it, and no generator is kept) with `var _ api.StrictServerInterface = Unimplemented{}`, and its test `TestUnimplemented_EveryMethod`: by reflection, every method called with a zero request returns a `*problem.Error` whose code is `not_implemented` and whose detail is `The operation <name> is not implemented.`, with `<name>` equal to `opmeta.SnakeName` of the method's operationId (the method's name with its first letter in lower case).
- [ ] **Step 2: Write the failing tests** (the HTTP ones, in `core_test.go`, drive `httpserver.New` with the stub through `newTestServer`; no database).
  - `TestOpmeta_Load` (`opmeta_test.go`): 70 operations; 62 with a required bearer, 1 optional (`getHealth`), 7 none; every id in the flag lists exists; `SnakeName("getHistory") == "get_history"`, `SnakeName("issueToken") == "issue_token"`.
  - `TestOpmeta_UnknownSecurity`: the table knows the document's six schemes (`bearerAuth`, `oauth2`, `clientBasic`, `enrollmentToken`, `registrationToken`, `inspectorKey`), and the test asserts that this list equals `components.securitySchemes`; a document whose operation names any other scheme fails `Load`, naming the operation and the scheme.
  - `TestRule_api_10/unknown_route` (Review Focus 1): `GET /v1/nope`, `DELETE /livez`, `GET /v1/channels/`, `GET //v1/info` and `GET /v1/../v1/info` each answer a 404 `not_found` problem with `X-Request-Id`, never a redirect and never plain text.
  - `TestImplemented_UnknownName`: `New` fails naming the entry when `Implemented` holds a name that is no operationId.
  - `TestPrincipalContext` (`context_test.go`): `PrincipalFrom` on a bare context reports false; after `WithPrincipal` it returns the same value.
  - `TestRule_api_10`: for each problem this task can produce (413, a handler panic, a handler error, 501), the response has `Content-Type: application/problem+json`, the members `type` (`urn:agentmesh:problem:<code>`), `title`, `status` (equal to the HTTP status), `code`, `detail`, `retryable` and `request_id` (equal to the `X-Request-Id` header), and it validates against the spec's `Problem` schema.
  - `TestRule_api_11` (in `problem_test.go`): `Status` gives 400, 401, 403, 404, 409, 409, 409, 413, 422, 429, 500 and 503 for the 12 codes in the table's order and 501 for `not_implemented`; a code outside the list gives 500. `New` sets `Retryable` true for `rate_limited` and `internal` only.
  - `TestRule_api_12`: a handler returning `errors.New("dial tcp 10.1.2.3:5432: password=hunter2")` answers 500 with the fixed detail; the body holds neither the address nor the password.
  - `TestRule_api_20`: with a bound of 1024, on a stub operation, each case on HTTP/1.1 and on HTTP/2 (`httptest` with `EnableHTTP2` and `StartTLS`): a declared length of 1025 answers 413 `payload_too_large` at once; a body of undeclared length (chunked on HTTP/1.1, no `content-length` on HTTP/2) of 1025 bytes, and one of 10 MiB, answer 413 and the handler never ran; an undeclared 1024-byte body and a declared one reach the handler byte for byte with `BodyBytes` 1024. With a counting reader handed straight to the chain: the declared 1025 costs zero bytes read, and the undeclared 10 MiB at most 1025.
  - `TestBounds_SlowBody` (both protocols, a body timeout of 200 ms): a client that sends its headers and 3 bytes of a declared 100 and then stalls is answered `validation` with the fixed detail `request body could not be read` and its connection or stream is closed within 1 second; the handler never ran.
  - `TestBounds_DeadlineCleared` (both protocols): after a small body, a handler that holds its response for 4 times the body timeout answers 200 and its context was never canceled; a request without a body sets no deadline. (Probed while planning with Go 1.27.4: all three bounds tests' behaviors hold on both protocols.)
  - `TestBounds_UnreadBodyCloses` (HTTP/1.1): the 413 for a declared oversize carries `Connection: close`; the answer to a request whose body was read in full does not, and neither does the answer to a request without a body; `http.NewResponseController` still sets a read deadline through the wrapper.
  - `TestBounds_BufferGrowsWithBytes` (unit, on the unexported read function): with a declared length of 16 MiB and a reader that yields 3 bytes and then blocks, the buffer's capacity is under 64 KiB.
  - `TestRule_api_60`: without the header the response carries an id matching `^[A-Za-z0-9._-]{1,64}$`; a valid one is echoed; a 65-byte one, one with a space, an empty one and two header lines are each replaced by a new id; a problem's `request_id` and the log line's `request_id` equal the header.
  - `TestRule_health_01`: `GET /livez` answers 200 with an empty body, with no token and with no store constructed.
  - `TestBounds_BodylessOperation`: an operation whose spec declares no request body (`getLiveness`, and every GET) is never given to the body read: a `GET /livez` carrying a chunked body answers 200 at once with zero body bytes read (counting reader), on HTTP/1.1 (with `Connection: close`) and HTTP/2; so does a `GET /livez` declaring a `Content-Length` above the bound (the declared-length check, too, runs only for operations with a request body, so `/livez` answers only 200, health-01). GPT review of this plan, rounds 4 and 5.
  - `TestRule_log_02`: the request's log line is one JSON object with `time` matching `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`, `level`, `msg`, `request_id`, and for a problem its `code`.
  - `TestRule_log_03`: at log level `debug`, after a request carrying `Authorization: Bearer amtok_SENTINELSENTINELSENTINELSENTINELSENTINEL123` (a well-formed 49-byte token), the query `?access_token=amtok_SENTINELSENTINELSENTINELSENTINELSENTINEL123` and the body `SENTINEL-content`, no log line holds `SENTINEL`. The access log carries the method and the path and never the query string or a header value.
  - `TestRecover`: a panicking handler answers 500 `internal`, and the next request is served.
- [ ] **Step 3: Implement.** The chain so far: recover, request id (a malformed or repeated header is replaced before the generated code sees it), access log, the operation lookup, the declared-length check, the body read, then `api.HandlerWithOptions` on a new `http.ServeMux`. The operation lookup stands here, and not in Task 16, because the two checks after it need the table: the operation is found before anything is parsed, with `mux.Handler(r)` and its pattern; a request with no operation answers `not_found`. `ServeMux.Handler` returns a real pattern, with a redirect handler, for a path that is not clean (checked: `//v1/info` and `/v1/../v1/info` both report `GET /v1/info`), so a request whose path differs from `path.Clean` of itself is `not_found` before the lookup. The body read runs only for an operation whose spec declares a request body (`OpFrom(ctx).Spec`); a body sent to any other operation is never read, and the unread-body rule closes the HTTP/1.1 connection. Tasks 16, 18 and 19 put their header checks between the declared-length check and the body read, so the body is read only for a request that passed them. The declared-length check, for an operation with a request body: a `Content-Length` above the bound answers 413 at once, unread. The body read: a request with no body, or a declared length of zero, passes untouched and sets no deadline. Any other body is read once through `http.MaxBytesReader` at the bound, whose overflow answers 413, under a read deadline of `BodyReadTimeout` set with `http.ResponseController.SetReadDeadline` and cleared afterwards, so a response held open (part 2's `watch`) is not cut. The buffer grows with the bytes received and is never sized from the declared length; the bytes read become the request body and their count is `BodyBytes`. One mechanism owns the rule that an answer written while a body is unread or partly read carries `Connection: close` on HTTP/1.1, so the server closes instead of reading on: the declared-length check wraps the `ResponseWriter` (with `Unwrap`, so `http.ResponseController` still reaches the connection), and at the first header write it sets that header unless the request has no body or the body read has finished. It therefore covers every writer of the later tasks, `problem.Write` and `problem.WriteOAuth` alike. Every error path, the generated code's `ErrorHandlerFunc`, `RequestErrorHandlerFunc` and `ResponseErrorHandlerFunc` included, ends in `problem.Write`.
- [ ] **Step 4: Run** `make check`. Expected: pass.
- [ ] **Step 5: Hand to the controller** for the reviews and the commit `feat(http): problems, request ids, logging, operation table, body bound and /livez`.

### Task 16: The 501 check for unimplemented operations

**Database-touching:** no.

**Files:**
- Create: `internal/middleware/notimpl.go`
- Modify: `internal/httpserver/server.go`, `internal/middleware/logging.go` (the `operation` attribute)
- Test: `internal/httpserver/notimpl_test.go`

**Interfaces:**
- Consumes: `opmeta.Table`, `opmeta.Op`, `middleware.OpFrom`, the operation lookup and `newTestServer` (all Task 15); `httpserver.Deps.Implemented`.
- Produces: the 501 check in the chain; the log attribute `operation`.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_api_13/operation`: for every operation outside the stub's implemented set, a request to it answers 501 `not_implemented`, `retryable: false`, detail `The operation <name> is not implemented.`, the handler never ran (each request carries the helper's token, so the test holds unchanged once Task 18 adds authentication), a body that is not JSON changes nothing about the answer, and a counting reader shows that the chain read zero bytes of the body, declared or not. This is the operation half of api-13; the input half (an implemented operation given an unsupported member, parameter or value) is Task 17's `TestRule_api_13/input`.
  - `TestRule_api_13/oauth`: `POST /oauth/token` outside the implemented set answers a 501 problem, not an OAuth error body.
  - `TestImplementedSet`: every operation in `handlers.Implemented` answers something other than 501. (That `New` refuses an unknown name is Task 15's `TestImplemented_UnknownName`.)
  - `TestRule_api_06`: the log line's `operation` and the 501 detail carry the snake_case name.
- [ ] **Step 2: Implement.** The 501 check reads the operation that Task 15's lookup found. It sits after the request rate limit's place in the chain and before the body read, so it answers with the body unread (Task 18 fills the places before it, Task 17 the place after the read). Run `make check`. Expected: pass.
- [ ] **Step 3: Hand to the controller** for the reviews and the commit `feat(http): the 501 check for unimplemented operations`.

### Task 17: Request normalization and validation

**Database-touching:** no.

**Files:**
- Create: `internal/middleware/reqjson/names.go`, `normalize.go`, `merge.go`, `bytes.go`, `internal/middleware/validate.go`, `internal/middleware/unsupported.go`
- Modify: `internal/httpserver/server.go`, `internal/opmeta/opmeta.go` (`Input`), `internal/handlers/server.go` (`Unsupported`)
- Test: `internal/middleware/reqjson/reqjson_test.go`, `internal/httpserver/validate_test.go`

**Interfaces:**
- Consumes: `opmeta.Op.Spec`, `api.GetSwagger`, kin-openapi's `openapi3filter`.
- Produces, package `opmeta`: `type Input struct { Operation, In, Name string; Values []string }` (`In` is `body` or `query`; `Name` is a top-level body member or a query parameter; without `Values` the entry means the member or parameter itself, with them only those enumerated values). Added to `httpserver.Deps`: `Unsupported []opmeta.Input`; `var handlers.Unsupported []opmeta.Input` (empty in part 1). `New` refuses, naming the entry, one whose operation is not in `Implemented`, whose member or parameter the operation's schema does not define, or whose value that schema's `enum` does not list; so a 501 `detail` is built from the table alone and can only hold names and values the OpenAPI document defines: `The member <name> of <operation> is not implemented.` or `The value <value> of <name> is not implemented.`
- Produces, package `reqjson`: `func CheckNames(s *openapi3.Schema, raw []byte) []problem.MemberError`; `func Normalize(s *openapi3.Schema, raw []byte, mergePatch bool, keepEmpty []string) ([]byte, error)` (`keepEmpty` holds member paths such as `acl` and `entries[].permissions`, where an empty array is kept); `func ByteBounds(s *openapi3.Schema, body []byte) []problem.MemberError`; `func Merge(stored, patch map[string]any) (merged map[string]any, changed bool)` (RFC 7396 as api-04 states it. No operation of parts 1 and 2 calls it: the design's Middleware bullet puts JSON Merge Patch in the middleware, so it is built and unit-tested here, `TestRule_api_04/merge`, and its first caller arrives with tasks and memories. It is kept on purpose; a reviewer does not reject it as dead code).
- One order, on a body that Task 15's read has already bounded, and so after authentication, for an implemented operation that is not an OAuth endpoint: (1) query parameter names the operation does not define; (2) the body is a JSON object where the operation takes one, sent with a media type the operation defines; (3) member names on the request as sent (api-05, api-07: a server-managed member is simply one the schema does not define); (4) unsupported inputs (api-13), also on the request as sent: a listed member or parameter that is present, whatever its value, or a listed value of one, answers `not_implemented`; (5) normalization (api-04); (6) schema validation of parameters and the normalized body; (7) byte bounds (api-08); (8) the normalized body replaces the request body. The first step that fails answers with every error of that step: `validation` for all but step 4. Step 4 comes before normalization because normalization would erase a member sent as `null` or `[]` (GPT review of this plan, finding 4), and after steps 1 to 3 so that a request that is malformed as well answers `validation`. Nothing before the handler looks an object up, so the 501 cannot depend on whether one exists.

- [ ] **Step 1: Check the byte bounds in the spec.** api-08 says `maxLength` is an upper bound and the byte bound is the contract's. List every string schema whose description says "At most N bytes" with a `maxLength` other than N (a short script in the scratchpad). Expected: none, so the rule this task enforces is "a string of `maxLength` N holds at most N bytes". Any mismatch is reported to the controller as a contract gap and not decided here.
- [ ] **Step 2: Write the failing tests** (the HTTP ones use the stub's `createChannel`, `sendMessage`, `listChannels` and `updateTask` through `newTestServer`. Every test builds the server with an empty `Unsupported` list, except `TestRule_api_13/input` and `TestUnsupported_BadEntry`, which pass their own; so `tags: []` on `sendMessage` is normalized in `TestRule_api_04/create` and answers 501 only where the list names `tags`).
  - `TestRule_api_05`: `bogus` on `createChannel` answers `validation` with `errors[0].member == "bogus"`, also when its value is `null` or `""`; an unknown member inside an ACL entry is named with its path; `?zzz=1` on `listChannels` is named; `kind: "nope"` names `kind`; the handler ran in none of them.
  - `TestRule_api_07`: `id: 5`, `created_at: null` and `creator: ""` on `createChannel` are each refused naming the member.
  - `TestRule_api_04/create`: on `sendMessage`, `subject: ""`, `metadata: null` and `tags: []` all reach the handler absent, and `content: ""` (required) is `validation`; on `createChannel`, `acl: null` reaches the handler absent and `acl: []` as an ACL with no entries.
  - `TestRule_api_04/update`: on `updateTask` an omitted member is absent from what the handler sees, `priority: null` stays `null`, `description: ""` becomes `null`, `references: []` becomes `null`, `subject: null` (required) is `validation`, `metadata: {"k": null}` is kept as sent, and both `application/merge-patch+json` and `application/json` are accepted.
  - `TestRule_api_04/merge` (`Merge`): an omitted key keeps its value; `null` removes it; a map merges key by key and a `null` key is removed; an array replaces the old one; `changed` is false when the patch changes nothing.
  - `TestRule_api_08`: a member of `maxLength` N given N two-byte characters is refused naming it; N ASCII bytes pass.
  - `TestValidate_Schema`: a wrong type, a missing required member and 101 ACL entries (access-25) each answer `validation` naming the member; `detail` is at most 1024 bytes and holds no schema text.
  - `TestValidate_Body`: `[]`, `"x"`, broken JSON and an empty body where one is required each answer `validation`; so does a JSON body sent as `text/plain`, as `application/x-www-form-urlencoded` or with no `Content-Type`, and the handler ran in none of them (on the plain-HTTP loopback listener the media type is what stops a web page's form post, which needs no preflight).
  - `TestRule_api_13/input` (the stub, with the list: `sendMessage` body `tags`; `createChannel` body `kind` values `tasks` and `memory`; `listChannels` query `scope`; `listChannels` query `kind` values `tasks` and `memory`): `tags: ["a"]`, `tags: []` and `tags: null` each answer 501 `not_implemented`, `retryable: false`, with the member detail naming `tags`; `kind: "tasks"` answers 501 with the value detail and `kind: "chat"` reaches the handler; `kind: "nope"` is `validation` and no 501 ever holds it; `?scope=zzz` answers 501 naming `scope`, and the response does not hold `zzz`; `?kind=memory` answers 501. In every 501 the stub recorded no call, and `sendMessage` with `tags` to two different channel path values gives bodies equal but for `request_id`. A request with both `bogus` and `tags` answers `validation`.
  - `TestUnsupported_BadEntry`: `New` fails naming the entry for an operation outside `Implemented`, a member the schema lacks (`sendMessage` body `nope`) and a value outside the enum (`createChannel` `kind` value `nope`).
  - `TestUnsupported_PartOneEmpty`: `handlers.Unsupported` is empty, `handlers.Implemented` is `getLiveness` alone, and by the spec that operation takes no body and no query parameter. So part 1's binary has no input to refuse, and the proof against real objects is part 2's: `TestRule_api_13/input` in part 2's API suite, on both engines, one row per entry of `handlers.Unsupported`, each sent for an object that exists and for one that does not, with equal answers and no row changed.
  - `TestValidate_OAuthUntouched`: an OAuth operation in the implemented set receives its form body byte for byte, read under the same bound: with a bound of 1024, a 1025-byte form body of undeclared length answers 413.
  - `TestValidate_ExceptionsExist`: every `keepEmpty` path the middleware lists (`acl` for `createChannel`; `entries[].permissions` for `changeAcl`) exists in the spec.
- [ ] **Step 3: Implement.** Map keys (`metadata`, `context`) are not checked or normalized: their map schemas govern them. Run `make check`. Expected: pass.
- [ ] **Step 4: Hand to the controller** for the reviews and the commit `feat(http): request normalization and validation`.

### Task 18: The bearer middleware and rate limits

**Database-touching:** no.

**Files:**
- Create: `internal/ratelimit/limiter.go`, `internal/ratelimit/address.go`, `internal/middleware/ratelimit.go`, `internal/middleware/auth.go` (the bearer middleware, without the bound on lookups, which is Task 19's)
- Modify: `internal/httpserver/server.go`, `internal/httpserver/helper_test.go` (the fake authenticator)
- Test: `internal/ratelimit/limiter_test.go`, `internal/ratelimit/address_test.go`, `internal/httpserver/ratelimit_test.go`, `internal/httpserver/auth_test.go`

**Interfaces:**
- Consumes: `tokens.WellFormed`, `tokens.Hash` and `tokens.ErrNotFound` (Task 14: this task needs no database, but it needs Task 14 built); `access.WithPrincipal` and `access.Principal` (Task 15); `opmeta.Op.Bearer`, `RateExempt` and `AuthEndpoint`.
- Produces (moved here from Task 19 by the pre-flight scan, because the limits per identity and their tests need an identity): `type middleware.Authenticator interface { Lookup(ctx context.Context, hash string) (access.Principal, error) }` (`*tokens.Store` satisfies it); added to `httpserver.Deps`: `Auth middleware.Authenticator`. `New` refuses a nil `Auth` (a typed nil included) whenever the operation table holds an operation that takes a bearer, which the product's table always does, so a server built without an authenticator never serves a bearer operation unauthenticated. The helper of Task 15 gets a fake `Authenticator` that maps `validToken`, and the tokens a test adds, to identities and counts its calls.
- The bearer middleware of this task (api-34's first two sentences; identity-23). It acts only on an operation whose `Bearer` is required or optional, that is, one that takes `bearerAuth`. On every other operation (the enrollment token of `registerClient`, the registration token of `updateClient`, Basic on `issueToken` and `revokeToken`, `/livez`) an `Authorization` header is not read, judged, counted or refused here.
  - On a bearer operation: exactly one `Authorization` header, the scheme `Bearer` in any case, one space, the token. A required bearer that is absent answers `unauthenticated`. A token that is not well formed answers `unauthenticated` with no lookup.
  - An unknown, expired or revoked token (`tokens.ErrNotFound`) answers `unauthenticated`. Nothing is counted against an address, and no earlier failure changes a later answer. An optional bearer that is presented is judged the same way (health-03); `getHealth` without one goes on unauthenticated and stays unlimited (api-30). The principal goes into the context (`access.WithPrincipal`) and the log line's `identity`.
  - What this task leaves to Task 19: the lookup is not yet bounded or timed, and a `Lookup` error other than `tokens.ErrNotFound` answers `internal` through `problem.From`. The binary is first built in Task 21, so no server runs in this state.
- Produces, package `ratelimit`:
  - `func New(perMinute, maxKeys int, now func() time.Time) *Limiter`; `const DefaultMaxKeys = 100000`
  - `func (*Limiter) Allow(key string, cost int) (ok bool, retryAfter time.Duration)` (the check and the charge are one step under one lock); `func (*Limiter) Len() int`
  - `func SourceAddress(r *http.Request, trusted []netip.Prefix) string` (api-32)
- Produces, added to `httpserver.Deps`: `Limits struct { RequestsPerMinute, WriteBytesPerMinute, AuthPerMinute int }`; `TrustedProxies []netip.Prefix`.
- The limiter is a token bucket per key: capacity `perMinute`, refilled at `perMinute/60` a second, a new key full. `Retry-After` is the time until the cost is available, in whole seconds rounded up, at least 1. The table holds at most `maxKeys` keys and evicts the key idle longest. Callers bound any attacker-chosen part of a key before building it; part 2's (`client_id`, address) limit uses the same type. The limiter has two users in part 1, api-30's limits per identity and api-32's limit per address on the four authentication endpoints; bearer authentication draws on neither (api-34 has no count), so a failed bearer never spends a client's api-32 allowance. The limits on requests are judged on headers, before the 501 check. api-30's limit on bytes is charged after the body read, with `BodyBytes` (the bytes actually read), and answers 429 before validation.

- [ ] **Step 1: Write the failing unit tests** (an injected clock).
  - `TestLimiter_Bucket`: at 60 a minute, 60 calls pass, the 61st is refused with 1 second, and one more passes a second later.
  - `TestLimiter_Cost`: with 100 tokens left and a refill of 100 a second, a cost of 500 is refused with 4 seconds; a cost above the capacity is refused with 60 seconds.
  - `TestLimiter_Bound`: with `maxKeys` 3, after `a`, `b`, `c`, `a` again and then `d`, `Len() == 3`, `b` is gone and `a` kept its count.
  - `TestRule_api_32/source_address`: an untrusted peer is the address whatever `X-Forwarded-For` says; a trusted peer with `1.2.3.4` gives `1.2.3.4`; `1.2.3.4, 10.0.0.1` with `10.0.0.0/8` trusted gives `1.2.3.4`; all entries trusted gives the peer; `1.2.3.4, bogus, 10.0.0.1` gives the peer (never skipped); two header lines are read as one list in order; `2001:db8:1:2:a::1` and `2001:db8:1:2:b::2` give one key; no header gives the peer.
- [ ] **Step 2: Write the failing HTTP tests** (the helper's fake authenticator maps tokens to identities and counts its `Lookup` calls; unimplemented operations answer 501 when they pass the limiter, which also proves the order). The first nine are in `auth_test.go`, the rest in `ratelimit_test.go`.
  - `TestNew_RefusesNilAuth`: `New` with a nil `Auth` fails naming `Auth`, and so does a typed nil (a nil `*tokens.Store` inside the interface, which an `== nil` test would let through to panic at the first `Lookup`); with the fake it succeeds. No field of `Deps` turns the check off: `New` always loads the table from `api.GetSwagger` (security review of the pre-flight commit, note 4).
  - `TestRule_api_34/malformed`: a wrong prefix, 48 bytes, 50 bytes and a `+` in the token each answer 401 with zero `Lookup` calls.
  - `TestAuth_HeaderForms`: `bearer` in lower case is accepted; two `Authorization` headers, two spaces, the `Basic` scheme and a token in `?access_token=` each answer 401.
  - `TestRule_access_01/authentication_first`: a table over `opmeta.All()`, on a server whose helper is asked for no default token. Each of the 62 operations with a required bearer answers 401 with no token and with an unknown well-formed one, whether or not it is implemented and whatever its body, and no handler ran; `getHealth` answers 401 with an unknown one; an unknown route without a token answers 404. Every other test sends the helper's token, so this is the one that fails if the chain ever lets a bearer operation through (security review of the pre-flight commit, note 5).
  - `TestRule_api_34/no_lockout`: 200 unknown well-formed tokens and 200 malformed ones in a row from one address each answer 401; the next request from that address with a valid token is served; none of the 401 responses was a 429; and `POST /oauth/token` from that address has its full api-32 allowance.
  - `TestRule_api_34/scope`: an enrollment-shaped bearer on `registerClient`, Basic on `issueToken` and a bearer on `/livez` cause zero `Lookup` calls, and each answer is the one the operation gives without the header (501, 501, 200).
  - `TestRule_log_03/auth`: the 49-byte sentinel of Task 15 sent as an unknown token, as a valid one (the fake returns a principal), cut to 48 bytes (malformed) and in `?access_token=`, at level `debug`: no log line holds `SENTINEL`.
  - `TestRule_health_03`: `getHealth` with an unknown token answers 401; without a token it goes on (501).
  - `TestRule_api_13/order` (bodies are handed to the chain through a counting reader): a declared oversize answers 413 at once, with or without a token, with zero `Lookup` calls and zero bytes read. An undeclared 10 MiB body with no token, and with a malformed one, answers 401 with zero `Lookup` calls, zero handler calls and zero bytes read; with an unknown well-formed token it answers 401 after one `Lookup`, still with zero bytes read. An identity over its request limit answers 429 and an unimplemented operation 501, each with zero bytes read. On a stub operation with a valid token, an undeclared body of 1024 bytes reaches the handler byte for byte after one `Lookup`, and one of 1025 bytes answers 413 with the handler never called. A stub operation given an unsupported input (Task 17's list) answers 401 without a token and its 501 with one.
  - `TestRule_api_30`: with 3 requests a minute, identity A's first 3 requests (through two different tokens) pass and the 4th answers 429 `rate_limited`; identity B is unaffected; 10 `GET /livez` and 10 `getHealth` requests are never limited.
  - `TestRule_api_30/write_bytes`: with 2048 bytes a minute, two 1024-byte `sendMessage` bodies pass and a third answers 429; two 1024-byte bodies of undeclared length are charged the same way (`BodyBytes`, the bytes read, not `Content-Length`); a body sent to an operation outside `ContentWrite` is not charged, and neither is one whose request was refused before the read (401, the request limit's 429, 501). The charge is the bytes actually consumed, even when an overflow (413) or the read deadline ends the read early: with a fixed clock, `max_request_bytes` 1024 and a fresh allowance of 2048, a 2000-byte chunked body answers 413 (not 429) and is charged the 1025 bytes read, leaving 1023, so a following 1024-byte body answers 429; a body cut off by the read deadline after 600 bytes answers its timeout error and is charged 600. GPT review of this plan, round 4.
  - `TestRule_api_31`: every 429 carries `Retry-After`, an integer of at least 1, equal to the limiter's time rounded up.
  - `TestRule_api_32/every_attempt`: with 3 a minute, the 4th `POST /oauth/token` from one address answers HTTP 429 with the OAuth body `temporarily_unavailable`, `Retry-After` and `Cache-Control: no-store`; another address is unaffected; `registerClient`, `updateClient` and `revokeToken` are limited the same way; `getInfo` is not.
  - `TestRule_api_33`: two servers built with the same limit of 3 each pass 3 requests of one identity (6 in all).
- [ ] **Step 3: Implement** and run `make check`. Expected: pass.
- [ ] **Step 4: Hand to the controller** for the reviews and the commit `feat(http): bearer middleware and rate limits`.

### Task 19: The bound on token lookups, store errors as answers, and the API integration suite

**Database-touching:** yes (it adds no SQL, but `StoreProblem` decides how every store error class is answered and whether a retry is offered). The suite runs on Postgres, and in the release run on the ADB.

**Files:**
- Create: `internal/apitest/harness.go`, `internal/apitest/proxy.go`, `internal/apitest/auth_api_test.go` (tag `apitest`)
- Modify: `internal/middleware/auth.go` (the slots, the wait, the timeout, the store classes), `internal/httpserver/server.go`, `internal/httpserver/helper_test.go` (`AuthLookups`; a fake `Lookup` that can block), `Makefile` (`api-test`, the API row of `selected`)
- Test: `internal/httpserver/auth_test.go` (added to)

**Interfaces:**
- Consumes: Task 18's bearer middleware, `middleware.Authenticator` and `Deps.Auth`; `tokens.Store`, `opmeta.Op.Bearer`, `access.PrincipalFrom`, `storetest`.
- Produces, added to `httpserver.Deps`: `StoreClass func(error) dialect.Class`, `AuthLookups int` (`New` refuses a value below 1), `AuthLookupWait`, `AuthLookupTimeout time.Duration` (zero means `middleware.DefaultAuthLookupWait = 500 * time.Millisecond` and `DefaultAuthLookupTimeout = 5 * time.Second`). `serve` passes `db_max_open_conns / 2` (Task 21).
- Produces: `func httpserver.StoreProblem(c dialect.Class, commitUnknown bool) *problem.Error`, the one place a store error becomes an answer: `LockTimeout`, `LostConnection`, `SessionLimit`, `Serialization` and `Deadlock` are `unavailable` with `retryable: true`; an unknown commit outcome is `unavailable` with `retryable: false`; `UniqueViolation` is `conflict`; `Constraint` is `validation`; `Privilege`, `TxAborted` and `Other` are `internal`. A call site in part 2 may give a more exact answer; none may let a constraint error become a 500.
- Produces, package `apitest`: `func Start(t *testing.T) *Instance` and `func StartPair(t *testing.T) (a, b *Instance)` (two servers on one schema: two replicas); `type Instance struct { URL string; Client *http.Client; Env *storetest.Env; Logs *bytes.Buffer; Proxy *Proxy }`; `func (*Proxy) Stop()`, `func (*Proxy) Start()` (an in-process TCP forwarder in front of the database, to make an outage). `AGENTMESH_API_ENGINE` selects the engine (default `postgres`).
- Behavior added to Task 18's bearer middleware (api-34):
  - A well-formed token needs one of `AuthLookups` slots (a semaphore). The request waits up to `AuthLookupWait` for one and then answers `unavailable`, `retryable: true`, with the fixed detail `server busy`. A brief wait was chosen over an immediate refusal (the call the ruling left to this plan): a lookup takes milliseconds, so a burst of honest requests larger than the bound is absorbed instead of failed, and the wait is short and fixed, so waiting requests cannot pile up without limit.
  - The lookup runs under `AuthLookupTimeout`, on the request's own goroutine. Its slot is released exactly once, when the `Lookup` call has returned, whatever its outcome. A client that goes away cancels the context and nothing more: a lookup still unwinding in the driver keeps its slot until it returns, so the calls in flight never exceed the bound (GPT review, round 2, note 3). A request canceled while it waited for a slot never held one and releases none.
  - A store error of class `LostConnection`, `SessionLimit` or `LockTimeout` answers `unavailable` (`store unreachable`, retryable) through `StoreProblem`; so does the lookup's own timeout, which arrives as `context.DeadlineExceeded` while the request is still live and which `Classify` alone would call `Other`. Until this task those errors answered `internal`.
  - A request that needs no lookup takes no slot: a malformed or absent bearer, an operation without `bearerAuth`, `getHealth` without a token. `getHealth`'s 503 for a full bound is a response it already declares.

- [ ] **Step 1: Write the failing unit tests** (added to `auth_test.go`; the helper's counting fake `Authenticator`, here able to block).
  - `TestRule_api_34/cap`: with `AuthLookups` 2, a wait of 50 ms and a fake authenticator whose `Lookup` blocks until released, two requests are inside `Lookup`; a third answers 503 `unavailable`, `retryable: true`, detail `server busy`, after the wait, and the fake still counts 2 calls; across 20 concurrent requests no more than 2 calls are ever in flight; after the release a new request is served.
  - `TestRule_api_34/release`: the slot is free again after a lookup that succeeded, one that returned `ErrNotFound`, one that returned a `LostConnection` error and one that timed out (answered 503 `store unreachable`): after each, 2 further requests enter `Lookup` at once. With a fake that sees the cancellation and returns 200 ms later, a client that disconnects inside `Lookup` leaves its slot held for those 200 ms (a third request waits, and the calls in flight never pass 2) and free afterwards. A client that disconnects while waiting for a slot changes nothing: once the holders return, exactly 2 requests enter.
  - `TestRule_api_34/no_slot_needed`: with every slot held, a malformed bearer answers 401 at once, a request without a token answers 401 at once, `GET /livez` answers 200 and `getHealth` without a token goes on (501); an enrollment-shaped bearer on `registerClient` and Basic on `issueToken` are answered at once too (501, 501), since they take no slot.
  - `TestRule_health_03/bound`: with every slot held, `getHealth` with a well-formed token answers 503 after the wait.
  - `TestStoreProblem`: one row per class and the unknown-commit case, with the code, status and `retryable` above.
- [ ] **Step 2: Write the failing API tests** (`auth_api_test.go`, real store, runtime user).
  - `TestRule_identity_23`: a seeded token reaches the stub's `whoami` and returns the identity's name; a 1-second token answers 401 after 1.5 seconds; after the token row is deleted through instance A's store, instance B answers 401 on the next request; a retired identity's token answers 401.
  - `TestRule_api_30/shared_by_tokens`: two tokens of one identity share one limit.
  - `TestRule_api_34/pool`: with a pool of 4 (a bound of 2) and 50 concurrent requests bearing unknown well-formed tokens, `SQL().Stats().InUse`, sampled throughout, never exceeds 2; a request with a valid token sent meanwhile answers 200 or a retryable 503, never 429; and when the flood ends the same token answers 200.
  - `TestRule_api_12/store_outage` (Review Focus 2): with the proxy stopped, an authenticated request answers 503 `unavailable`, `retryable: true`, detail `store unreachable`, with no host or port in the body; `/livez` answers 200; with the proxy started again the same token answers 200, with no restart.
- [ ] **Step 3: Implement,** then add `make api-test`. The variable `AGENTMESH_API_ENGINE` (default `postgres`; any value but `postgres` and `oracle` is refused, naming it) names its one engine, and the recipe sets `AGENTMESH_TEST_ENGINES` to it, so `storetest` asks for that engine's key alone (left at its own default of both engines, it would fail the first run on the missing ADB key). On `postgres`: `scripts/dev-db.sh up`, then `scripts/with-keys.sh --scan .local/test-out AGENTMESH_TEST_PG_PW -- go test -tags apitest -p 1 ./internal/apitest/... ./cmd/...` through gotestsum. On `oracle`: `make preflight` first, and the key loaded is `AGENTMESH_TEST_ADB_PW`. Either way the same sentinel check of `.local/test-out/` as `store-test` follows. Its row in `selected`: `api/% internal/api/% internal/middleware/% internal/httpserver/% internal/problem/% internal/opmeta/% internal/ratelimit/% internal/handlers/% internal/access/% internal/secret/% internal/config/% internal/apitest/% cmd/%` → `api-test` (Postgres by default).
- [ ] **Step 4: Run** `make api-test` and `make check`. Expected: pass.
- [ ] **Step 5: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(http): bounded token lookups, store errors as answers and the API integration suite`.

### Task 20: The access decision point

**Database-touching:** no.

**Files:**
- Create: `internal/access/decide.go`, `internal/access/table.go`
- Test: `internal/access/decide_test.go`

**Interfaces:**
- Consumes: `access.Principal` and `access.Kind` (Task 15), `problem.Code`, `opmeta.SnakeName` (tests only, Task 15). Nothing of Task 14 or of any other store task.
- Produces:
  - `type Permissions uint8` (`Read`, `Write`, `Admin`, `Relay`); `type Entry struct { IdentityID int64; Group string; Permissions Permissions }`
  - `func Effective(p Principal, acl []Entry) Permissions` (access-02, access-03, access-11)
  - `func CanSeeIdentity(p Principal, targetKind Kind, targetAdmin bool, targetScope *int64) bool` (access-30)
  - `func OutsideScope(p Principal, op string, channelScope *int64, inboxOfVisibleIdentity bool) bool` (access-01 step 2, access-22)
  - `type Facts struct { OutsideScope, Visible, OwnSession, HasSubscription, ChannelCreationAdminsOnly bool; Held Permissions }`
  - `func Decide(p *Principal, op string, f Facts) (Decision, error)`; `type Decision struct { Allowed bool; Code problem.Code; Missing string }`; `var ErrNoRow error`
- The table has one row for each of the slice's 26 operations (the design's part 2 list) and `get_liveness`, keyed by the snake_case name, each with what the contract's access table requires: open; authenticated; administrator; see; `read`; `write`; own session; the unsubscribe rule (access-15); the creation setting (access-16). An operation with no row is `ErrNoRow`, never an allow.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_access_01`: for an operation that needs `write`, the first failing step decides: no principal → `unauthenticated`; outside the scope → `not_found`; not visible → `not_found`; visible without the permission → `forbidden` with `Missing == "write"`.
  - `TestRule_access_03`: `Effective` is the union of the entries naming the identity, `everyone`, `admins` for an administrator and `humans` for a human; `TestRule_access_11`: an administrator holds `Admin` on a channel with no entry for it, and neither `Read` nor `Write`.
  - `TestRule_access_13` and `_14`: an unseen channel is `not_found` and a seen one without the permission is `forbidden`, for `get_channel`, `get_history`, `send_message` and `subscribe`.
  - `TestRule_access_15`: `unsubscribe` on an unseen channel is allowed with a subscription and `not_found` without one.
  - `TestRule_access_16`: `create_channel` is allowed to anyone when creation is open and only to administrators otherwise (`forbidden`).
  - `TestRule_access_22`: a scoped agent's `send_message` to the inbox of an identity it may see is not outside its scope; any other operation on that inbox is.
  - `TestRule_access_30`: the visibility table (unscoped caller; human, administrator and same-scope targets; an agent of another scope).
  - `TestRule_access_40`: another identity's session is `not_found` for `receive`, `watch`, `touch_session` and `close_session`.
  - `TestRule_access_42`: each administrator row refuses a non-administrator with `forbidden`.
  - `TestTable_CoversSlice`: each of the 27 names has a row and is an operation of the spec (`opmeta.SnakeName`); `Decide` for `create_task` returns `ErrNoRow`.
- [ ] **Step 2: Implement** and run `make check`. Expected: pass. These are the decision's unit proofs; part 2 proves the same rules through the API on both engines.
- [ ] **Step 3: Hand to the controller** for the reviews and the commit `feat(access): the access decision point`.

### Task 21: The server binary: configuration, `serve`, `admin schema apply`

**Database-touching:** yes (pool settings, the start checks and the applier command are wired here).

**Files:**
- Create: `internal/config/config.go`, `cmd/agentmesh-server/main.go`, `serve.go`, `admin.go`, `listen.go`
- Test: `internal/config/config_test.go`, `cmd/agentmesh-server/listen_test.go`, `cmd/agentmesh-server/serve_test.go`, `cmd/agentmesh-server/serve_api_test.go` (tag `apitest`)

**Interfaces:**
- Consumes: `httpserver.New`, `handlers.Server`, `handlers.Implemented`, `store.Open`, `store.CheckStartup`, `tokens.NewStore`, `wake.Start`, `applier.Apply`, `applier.NewHolder`, `schema.Load`, `Dialect.Catalog`.
- Produces: `agentmesh-server serve --config <file>`; `agentmesh-server admin schema apply --config <file> [--take-over <holder>]`; `agentmesh-server version`. Exit status 0, 1 (failure) or 2 (usage: an unknown command or flag, named).
- Produces: `func config.Load(path string, env []string) (Config, error)`. The file is YAML with these flat keys; `AGENTMESH_SERVER_<KEY>` in the environment overrides a key; an unknown key or an unknown `AGENTMESH_SERVER_` variable fails the start naming it.

  | Key | Default | Rule |
  |---|---|---|
  | `listen` | `127.0.0.1:8420` | `<IP literal>:<port>` or `unix:<absolute path>` |
  | `tls_cert_file`, `tls_key_file` | none | both or neither |
  | `log_level` | `info` | `debug`, `info`, `warn`, `error` |
  | `max_request_bytes` | 1048576 | 1024 to 16777216 |
  | `rate_requests_per_minute` | 600 | at least 1 |
  | `rate_write_bytes_per_minute` | 8388608 | at least `max_request_bytes` |
  | `rate_auth_per_minute` | 30 | at least 1 |
  | `trusted_proxies` | empty | a list of CIDR prefixes |
  | `db_engine` | required | `postgres`, `oracle` |
  | `db_connect`, `db_user`, `db_password_file` | required | the connect string carries no credentials: one with a userinfo part or a `password` parameter is refused naming the key, never the value; there is no inline password key |
  | `db_wallet_dir` | none | Oracle only |
  | `db_owner` | required | `^[a-z][a-z0-9_]{0,29}$` |
  | `db_runtime_role` | none | required by `admin schema apply`; same pattern |
  | `db_max_open_conns` | 10 | 2 to 100; half of it, rounded down, is the bound on server-token lookups (api-34) |
  | `db_max_idle_conns` | 2 | 0 to `db_max_open_conns` |
  | `db_conn_max_lifetime_seconds` | 1800 | at least 1 |
  | `db_conn_max_idle_seconds` | 300 | at least 1 |
  | `wake_poll_interval_milliseconds` | 250 | 1 to 500 |

- `serve` starts in this order and stops at the first failure with one line naming it: configuration; the listener rule; `store.Open` (a database that cannot be reached is `store unreachable`, exit 1, with no host in the message); `store.CheckStartup` (the login owns the schema; the schema version, naming both versions); the wake poller; the listener. It shuts down on `SIGTERM` or `SIGINT` within 10 seconds.
- The listener rule (design, TLS): with a certificate and key the server speaks TLS 1.2 or newer. Without them it starts only on a Unix socket or on an address whose parsed IP is loopback (`127.0.0.0/8`, `::1`); `listen` never takes a host name, `localhost` included, so the rule is always judged on a parsed IP. The Unix socket is created under a umask of 077, so it has mode 0600 from the moment it exists (a `chmod` after the bind would leave a window); a stale socket at the path is replaced, and a path that exists and is not a socket is refused naming `listen` and left as it is. `http.Server` has `ReadHeaderTimeout` 10 seconds, `IdleTimeout` 120 seconds and `MaxHeaderBytes` 65536; it has no `ReadTimeout`, because Task 15's deadline bounds every body read, and no write timeout (part 2's `watch` holds responses open).
- `admin schema apply` prints its holder name before the first statement, then the versions and the statement count (`applied 0 -> 1, <n> statements`). A held lease prints the holder and its expiry and exits 1 with nothing changed; when that lease has expired, the message adds the command `agentmesh-server admin schema apply --config <file> --take-over <holder>` and says to confirm first that the old run has stopped. The command never takes over by itself.

- [ ] **Step 1: Write the failing unit tests.**
  - `TestConfig_Defaults`; `TestConfig_UnknownKey` and `_UnknownEnv` (each names the item); `TestConfig_EnvOverrides`; `TestConfig_Bounds` (one row per rule of the table that can be broken, each naming the key: `db_engine: mysql`, `db_max_open_conns: 1`, and `db_password: SENTINEL-pw-7f3a`, a `db_connect` with `user:SENTINEL-pw-7f3a@` and one with `password=SENTINEL-pw-7f3a`, whose errors name the key and never hold the sentinel); `TestConfig_PasswordFile` (a trailing newline is trimmed; the value is in no error text).
  - `TestListenRule`: plain HTTP is accepted for `127.0.0.1:8420`, `127.8.9.1:1`, `[::1]:8420` and `unix:/tmp/x.sock`; refused, naming `listen`, for `0.0.0.0:8420`, `192.168.1.5:8420` and `[::]:8420`, which are all accepted with TLS; `localhost:8420` and `:8420` are refused with or without TLS, because `listen` takes an IP literal.
  - `TestServe_TLSMinVersion`: a client capped at TLS 1.1 fails the handshake and one at TLS 1.2 succeeds (the test makes its own certificate).
  - `TestServe_UnixSocket`: the socket has mode 0600 as soon as the listener returns (no `chmod` is called) and `/livez` answers 200 over it; a stale socket at the path is replaced; a regular file at the path fails the start naming `listen` and is unchanged.
  - `TestServe_SlowBodyClosed`: through the real listener code, serving the stub with a fake authenticator, over HTTP/1.1 and over HTTP/2 with TLS, with the body timeout set to 200 ms: a request with a valid token that stalls after part of its body is closed within 1 second.
  - `TestServe_UnreadBodyClosed`: the same server over HTTP/1.1: a request with no token that keeps sending a body of undeclared length is answered 401 with `Connection: close` in under 200 ms (the server did not read on first) and its connection is closed within 1 second; with `rate_auth_per_minute` 1, so is the second `POST /oauth/token` that keeps sending a body, answered 429 with the OAuth body (`problem.WriteOAuth`).
  - `TestServe_SlowHeaderClosed` (Review Focus 5): with the header timeout set to 200 ms, a connection that sends half a request line is closed by the server within 1 second.
  - `TestCLI_Usage`: an unknown command, an unknown flag and a missing `--config` each exit 2 naming the item.
- [ ] **Step 2: Write the failing API tests** (`serve_api_test.go`, Postgres, the runtime user and an extra owner).
  - `TestServe_Starts`: `/livez` is 200; a seeded token on an unimplemented operation answers 501; cancel stops the server within 10 seconds.
  - `TestServe_VersionMismatch`: with the stored version one lower, the start fails and the message holds both numbers.
  - `TestServe_RefusesOwnerLogin`: a configuration with the owner's login fails naming the reason.
  - `TestServe_StoreUnreachable`: with the proxy stopped the start fails with `store unreachable` and the output holds neither host nor port.
  - `TestAdminSchemaApply`: on an empty owner the command exits 0 and prints its holder and `0 -> 1`; again, `1 -> 1, 0 statements`; with a live lease of another holder it exits 1 naming that holder; with an expired lease of another holder a plain run exits 1, changes nothing and prints that holder and the `--take-over` command; `--take-over` of a live lease exits 1; of the expired one, 0.
- [ ] **Step 3: Implement** and run `make api-test` and `make check`. Expected: pass.
- [ ] **Step 4: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(server): configuration, serve and admin schema apply`.

### Task 22: The local TLS script

**Database-touching:** no.

**Files:**
- Create: `scripts/local-tls.sh`, `scripts/tests/local-tls.test.sh`

**Interfaces:**
- Produces: `~/.keys/agentmesh-dev-ca.key` and `~/.keys/agentmesh-dev-server.key` (mode 0600); `.local/tls/ca.crt` and `.local/tls/server.crt` (public). The CA certificate is name-constrained to `localhost`, `127.0.0.1` and `::1`, with critical basic constraints `CA:TRUE, pathlen:0` and the key usages `keyCertSign` and `cRLSign`; the server certificate names the same three in its subject alternative names and has `CA:FALSE` and the extended key usage `serverAuth` alone. Task 23 mounts the server key; part 3's client profile trusts `ca.crt`.

- [ ] **Step 1: Write the failing self-test** (temporary `AGENTMESH_KEYS_DIR` and `AGENTMESH_LOCAL_DIR`; one line per case and a count).
  1. First run: the four files exist; both keys have mode 600; `openssl verify -CAfile ca.crt server.crt` succeeds; the CA certificate shows critical name constraints for the three names and `pathlen:0`; the server certificate shows `CA:FALSE` and `serverAuth` only.
  2. Second run: the SHA-256 of all four files is unchanged.
  3. `server.crt` deleted: the server key and certificate are regenerated and the CA files are unchanged.
  4. The CA certificate deleted: all four files are regenerated (the old server certificate would not chain).
  5. A server certificate that expires within a day (made with `AGENTMESH_TLS_SERVER_DAYS=0`): the next run replaces it.
  6. A certificate with `evil.example` in its subject alternative names (not only its common name), signed with the test CA key, fails `openssl verify` against `ca.crt`; so does a certificate issued by the server certificate's key (`CA:FALSE`).
  7. A key file that exists with mode 644 fails the run naming the file and changes nothing.
  8. Two runs at once: the second fails naming the lock directory; the first completes.
- [ ] **Step 2: Write `scripts/local-tls.sh`:** preconditions (OpenSSL 3.0 or newer and not LibreSSL, `~/.keys/` with mode 700); a `mkdir` lock; keys created under `umask 077`; the CA valid 3 years and the server certificate 1 year; a file is regenerated only when it is missing or `openssl x509 -checkend 86400` fails; no key content is printed.
- [ ] **Step 3: Run** `bash scripts/tests/local-tls.test.sh` (expected `8 run, 8 passed, 0 failed`) and `make check`.
- [ ] **Step 4: Hand to the controller** for the reviews and the commit `feat(scripts): local CA and server certificate`.

### Task 23: The container image and the compose setup

**Database-touching:** yes (it creates database roles and applies the schema in the local Postgres).

**Files:**
- Create: `deploy/Dockerfile`, `deploy/server.yaml`, `deploy/apply.yaml`, `scripts/dev-up.sh`, `scripts/dev-down.sh`, `scripts/tests/dev-up.test.sh`
- Modify: `deploy/compose.yaml` (the `schema-apply` and `server` services), `scripts/dev-db.sh` (the development database and roles), `Makefile` (`image`, `dev-up`, `dev-down`; the row `deploy/Dockerfile` → `image`)

**Interfaces:**
- Consumes: `agentmesh-server` (Task 21), `scripts/local-tls.sh`, `scripts/dev-db.sh`, `scripts/with-keys.sh`.
- Produces: the image `agentmesh-server:dev`; the stack `agentmesh-dev` with the server at `https://localhost:8421`; `~/.keys/AGENTMESH_DEV_PG_OWNER_PW` and `~/.keys/AGENTMESH_DEV_PG_APP_PW` (Task 4 made `AGENTMESH_DEV_PG_SUPER_PW`); in Postgres the database `agentmesh_dev`, the owner login `agentmesh_owner` with its schema, the runtime login `agentmesh_app` and the role `agentmesh_runtime`.

- [ ] **Step 1: Write the failing smoke test `scripts/tests/dev-up.test.sh`** (it runs `scripts/dev-up.sh` and asserts; local Docker is pre-approved).
  1. `curl --cacert .local/tls/ca.crt https://localhost:8421/livez` answers 200; the same without `--cacert` fails on the certificate.
  2. `https://localhost:8421/v1/whoami` without a token answers 401 with `application/problem+json`.
  3. `docker compose -p agentmesh-dev port server 8421` and `port postgres 5432` both start with `127.0.0.1:`.
  4. The server container's mounts hold exactly one path from `~/.keys/`, the file `agentmesh-dev-server.key`, read-only; no mount is the `~/.keys/` directory; no container mounts the CA key; the key file's mode on the host is still 600.
  5. Every `FROM` line of `deploy/Dockerfile` and every `image:` of `deploy/compose.yaml` that is not built locally carries `@sha256:`.
  6. The binary in the image is static: the build stage's `go version -m` output shows `CGO_ENABLED=0`, and the final image has no shell.
  7. A second `scripts/dev-up.sh` exits 0 and the container ids are unchanged; after `scripts/dev-down.sh` and `dev-up.sh`, the `schema-apply` log says `0 statements`.
  8. The server's log lines are JSON. The logs of all three containers (`server`, `schema-apply`, `postgres`), written to `.local/test-out/dev-up/`, pass `with-keys.sh --scan` for the four password keys (super, test, owner, app).
  9. Secrets by service (`docker compose config --format json`, written to `.local/test-out/dev-up/compose-config.json` and so inside test 8's scan; confirm while building that the installed Compose prints a secret taken from the environment by its variable's name and not by its value, and if it prints the value, read the services' secret lists from `deploy/compose.yaml` instead and write no such file): `server` receives the app password alone, `schema-apply` the owner password alone, `postgres` the superuser password alone; no container's `Config.Env` in `docker inspect` holds any of the four values (compared in the script, printing nothing); the `server` container's mounts hold no owner-password secret and no CA key; `deploy/server.yaml` has no `trusted_proxies` key.
  10. A dead apply: with the stack down and the lease row set through SQL to a holder `h1` and an expired time, `scripts/dev-up.sh` exits nonzero, prints `h1` and the take-over command, and starts no `server`; `scripts/dev-up.sh --take-over h1` then succeeds. `dev-up.sh` never takes over by itself.
  11. The development owner, its login and the runtime role are created by the Postgres superuser over the container's local socket, never through `am_test_admin`'s login: after `dev-up.sh`, `pg_has_role('am_test_admin', 'agentmesh_owner', 'MEMBER')` is false (security review of this plan, round 5).
- [ ] **Step 2: Write `deploy/Dockerfile`:** a build stage on the official Go 1.27 image and a final stage on a distroless static, non-root image, both by digest; `CGO_ENABLED=0 go build -trimpath` of `./cmd/agentmesh-server`; the context excludes `.local/` (`.dockerignore`, Task 2). After any Dockerfile edit, `docker build` runs before the tests; an unexpected failure is checked against `.dockerignore` and stale layers (`--no-cache`) first.
- [ ] **Step 3: Extend compose and the scripts.** `schema-apply` runs `admin schema apply` once as the owner and `server` starts only after it completed; `server` listens on `0.0.0.0:8421` inside the container with TLS and is published on 127.0.0.1 only. Passwords reach the containers as compose secrets taken from the environment that `scripts/with-keys.sh` loads, each service declaring only its own (the split between owner and runtime user means nothing if the server can read the owner's password); none is an environment variable of a container; the server key is a read-only bind of the one file, and the server's user is the host user's id so the mode need not be loosened. `scripts/dev-up.sh` checks its preconditions, runs `local-tls.sh` and `dev-db.sh up` (which now also makes the development database, logins and role idempotently and sets their passwords from the key files as verifiers, as in Task 4), builds and starts; `--take-over <holder>` is passed through to `schema-apply` and to nothing else. `scripts/dev-down.sh` stops the stack and keeps the volume; `--purge` removes it. The gateway address is never put in `trusted_proxies`.
- [ ] **Step 4: Run** `bash scripts/tests/dev-up.test.sh` (expected `11 run, 11 passed, 0 failed`) and `make check`.
- [ ] **Step 5: Hand to the controller** for the reviews (`oracle-db-admin` included) and the commit `feat(deploy): container image and local compose with TLS`.

### Task 24: The selection map, `make release-check` and the deployment notes

**Database-touching:** yes for the review (it decides which database suites run); it adds no SQL.

**Files:**
- Modify: `Makefile`, `docs/test-databases.md`
- Create: `docs/deployment.md`

**Interfaces:**
- Consumes: every suite target of the earlier tasks.
- Produces: the complete `selected` map; `make release-check`.

- [ ] **Step 1: Complete the map.** The rows, each one `$(filter ...)` line (the reset design's table):

  | Changed paths | Runs |
  |---|---|
  | `docs/%`, `%.md`, `LICENSE`, `.gitignore` | nothing beyond `lint` |
  | `internal/store/tokens/%` only | `store-test-tokens` (that aggregate, both engines) |
  | any other `internal/store/%`, `internal/access/%`, `internal/secret/%`, `tools/dbreset/%`, `tools/adbsetup/%`, `tools/pgscram/%`, `deploy/compose.yaml`, `scripts/dev-db.sh`, `scripts/test-preflight.sh`, `go.mod`, `go.sum` | `store-test` (both engines) |
  | `api/%`, `internal/api/%`, `internal/middleware/%`, `internal/httpserver/%`, `internal/problem/%`, `internal/opmeta/%`, `internal/ratelimit/%`, `internal/handlers/%`, `internal/access/%`, `internal/secret/%`, `internal/config/%`, `internal/apitest/%`, `cmd/%`, `go.mod`, `go.sum` | `api-test` (Postgres); CATS joins this row in part 2 |
  | `scripts/%`, `Makefile` | `scripts-test` |
  | `deploy/Dockerfile`, `.dockerignore` | `image` |
  | any other `%.go`, or any path no row names | everything: `store-test`, `api-test`, `scripts-test` |

  `preflight` has one caller per suite and none in `check`: `store-test` runs it first (Task 6), and so does `api-test` on Oracle (Task 19). So whenever a selected row reaches the ADB, a stopped ADB is started and a reclaimed one fails the gate with the provisioning command.
- [ ] **Step 2: Verify with `make selected-print`** (it runs nothing): `CHANGED=docs/x.md` prints nothing; `internal/store/dialect/dialect.go` prints `store-test`; `internal/store/tokens/store.go` prints `store-test-tokens`; `internal/middleware/auth.go` prints `api-test`; `api/openapi.yaml` prints `api-test`; `go.mod` prints `store-test api-test`, and so do `internal/access/principal.go` and `internal/secret/secret.go`; `scripts/dev-up.sh` prints `scripts-test`; `deploy/Dockerfile` prints `image`; and (Review Focus 3) `internal/newpkg/x.go` and `somefile.txt` each print `store-test api-test scripts-test`.
- [ ] **Step 3: Add `make release-check`:** `lint`, `generate-check`, `unit`, `vuln`, `scripts-test`, `store-test` on both engines, `api-test` on Postgres, `api-test` again with `AGENTMESH_API_ENGINE=oracle` (the release run repeats it on the ADB; that run loads the ADB key and runs `preflight`, Task 19; if go-ora refuses the ADB through the in-process forwarder of `apitest`, because of the wallet's server-name match, report it to the controller: the outage tests are not skipped on a guess, and the repair is never to turn the server-name match off, in the test connect string or anywhere else, because that match is what ties the connection to the bound database), the unit tests once more in a Linux container of the pinned Go image, `image`, and the compose smoke test.
- [ ] **Step 4: Write `docs/deployment.md`:** the schema owner, the runtime user and the runtime role, and what each may do; `admin schema apply` with the replicas stopped; the lease, what an overlapping or dead run leaves and the `--take-over` procedure; that a login with `ANY` privileges or DBA rights escapes the owner check; the message of a plain apply that meets an expired lease; TLS and the loopback rule; the default `listen` address, 127.0.0.1:8420, which is kept as the product's default, and that a machine where another local service already holds that port sets `listen` to another; the configuration keys; per-replica rate limits; the sessions one replica uses, `db_max_open_conns` plus one for the wake poller, with one more while `admin schema apply` runs, and that the sum over all replicas must stay under the database's session limit (the ADB's measured one is in `docs/test-databases.md`); the bound on server-token lookups (half the pool, a 503 `server busy` when it is full, no lockout); that a proxy absent from `trusted_proxies` puts every client behind it in one api-32 bucket for the authentication endpoints, as Docker's gateway does for the local stack (bearer authentication has no bucket); that no body is read before authentication on an operation that takes a bearer, while the token and registration endpoints read up to `max_request_bytes` before they can know the client, under api-32's limit per address and the 30-second read deadline; that `max_request_bytes` bounds the payload admitted for a request and not the memory it takes (the reader can hold one byte more, and a growing buffer has spare capacity), so the process is sized with headroom; the manual step when a resumed check constraint cannot be verified (drop it, then apply again with `--take-over`). Verify it carries no private detail: `bash scripts/public-scan.sh` passes.
- [ ] **Step 5: Run** `make check`, then `make release-check`. Expected: both pass; every store task is done on both engines; `CLAUDE.md` says `Done gate: \`make check\``.
- [ ] **Step 6: Hand to the controller** for the reviews (`oracle-db-admin` included), the commit `feat: selection map, release check and deployment notes`, the whole-branch review, and the report to Eric, who decides on the merge.

## Self-Review

**Coverage of the design's part 1, bullet by bullet**

| Design bullet | Task |
|---|---|
| Contract change first: `not_implemented`, shared 501, out-of-scope inputs, per-replica limits, bounded token lookups | 1 (rules), 15 and 16 (501 for operations), 17 (501 for inputs), 18 (per replica, no lockout), 19 (the lookup bound) |
| Generator, checked against the whole spec, ADR | 2 |
| Middleware, once each | 15 (ids, logging, the operation table, the body read with its bound and deadline, problems, the access context), 16 (501), 17 (unknown members, normalization, merge patch), 18 (the bearer middleware, rate limits, bounded tables), 19 (the lookup bound, store errors as answers) |
| One access decision point | 20 |
| Store: `database/sql`, pgx, go-ora, the seam, error classes, engine modules | 4, 5 |
| Locks: two mechanisms | 12 (transactional), 10 (the committed lease) |
| Contended rows | 12 |
| Wake: one poll, own connection, at most 500 ms, the global watch counter | 13 (the per-session generation and `replaced` need part 2's sessions table) |
| Tokens: a lookup per request, no cache, unique hash, one stored form | 14, 18, 19 |
| Schema: hand-written DDL, numbered files, version table; applied by the admin command | 9, 10, 21 |
| Runtime user and name resolution; grants; `serve` refuses the owner's login and a version mismatch | 4 (connector, owner pattern), 10 (grants), 11 (checks, runtime-user test) |
| The applier: lease, fencing, progress, resume with the catalog check, take-over, pinned session, lock timeouts, catalog parity, build versus adopt | 9 (parity, build versus adopt), 10 |
| Only the tables the slice uses | 9 holds part 1's share; the rest, the `jti` table included, is part 2's |
| Test databases: run schemas, owner and runtime users, roles, serial server-wide tests, passwords, reset tool, preflight, sentinel credentials, pool caps, session-limit class | 4 (harness, pool), 5 (classes), 6 (preflight), 7 (session figures), 8 (reset) |
| Test-selection map and the Done gate | 2 (gate), 4, 14, 19 (rows), 24 (complete map, `release-check`) |
| Server binary: `serve`, `admin schema apply`, configuration, `/livez` | 15 (`/livez`), 21 |
| TLS and the loopback rule | 21 |
| Container and compose | 23 |
| Local TLS, keys in `~/.keys/` | 22, 23 |
| Test ADB: script, grants, acceptance step, notes | 3, 6 |
| Order and gates: the ADB script early, the sync point | 3, 7, the ADB sync rule |
| Notes for the builder (security): `go.sum`, digests, `govulncheck` | 2, 23 |
| Notes for the builder (Oracle), round 4 | 5 (lost connection, constraint class), 8 (RAC kill, ORA-01940, identity value), 9 (descriptors, `USER_*`, `CHAR_USED`), 10 (take-over, clock types), 11 (ownership check, privilege errors), 12 (lock timeout class) |

**Step scan, types and proportion:** every step names its files, signatures, test names and values; no step leaves a choice open. Names used across tasks were checked against their Interfaces blocks: `store.Config`, `store.Open`, `dialect.Dialect`, `dialect.Class`, `storetest.Env`, `schema.File`, `applier.Options`, `counters.Bump`, `wake.Start`, `tokens.Store`, `access.Principal`, `problem.Error`, `opmeta.Op`, `httpserver.Deps`, `ratelimit.Limiter`, `secret.String`, `opmeta.Input`, `middleware.Authenticator`, `storetest.CheckTarget`, `Env.ExtraOwner`, `Dialect.Catalog`. A pre-flight scan of 2026-12-07 then checked every producer against its consumers and every task against itself; its rulings are applied, and the last table below says where each went. After the revisions of 2026-12-07 the plan has about twice the lines of the whole design (547); it holds signatures, test names, assertions and exact values, and no function body.

**Gaps and contradictions found in the frozen inputs (listed, not resolved)**

1. The design says both "contract change first" and "the ADB script is part 1's first task". This plan follows the later instruction: contract (Task 1), skeleton (Task 2), ADB script (Task 3).
2. Resolved by the controller: the design's "a shared 501 response is added to every operation" met health-01, by which `/livez` answers only 200. Task 1 adds the 501 to the other 69 operations.
3. The 501 body on the OAuth endpoints is not stated; api-11 gives them RFC error bodies. Task 1's api-13 text makes `not_implemented` a problem everywhere (proposal).
4. Whether an invalid body on an unimplemented operation answers 400 or 501 is not stated. Task 1's api-13 text says 501, before the body is parsed (proposal).
5. Resolved by Eric's ruling of 2026-12-07: api-34 bounds the server-token lookups a replica runs at once and has no count per address and no lockout. Left to this plan and stated in "File structure and builder's decisions": the bound is half the pool, a request waits up to 500 ms for a slot and then answers a retryable `unavailable`, and a lookup runs for at most 5 seconds.
6. Resolved by the controller: `issueToken`, `revokeToken`, `openSession` and `receive` take a body but declared no 413; Task 1 adds it.
7. No rule says what a request for an undefined path or method answers. This plan answers the `not_found` problem.
8. What `serve` does when the database cannot be reached at start is not stated. This plan refuses to start (`store unreachable`).
9. The design names the command `agentmesh admin schema apply`; identity-60 names the binary `agentmesh-server`. This plan uses `agentmesh-server`.
10. The design gives the lease clock as `now()` on Postgres; issue #2 says `clock_timestamp()`, never `now()`. This plan uses `clock_timestamp()` everywhere, in the scalar-subquery form of `Dialect.Now()`.
11. The reset tool is to drop by "age", but Postgres records no creation time for a schema or role, and Oracle none for a role. This plan puts the creation time in the run id on both engines; the `ALL_USERS.CREATED` grant is still made and checked.
12. The Unix socket's mode is not stated (security review, round 2, note 5). This plan uses 0600.
13. The design lists identities and tokens among the slice's tables without assigning them to a part. Part 1 creates `identities` (the columns the access context reads) and `server_tokens`, because bearer authentication needs them; part 2 adds the rest.
14. `UpdateTaskRequest.blocks` is an array that does not admit `null`, while api-04 turns `blocks: []` in an update into `null`. Tasks are outside this slice; listed for the tasks slice.
15. Resolved: the design's Middleware bullet now reads "the per-address limit on the authentication endpoints (api-32)" (security review, round 2, note 3).
16. api-13 does not say how a member counts as carried. Task 1's text judges it on the request as sent, as api-04 judges an unknown member, so `tags: null` answers 501 (proposal, for Eric's reading of the rule text).
17. `db_max_open_conns` now has a minimum of 2, so that api-34's bound is below the pool (the design gives no minimum).
18. Eric's ruling of 2026-12-07 on request bodies (nothing is buffered before authentication, and api-13 no longer puts the body bound before authentication) changed the design's sentence "Request bounds, authentication and rate limits run before the 501 check"; that sentence is edited and marked. It is recorded in Task 1 (api-13 and its Decisions entry).
19. Additions from the `oracle-db-admin` review of this plan (round 5) that the design does not have: the grant of `SELECT` on `V_$PDBS` to the ADB test account; the Postgres setting `createrole_self_grant = 'set, inherit'` on `am_test_admin`, which makes it a member of every run role; the scalar-subquery form of `Now()` on Postgres; the wake poller's 10-second connect bound.
20. Resolved by the controller after the pre-flight scan of 2026-12-07 (for Eric to confirm): the design's ownership check on Postgres read `pg_has_role(current_user, nspowner, 'USAGE')`, which answers false for a `NOINHERIT` member that can still `SET ROLE` to the owner. The design's line now reads `'MEMBER'` and is marked; Task 11 implements it.
21. For Eric to confirm, found by the pre-flight scan and the reviews of its commit: the design gives the run users `QUOTA UNLIMITED ON DATA` "with admin option", but a quota is not a privilege and cannot be granted. Each owner gets its quota in its own `CREATE USER` statement, which needs only the `CREATE USER` privilege, and the test account holds no `ALTER USER` (Tasks 4 and 6). One addition the design does not have: SQLSTATE 42704 among the codes a resumed `drop-constraint` may answer (Task 10).
22. The design gives no number for the wait on a contended row. Part 1 passes the wait as an argument and defines no shared constant; part 2 chooses the value with its first caller.

**Security reviews of this plan (2026-12-07): where each finding went**

| Finding | Task and test |
|---|---|
| GPT 1, take-over of an expired held lease | 10 (`TestApplier_ExpiredHeldLeaseRefused`, `_ReleasesLease`, `_ResumeAfterDeath`, `_TakeOver`), 21 (`TestAdminSchemaApply`), 23 (smoke test 10) |
| GPT 2, bind provisioning and `ADMIN` work to the intended ADB | 3 (the binding rule, cases 7 and 11 to 15, its own `Approve:` lines), 6 (`TestCheckTarget`, `TestIdentityAttr`, `TestLeftoverNames`, preflight by id), 8 (`CheckIdentity` with `--as-admin`) |
| GPT 3, security notes 1 to 3: bearer lookups | Eric's ruling: 1 (api-34), 18 (no `Exhausted` or `Charge`; `TestRule_api_34/malformed`, `/no_lockout`, `/scope`), 19 (`TestRule_api_34/cap`, `/release`, `/no_slot_needed`, `/pool`) |
| GPT 4, security note 11: api-13 on inputs | 17 (`TestRule_api_13/input`, `TestUnsupported_BadEntry`, `_PartOneEmpty`, which names part 2's test), 18 (`TestRule_api_13/order`) |
| GPT 5 and 6, security note 13: the byte bound for bodies of undeclared length, slow bodies | Reshaped by Eric's ruling: the bound holds where the body is read, after authentication. 15 (`TestRule_api_20`, `TestBounds_SlowBody`, `_DeadlineCleared`, `_BufferGrowsWithBytes`), 18 (`write_bytes`, `TestRule_api_13/order`), 21 (`TestServe_SlowBodyClosed`, `_UnreadBodyClosed`) |
| GPT 7, constraint semantics on resume | 9 (header, `Object`, `TestCatalog_Descriptors`), 10 (`TestApplier_ResumeCatalogMismatch`); a check's predicate text is not compared |
| GPT 8, readiness and failed bearers | No 429 exists under the ruling; 1 (Step 4, the 503 is declared), 18 (`TestRule_health_03`), 19 (`TestRule_health_03/bound`, `TestRule_api_34/no_slot_needed`) |
| GPT 9, token randomness | 14 (`TestTokenNew_ReaderFailure`), 2 (`depguard`) |
| GPT 10, security note 8: secrets by service | 23 (smoke tests 8 and 9) |
| Security note 4, Postgres superuser | 4 (Step 2 and its self-test) |
| Security note 5, passwords in the Postgres log | 4 (`pg.ScramVerifier`, `tools/pgscram`), 23 (smoke test 8) |
| Security note 6, secret-safe diagnostics | 15 and 18 (`TestRule_log_03`), 4 (`TestSecret_Masked`, `TestCreateRun_NoSecretOnFailure`), 2, 4 and 19 (`with-keys.sh --scan`), 21 (`TestConfig_Bounds`) |
| Security note 7, reset target on Postgres | 4 (`TestPgAdmin_RefusesNonLoopbackHost`, `TestRun_ChecksIdentityBeforeCreate`), 8 (`TestReset_RefusesWrongDatabase`) |
| Security note 9, supply chain | 2 (`vuln` for Linux with tags, `tools.mod` verified, LibreSSL refused) |
| Security note 10, public-repository scan | 2 (`scripts/public-scan.sh` in `make lint`), 3 (names-only shapes, fake ids), 3 and 24 (verification by the script) |
| Security note 12, content type | 17 (`TestValidate_Body`); for part 2: `registerClient` in `open` mode on loopback also needs a `Host` check against DNS rebinding |
| Security note 14, script items | 2 (`with-keys.sh`), 3 (temporary files in the keys directory), 22 (CA and server extensions, case 6), 21 (`TestServe_UnixSocket`) |
| Round 2, GPT 1 and security note 1: total memory before authentication | Removed at the root by Eric's ruling: no body is read before authentication, so there is nothing to cap. 1 (api-13), 15, 18 (`TestRule_api_13/order`), 24. Round 3's note on sizing: 24 (payload bytes, not memory) |
| Round 2, GPT 2: the privileged SQL connection and the bound ADB | 3 (wallet provenance, case 16), 6 (`storetest.CheckTarget`, checked before dialing), 8 |
| Round 2, GPT 3: the lookup slot | 19 (`TestRule_api_34/release`) |
| Round 2, GPT 4: an unverified check on resume | 9 (the residual for inline checks), 10 (`TestApplier_ResumeCheckRefused`), 24 |
| Round 2, GPT 5: tenancy before the compartment | 3 (the binding rule's order, case 13) |
| `oracle-db-admin` round 5, blocking 1 and 2 | 4 (`createrole_self_grant` in `dev-db.sh` and its self-test; `storetest.NewPassword`, `TestNewPassword`, quoted `IDENTIFIED BY`), 6 |
| `oracle-db-admin` round 5, notes 1 to 7 | 5 (`NowPlusMillis`, the subquery form of `Now()`, `ExecUpsert`, ORA-00028 and ORA-01012, `TestPool_DiscardsDeadConnection`, the explicit rollback in `InTx`, the reset of `ForUpdate`), 12 |
| `oracle-db-admin` round 5, notes 8 to 14 | 9 (`Snapshot` without checks, `server_tokens_identity_ix`, `TestSchema_EveryForeignKeyIndexed`), 11 (`'MEMBER'`), 6 (`V_$PDBS` grant, `JSON_VALUE`), 8 (upper-case `LIKE`), 13 and 7 (query-only timeout, skipped tick, measured round trip), 24 (session sum) |
| Round 2, security notes 2 and 4 | 2 (the scan skips the project's own name, case 8 of its self-test), 23 (smoke test 9) |

**Pre-flight scan of this plan (2026-12-07): where each ruling went**

The references are the scan's own: a row of its table of task pairs, a task of its second section, or an item of its third or fourth section.

| Scan reference | Where it went |
|---|---|
| Row 12; Task 6 (counts) | 6 (Step 3, cases 17 to 20 and `20 run`; Step 4, eleven numbered cases and `11 run`) |
| Row 13 | 5 (Files: `pg.go` and `ora.go` keep the engine wiring) |
| Rows 15 and 16 | 4 (`CheckIdentity` specified; `Main` calls it before `CreateRun`; `TestPgAdmin_RefusesNonLoopbackHost`, `TestRun_ChecksIdentityBeforeCreate`, `TestOraAdmin_CheckIdentity`), 6 (`oraadmin.go` wired to `CheckTarget`) |
| Row 17 | 6 (`OracleTarget`, `Dialer`, `TargetCheck` with its pinned `Conn`, `CheckTarget`) |
| Row 18 | 4 (`Env.ExtraOwner`) |
| Row 19 | 4 (the harness pool cap, 4) |
| Row 20; item 3.2 | 4 (`DropRun`, complete and the one drop path), 6 and 8 (its callers; `TestReset_UsesDropRun`) |
| Row 24 | 5 (package `dialect` named) |
| Row 28; Task 7 | 7 (a probe read instead of `counters.Read`), 13 (the measurement) |
| Row 29 | 9 (`Dialect.Catalog(owner)`), 10 and 21 (Consumes) |
| Row 30 | 11 (Files) |
| Row 31 | 10 (the applier's tables in the type mapping, named keys) |
| Row 36 | 12 (no shared constant), gap 22 |
| Rows 39 and 43; item 4.4 | 15 (`principal.go`, `context.go`), 14 and 20 (Consumes), Global Constraints (Task 15 before Task 14; the tasks that need no database) |
| Row 40 | 4 and 14 (the store row), 19 and 24 (both rows) |
| Rows 41 and 42; item 3.1 | 15 (the operation table, the lookup, `SnakeName` used by `handlers`), 16 (the 501 check alone) |
| Rows 46 and 47; item 3.5; Task 16 | 15 (`newTestServer`), 18 (`Authenticator`, `Deps.Auth`, `TestNew_RefusesNilAuth`, the bearer middleware and its tests), 19 (the bound) |
| Row 49 | 19 (`api-test` by engine), 24 (the release run) |
| Rows 55 and 56; item 3.4 | 4 (`STORE_PKGS`), 14 (`store-test-tokens`), 24 (`preflight` has one caller per suite) |
| Task 2 | 2 (ten numbered cases for each self-test; `10 run` twice) |
| Tasks 3 and 6; item 4.3 | 3 (Step 5) and 6 (Step 5): `make check` |
| Task 4 | 4 (`TestOpen_StalledDialTimesOut` in Step 1) |
| Task 5; item 3.3 | 5 (`TestClassify_Codes/session_limit`), "Engine skips" |
| Task 6; item 4.8 | 6 (`DEV_DB_CMD`; one named addition, `V_$PDBS`; no `ALTER USER`), 4 (the quota in each owner's `CREATE USER`), gap 21 |
| Task 8 | 8 (`make db-reset` and its `RUN`) |
| Task 9 | 9 (`TestCatalogParity` skips only with one engine; named constraints), "Engine skips" |
| Task 10; item 4.7 | 10 (`TestApplier_ResumeEachKind` without `seed`; `TestCodes` by class; 42704 marked as this plan's), gap 21 |
| Task 17 | 17 (an empty `Unsupported` list in every test but two) |
| Task 19 | 18 (`TestRule_api_34/malformed`) |
| Task 21 | 21 (the default kept), 24 (the deployment note) |
| Item 3.6 | 17 (`reqjson.Merge` kept on purpose) |
| Item 3.7 | "Test packages" |
| Item 4.1 | Global Constraints (branch `part-1-foundation`) |
| Item 4.2 | the design (amended and marked), 11, gap 20 |
| Item 4.5 | the file structure |
| Item 4.6 | Review Focus 3 |

**Reviews of the pre-flight commit (2026-12-07): where each finding went**

| Finding | Where it went |
|---|---|
| `oracle-db-admin`, blocking; security note 1; GPT's remark on the grant: no `ALTER USER` | 4 (the quota in each owner's `CREATE USER`), 6 (`TestGrantStatements` and its three absences; the acceptance item with no way around), gap 21 |
| GPT, blocking; `oracle-db-admin` note 7; security note 3: one pinned session for privileged work | 4 (the `Admin` rule, `ErrNotChecked`, `Env.NewAdmin`, `TestAdmin_PinnedConnection`, `TestAdmin_LostSessionFailsClosed`), 6 (`TargetCheck.Conn`, `TestCheckTarget`, `TestOraAdmin_OnlyCheckTargetDials`), 8 (`TestReset_Overlapping` with two admins) |
| `oracle-db-admin` notes 1 and 2: one Oracle drop path by Task 6; the codes for "already gone" | 4 (`DropRun` complete, `TestDropRun_DoneCodes`), 6 (`adbsetup` calls it), 8 (`ListRunNames` only) |
| `oracle-db-admin` note 3: roles from `USER_ROLE_PRIVS` | 8 (Step 2) |
| `oracle-db-admin` note 4: extra owners | "Test names in the databases", 4 (`TestRunID`, `CreateRun`, `DropRun`), 8 (`TestReset_FinishesPartialRun`, the grouping) |
| `oracle-db-admin` note 5: the catalog needs the owner's session | 9 (`Catalog(owner)`, `ErrNotOwnerSession`, `TestCatalog_OwnerSession`), "Engine skips" |
| `oracle-db-admin` note 6: a wait of zero or less | 5 (`ForUpdate` returns `ErrBadWait`, `TestForUpdate_RefusesNonPositiveWait`), 10 (`TestApplier_NegativeWait`), 12 (`TestLocks_BadWait`) |
| Security note 2: a binding with no recorded identity | 6 (`TestOraAdmin_CheckIdentity`) |
| Security note 4: a typed-nil `Auth`, no switch in `Deps` | 18 (`TestNew_RefusesNilAuth`) |
| Security note 5: every bearer operation without the default token | 18 (`TestRule_access_01/authentication_first`) |
| Security note 6: the interim states rest on the task order | Global Constraints (Task 21 never ahead of Task 19) |
| Security note 8: the server-name match | 24 (Step 3) |
| Security notes 9 and 10: gap 21 marked; who ruled on the staging | gap 21, Review Focus 3 |
| Security note 7: the 501 check alone in Task 16 | no change needed |
