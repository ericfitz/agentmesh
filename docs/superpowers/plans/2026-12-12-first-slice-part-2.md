# First Slice, Part 2: Identity, Authentication and Chat Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. Three agents in three harnesses execute this plan; each task names its owner, and "Task flow" under Global Constraints replaces the skills' commit and review steps.

**Goal:** Implement the 26 part 2 operations (agent identity and authentication, channels, messages, sessions, receive and watch) on both engines, with the bootstrap file, the host `admin` commands, idempotency, list cursors and CATS in the Done gate, so part 3 can pin a client to the merge commit.

**Architecture:** One `0002` schema pair adds every table of the slice. Each area gets a store package under `internal/store/` and a handler package under `internal/handlers/`, composed explicitly in `internal/wire`; the streams meet only through seven seams: five small interfaces in `internal/store/ports`, the identity-row package `internal/store/idrow`, and the cursor codec. `internal/access` builds every access fact from store views, so a forgotten check denies. Retirement, reset and every write that creates state for a caller serialize on the caller's `identities` row.

**Tech Stack:** Go 1.27 (`CGO_ENABLED=0`), oapi-codegen v2 strict server, pgx v5 and go-ora v2 through `database/sql`, `log/slog`, `go.yaml.in/yaml/v4` (bootstrap file), go-jose v4 for the compact JWS parse and verify only (ADR 0005 Decision 21; `docs/adr/0006-jose-library.md`), GNU Make, CATS 15.6.0 or newer.

**Spec:** `docs/superpowers/specs/2026-12-06-first-slice-design.md` ("Part 2: identity, authentication and chat", "Order and gates"). Binding with it: `docs/adr/0005-part-2-inventory-rulings.md` (Eric's rulings; Decisions 15 to 24 answer this plan's own questions; where it and the inventory differ, the ADR wins) and `docs/adr/0004-rulings-before-part-2.md`. Required reading for every task owner: `docs/superpowers/plans/2026-12-12-part-2-inventory.md` (cited below as "the inventory"), the contract file of the task's rules under `docs/contract/`, `docs/team/working-agreement.md`, `docs/team/coding-standards.md`, and GitHub issues #2 and #52.

**Task ids.** Foundation steps are "Foundation 1" to "Foundation 5" (the working agreement's foundation steps). Stream tasks are "Task A.n" (identity and authentication), "Task B.n" (channels, sessions, receive, watch) and "Task C.n" (cross-cutting). The retirement contract is "Joint 1" to "Joint 4". The end is "Close 1" and "Close 2".

## Global Constraints

**Task flow (working agreement)**

- Integration branch `part-2`. Each task is one PR from `<agent>/<topic>` into `part-2`, from a worktree under `.claude/worktrees/<agent>-<topic>`.
- Before the PR is opened: the task's own tests, then the full `make check CHECK_BASE=origin/part-2` (ADR 0005 Decision 22; Foundation 5 adds `CHECK_BASE`; before it, plain `make check`). The PR body gives the tested SHA, the `make selected-print` suites and engines, the exit code and a sanitized summary.
- Reviews on a frozen diff (base SHA and tree recorded), dispatched by `agentmesh`: the canonical `security-reviewer` for every task; `oracle-db-admin` for a task marked **Database-touching: yes**; a peer review by the agent the task names. A change after review reruns the affected review. Blocking findings are fixed or ruled on by Eric.
- Merge with a merge commit, never squash or rebase. Post claim, PR-ready, merge and lock releases on general/agentmesh. Tasks live in `tasks/part-2`, linked by the dependencies below.
- A task's **Locks** line names the standing locks its gate needs (`dev-stack` for any run on the local Postgres, `test-adb` for any run on the ADB), claimed in the working agreement's order and released in reverse. `make selected-print CHECK_BASE=origin/part-2` is the authority when the line and the map disagree.
- The design is frozen. A gap found while building is posted as a contract or design change (tags `change`, `area:*`) and goes to Eric as explicit options; it is not decided in code.
- A task marked **Database-touching: no** becomes database-touching the moment a fix in it changes SQL, a store package or the schema; it then gets the `oracle-db-admin` review.
- A change to a frozen interface (the Interfaces blocks of Foundation 1 to 5) is a `change` post, and the foundation's owner (`agentmesh`) makes it. After Foundation 1 merges, a schema change is a new `0003` file pair requested from `agentmesh`; `0001` and `0002` are never edited.
- `api/openapi.yaml` and `internal/api/api.gen.go` change only in Task C.1 and in a later task owned by `agentmesh`. Streams A and B never regenerate.

**Rule tests and engines**

- Every rule of the slice is proved by a test named `TestRule_<area>_<NN>` or `TestRule_<area>_<NN>_<Aspect>`. A task's **Proves** line lists the rules it proves. One function name is used once per package; a second task that adds to a rule in the same package uses a new `_<Aspect>` suffix, never an edit of another task's function.
- A rule that a store call can prove is proved in that area's `*_store_test.go` through `storetest.EachEngine`, so `make check` runs it on Postgres and on the ADB.
- A rule that only a request can prove is proved in the stream's API test package (`internal/apitest/identity`, `chat`, `delivery`, `cross`). `make check` runs those on Postgres. Before its PR each task also runs its own package, uncached, on the ADB: `AGENTMESH_API_ENGINE=oracle make api-test API_PKGS=./internal/apitest/<area>/...` (lock `test-adb`), and reports it (ADR 0005 Decision 23). For Joint 3, Joint 4, Task B.10, Task C.6 and Task C.9 that run is mandatory: the PR carries its output and is not merged without it. `make release-check` runs the whole API suite on both engines.
- **ADB checkpoints (ADR 0005 Decision 23).** `agentmesh` runs the whole API suite on the ADB (`AGENTMESH_API_ENGINE=oracle make api-test`, lock `test-adb`) twice before the release check: after Joint 2 merges, and after Joint 4 and Task B.10 have both merged. It posts the SHA, the counts and the failed test names on general/agentmesh. A failure is fixed by its owner as the next task of that stream, with the failing test named in the fix.
- Tests that need two replicas use `apitest.StartRealPair` (glossary-13). Tests of server-wide state (the `general` marker, the bootstrap apply, the last-administrator guard, shared settings) do not run in parallel.
- A test that claims "exactly one wins", "both succeed, one after the other" or "both orders" between two pools or two replicas forces the overlap: `hook.Pause` holds one side inside its transaction while the other runs, or the test asserts that the other side waited (the hook's `reached` channel closed before the release, or the measured lock wait is above zero). Rounds of two unsynchronized calls may never overlap at the ADB's round-trip times and then prove nothing; they stay only as an addition to a forced case. This applies to every test below that says "at once" or "N rounds".
- A bug fix carries a regression test that fails without the fix; the PR shows both results. After a fix, search for the same pattern and fix or list every other instance.

**Code**

- Lock order, everywhere, in one transaction: the request's own `idem_receipts` row (Task C.5), then lock rows (`bootstrap` before `admins`), then `enroll_tokens` rows in ascending id, then `scopes` rows in ascending id, then `identities` rows in ascending id, then `sessions` rows in ascending id, then `channels` rows in ascending id, then counter rows (`watch` before `commit_order`). Lock multiple rows in ascending id with one statement per row. Decision 56 allows one exception for retirement. After locking the identity, close its sessions together because every writer and locker of those sessions must hold that identity first. The commit-order counter is taken last, with as few round trips after it as possible, and no row lock is taken after a counter row.
- Every lock is `FOR UPDATE WAIT n` through `Dialect.ForUpdate` with `store.LockWait` (5 seconds; Foundation 2), or a conditional `UPDATE` with a row-count check. Oracle has no `FOR SHARE`. A lock timeout is a retryable `unavailable`. On Postgres `Dialect.ForUpdate` emits `FOR NO KEY UPDATE` (Foundation 2): no id ever changes, and a held row then never blocks a foreign-key child insert, as on Oracle.
- A conditional `UPDATE` has no lock bound on either engine (Oracle DML has no `WAIT`; Postgres sets `lock_timeout` only inside `ForUpdate`). The caller’s context bounds it, and ending a go-ora call that way can drop the connection. That is accepted for rows no transaction holds for longer than a few statements (`SpendEnrollToken`, `EndWatch`, `ResolveSession`). For retirement, `OnRetire` imposes a ten-second deadline even when the caller has none. Joint 2 also bounds the transaction and maps a timeout to retryable `unavailable`. A row another transaction may hold for its whole length (an idempotency receipt, an `identities` row) is locked through `ForUpdate` before it is updated. The one exception is a request's last statement on its own receipt after its mutation transaction has ended (Task C.5, steps 6 and 7): it names the row by `id` and `attempt`, so the only transaction it can wait behind is a reclaim's short reset, and once that commits the `attempt` has changed and the statement matches no row on either engine. A request whose session is lost may leave its mutation transaction holding the receipt's row lock until the server notices; until then a retry answers `ErrKeyInUse` and nothing runs twice.
- After a failed statement a transaction is only rolled back. Postgres aborts the transaction (every later statement is SQLSTATE 25P02); Oracle rolls back the statement alone and would go on, so code that goes on passes on Oracle and fails on Postgres. A store function therefore either checks first under the lock it holds, or returns the error; its caller rolls back and continues in a new transaction. This covers a unique violation that is an expected answer (`ErrNameTaken`, `ErrReplay`, an idempotency key seen before, the `general` marker). The slice uses no savepoint; one that becomes necessary is added as a named helper in `internal/store`, by a `change` post, and is never written inline. A test of such a path makes a real statement fail on both engines; a `hook` that only returns an error does not count.
- Every write that creates or revives state for the caller (a subscription, a session, a cursor, a batch, a lease, a message, a channel, a token, a credential) first takes `LockLive` on the caller's `identities` row in its own transaction and answers `unauthenticated` when the caller is retired (api-72, identity-23). A predicate that only reads `retired_at` is not enough.
- Every "now" is the database clock (`Dialect.Now`, `NowPlusMillis`). Stored times are returned as stored. `""` is normalized to NULL in Go before binding. Every list filter, the access filter included, is applied in SQL, never to a fetched page.
- No handler reads `Principal.Admin`, `Principal.ScopeID` or a permission bit: it builds facts with an `internal/access` constructor and calls `access.Decide` with its own operation's name as `internal/access/table.go` keys it (`send_message`, `get_history`, `register_client`, `issue_token`). The open rows are no exception: `getInfo`, `getAuthorizationServerMetadata`, `registerClient` and `issueToken` call `Decide(nil, name, access.ServerFacts(name))` first. Administrator rows call `Decide` before any target lookup; own-session rows call it before the `session_lapsed` check. Foundation 5's guard test enforces the first sentence.
- No placeholder accepts input. An input of the 501 list answers `not_implemented` naming it, before any object is looked up.
- Secrets (`amsec_`, `amreg_`, `amenr_`, `amtok_` and `amres_` values, client assertions, the `Authorization` header) never reach a log line, a trace, a problem detail, a test artifact or an idempotency receipt. They are carried as `secret.String`.
- Test-only hooks live in files built only with the `store` or `apitest` tag and never link into the server binary (Foundation 4's test proves it).
- American English. Settings are flat snake_case keys with the unit in the name (api-03).

**Shell, tools and secrets:** as in the part 1 plan's section of the same name (`docs/superpowers/plans/2026-12-07-first-slice-part-1-foundation.md`), unchanged.

## Review Focus

1. **A `registerClient` response is lost and the client sends the request again.** The OAuth endpoints take no idempotency key (api-50), so the second request answers 409 `invalid_client_metadata` and the first secret is gone. Expected: exactly one identity, one use spent, and `resetCredential` recovers it. Owner: Task A.5, `TestRegister_RetryAfterLostResponse`.
2. **Two replicas start together on an empty database with a bootstrap file.** Expected: one apply, one `general`, one inbox per identity, both replicas serve. Owner: Task A.12, `TestBootstrap_TwoReplicasStartTogether`; Task B.1, `TestRule_channel_15_FirstStartRace`.
3. **A secret file written with `echo`, so it ends in a line break.** Expected: one trailing LF or CRLF is removed, as part 1 reads `db_password_file`; any other content outside the stated form fails the start naming the entry. Owner: Task A.11, `TestBootstrap_SecretFileTrailingNewline`.
4. **The server restarts, or the database goes away, while a session is open or a watch is held.** Expected: a resume after a restart restores the same id, cursors and pending batch; a held watch answers by its `timeout` at the latest and never leaks its slot. Owner: Task B.6, `TestSession_ResumeAfterRestart`; Task B.9, `TestWatch_StoreOutage`.
5. **The operator runs an `admin` subcommand while replicas serve.** Expected: it takes the same lock rows as the API, and its effect holds for the next request on every replica. Owner: Task A.13, `TestAdmin_WhileServing`.

---

## File structure and builder's decisions

```
internal/store/schema/{postgres,oracle}/0002_part2.sql   Foundation 1 (the only new schema pair)
internal/store/ports/            five seam interfaces; portstest/ holds their fakes  Foundation 2
internal/store/idrow/            the identity row, read and locked (the sixth seam)   Foundation 4
internal/store/fixture/          test fixture that mints through the stores          Foundation 4
internal/store/sharedsettings/   the settings replicas must share                    Stream C
internal/store/hook/             test barriers, a no-op without the store or apitest tag  Foundation 2
internal/credential/             secret forms and hashing (leaf; #26)               Foundation 2
internal/cursor/                 the list cursor codec (the seventh seam)           Foundation 2
internal/store/identities/       scopes, credentials, registration and enrollment tokens, jtis, admins   Foundation 4, then Stream A
internal/store/bootstrap/        the bootstrap apply and its bindings               Stream A
internal/store/channels/         channels, ACLs, the general marker                 Foundation 4, then Stream B
internal/store/messages/         append and history                                 Stream B
internal/store/delivery/         sessions, subscriptions, cursors, batches, the retirement and inbox seams   Foundation 4, then Stream B
internal/store/idempotency/      receipts                                           Stream C
internal/handlers/kit/           helpers shared by handler packages                 Foundation 5
internal/handlers/identity/      14 operations                                      Stream A
internal/handlers/chat/          6 operations (channels, messages)                  Stream B
internal/handlers/delivery/      6 operations (subscriptions, sessions, receive, watch); the watch registry   Stream B
internal/oauth/                  form and JSON decoding, RFC error bodies, client authentication   Stream A
internal/bootstrapfile/          the bootstrap file's parser (no database)           Stream A
internal/wire/                   the one composition of stores, seams, handlers and start steps   Foundation 5
internal/apitest/{identity,chat,delivery,cross}/   the API suite, one package per owner   Foundation 5
```

- **Uniqueness without expression indexes (inventory 5.2, gap 2: option B).** Live-only uniqueness uses a derived nullable column under a plain unique index (`channels.live_name`, `credentials.live_identity_id`, `reg_tokens.live_identity_id`); no composite unique key has a nullable part. This departs from the letter of #2's CASE-index notes. The `oracle-db-admin` review of this plan accepted it, with one addition: an inline CHECK on each of the three tables ties the derived column to its source, so the two cannot drift (Foundation 1).
- **Hashes** are 64 lowercase hex bytes in `string(64)`, as part 1 stores a token hash; no binary type is added. The same review accepted it (with `NLS_COMP` and `NLS_SORT` at `BINARY`, which part 1's `SessionSetup` sets, the comparison is exact).
- **Large text** is a new logical type `text`: Postgres `text COLLATE "C"` with an inline `CHECK (octet_length(c) <= 65536)`, Oracle `CLOB`. Oracle cannot bound a multi-byte CLOB in bytes (`LENGTHB` raises ORA-22998), so every writer checks the byte length in Go first; the Postgres check is a second line of defense. The catalog readers report `text` for exactly that pair (a Postgres bound of exactly 65536; an Oracle `CLOB`); `string(n)` stays for n up to 4000. A value is bound through the new `Dialect.Text`, which exists before Foundation 2 freezes the dialect. `idem_receipts.errors` uses the type too, and no statement compares, sorts, groups or de-duplicates a `text` column (ORA-00932, ORA-22848).
- **A message's size is stored.** `messages.size_bytes` holds the bytes of the content, the subject and the metadata keys and values, computed in Go by `messages.Append`. `receive` cuts a batch at 1 MiB (delivery-22) from that column, in Go, before it reads any content: Oracle cannot measure a CLOB's bytes in SQL, and reading up to 100 large objects to discard most of them costs a round trip each.
- **Not in 0002:** the human columns of `identities`; origin columns and a session-context table (ADR 0005 Decisions 3 and 4); `channels.catchup_max_messages` (nothing in the slice sets or reads a channel's own bound; a later slice adds it with a `column` statement); an index on `server_tokens(expires_at)` (Decision 12 leaves that purge to maintenance).
- **One table beyond the inventory's twenty:** `shared_settings`, where each replica records `registration`, `inboxes` and `channel_creation` at start. On a mismatch it logs at error level with `audit` true and keeps running; it never refuses to start (ADR 0005 Decision 19; Ambiguity 12).
- **Bootstrap bindings** exist for identities, scopes, channels and enrollment tokens. An `admins` reference has no binding and no `entry_kind`: at every start the file adds the reference again when its identity is not an administrator, and skips it when it is (ADR 0005 Decision 17). This is an emergency access path; an operator who does not want it removes the reference or the file. A reference whose identity has since been retired is logged and skipped, and the start continues (Task A.12).
- **An armed watch and the lease.** Arming sets `lease_expires_at` to the database clock plus the watch's timeout plus `session_lease_seconds`, in the transaction that bumps the generation. When the watch ends, the replica that held it sets the lease back to now plus `session_lease_seconds` with `WHERE id = :s AND watch_generation = :g AND closed_at IS NULL`, so a stale completion changes nothing. No column is added for this, and no periodic write runs while a watch is held.
- **Held watches are capped** (security note 6): 16 per identity and 4096 in all, per replica, as constants. A slot is reserved in one step before the watch is armed and released on every exit. A watch over either cap answers `unavailable` (503, retryable) with the fixed detail `server busy`.
- **Watch fan-out bound.** Per poller event a replica runs a fixed set of query families, and each family runs once per group of at most 1000 held sessions, never once per watch: the sessions' generations (when the watch counter moved); the messages committed since the last event (one statement); the held identities subscribed to those messages' channels; `Deliverable` for the candidate sessions; and `Deliverable` once more per group when a merge window closes. With 4096 held watches a family is at most five statements. At most `db_max_open_conns / 4` (at least 1) group statements run at once. An IN list is padded to 10, 100 or 1000 values (the last id repeated), so Oracle parses three statements per family and not one per list length. The arithmetic of delivery-35 is `wake`'s: 500 ms + 250 ms + 2000 ms = 2750 ms at the largest poll interval, which leaves 250 ms for the one batched read after the merge window.
- **An assertion is spent when it is accepted.** `Authenticator.Client` records the `jti` of every assertion it accepts, in its own short transaction, before it returns, whichever endpoint called it (the token endpoint and the revocation endpoint in this slice). No endpoint can forget the record, and one assertion authenticates at most one request on any number of replicas. A request whose own transaction then fails has still spent its assertion; the client signs a new one for the retry.
- **The `jti` purge** (ADR 0005 Decision 12) runs on the token endpoint's path only, as its own transaction bounded at one second, after the assertion is accepted and before the token transaction. Its failure is logged and ignored. The replay check has already run by then, so no purge outcome can skip it, and no purge lock is held while a token is issued.
- **Idempotency before Task C.5.** `wire` starts with `idempotency.Unwired`, which answers `not_implemented` naming `Idempotency-Key` when a key is present and otherwise runs the mutation in one transaction, which commits only a result that carries no `Problem` (security note 2). Task C.5 replaces that one line. The seam runs the caller's `authorize` function before a fresh run and before a replay, so replay re-authorization cannot be skipped.
- **Settings and their bounds** (the contract gives the defaults; the bounds are the builder's): `agent_token_lifetime_minutes` 60 (1 to 1440; #24), `inboxes` `enabled`, `channel_creation` `open`, `registration` unset (identity-10's default, with ADR 0005 Decision 20: `enrollment` whenever `public_base_url` is not a loopback origin or `trusted_proxies` is set), `session_lease_seconds` 60 (5 to 3600), `session_retention_hours` 24 (1 to 720), `watch_max_seconds` 50 (1 to 3600), `catchup_max_age_hours` 24 (1 to 8760), `catchup_max_messages` 100 (1 to 10000), `idempotency_retention_hours` 24 (1 to 720), `bootstrap_file` unset, `public_base_url` unset.
- **`make check` on `part-2`** (ADR 0005 Decision 22). The Makefile computes the changed paths against `origin/main`, so on the integration branch every task would select every suite the branch has touched. Foundation 5 adds `CHECK_BASE` (default `origin/main`); task PRs pass `origin/part-2`. The gate fetches the base first and fails, naming it, when the base is unknown. A change under `internal/store/schema`, `dialect`, `ora`, `pg` or `applier`, or a new schema pair, still selects the whole store suite on both engines and `api-test`. `release-check` still runs everything before the merge into `main`.
- **JOSE: adopt** (ADR 0005 Decision 21). go-jose v4 parses and verifies the compact JWS only (`ParseSignedCompact` with an explicit two-algorithm list, then `Verify` with a standard-library public key). Our own code builds the public key from the stored `x` and `y`, applies the 8192-byte bound before parsing, and decodes the claims with a strict decoder. A key in the assertion's header is never used. Task A.7's first step confirms the current version and API from the library's documentation, runs `govulncheck`, and records the dependency review in `docs/adr/0006-jose-library.md` ("that version or newer").

### Engine skips

No rule test is skipped on an engine. Tests that differ by engine, each with its reason:

| Test | Engines | Reason |
|---|---|---|
| `TestSchema_TextByteCheck` (Foundation 1) | asserts on Postgres, skipped on Oracle | Oracle has no byte-length check for a multi-byte CLOB; the Go bound is tested on both by `TestText_GoBound` |
| `TestCatalogParity` (part 1) | skipped when one engine is selected | it compares the two engines with each other |
| CATS (Task C.10) | Postgres only | the reset design's table: CATS runs against the API on Postgres |
| API rule tests in `make check` | Postgres; the ADB run is per task (mandatory for five tasks), at two checkpoints and in `release-check` | the selection map's API row (ADR 0004 Decision 5); ADR 0005 Decision 23 |
| `TestStore_SerializationAtCommit` (Foundation 2) | Postgres only | on Oracle the same conflict arrives at the statement, which part 1's test covers |

A task that needs another skip adds a row here in its own PR, with the reason. The part 1 skips are listed in the part 1 plan and are unchanged.

## Ledgers

### Operations (26) and their tasks

| Task | operationIds |
|---|---|
| Task A.2 | `createIdentity`, `whoami`, `listIdentities` |
| Task A.3 | `createEnrollmentToken`, `listEnrollmentTokens`, `revokeEnrollmentToken` |
| Task A.4 | `getAuthorizationServerMetadata`, `getInfo` |
| Task A.5 | `registerClient` |
| Task A.6 (and A.7) | `issueToken` |
| Task A.8 | `updateClient`, `revokeToken` |
| Task A.9 | `resetCredential` |
| Joint 2 | `retireIdentity` |
| Task B.2 | `createChannel`, `getChannel`, `listChannels` |
| Task B.4 | `sendMessage`, `getHistory` |
| Task B.5 | `subscribe`, `unsubscribe` |
| Task B.6 | `openSession`, `closeSession`, `touchSession` |
| Task B.8 (the store half is Task B.7) | `receive` |
| Task B.9 (and B.10) | `watch` |

The other 43 path operations keep answering 501 through `handlers.Unimplemented`.

### Inputs that answer 501 (20; api-13)

Fourteen from the inventory's section 4.1 and six from ADR 0005 Decisions 3 and 4. `group: humans` in an ACL is accepted (Ambiguity 14).

| # | operationId | In | Input | Values | List | Task |
|---|---|---|---|---|---|---|
| 1, 2 | `createChannel` | body | `kind` | `tasks`, `memory` | `chat.Unsupported` | B.2 |
| 3, 4 | `listChannels` | query | `kind` | `tasks`, `memory` | `chat.Unsupported` | B.2 |
| 5 | `sendMessage` | body | `tags` | any | `chat.Unsupported` | B.4 |
| 6 | `sendMessage` | body | `on_behalf_of` | any | `chat.Unsupported` | B.4 |
| 7 | `createIdentity` | body | `kind` | `human` | `identity.Unsupported` | A.2 |
| 8, 9 | `createIdentity` | body | `issuer`, `email` | any | `identity.Unsupported` | A.2 |
| 10 | `listIdentities` | query | `kind` | `human` | `identity.Unsupported` | A.2 |
| 11 | `getHistory` | query | `tags` | any | `chat.Unsupported` | B.4 |
| 12 | `issueToken` | form | `grant_type` | `urn:ietf:params:oauth:grant-type:token-exchange` | handler check (`oauth`) | A.6 |
| 13, 14 | `issueToken` | form | `subject_token`, `subject_token_type` | any | handler check (`oauth`) | A.6 |
| 15 | `sendMessage` | body | `origin` | any | `chat.Unsupported` | B.4 |
| 16 | `getHistory` | query | `exclude_origin_system` | any | `chat.Unsupported` | B.4 |
| 17 | `receive` | body | `exclude_origin_system` | any | `delivery.Unsupported` | B.8 |
| 18 | `watch` | query | `exclude_origin_system` | any | `delivery.Unsupported` | B.9 |
| 19 | `createChannel` | body | `acl[].permissions` | `relay` | `chat.Unsupported` (nested form, Foundation 5) | B.2 |
| 20 | `openSession` | body | `context` | any | `delivery.Unsupported` | B.6 |

Task C.8 proves all twenty against real objects. The bootstrap file's analog (inventory 4.3, plus `relay` in a channel's `acl`) fails the start and is Task A.11's.

### Rules out of the slice (139), by identifier

No task implements or tests these. The inventory's 135 plus the four that ADR 0005 Decision 3 moved out.

| Rules | Waits for |
|---|---|
| identity-04, identity-05, identity-30, identity-31, identity-32, identity-33, identity-34, identity-35, identity-56 | Human sign-in |
| identity-52, its human half (clear the provider subject, revoke the human's server tokens) | Human sign-in (Eric, 2026-12-16; issue #121) |
| identity-09 | Server-written messages |
| identity-71 | Tasks |
| access-12, access-19, access-21, access-23 | ACL changes and `get_acl` |
| access-24 | Tasks and memories (receipts) |
| access-41 | Statuses |
| access-50, access-51, access-52, access-53, message-40, message-41, message-42 | Relaying and the bridge hooks (ADR 0005 Decision 3) |
| channel-03 | Tasks |
| channel-04 | Memories |
| channel-08 | `get_acl` |
| channel-11 | `renameChannel` |
| channel-13, channel-16, channel-17 | Retention and maintenance |
| message-12, message-13 | Server-written and typed messages |
| message-21 | Message tags |
| message-34 | Redaction |
| delivery-12 | Memories |
| delivery-16, delivery-17, delivery-18, delivery-19, delivery-28 | Tag subscriptions |
| delivery-30 | Peek |
| task-10, task-11, task-12, task-13, task-14, task-15, task-16, task-17, task-20, task-21, task-22, task-23, task-24, task-30, task-31, task-32, task-33, task-34, task-35, task-40, task-41, task-42, task-50, task-51, task-52, task-60, task-61, task-62, task-63, task-64, task-70, task-71 | Tasks |
| memory-01, memory-02, memory-03, memory-04, memory-05, memory-06, memory-07, memory-10, memory-30, memory-31, memory-32, memory-33, memory-40, memory-41, memory-42, memory-43, memory-44 | Memories |
| search-01, search-02, search-10, search-11, search-12, search-13, search-14, search-15, search-16, search-17, search-18, search-20, search-21, search-22, search-30, search-31, search-32, search-33, search-34, search-35, search-36, search-37 | Search |
| status-01, status-02, status-03, status-04, status-05, status-06, status-07 | Statuses |
| health-02, health-03, health-04, health-05 | Health beyond `/livez`, and maintenance |
| inspect-01, inspect-02, inspect-03, inspect-04, inspect-05, inspect-06, inspect-07, inspect-08 | Write inspection |
| metrics-01, metrics-02, metrics-03, metrics-04, metrics-05, metrics-06, log-04 | The metrics listener and OpenTelemetry export |

The 64 rules with a waiting clause are the inventory's section 3.2, unchanged; each is proved for its in-slice part by the task whose **Proves** line names it. Part 1's tests keep proving, unchanged: api-10, api-12, api-31, api-34, api-60, health-01, log-03.

## How the review inputs are resolved

### Issue #52

| Note | Resolution | Task |
|---|---|---|
| Bootstrap enrollment tokens need a binding | `bootstrap_bindings.entry_kind` includes `enroll_token`, keyed by the entry's `label`; a spent or revoked token keeps its binding and is never inserted again; a token made by hand has no binding and is never adopted | Foundation 1, A.12 |
| `credential_keys` columns | `y` nullable; unique (`credential_id`, `ordinal`); `kid` nullable with no database uniqueness; two keys of one set with the same `kid` are refused with `invalid_client_metadata` | Foundation 1, A.1 |
| Resets serialize on the identity row | `ResetCredential`, the redemption of a `replaces` token, `RotateCredential` and token issue all take `LockLive` on the target first | A.5, A.6, A.8, A.9 |
| An armed watch keeps the lease across replicas | The lease decision above; the four tests named | B.10 |
| Retirement serializes by an identity-row lock | The `LockLive` constraint above; barriers force both commit orders on both engines; an inbox send locks the channel row and rechecks `deleted_at` | Foundation 2 (`hook`), Joint 3, Joint 4, B.4 |
| Old subscription ids and a pending batch ack | `batch_channels` stores the subscription id with no foreign key; an ack updates only cursor rows whose subscription id matches; the low watermark is kept; the token is returned for an empty rebuild | Foundation 1, B.8 |
| Receipt takeover needs an ownership check | `idem_receipts.attempt` is a random owner value; the mutation transaction locks its own receipt by `attempt` before `do` and completes it on that locked row; a takeover or a reclaim locks the row and compares `attempt`; the 60 seconds are a constant apart from `idempotency_retention_hours` | Foundation 1, C.5 |
| Cursor decode keeps expired apart from invalid, on database time | `cursor.Decode(s, now)` with `ErrExpired` and `ErrInvalid`; `now` and the issue time are database-clock values | Foundation 2, C.7 |
| Channel creation is not a seam (Bugbot) | `ports.ChannelCreator`, with a fake; the bootstrap store depends on the interface only | Foundation 2, B.1 |
| Question 1: test the encoded wire boundary | The boundary tests send bodies of exactly 65536 and 65537 bytes on the wire | C.4 |
| Question 7: a Unix socket path is no issuer | `public_base_url` is required unless the server has exactly one loopback HTTP origin | C.2 |
| Question 12: expired receipts are reclaimable; growth is tracked | Reclaim on the request's path, in the claim step; one issue for the growth of expired server tokens, gone sessions, hidden inboxes and receipts | C.5, Close 1 |

### The security review's notes on the inventory

| # | Resolution | Task |
|---|---|---|
| 1 | Every Stream A write re-checks under `LockLive`: on the target (reset, update, retire) and on the acting administrator (every administrator row). Two-replica tests cover a just-retired and a just-demoted administrator | A.2, A.3, A.8, A.9, Joint 3 |
| 2 | `idempotency.Unwired` refuses the header; `authorize` is a required argument of the seam | Foundation 5, C.5 |
| 3 | `ClientUpdateFacts` and `RevocationFacts` take looked-up views and compare inside `internal/access` | Foundation 3 |
| 4 | The cursor holds a position only; strict, bounded decode; filters and caller from the request; access filter in SQL on every page; the contract sentence and the accepted-risk entry | Foundation 2, C.1, C.7 |
| 5 | The `jti` purge runs on the token endpoint's path after the assertion is accepted, in a bounded transaction of its own, and deletes only rows expired by the database clock; the replay check has already run, so no purge outcome skips it; an expired receipt is reclaimed; the growth issue | A.7, C.5, Close 1 |
| 6 | The caps, reserved in one step before arming, and the `server busy` refusal above | C.1 (sentence), B.9 |
| 7 | `iat` at most 60 seconds ahead of the database clock, in the same edit as the `jti` bound | C.1, A.7 |
| 8 | Accepted and recorded with its real bound (ADR 0005 Decision 24): the watch runs to its timeout, at most `watch_max_seconds`, and shows only wake metadata; a test pins it | C.1, C.9 |
| 9 | `shared_settings`: record at start, log a mismatch at error level with `audit` true, never refuse (ADR 0005 Decision 19) | Foundation 1, C.2 |
| 10 | `bootstrap` before `admins`, in the lock order above | Foundation 2, A.10, A.12 |
| 11 | The `Authorization` header and form secrets travel as `secret.String`; a sentinel test scans the log, the problem bodies and the test artifacts; resume tokens (`amres_`) are in the secrets rule with their own sentinel test | A.4, A.8, B.6 |

### Other inputs

| Input | Resolution | Task |
|---|---|---|
| ADR 0005 Decisions 1 to 13, 15 to 20 and 24, and the 16 ambiguities | Each has a contract sentence or a ledger entry in Task C.1's table, and the task named there carries its tests | C.1 |
| ADR 0005 Decisions 21, 22 and 23 | The JOSE library; `CHECK_BASE`; the API suite on the ADB | A.7; Foundation 5; "Rule tests and engines", Joint 2, Joint 4 |
| ADR 0005 Decision 14 (#45 exit status) | Done: PR #53, merged into `part-2` at aaa63ab. Foundation 5 and Task B.9 build on its `middleware.Draining` and `(*wake.Poller).StopContext` | done, not a task |
| #47: bracketed host in URL query form | Task C.11 | C.11 |
| #47: `-count=1` in the suite recipes | With the CATS Makefile edits | C.10 |
| #47: verify-full `serve` fixture, the three `PG*` helper copies, the SIGPIPE follow-up | Queued or tracked outside this plan; not planned again | none |
| #27 (classifier gaps) | Foundation 2 | Foundation 2 |
| #24 (lifetime bound; tokens-only selection row; `storetest` out of the binary) | Foundation 2 (bound), Foundation 5 (row), Foundation 4 (dependency test) | as named |
| #26 (`WellFormed`, `Hash`, `ErrNotFound` in a leaf package) | `internal/credential` | Foundation 2 |
| #23 and the other unpurged rows | The growth issue; no purge in this slice (Decision 12) | Close 1 |
| #29 (hold the handlers to the access decision) | Foundation 3 (constructors, polarity, one operation name), Foundation 5 (guards), Task C.9 (the API tests) | as named |
| #16 (watch-related parts) | Read committed state and the generation after subscribing; always call cancel; the caps | B.9 |
| #16 (the rest) | The repeated outage warning, the slow-dial test, the read abort on the runtime pool, the applier and `store.Open`'s ping | C.12 |
| #2 | Followed table by table in Foundation 1 and the store tasks; the notes for tables outside the slice move to a new issue and #2 closes | Close 1 |

### Decided (ADR 0005 Decisions 15 to 24)

The first draft of this plan put nine questions to Eric, and its security review a tenth. All ten are ruled, the plan is written for the rulings, and no task waits for an answer.

| Question | Ruling | Decision | Where it lands |
|---|---|---|---|
| The refusal a wrong `Host` gets | `validation` (400) with a fixed detail; `invalid_request` on the OAuth endpoints | 15 | C.1 (api-35), C.3 |
| Retiring or resetting the `server` identity | `conflict`, not retryable, after the administrator check | 16 | C.1 (identity-07), A.9, Joint 2 |
| A bootstrap `admins` reference removed by hand | Added again at every start when its identity is not an administrator, skipped when it is: an emergency access path. No `admin` entry kind | 17 | C.1 (identity-68), Foundation 1, A.12 |
| The five ambiguities that state no behavior | Into the first-slice spec; the other eleven become contract sentences | 18 | C.1 |
| Replicas with different `registration`, `inboxes` or `channel_creation` | Recorded at start; a mismatch is logged at error level with `audit` true; the server never refuses to start | 19 | C.1, C.2 |
| The default of `registration` behind a public origin or a proxy (the security review's question) | `enrollment` whenever `public_base_url` is not a loopback origin or `trusted_proxies` is set; `open` only for a purely local server | 20 | C.1 (identity-10), C.2 |
| The JOSE library | go-jose v4, to parse and verify compact JWS only; an explicit algorithm list; keys only from the stored JWKS; `govulncheck` and a dependency review in ADR 0006 | 21 | A.7 |
| How task PRs run the Done gate | `CHECK_BASE`, default `origin/main`, failing on an unknown base; task PRs pass `origin/part-2` | 22 | Foundation 5 |
| Rules only a request can prove, on Oracle | Each task runs its API package on the ADB before its PR, mandatory for Joint 3, Joint 4, B.10, C.6 and C.9; the whole API suite on the ADB after Joint 2 and after Joint 4 and B.10; `release-check` runs everything | 23 | "Rule tests and engines"; Joint 2, Joint 4 |
| A watch held after its token dies | An accepted risk, recorded with its bound: at most `watch_max_seconds` (3600 seconds), wake metadata only; it covers reset, revocation, client update and expiry | 24 | C.1, C.9 |

### The reviews of this plan

The first draft was reviewed by `security-reviewer` (one blocking finding), `oracle-db-admin` (two) and both peer agents. Every finding and note is applied; this table says where. The revised plan was then reviewed again by both reviewers: the security re-review approved it with notes, and the database re-review found one blocking issue, which the security re-review had noted too. The last three rows say where those are applied.

| Source | Finding | Resolution | Task |
|---|---|---|---|
| Security, blocking | A client assertion presented at the revocation endpoint was never recorded, so it could be replayed at the token endpoint | `Authenticator.Client` records every assertion it accepts, at any endpoint, before it returns; `TestRule_identity_28_ReplayAcrossEndpoints` | A.7, A.8 |
| Database, blocking 1 | Work went on in a transaction after a failed statement, which Postgres does not allow | The Global Constraint on failed statements; a `Problem` rolls the mutation back and its receipt is stored apart, fenced by `attempt`; tests that fail a real statement on both engines | Global Constraints, Foundation 2, C.5, C.6 |
| Database, blocking 2 | The `jti` purge ran inside the token transaction | Its own transaction, bounded at one second, before the token transaction; one statement form for both engines; the failure test holds a real row lock | A.7 |
| Security, notes | Assertion claims and headers; the limiter key; like failures at `updateClient`; a reset token's name; non-JSON bodies; the deny-by-default test's principal; the guard proves the gate; replay by a demoted administrator; an atomic watch slot and a current principal; `amres_`; CATS reports; the Host check's edges | Applied where each belongs | A.7; A.4; A.8; A.5; A.4, A.5, A.8; Foundation 3; Foundation 5, C.9; C.6; B.9; B.6; C.10; C.1, C.3 |
| Database, notes | The live-key CHECKs; the `sessions` index; the `text` mapping and bind; a stored message size; the time bind; `NextSeq` returns what it stored; one row per lock statement; the receipt locked first; ACL identities locked; the channel rechecked in `Subscribe`; `FOR NO KEY UPDATE`; the conditional-UPDATE stance; a set-based `Deliverable`; forced overlap in race tests; the session budget of a pair; the classifier; paging by `live_name`; padded IN lists; a token entry's label; the seeded `server` row against part 1's tests | Applied where each belongs | Foundation 1; Foundation 2; Foundation 4; Foundation 5; Global Constraints; A.11; B.1; B.2; B.3; B.5; B.7; B.9; C.5 |
| `agentmesh-agy` | The generated strict server binds OAuth bodies before a handler runs; an unknown scope at `Create`; the bootstrap apply's two channel reads; a reset token's name and the method and key pairing; denials inside `do`; `SessionGrace` and the host commands | A pre-decode chain step; `ports.ErrNotFound` before the insert; `ports.ChannelCreator` gains two read methods; checks in `Register`; denials are errors, never stored; one constant, and the command changes | A.4; Foundation 4; Foundation 2, B.1, A.12; A.5; Foundation 2, C.5; Foundation 2, A.2, B.6, A.13 |
| `agentmesh-codex` | access-20's stored and ineffective entry, and the list's scope gate; the DAG and the chat wiring; `unsubscribe`; the backlog modes and the 1 MiB measure; `receive` served only with the rebuild; the watch slot, the generation recheck and the fan-out count; `OnRetire`'s order; the Joint 4 assertions; the receipt algorithm | Applied where each belongs | B.1, B.2; Dependencies, B.4, B.6; B.5; B.6, B.7; B.7, B.8; B.9; Joint 1; Joint 4; C.5 |
| `agentmesh` | The rest of #16 belongs in Stream C | A new task | C.12 |
| Database re-review, blocking; security re-review, note 1 | The reclaim of a released key compared only `attempt` under its lock, so an owner that committed its receipt during the taker's lock wait had its mutation run a second time | Under the lock the row is read again and judged by all four cases; only a row that is still released is reset; `TestRule_api_51_OwnerFinishesDuringReclaimWait` on both engines | C.5 |
| Security re-review, notes | The `jti` expiry edge; a confirmation step for gaps 5 and 6; the `Host` value never logged; the CATS scrub list; Decision 17's operator guidance and accepted-risk entry; Decision 20's residuals; a secret-bearing list derived from the OpenAPI document; a retry after a 503 | Applied where each belongs | A.7; C.1; C.3; C.10; C.1, Close 1; C.2, C.3, Close 1; C.1, Foundation 5; C.1, A.7 |
| Database re-review, notes | What an abort leaves on the server, and the applier's rerun; the live-key CHECK's NULL case; multi-column CHECKs as table constraints; a claim that finds no row; the receipt's closing statements against the conditional-UPDATE rule; the purge tests' bound; the session limit read by the test tooling's account; bounded batch reads; named pause points; the `NextSeq` fallback | Applied where each belongs | C.12; Foundation 1; Foundation 1; C.5; Global Constraints, C.5; A.7; Foundation 5; B.7; A.5, A.8; Foundation 2 |
| Task C.5 implementation, deviation | `TestIdempotency_ReceiptLockedFirst` names a statement log, but `Run` opens the mutation transaction itself, so a log cannot wrap it | The test tries `FOR UPDATE NOWAIT` on the receipt from a second pool inside `do` (a lock failure proves the receipt is locked before `do` runs) and checks that the receipt completes with the seq `do` took | C.5 |
| Task C.5 implementation, deviation | The schema keeps a problem's code and `errors`, not its `detail` | A replayed Problem carries the fixed detail `idempotency.ReplayDetail` ("The request failed as it did when it was first made."); `code` and `errors` are the stored ones | C.5 |

### Not planned here

- Purges of expired server tokens, receipts, gone sessions and hidden inboxes (Decision 12): the maintenance slice.

## Dependencies

```
Task C.1 (contract, OpenAPI)
  -> Foundation 1 -> Foundation 2 -> Foundation 3 -> Foundation 4 -> Foundation 5   (serial, agentmesh; the #45 drain is already on part-2)
Foundation 5 -> A.1, A.3, A.10, B.1, C.2, C.4, C.5, C.12       Task C.11 depends on nothing
Stream A:  A.1 -> A.2;  A.1 -> A.11;  C.2 + C.4 -> A.4;  A.2 + A.3 + A.4 -> A.5;  A.2 + A.4 -> A.6 -> A.7 -> A.8;  A.3 + A.5 + A.6 -> A.9
           A.3 + A.6 + A.10 + A.11 + B.1 -> A.12;  A.2 + A.3 + A.9 + A.10 + A.12 + Joint 2 -> A.13
           A.8 -> A.14;  A.15 depends on nothing;  A.8 + A.14 + A.15 -> A.16   (the registration access token's window, issue #123; agentmesh owns A.14 and A.15)
Stream B:  B.1 -> B.2;  B.1 -> B.3;  B.2 + B.3 -> B.4;  B.3 -> B.5;  B.4 + B.5 -> B.6 -> B.7 -> B.8 -> B.9 -> B.10;  B.7 -> B.11 and B.6 -> B.12, and B.8 opens `receive` only after B.11 and B.12 (ADR 0005 Decisions 48 and 49)
Joint:     B.7 -> Joint 1;  Joint 1 + A.2 + A.3 + A.10 -> Joint 2;  Joint 2 + A.5 + A.8 + A.9 -> Joint 3;  Joint 2 + B.8 + B.10 -> Joint 4
Stream C:  C.1 + C.2 -> C.3;  C.5 + B.2 + B.4 + B.5 + B.6 + A.3 + Joint 2 -> C.6;  A.2 + A.3 + B.2 -> C.7
           A.2 + A.6 + B.2 + B.4 + B.6 + B.8 + B.9 -> C.8;  every handler task -> C.9;  A.6 + A.12 + B.2 + the CATS scaffolding -> C.10
ADB:       Joint 2 -> checkpoint 1;  Joint 4 + B.10 -> checkpoint 2   (the whole API suite on the ADB, agentmesh)
Close:     everything -> Close 1 -> Close 2
```

Streams A and B start when Foundation 5 merges. Their first tasks (A.1, A.3, A.10; B.1) depend on nothing else. The only edges that cross between Streams A and B are B.1 -> A.12 and the joint tasks; edges into Stream C's test tasks never block a stream. Stream B is one chain from Task B.6 on: `sendMessage` (B.4) comes before sessions because a session test sends, B.2 comes before B.4 because both build the chat handler package, and `receive` is served only from Task B.8, which `watch` needs.

---

## Contract first

### Task C.1: Contract and OpenAPI edits from ADR 0005

**Owner:** `agentmesh`. **Peer review:** `agentmesh-codex` (the dissent on Question 10 reads the api-40 text). **Database-touching:** yes (contract rules that dictate storage: identity-28, channel-07, api-51). **Locks:** `dev-stack` (an `api/` change selects the API suite). **Depends on:** nothing in the repository. ADR 0005 Decisions 15 to 20 and 24 give the wording of the rows marked with them.

**Proves:** nothing by test; it changes text. Every sentence below names the task whose tests prove it.

**Files:**
- Modify: `docs/contract/identity.md`, `docs/contract/access.md`, `docs/contract/channels-messages.md`, `docs/contract/delivery.md`, `docs/contract/api-conventions.md`, `docs/contract/sources.md` (one line per change, citing ADR 0005)
- Modify: `api/openapi.yaml`; regenerate `internal/api/api.gen.go` with `make generate`
- Modify: `docs/superpowers/specs/2026-12-06-first-slice-design.md` (the part 2 section gains a pointer to ADR 0005 and the readings marked "spec" below)
- Modify: `docs/adr/0005-part-2-inventory-rulings.md` (no edit: Eric's confirmation of the two departures from Decision 12's letter is already recorded as Decision 27)
- Test: `internal/opmeta/spec_part2_test.go`
- Outside the repository: three entries in `.local/ACCEPTED-RISKS.md`. Decision 10: unsigned list cursors, whose binding and expiry are advisory. Decision 24: a watch held when its token dies (a credential reset, a revocation, a client update or the token's expiry) runs until its timeout, at most `watch_max_seconds` (up to 3600 seconds), and exposes only wake metadata (the highest seq, a count, channel ids), never content; the dead token cannot call `receive` afterward. Decision 17: a bootstrap `admins` reference is added again at every start, so removing a bootstrap administrator (through the API or `admins remove`) does not survive the next start of any replica whose file still holds the reference; what makes a removal stick is retiring the identity, resetting its credential (the flag returns, the suspected credential does not), or removing the reference from every replica's file.

**The edits.** "Proof" is the task whose tests cover the sentence.

| Source | Where | Change | Proof |
|---|---|---|---|
| Decision 1 | api-20, api-32 | The OAuth endpoints read at most 64 KiB, or `max_request_bytes` when lower; more is `payload_too_large` | C.4 |
| Decision 2, Ambiguity 16 | identity-26; `access.md` table; `revokeToken` description in the OpenAPI | Only a server token is revoked; any other value answers 200 and changes nothing; client authentication that is presented and fails is `invalid_client` and revokes nothing; the sentence on revoking credentials and registration access tokens is removed. The description also says that possession of a server token is enough to revoke it, whichever client authenticated (so no later reader turns the 200 into an oracle), and that a client assertion presented here is spent as at the token endpoint | A.8 |
| Decision 3 | spec | `origin`, `exclude_origin_system` and `relay` in a create ACL answer 501; message-40, message-41, message-42 and access-50 land with relaying | B.2, B.4, B.8, B.9, C.8 |
| Decision 4 | spec | `openSession` `context` answers 501 | B.6 |
| Decision 5, Ambiguity 11, security note 6 | delivery-31; `watch` description | A timeout may come early (a stopping replica answers one); a `timeout` above `watch_max_seconds` is `validation` naming `timeout`; a replica that holds too many watches refuses another with a retryable `unavailable` | B.9 |
| Decision 6 | identity-60 | The subcommands of the slice: `identity create`, `identity retire`, `identity reset-credential`, `enrollment-token create`, `list`, `revoke`, `admins add`, `admins remove` | A.13 |
| Decision 7 | identity-29, identity-28 | The issuer identifier is the setting `public_base_url`; it defaults to the listener's origin only when the server has exactly one listener and it is plain HTTP on a loopback address; otherwise the start fails without it; it is never taken from a request | C.2, A.4 |
| Decisions 8 and 15 | new rule **api-35** | On a plain-HTTP loopback listener a request whose `Host` is not a loopback literal, `localhost` or the issuer's host is refused with `validation` (400) and a fixed detail, and with the OAuth error `invalid_request` on the OAuth endpoints. The rule states its two edges: a listener on a wildcard address is not a loopback listener, so a connection that reaches `127.0.0.1` through it is not checked; and a path that matches no operation is answered before the check. `getLiveness` gains the 400 response in the OpenAPI | C.3 |
| Decision 9 | identity-29; metadata example in the OpenAPI | "the grants it supports"; the example lists `client_credentials` only (the enum keeps both values, api-70) | A.4 |
| Decision 10 | api-40 | The cursor is a position; the binding to operation, caller and filters and the one-hour expiry are advisory, and every page is filtered for the caller | C.7 |
| Decision 11; the security review of this plan | identity-28 | `jti` is at most 256 bytes; `iat` is at most 60 seconds ahead of the server's clock; either violation is `invalid_client`. In the same edit: `aud` is exactly one value (a string, or an array of one string) equal to the issuer identifier or the token endpoint URL, so an assertion that lists other audiences too is refused; `exp`, `iat` and `jti` are required; an `nbf`, when present, is not more than the same 60 seconds ahead. No ADR decision covers this second sentence: it narrows what the plan's first draft accepted (an array that contains a valid value), and Eric confirmed it as ADR 0005 Decision 26 | A.7 |
| Decision 12 | none | Behavior inside the rules as written (identity-28's replay check, api-51's retention); no contract text | A.7, C.5 |
| Ambiguity 1 | api-50 | The OAuth endpoints refuse the header with the OAuth error `invalid_request` | A.4 |
| Ambiguity 2 | api-05, identity-11 | An unknown member of a registration or client-update body is `invalid_client_metadata` | A.5, A.8 |
| Ambiguity 3 | identity-30 | A server without token exchange answers it 501 (api-13) | A.6 |
| Ambiguity 4 | channel-07 | An inbox has no stored ACL entries; its ACL is computed | Foundation 3, B.1 |
| Ambiguity 5 | spec | access-34's `done` and `retired` branches are proved by store tests that set the state | A.1, A.3, B.1 |
| Ambiguity 6 | spec | The human columns of `identities` wait for human sign-in | Foundation 1 |
| Ambiguity 7 | api-13 | A filter value that names an unimplemented kind is an unsupported input | A.2, B.2, C.8 |
| Ambiguity 8 | spec | Message tags are out; `getHistory` `tags` is 501 | B.4 |
| Ambiguity 9 | spec | Metrics wait for human sign-in | none |
| Ambiguity 10 | api-71; `Info.features` in the OpenAPI | `sign_in_issuers` is optional and absent when there is none | A.4 |
| Ambiguity 12, security note 9, Decision 19 | identity-10, channel-06, access-16 | The replicas of one deployment share `registration`, `inboxes` and `channel_creation`; each replica records its values at start and, when they differ from the recorded ones, logs at error level with `audit` true and keeps running. identity-10 names the setting `registration`; identity-61 names `bootstrap_file` | C.2 |
| Decision 20 | identity-10 | The default is `enrollment` whenever `public_base_url` is not a loopback origin or `trusted_proxies` is set, whatever the listen address; `open` is the default only for a server that is local in all three respects | C.2 |
| Decision 17 | identity-68, identity-62 | An `admins` reference of the file is added again at every start when its identity is not an administrator, and is skipped when it is; a reference whose identity is retired is logged and skipped. identity-62's "a second start changes nothing" gains that one exception. The ADR gives the behavior and not the rule text; the PR shows Eric both sentences. The accepted-risk entry above records that a removal does not survive a start | A.12 |
| Decision 24 | none | An accepted risk, recorded outside the repository (above); a test pins its bound | C.9 |
| Ambiguity 13 | none | identity-12 holds as written | A.5 |
| Ambiguity 14 | access-02 | `humans` is accepted in an ACL and matches nobody while no human exists | B.1 |
| Ambiguity 15 | identity-58 | A watch armed by a session that retirement closes ends with `replaced` | Joint 4 |
| Decision 16 | identity-07 | `retire_identity` and `reset_credential` naming the `server` identity are refused with `conflict`, not retryable, after the administrator check | A.9, Joint 2 |
| The reviews of this plan, confirmed as ADR 0005 Decisions 25 and 26 | api-51, api-52 | Three sentences. api-52: a request refused as `unauthenticated` or `forbidden` stores nothing, so a stored denial never outlives the access change that caused it. api-51: a released key (in progress for more than 60 seconds, or completed and past the retention) is free, and the next request with it runs whatever its operation or body. api-51: a key whose first request is still running is in use however long that takes | C.5, C.6 |
| The reviews of this plan, confirmed as ADR 0005 Decisions 26 and 27 | The `issueToken` description in the OpenAPI (identity-28 keeps its text); ADR 0005 Decision 12 (the row above adds no contract text for it) | Two readings. identity-28: an assertion is spent when it is accepted, even when the endpoint's own transaction then fails; the `issueToken` description says that a client which retries after a 503 signs a new assertion, because the earlier one is refused as a replay. ADR 0005 Decision 12, whose letter this plan leaves in two places: an expired or stale receipt is reclaimed in the claim's own short transaction on the request's path, not "inside the request transaction"; and the `jti` purge stays on the token endpoint's path although the revocation endpoint records assertions too. Eric confirmed the two departures as ADR 0005 Decision 27 | A.7, C.5 |
| The security re-review of this plan | `api/openapi.yaml` schemas | Every schema member whose value is a secret of the Global Constraints' list (a client secret, a registration access token, a server token, an enrollment token, a resume token, a client assertion, the token exchange's subject token) gains the extension `x-secret: true`, so the test that keeps `Idempotency-Key` off the operations that carry a secret derives its list from the document. The `resume_token` examples, which still show `rsm_`, take the `amres_` prefix. `make generate` rewrites the copy of the document embedded in `api.gen.go`, as it does for every edit of this task; no Go type or signature is expected to change, and one that does is posted before it is committed. Checked for this plan against the document as it is: no operation that declares `Idempotency-Key` reaches such a member | Foundation 5 |

ADR 0005 Decision 18 narrows Decision 13: the five ambiguities that state no behavior (5, 6, 8, 9, 13) go into the first-slice spec, cross-referenced from the ADR; the other eleven become the contract sentences above.

- [ ] **Step 1: Write the failing spec tests** in `internal/opmeta/spec_part2_test.go`, loading the document as that package's tests do:
  - `TestSpec_SignInIssuersOptional`: `Info.features.required` does not contain `sign_in_issuers`.
  - `TestSpec_MetadataExample`: the `AuthorizationServerMetadata` example's `grant_types_supported` equals `["client_credentials"]`.
  - `TestSpec_LivenessHostRefusal`: `getLiveness` declares the response status of the api-35 answer (400; ADR 0005 Decision 15).
  - `TestSpec_RevokeDescription`: the `revokeToken` description contains neither "registration access tokens needs client authentication" nor "Revoking credentials".
  - `TestSpec_TokenDescriptionRetry`: the `issueToken` description says that a retry after a failure signs a new assertion (it contains "new assertion").
  - `TestSpec_SecretMembersMarked`: every schema member whose example begins with `amsec_`, `amreg_`, `amenr_`, `amtok_` or `amres_`, or is a compact JWS (three base64url parts joined by dots, the first beginning `eyJ`; a cursor example begins `eyJ` too and has no dot), carries `x-secret: true`; no example begins with `rsm_`; and each of `registerClient`, `updateClient`, `issueToken`, `revokeToken`, `createIdentity`, `resetCredential`, `createEnrollmentToken` and `openSession` reaches a marked member from its request body or one of its response bodies.
- [ ] **Step 2:** `go test ./internal/opmeta/ -run TestSpec_ -count=1`. Expected: six failures.
- [ ] **Step 3: Make the edits of the table**, then `make generate`. Each contract sentence is one sentence, in the rule named; the rule count becomes 320 (api-35). Add api-35 to the ledger of `docs/contract/README.md` if it lists rules.
- [ ] **Step 4:** `go test ./internal/opmeta/ -run TestSpec_ -count=1` (pass), then `make generate-check` (clean) and `make check`.
- [ ] **Step 5: Open the PR** `docs(contract): ADR 0005 rulings in the contract and the OpenAPI document`, with the table above in its body. The body cites ADR 0005 Decisions 25 to 28 for the sentences no earlier decision covered: identity-28's `aud`, required claims and `nbf`; the three sentences of api-51 and api-52; identity-62 and identity-68 for Decision 17; an assertion spent on acceptance, with the `issueToken` sentence; and the two departures from Decision 12's letter. Eric confirmed all of them on 2026-12-12; the PR shows each sentence beside its decision.

## Foundation (serial, `agentmesh`)

### Foundation 1: The `0002` schema pair and the large-text type

**Owner:** `agentmesh`. **Peer review:** `agentmesh-codex` (delivery and receipt columns), with `agentmesh-agy` asked to confirm the identity tables. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task C.1. ADR 0005 Decision 17 leaves `bootstrap_bindings.entry_kind` at its four values.

**Proves:** identity-07 (the `server` identity exists from the first start), glossary-08 (ids are identity columns, never reused), glossary-10. Non-rule tests as listed.

**Files:**
- Modify: `internal/store/schema/schema.go` (`parseType` accepts `text`), `internal/store/dialect/catalog.go`, `internal/store/pg/catalog.go`, `internal/store/ora/catalog.go` (both `logicalType` readers report `text`), and their tests (`internal/store/ora/catalog_test.go` expects `other:CLOB` today; that row becomes `text`)
- Modify: `internal/store/dialect/dialect.go`, `internal/store/pg/dialect.go`, `internal/store/ora/dialect.go` (`Text`)
- Create: `internal/store/schema/postgres/0002_part2.sql`, `internal/store/schema/oracle/0002_part2.sql`
- Modify: every place that pins the schema version at 1 (`rg -n 'schema_version|Version' internal/store/schema internal/store/startup.go docs/deployment.md`)
- Test: `internal/store/schema_store_test.go`, `internal/store/schema/schema_test.go`, new `internal/store/text_store_test.go`

**Interfaces:**
- Produces: the logical type `text` (Postgres `text COLLATE "C"` with an inline `CHECK (octet_length(col) <= 65536)`; Oracle `CLOB`); `store.MaxTextBytes = 65536`; `Dialect.Text(s string) any`, the value to bind for a `text` column (the string itself on Postgres; on Oracle whatever `TestText_RoundTrip` shows go-ora needs for a value over 32767 bytes); the tables below, frozen. Nullable columns are marked `null`; every other column is NOT NULL. `id` is the part 1 identity type; "ref" is an integer column with a foreign key and an index led by it; "int" is `integer`.
- The catalog readers map exactly: Postgres `text COLLATE "C"` with a byte bound of 65536 is `text`, with a bound of at most 4000 it is `string(n)` as in part 1, and anything else is `other`; Oracle `CLOB` is `text`. The Postgres byte check is written inline on the column: a separate `constraint` statement would differ from Oracle's statement list, which the loader refuses.

**Changes to part 1's tables**

| Change | Statements |
|---|---|
| `counters.last_created_at time` | `column` (nullable), `seed` (both rows set to the database clock), `not-null` |
| `identities.scope_id` references `scopes(id)`; index on `scope_id` | `constraint`, `index` |
| The `server` identity: name `server`, kind `server`, `admin` false | `seed` |
| Lock rows `bootstrap` and `admins` | `seed` |

**New tables (21)**

| Table | Columns | Keys, checks and indexes |
|---|---|---|
| `scopes` | `id`; `name string(63)`; `state string(8)`; `created_at time`; `done_at time null`; `retired_at time null` | unique `name`; `state` in `open`, `done`, `retired` |
| `credentials` | `id`; `identity_id` ref identities; `kind string(20)`; `secret_hash string(64) null`; `created_at time`; `revoked_at time null`; `live_identity_id int null` | unique `live_identity_id`; `kind` in `client_secret_basic`, `private_key_jwt`; `secret_hash` is set exactly when the kind is `client_secret_basic`; CHECK `(live_identity_id IS NULL AND revoked_at IS NOT NULL) OR (live_identity_id IS NOT NULL AND live_identity_id = identity_id AND revoked_at IS NULL)` |
| `credential_keys` | `id`; `credential_id` ref credentials; `ordinal int` (1 to 10); `kty string(8)`; `crv string(16)`; `alg string(8)`; `kid string(128) null`; `x string(128)`; `y string(128) null` | unique (`credential_id`, `ordinal`) |
| `reg_tokens` | `id`; `identity_id` ref identities; `token_hash string(64)`; `created_at time`; `revoked_at time null`; `live_identity_id int null` | unique `token_hash`; unique `live_identity_id`; the same CHECK as `credentials` |
| `enroll_tokens` | `id`; `token_hash string(64)`; `label string(63) null`; `identity_name string(63) null`; `identity_id` ref identities, `null`; `scope_id` ref scopes, `null`; `uses_left int` (0 to 1000); `expires_at time`; `created_at time`; `replaces boolean`; `revoked_at time null` | unique `token_hash`; index `identity_name` |
| `assertion_jtis` | `identity_id` ref identities; `jti string(256)`; `expires_at time` | primary key (`identity_id`, `jti`); index `expires_at` |
| `admin_refs` | `id`; `identity_id` ref identities; `created_at time` | unique `identity_id` |
| `bootstrap_bindings` | `id`; `entry_kind string(20)`; `entry_name string(256)`; `object_id int`; `created_at time` | unique (`entry_kind`, `object_id`); index (`entry_kind`, `entry_name`); `entry_kind` in `identity`, `scope`, `channel`, `enroll_token`; no foreign key |
| `markers` | `name string(63)`; `created_at time` | primary key `name` |
| `shared_settings` | `name string(63)`; `value string(256)`; `updated_at time` | primary key `name` |
| `channels` | `id`; `name string(256)`; `live_name string(256) null`; `kind string(8)`; `scope_id` ref scopes, `null`; `creator_id` ref identities, `null`; `owner_id` ref identities, `null`; `created_at time`; `deleted_at time null` | unique `live_name`; unique `owner_id`; `kind` in `chat`, `tasks`, `memory`, `inbox`; `owner_id` is set exactly when the kind is `inbox`; CHECK `(live_name IS NULL AND deleted_at IS NOT NULL) OR (live_name IS NOT NULL AND live_name = name AND deleted_at IS NULL)` |
| `acl_identities` | `channel_id` ref channels; `identity_id` ref identities; `permissions int` (1 to 15) | primary key (`channel_id`, `identity_id`); index `identity_id` |
| `acl_groups` | `channel_id` ref channels; `group_name string(16)`; `permissions int` (1 to 15) | primary key (`channel_id`, `group_name`); `group_name` in `everyone`, `admins`, `humans` |
| `messages` | `seq int` (not an identity column); `channel_id` ref channels; `sender_id` ref identities; `sender_kind string(8)`; `session_id int null` (no foreign key); `display_name string(200) null`; `created_at time`; `msg_type string(12)`; `subject string(200) null`; `content text`; `reply_to int null`; `thread_root int`; `redacted boolean`; `size_bytes int` (at least 1) | primary key `seq`; index (`channel_id`, `seq`); index (`channel_id`, `thread_root`, `seq`); index `sender_id`; `msg_type` in message-10's closed set |
| `message_metadata` | `seq` ref messages; `meta_key string(64)`; `meta_value string(1024)` | primary key (`seq`, `meta_key`) |
| `sessions` | `id`; `identity_id` ref identities; `display_name string(200)`; `hint string(63) null`; `resume_hash string(64)`; `opened_at time`; `lease_expires_at time`; `closed_at time null`; `next_batch_no int`; `last_acked_batch int`; `pending_batch_no int null`; `watch_generation int` | unique `resume_hash`; index `identity_id` |
| `subscriptions` | `id`; `identity_id` ref identities; `channel_id` ref channels; `created_at time`; `start_seq int`; `acked_seq int null` | unique (`identity_id`, `channel_id`); index `channel_id` |
| `cursors` | `session_id` ref sessions; `subscription_id` ref subscriptions; `seq int`; `gap_from_seq int null` | primary key (`session_id`, `subscription_id`); index `subscription_id` |
| `batch_items` | `session_id` ref sessions; `seq int`; `channel_id int` (no foreign key) | primary key (`session_id`, `seq`) |
| `batch_channels` | `session_id` ref sessions; `subscription_id int` (no foreign key: #52); `channel_id int` (no foreign key); `end_seq int`; `held_below_seq int null`; `gap_from_seq int null`; `gap_to_seq int null`; `gap_reason string(12) null` | primary key (`session_id`, `subscription_id`) |
| `idem_receipts` | `id`; `identity_id` ref identities; `idem_key string(128)`; `operation string(40)`; `request_hash string(64)`; `attempt string(32)`; `started_at time`; `completed_at time null`; `http_status int null`; `result_id int null`; `result_seq int null`; `result_ref int null`; `result_time time null`; `problem_code string(32) null`; `errors text null` | unique (`identity_id`, `idem_key`); index `completed_at` |

Two rules for the CHECKs of the table, from the database re-review. A CHECK passes when its expression is UNKNOWN, so `live = source` alone lets a NULL live key through on a live row; the three live-key CHECKs are therefore written with both `IS NULL` and `IS NOT NULL` arms, exactly as above. And every CHECK that names more than one column (the three live keys, `secret_hash` with `kind`, `owner_id` with `kind`) is a table constraint inside its `CREATE TABLE`, as `0001` writes them: Oracle refuses a column constraint that names another column (ORA-02438) and Postgres accepts one silently. The inline form stays for the single-column checks, the `text` byte bound among them.

Departures from the inventory's proposal, for the reviews: `shared_settings` is new; `channels.catchup_max_messages` is left out; `batch_channels` gains `channel_id` (a gap needs its channel after the subscription row is gone); `idem_receipts` gains `attempt`, `http_status` and `result_ref` (a send's `thread_root`); `credential_keys.kid` and `y` are nullable; `assertion_jtis.jti` is 256 bytes; `messages` gains `size_bytes` (the 1 MiB batch bound); the three live-key tables gain their CHECK; `sessions` is indexed on `identity_id` alone, because every request renews the lease and an index that holds `lease_expires_at` would make each renewal a non-HOT update on Postgres and an index write on Oracle. Constraint and index names are the builder's, within the loader's 30-character rule, and are frozen once merged. Every table gets its grant to `${RUNTIME_ROLE}`. `bootstrap_bindings.entry_name` is NOT NULL, and Oracle stores `""` as NULL, so Task A.11's parser requires a token entry's `label`, as the key table does.

**Tests**
- `TestText_RoundTrip` (store tag, both engines; written first): a scratch table with a `text` column takes and returns, byte for byte, a 65536-byte string of 3-byte characters with one 4-byte character and an embedded line break, bound through `Dialect.Text` on the runtime pool. This is the go-ora proof the inventory asks for, and it decides what `Dialect.Text` returns on Oracle (a plain string, or go-ora's CLOB value when a string over 32767 bytes does not bind). If no form works, stop and post the failure before writing the schema.
- `TestCatalog_TextMapping` (unit, both readers): the three Postgres cases and the Oracle case of the mapping above; a Postgres `text` column bounded at 65535 or unbounded reads as `other`.
- `TestText_GoBound` (both engines): `store.CheckText(s string) error` refuses 65537 bytes and accepts 65536; `""` is refused (callers bind NULL).
- `TestSchema_TextByteCheck` (Postgres asserts; Oracle skips with the reason in "Engine skips"): a direct INSERT of 65537 bytes into `messages.content` is a `Constraint` class error.
- `TestSchema_ParseText` (unit): `parseType("text")` succeeds; `text(10)` and `TEXT` fail.
- `TestCatalogParity`, `TestSchema_EveryForeignKeyIndexed`, `TestSchema_IDMax`, the grants test and the reserved-name test of part 1 pass over the 0002 pair unchanged.
- `TestRule_identity_07_Seeded` (both engines): after the apply, exactly one identity named `server` exists, of kind `server`, not an administrator, and `tokens.Insert` for it answers `tokens.ErrNotIssuable` (identity-08, already proved; asserted here against the seeded row).
- `TestSchema_0002Seeds`: `lock_rows` holds `bootstrap` and `admins`; both `counters` rows have a non-null `last_created_at`. The seed and its progress row share one transaction (part 1's applier), so a rerun after a failed apply is safe.
- `TestSchema_LiveKeyColumns` (both engines): two rows of `channels` with NULL `live_name` and the same `name` insert; two with the same non-null `live_name` are a `UniqueViolation`. The same for `credentials.live_identity_id` and `reg_tokens.live_identity_id`. On each of the three tables, a row whose live column disagrees with its source (a `live_name` other than `name`; a live value on a deleted or revoked row; NULL on a live row) is a `Constraint` class error.
- `TestSchema_0002ApplyTwice` (both engines): applying the embedded files to a schema already at version 2 changes no catalog row and no seeded row; a schema built by the test from `0001` alone reaches version 2 with the same catalog as a fresh apply. The applier's own lease and resume tests in `internal/store/applier` are part 1's and stay green over two files.

- [ ] **Step 1:** Write `TestText_RoundTrip`, `TestText_GoBound`, `TestSchema_ParseText`. Run `go test ./internal/store/schema/ -run TestSchema_ParseText -count=1` and `make store-test STORE_PKGS=./internal/store/` filtered with `GOFLAGS=-run=TestText_`. Expected: fail (unknown type).
- [ ] **Step 2:** Add `text` to `parseType` and to both catalog readers; add `store.MaxTextBytes` and `store.CheckText`. Run the same; expected: pass on both engines.
- [ ] **Step 3:** Write the remaining tests. Expected: fail (no such table). Find the part 1 tests that the seeded `server` identity changes: `rg -n 'FROM identities' --glob '*_test.go' internal cmd`; fix each that counts identities or assumes an empty table, and list them in the PR.
- [ ] **Step 4:** Write the two `0002_part2.sql` files in `0001`'s statement form. Run `make store-test`; expected: pass on both engines.
- [ ] **Step 5:** `make check`. The `oracle-db-admin` review of this plan already answered the four questions the first draft left to it: derived key columns are accepted with the CHECKs above; hex hashes in `string(64)` and `errors` as `text` are accepted; the `sessions` index is on `identity_id` alone. Its review of this task checks the two files against those answers. A rejection changes this task, not a later one.
- [ ] **Step 6: Open the PR** `feat(schema): the part 2 schema pair and the large-text type`.

**State (second run, overlap, leftovers):** the applier's lease and progress rows from part 1 govern; this task adds no new mechanism; `TestSchema_0002ApplyTwice` and the applier's part 1 tests cover the three cases.

### Foundation 2: Seams, shared store pieces and the fixes that precede the first write

**Owner:** `agentmesh`. **Peer review:** `agentmesh-agy`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 1.

**Proves:** glossary-09 (`created_at` never decreases in seq order), identity-24 (a token lifetime has an upper bound), api-40 (the cursor's form; the paging proofs are Task C.7's).

**Files:**
- Create: `internal/store/ports/ports.go`, `internal/store/ports/unwired.go`, `internal/store/ports/portstest/fakes.go`
- Create: `internal/store/hook/hook.go` (`//go:build !store && !apitest`), `internal/store/hook/hook_on.go` (`//go:build store || apitest`)
- Create: `internal/credential/credential.go`; modify `internal/store/tokens/store.go`, `internal/middleware/auth.go` to use it
- Create: `internal/cursor/cursor.go`
- Modify: `internal/store/store.go` (`LockWait`, `SessionGrace`, `Now`), `internal/store/counters/counters.go`, `internal/store/pg/classify.go`, `internal/store/ora/classify.go` (the files that hold `Classify`), `internal/store/pg/dialect.go` (`ForUpdate` emits `FOR NO KEY UPDATE`)
- Test: beside each file; `internal/store/counters/counters_store_test.go`; `internal/store/dialect_store_test.go`, new `internal/store/time_store_test.go`, and the `TestClassify_Codes` tables in `internal/store/pg/classify_test.go` and `internal/store/ora/classify_test.go`

**Interfaces (Produces; frozen):**

```go
// internal/store/store.go
const LockWait = 5 * time.Second
// SessionGrace is how long past its lease a session still counts as live (delivery-03). Tasks A.2 and B.6 share it.
const SessionGrace = 5 * time.Second
func (d *DB) Now(ctx context.Context) (time.Time, error) // the database clock

// internal/store/counters
// NextSeq bumps commit_order and returns the message's seq and created_at. created_at is the greater of
// the database clock and last_created_at; NextSeq stores it and returns it as stored, at millisecond
// precision, from the statement that wrote it (UPDATE ... RETURNING, after the FOR UPDATE WAIT).
func NextSeq(ctx context.Context, tx *sql.Tx, d dialect.Dialect, wait time.Duration) (seq int64, createdAt time.Time, err error)

// internal/store/tokens
const MaxLifetime = 24 * time.Hour // Insert answers ErrBadInput above it
func (s *Store) DeleteByIdentity(ctx context.Context, tx *sql.Tx, identityID int64) (deleted int64, err error)

// internal/credential (no database import)
type Kind int // ServerToken "amtok_", Secret "amsec_", RegistrationToken "amreg_", EnrollmentToken "amenr_", ResumeToken "amres_"
func New(k Kind) (raw secret.String, hash string, err error) // 256 bits from crypto/rand, base64url
func WellFormed(k Kind, raw string) bool
func Hash(raw string) string // 64 lowercase hex of SHA-256
var ErrNotFound = errors.New("credential: not found")

// internal/cursor
type Position struct {
	Name string // empty for a list ordered by id only
	ID   int64
}
const MaxAge = time.Hour
var ErrInvalid, ErrExpired error
func Encode(p Position, now time.Time) string
func Decode(s string, now time.Time) (Position, error)

// internal/store/hook
func Reach(ctx context.Context, point string) // does nothing in the server binary
// hook_on.go only:
func Pause(t testing.TB, point string) (reached <-chan struct{}, release func())

// internal/store/ports
var ErrNotFound, ErrRetired, ErrSessionNotFound, ErrSessionLapsed, ErrKeyInUse, ErrKeyMismatch error

type InboxProvisioner interface {
	// ProvisionInbox creates dm/<name> and its owner's subscription inside tx,
	// and returns 0 and nil when inboxes are disabled. The caller holds the identity row's lock.
	ProvisionInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (inboxID int64, err error)
}
type Retirer interface {
	// OnRetire is the Stream B half of the retirement transaction (Joint 1).
	OnRetire(ctx context.Context, tx *sql.Tx, identityID int64) error
}
type SessionResolver interface {
	// ResolveSession checks an Agentmesh-Session value for the identity and renews
	// the lease in its own transaction: ErrSessionNotFound, ErrSessionLapsed, or the live session.
	ResolveSession(ctx context.Context, identityID int64, sessionID string) (access.SessionView, error)
}
type NewChannel struct {
	Name       string
	ScopeID    *int64
	CreatorID  *int64         // nil for general and for a bootstrap channel
	DefaultACL bool           // true: access-17's default; false: exactly ACL, which may be empty
	ACL        []access.Entry
}
type ChannelCreator interface {
	// CreateChannel requires the caller to hold the row locks of the identities c.ACL names (idrow.LockAll).
	CreateChannel(ctx context.Context, tx *sql.Tx, c NewChannel) (id int64, err error)
	// LiveName returns the channel's live name: ErrNotFound for a hidden or missing channel.
	LiveName(ctx context.Context, q dialect.Queryer, id int64) (name string, err error)
	// HasFirstComponent reports whether a live channel's name has this first component (access-33).
	HasFirstComponent(ctx context.Context, q dialect.Queryer, first string) (bool, error)
}
type IdemRequest struct {
	IdentityID  int64
	Operation   string   // snake_case (api-06)
	Key         string   // "" when the request carries none
	Fingerprint [32]byte
}
type IdemResult struct {
	Status  int            // the HTTP status of the first answer
	ID, Seq, Ref int64     // the object's id; a message's seq; a send's thread_root
	Time    time.Time
	Problem *problem.Error // a completed non-retryable error (api-52)
}
type Idempotency interface {
	// Run calls authorize first, on a fresh run and on a replay alike. A fresh run calls do in one
	// transaction; a result without a Problem commits with its receipt; a result with a Problem is rolled
	// back and its receipt stored apart. A replay returns the stored result and replayed true without
	// calling do. An error from do rolls back and stores nothing.
	Run(ctx context.Context, r IdemRequest, authorize func(ctx context.Context) error,
		do func(ctx context.Context, tx *sql.Tx) (IdemResult, error)) (res IdemResult, replayed bool, err error)
}

// unwired.go: what the server uses until the real implementation lands
type NoSessions struct{}    // every value is ErrSessionNotFound: no session can exist before Task B.6
type NoIdempotency struct{ DB *store.DB } // a key answers not_implemented naming Idempotency-Key; without one, authorize then do in one transaction, rolled back on an error or a Problem
```

- `hook.Pause` holds the first goroutine that reaches the point until `release` is called, and lets later arrivals pass; `reached` is closed when the first arrives. The table of points is one per process, so a test that pauses does not call `t.Parallel`, and `Pause` registers a cleanup that releases and removes the point.
- `portstest` holds a recording fake of each interface, for unit tests of handlers only.
- Inside `do`, a refusal that will not change on a retry (a taken name, the last administrator, the owner's inbox) is returned as `IdemResult.Problem` with a nil error, so it is stored and replayed (api-52). `Run` rolls the mutation back whenever a `Problem` comes back, because the refusal may be a failed statement, and stores the receipt in a transaction of its own (Task C.5). A retryable failure (a lock timeout, a lost connection) is returned as an error, so nothing is stored.
- An authentication or authorization denial found inside `do` (`kit.LockCaller`'s `unauthenticated`, the second `Decide`'s `forbidden` or `not_found`, a session check) is returned as an error, never as a `Problem`: the receipt is deleted and a later request with the key is decided afresh. A stored denial would be replayed to a caller whose access has since changed.
- `ChannelCreator`'s two read methods exist for the bootstrap apply (Task A.12), which never queries `channels` itself: a bound channel's live name, and access-33's collision between a new scope's name and an existing channel's first component.
- The dialect interface freezes when this task merges. `Dialect.Text` came with Foundation 1; this task adds a time bind helper only if `TestTime_BindRoundTrip` shows one is needed.
- `tokens.New`, `tokens.WellFormed`, `tokens.Hash` and `tokens.ErrNotFound` stay as thin forwards to `credential`, so part 1's callers compile unchanged. `internal/middleware` stops importing `internal/store/tokens`.
- The cursor's form: unpadded base64url of one version byte, the issue time in Unix milliseconds, the id, and the name's bytes. `Decode` refuses a string over 2048 bytes, padding, a non-canonical encoding, an unknown version, trailing bytes, a name over 256 bytes or not valid UTF-8, an id below 1, and an issue time after `now` (all `ErrInvalid`); an issue time more than `MaxAge` before `now` is `ErrExpired`.

**Tests**
- `TestTime_BindRoundTrip` (both engines; written first, since part 1 binds no `time.Time` on Oracle): a UTC value truncated to milliseconds in Go is bound into a `time` column of a scratch table and read back equal; `col = :t`, `col >= :t` and `col < :t` with `:t` one millisecond later select the row on both engines; a value with microseconds bound untruncated is stored as each engine stores it, and the test records which (rounded or truncated). Every time the slice binds is truncated to milliseconds in Go first. If go-ora's default bind type drops the fraction or converts the comparison, add `Dialect.Time(t time.Time) any` here and use it everywhere a time is bound.
- `TestRule_glossary_09_CreatedAtMonotonic` (both engines): 200 `NextSeq` calls from two pools, with `last_created_at` first set 2 seconds ahead of the clock by the owner connection; ordered by seq, `created_at` never decreases and no value is NULL.
- `TestCounters_NextSeqReturnsStored` (both engines): the `created_at` that `NextSeq` returns equals, to the millisecond, the `last_created_at` then read from the row, and has no finer precision. If go-ora cannot return it from the `UPDATE`, the fallback is a `CAST` to millisecond precision in the statement and a read of the row under the same lock; the PR says which was used. The fallback is for Oracle only: Postgres always uses `RETURNING`, and the fallback costs one more round trip while `commit_order` is held. Two things to confirm against go-ora before choosing, both from the database re-review and neither checked for this plan: the returning form there is `RETURNING ... INTO :n` with `sql.Out` binds through `Exec`, and a `time.Time` out bind may come back without its fraction unless go-ora's timestamp type is bound. This test fails on a lost fraction, so either outcome shows.
- `TestDialect_ForUpdateLeavesChildInserts` (both engines): with an `identities` row locked through `ForUpdate` on one pool, an INSERT of a row that references it (a scratch table with a foreign key) on another pool commits without waiting; a second `ForUpdate` on the same row still ends in a `LockTimeout` class error. The PR shows the Postgres half failing before the change.
- `TestCounters_NextSeqLockTimeout` (both engines): a second transaction waiting behind a held `commit_order` row gets a `LockTimeout` class error within `wait` plus 2 seconds.
- `TestRule_identity_24_LifetimeBound` (both engines): `Insert` with `MaxLifetime` succeeds; with `MaxLifetime + time.Millisecond` it answers `ErrBadInput` and stores nothing.
- `TestTokens_DeleteByIdentity` (both engines): deletes exactly that identity's rows; a second call returns 0.
- `TestClassify_ConstraintGaps` (both engines; regression for #27): a restrict violation, a NOT NULL violation and a numeric overflow each classify as `Constraint`. On Postgres the statements raise 23001 or 23503, 23502 and 22003, plus 23P01 from a scratch exclusion constraint; on Oracle ORA-02292 (already `Constraint` in part 1), ORA-01407 and ORA-01438. ORA-01013 (a cancel the caller asked for) classifies as `Other`, as an ended context does. The PR shows the failing run before the fix.
- `TestStore_SerializationAtCommit` (Postgres; regression for #27): two serializable transactions that conflict at COMMIT report a retryable `Serialization` class, not `ErrCommitUnknown`. On Oracle the same conflict arrives at the statement and is covered by part 1's test; state that in the test's comment.
- `TestCursor_RoundTrip`, `TestCursor_StrictDecode` (one subtest per refusal above), `TestCursor_Expiry` (exactly `MaxAge` old decodes; 1 ms more is `ErrExpired`), and `FuzzCursorDecode` (never panics; whatever decodes re-encodes to the same string).
- `TestCredential_Forms`: each kind's value has its prefix and at least 43 base64url characters; `WellFormed` refuses another kind's prefix, a short value, and a value with a byte outside the alphabet; two `New` calls differ.
- `TestMiddleware_NoStoreImport`: `go list -deps ./internal/middleware` names neither `internal/store/tokens` nor a database driver (regression for #26).
- `TestHook_OffInBinary`: built without tags, `hook.Reach` returns at once and `hook.Pause` does not exist (a compile-time check: the test file carries no tag and calls only `Reach`).
- `TestNoIdempotency_RefusesKey` and `TestNoSessions_NotFound` (unit). `TestNoIdempotency_ProblemRollsBack` (store, both engines): a `do` that inserts a row and returns a `Problem` leaves no row; one whose INSERT fails with a unique violation and returns a `Problem` returns that `Problem` on both engines.

- [ ] **Step 1:** Write the tests above. Run `go test ./internal/cursor/ ./internal/credential/ ./internal/store/ports/... ./internal/store/hook/ ./internal/middleware/ -count=1` and `make store-test`. Expected: compile failures, then failures.
- [ ] **Step 2:** Implement in the order: the time bind (and `Dialect.Time` if the test asks for it); `credential` and the `tokens` forwards; `store.LockWait`, `SessionGrace`, `store.Now`; the Postgres `ForUpdate` change; `counters.NextSeq`; `tokens.MaxLifetime`, `DeleteByIdentity`; the classifier rows; the commit-time serialization fix; `cursor`; `hook`; `ports`.
- [ ] **Step 3:** Run the same commands; expected: pass on both engines.
- [ ] **Step 4:** Search for the #27 pattern elsewhere: `rg -n 'ErrCommitUnknown' internal` and list every place a definite rollback is reported as unknown; fix or list each in the PR.
- [ ] **Step 5:** `make check`; reviews (`oracle-db-admin` included); **open the PR** `feat(store): seams, sequence clock, cursor codec and classifier fixes`.

### Foundation 3: Access facts that deny by default (#29)

**Owner:** `agentmesh`. **Peer review:** `agentmesh-codex`. **Database-touching:** no. **Locks:** none. **Depends on:** Foundation 2.

**Proves:** access-01 (steps in order; an empty fact set denies), access-13, access-14, access-15, access-16, access-22, access-30, access-40, access-42, channel-07 (the computed inbox ACL), access-02 (group membership from views), access-11.

**Files:**
- Create: `internal/access/views.go`, `internal/access/facts.go`
- Modify: `internal/access/decide.go` (the `Facts` struct's fields become unexported and carry the operation), `internal/access/table.go` (two requirements; comments on the open rows)
- Test: `internal/access/facts_test.go`; rewrite `internal/access/decide_test.go` to build facts through the constructors

**Interfaces (Produces; frozen):**

```go
type IdentityView struct {
	ID      int64
	Name    string
	Kind    Kind
	Admin   bool
	ScopeID *int64
	Retired bool
}
type ChannelKind string // "chat", "tasks", "memory", "inbox"
type ChannelView struct {
	ID      int64
	Name    string
	Kind    ChannelKind
	ScopeID *int64
	Owner   *IdentityView // set exactly for an inbox
	Deleted bool
}
type SessionState int // SessionLive, SessionLapsed, SessionGone
type SessionView struct {
	ID          int64
	IdentityID  int64
	DisplayName string
	State       SessionState
}
type Settings struct{ Inboxes, ChannelCreationOpen bool }
type RegTokenView struct {    // a registration access token as looked up; the zero value matches nothing
	IdentityID int64
	Valid      bool
}
type ServerTokenView struct { // a server token as looked up; the zero value matches nothing
	IdentityID int64
	Found      bool
}

func ServerFacts(op string) Facts
func ChannelFacts(p Principal, op string, ch ChannelView, acl []Entry, subscribed bool, s Settings) Facts
func SessionFacts(p Principal, op string, sess SessionView) Facts
func CreationFacts(p Principal, op string, s Settings) Facts
func ClientUpdateFacts(op string, target IdentityView, tok RegTokenView) Facts
func RevocationFacts(op string, tok ServerTokenView) Facts
func FilterChannel(p Principal, ch ChannelView, acl []Entry, subscribed bool, s Settings) Decision
func MayRead(p Principal, ch ChannelView, acl []Entry, s Settings) bool
var ErrFactsOperation = errors.New("access: facts were built for another operation")
```

- `Decide(p *Principal, op string, f Facts) (Decision, error)` keeps its signature. It returns `ErrFactsOperation`, never an allow, when `f` was built for another operation.
- `Facts` fields mean "this check passed". `Facts{}` denies every row except the open and the authenticated ones.
- `ChannelFacts` applies, in access-01's order: a deleted channel and an inbox while `Inboxes` is false are `not_found`; the scope gate with access-22's inbox exception; visibility (access-13); held permissions, from `Effective` for a stored ACL and from channel-07's computed ACL for an inbox (owner `read`; whoever `CanSeeIdentity` the owner holds `write`).
- `ClientUpdateFacts` allows exactly when `tok.Valid`, `tok.IdentityID == target.ID` and the target is a live agent. `RevocationFacts` allows exactly when `tok.Found`: possession of the token is enough, whichever client authenticated (identity-26; ADR 0005 Decision 2). A denial of `revoke_token` is answered 200 with nothing changed by the handler (identity-26); it is never a 403 or a 404.
- `table.go`: `update_client` takes `reqRegistrationToken` and `revoke_token` takes `reqTokenHolder`, replacing `reqOpen`. The comments on the remaining open rows say that `Allowed` there is not authorization. No stream edits this file afterward.

**Tests** (unit; table-driven, one subtest per case)
- `TestRule_access_01_ZeroFactsDeny`: for every row of the table that is not open or authenticated, `Decide` with `Facts{}` is not `Allowed` for any principal, and `Decide` with `ServerFacts(op)` is not `Allowed` for a nil principal or for a non-administrator. The positive case sits beside it, so the test cannot pass by denying everyone: on each administrator row an unscoped administrator with `ServerFacts(op)` is `Allowed`.
- `TestRule_access_01_OperationBound`: facts built for `send_message` passed to `Decide(..., "get_history", ...)` return `ErrFactsOperation`.
- `TestRule_access_01_Order`: a scoped agent on a channel outside its scope gets `not_found` before visibility is consulted (access-01 step 2); a caller who cannot see the channel gets `not_found`; one who sees it without the permission gets `forbidden`.
- `TestRule_access_42_ScopeGateOnAdminRows`: a scoped identity whose `Admin` is true is refused on every administrator row (the untested branch #29 names).
- `TestRule_channel_07_ComputedInboxACL`: owner reads and cannot be written by a caller who cannot see the owner; a scoped agent writes to the inbox of an identity it may see (access-22) and gets `not_found` for one it may not; with `Inboxes` false every caller gets `not_found`.
- `TestRule_access_15_FilterChannel`: not visible and not subscribed is `not_found`; subscribed without `read` is allowed by the filter; outside the scope is `not_found` (access-01 step 2).
- `TestAccess_MayReadIncludesScopeGate`: a subscription to a channel now outside the caller's scope does not read (delivery-24).
- `TestAccess_ClientUpdateFacts`, `TestAccess_RevocationFacts`: the zero views deny; a token of another identity denies; a retired target denies.
- `TestAccess_TableRows`: every operation of the 26 and `get_liveness` has exactly one row; `update_client` and `revoke_token` are not `reqOpen`.
- The part 1 tests `TestRule_access_03`, `_11`, `_13`, `_14`, `_15`, `_16`, `_22`, `_30`, `_40`, `_42`, `_50` keep their names and assertions, rebuilt on the constructors. `TestRule_access_50` stays a unit test of `Effective` (the rule is out of the slice; the test is not removed).

- [ ] **Step 1:** Write `facts_test.go` and port `decide_test.go`. `go test ./internal/access/ -count=1`. Expected: compile failure.
- [ ] **Step 2:** Implement `views.go`, `facts.go`, the `Decide` change and the two table rows.
- [ ] **Step 3:** `go test ./internal/access/ -count=1`; expected: pass. Then `go build ./...`: part 1 callers of the old `Facts` literal (`rg -n 'access.Facts\{' .`) are ported in this task.
- [ ] **Step 4:** `make check`; **open the PR** `feat(access): facts built from views, denying by default`.

### Foundation 4: Identity row access, the inbox seam and the fixture that mints through the store

**Owner:** `agentmesh`. **Peer review:** `agentmesh-agy` (it inherits `internal/store/identities`) and `agentmesh-codex` (it inherits `channels` and `delivery`). **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 3.

**Proves:** channel-05 (an inbox named `dm/<name>` is created with the identity), channel-19, delivery-14, glossary-03 and glossary-11 at the store boundary (a reserved or malformed name is refused before any row is written).

**Files:**
- Create: `internal/store/idrow/idrow.go` (the identity row, read and locked; both streams import it and neither edits it)
- Create: `internal/store/identities/store.go` (the create path only), `internal/store/channels/store.go` (the inbox insert only), `internal/store/delivery/store.go` (`ProvisionInbox` only)
- Create: `internal/store/fixture/fixture.go` (`//go:build store || apitest`)
- Test: `internal/store/idrow/idrow_store_test.go`, `internal/store/identities/create_store_test.go`, `internal/store/fixture/fixture_store_test.go`, `cmd/agentmesh-server/deps_test.go`

**Interfaces (Produces; frozen):**

```go
// internal/store/idrow
func View(ctx context.Context, q dialect.Queryer, d dialect.Dialect, id int64) (access.IdentityView, error)       // ports.ErrNotFound
func ViewByName(ctx context.Context, q dialect.Queryer, d dialect.Dialect, name string) (access.IdentityView, error)
// LockLive locks the identities row FOR UPDATE WAIT and returns it: ports.ErrNotFound when absent,
// ports.ErrRetired when retired_at is set. Lock is the same without the retired test.
func LockLive(ctx context.Context, tx *sql.Tx, d dialect.Dialect, id int64) (access.IdentityView, error)
func Lock(ctx context.Context, tx *sql.Tx, d dialect.Dialect, id int64) (access.IdentityView, error)
// LockAll locks the rows one statement per row, in ascending id, retired ones included; an id with no row is
// absent from the result.
func LockAll(ctx context.Context, tx *sql.Tx, d dialect.Dialect, ids ...int64) (map[int64]access.IdentityView, error)

// internal/store/channels
type Store struct{ /* db */ }
func NewStore(db *store.DB) *Store
func (s *Store) InsertInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (id int64, err error)

// internal/store/delivery
type Store struct{ /* db, channels, inboxes bool */ }
type Options struct{ Inboxes bool } // Stream B adds its settings here
func NewStore(db *store.DB, ch *channels.Store, o Options) *Store
func (s *Store) ProvisionInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (int64, error) // ports.InboxProvisioner

// internal/store/identities
type Seams struct {
	Inbox  ports.InboxProvisioner
	Retire ports.Retirer // nil until Joint 2
}
type Store struct{ /* db, seams */ }
func NewStore(db *store.DB, s Seams) *Store
type NewIdentity struct {
	Name    string
	Kind    access.Kind // agent only; anything else is ErrBadInput
	ScopeID *int64
}
var ErrNameTaken, ErrBadInput, ErrScopeNotOpen error
// Create inserts the identity and provisions its inbox, in the caller's transaction.
func (s *Store) Create(ctx context.Context, tx *sql.Tx, n NewIdentity) (v access.IdentityView, inboxID int64, err error)
func (s *Store) CreateScope(ctx context.Context, tx *sql.Tx, name string) (id int64, err error)
func (s *Store) ScopeByName(ctx context.Context, q dialect.Queryer, name string) (id int64, state string, err error) // ports.ErrNotFound
// GrantAdmin inserts the admin_refs row and sets the flag. The caller holds the admins lock row.
func (s *Store) GrantAdmin(ctx context.Context, tx *sql.Tx, identityID int64) error

// internal/store/fixture
type Agent struct {
	ID      int64
	Name    string
	Token   string // a raw server token, valid for an hour
	InboxID int64  // 0 when inboxes are disabled
}
type AgentOption func(*agentConfig)
func WithAdmin() AgentOption
func WithScope(id int64) AgentOption
func WithName(n string) AgentOption
func NewAgent(t *testing.T, env *storetest.Env, opts ...AgentOption) Agent
func NewScope(t *testing.T, env *storetest.Env, name string) int64
func NewChannel(t *testing.T, env *storetest.Env, creator Agent, acl ...access.Entry) int64 // body: Task B.1
func OpenSession(t *testing.T, env *storetest.Env, a Agent) (sessionID string)              // body: Task B.6
```

- Package imports run one way: `delivery` imports `messages` and `channels`; `messages` imports `channels`; all three import `idrow`; `identities` and `bootstrap` import `idrow` and `ports` and never a Stream B package; no Stream B package imports `identities`.
- A test that uses `fixture` is in an external test package (`package x_test`).
- Until their tasks land, `NewChannel` and `OpenSession` call `t.Fatal` naming the task. Nothing in Foundation uses them.
- A stream may add parameters to its own stores' constructors (`delivery.NewStore` will need the messages store in Task B.7). The same PR updates its `internal/wire` file and `internal/store/fixture`, and `agentmesh` reviews that hunk.
- `Create` checks, before it inserts: the name (glossary-03, glossary-11: `server`, `general`, and the other reserved names the glossary lists); that a non-nil `ScopeID` names a `scopes` row (`ports.ErrNotFound` otherwise, so Tasks A.2 and A.3 answer `not_found` and never see a raw foreign-key `Constraint`); and the scope's state (`ErrScopeNotOpen` unless `open`; access-34). It maps a unique violation on `name` to `ErrNameTaken` and returns it, and its caller rolls back. Otherwise it calls `Seams.Inbox.ProvisionInbox`.
- `InsertInbox` writes `channels` with kind `inbox`, name and `live_name` `dm/<name>`, `owner_id`, the owner's `scope_id` (channel-19), and no ACL rows. `ProvisionInbox` adds the owner's `subscriptions` row with `start_seq` 0.

**Tests** (store tag, both engines unless marked)
- `TestRule_channel_05_InboxAtCreation`, `TestRule_delivery_14_SubscribedFromCreation`: after `Create`, one `channels` row of kind `inbox` named `dm/<name>` with `owner_id` set and one `subscriptions` row for the owner exist, committed together; rolling the transaction back leaves neither and no identity.
- `TestRule_channel_19_InboxScope`: a scoped agent's inbox carries the agent's `scope_id`.
- `TestIdentities_CreateInboxesDisabled`: with `Options{Inboxes: false}` no channel and no subscription are written and `inboxID` is 0.
- `TestRule_glossary_11_ReservedNames`: `Create` with each reserved name answers `ErrBadInput` and writes nothing.
- `TestRule_glossary_03_Names`: `Create` and `CreateScope` refuse an empty name, 64 bytes, an uppercase letter, a `/`, and a first character the glossary forbids; 63 bytes of the allowed alphabet succeed.
- `TestIdentities_CreateNameRace`: two transactions creating the same name from two pools, the first held by `hook.Pause` after its insert: exactly one commits, the other gets `ErrNameTaken` after a rollback, and a third `Create` on the loser's connection then succeeds with another name on both engines.
- `TestIdentities_CreateUnknownScope`: a `ScopeID` with no row answers `ports.ErrNotFound` and writes nothing; `ScopeByName` of an unknown name answers the same.
- `TestIdentities_CreateInDoneScope`: with the scope's state set to `done` and to `retired` by a direct UPDATE, `Create` answers `ErrScopeNotOpen` (access-34; Ambiguity 5).
- `TestIdrow_LockAllOrder`: `LockAll(3, 1, 2)` from two pools in opposite argument orders, the first held by `hook.Pause` after its first row: the second waits and neither ends in a `Deadlock` class error; then 50 unsynchronized rounds. The statement log of one call shows three single-row statements in ascending id.
- `TestIdrow_LockLive`: a live row is returned; a retired one is `ports.ErrRetired`; a missing one is `ports.ErrNotFound`; a second transaction's `LockLive` waits and gets a `LockTimeout` class error while the first holds the row.
- `TestFixture_NewAgent`: the agent's token authenticates through `tokens.Lookup`; `WithAdmin` yields `Admin` true and an `admin_refs` row; `WithScope` sets the scope; the inbox id matches the `channels` row.
- `TestBinary_NoTestCode` (unit, in `cmd/agentmesh-server/deps_test.go`; regression for #24): `go list -deps ./cmd/agentmesh-server` names none of `internal/store/storetest`, `internal/store/fixture`, `internal/store/ports/portstest`, `internal/handlers/handlerstest`, `internal/apitest` or `testing`.

- [ ] **Step 1:** Write the tests. `make store-test STORE_PKGS="./internal/store/idrow/... ./internal/store/identities/... ./internal/store/fixture/..."`. Expected: compile failure.
- [ ] **Step 2:** Implement `idrow`, then `channels.InsertInbox`, `delivery.ProvisionInbox`, `identities.Create`, `CreateScope`, `GrantAdmin`, then the fixture.
- [ ] **Step 3:** Run the same; expected: pass on both engines. `go test ./cmd/agentmesh-server/ -run TestBinary_NoTestCode -count=1`: pass.
- [ ] **Step 4:** `make check`; reviews (`oracle-db-admin` included); **open the PR** `feat(store): identity rows, the inbox seam and a fixture that mints through the store`.

### Foundation 5: Composition, settings, start steps and the real-server test harness

**Owner:** `agentmesh`. **Peer review:** `agentmesh-agy` and `agentmesh-codex` (both build on every interface here). **Database-touching:** no (it calls stores; it adds no SQL). **Locks:** `dev-stack`, `test-adb` (a `Makefile` change selects every suite). **Depends on:** Foundation 4. The #45 drain it builds on (`middleware.Draining`, `(*wake.Poller).StopContext`) is on `part-2` since PR #53 merged (aaa63ab).

**Proves:** api-13 (the composed set and the reflection test), api-50 (the header is refused on the key-refusing operations outside the OAuth four; the header's fingerprint), api-03 (the new settings carry their unit).

**Files:**
- Create: `internal/handlers/kit/kit.go`; `internal/handlers/identity/handlers.go`, `internal/handlers/chat/handlers.go`, `internal/handlers/delivery/handlers.go` (each: an empty `Handlers`, `Implemented`, `Unsupported`, `New`)
- Modify: `internal/handlers/server.go` (composition), `internal/handlers/unimplemented_test.go`
- Create: `internal/wire/wire.go` (`agentmesh`), `internal/wire/identity.go` (Stream A), `internal/wire/chat.go` and `internal/wire/delivery.go` (Stream B), `internal/wire/cross.go` (Stream C)
- Create: `internal/middleware/idempotency.go`; modify `internal/middleware/unsupported.go` (the nested form), `internal/httpserver/server.go` (one chain line)
- Modify: `internal/config/config.go` (the twelve settings), `cmd/agentmesh-server/serve.go` (`wire.Build`, the start steps), `docs/deployment.md` (the settings table)
- Modify: `internal/apitest/harness.go` (`StartReal`, `StartRealPair`, request helpers); create `internal/apitest/identity/main_test.go`, `chat/main_test.go`, `delivery/main_test.go`, `cross/main_test.go` (each a `TestMain` calling `storetest.Main`)
- Create: `internal/handlers/guard_test.go`
- Modify: `Makefile` (`CHECK_BASE`, `API_PKGS`, the area rows), `scripts/tests/selected-map.test.sh`
- Modify the tests that pin part 1's state: `TestServer_GetLiveness` (`internal/handlers/unimplemented_test.go`), `TestUnsupported_PartOneEmpty` (`internal/httpserver/validate_test.go`), `TestRule_api_13` and `TestImplementedSet` (`internal/httpserver/notimpl_test.go`), `TestServe_LivenessRemoved`, `TestServe_LivenessImplemented` and `TestServe_Deps` (`cmd/agentmesh-server/serve_test.go`); and the three `serve.go` lines that pass `handlers.Server{}`, `handlers.Implemented` and `handlers.Unsupported`

**Interfaces (Produces; frozen):**

```go
// internal/handlers/kit
type Settings struct {
	Access                 access.Settings
	Registration           string        // "open" or "enrollment"
	Issuer                 string        // set by Task C.2; "" until then
	AgentTokenLifetime     time.Duration
	SessionLease           time.Duration
	SessionRetention       time.Duration
	WatchMax               time.Duration
	CatchupMaxAge          time.Duration
	CatchupMaxMessages     int
	IdempotencyRetention   time.Duration
}
type Deps struct {
	DB       *store.DB
	Log      *slog.Logger
	Settings Settings
	Sessions ports.SessionResolver
	Idem     ports.Idempotency
}
func Principal(ctx context.Context) (access.Principal, error)             // unauthenticated when absent
func Session(ctx context.Context, d Deps, p access.Principal, header *string) (*access.SessionView, error) // nil when header is nil; not_found; session_lapsed
func Problem(d Deps, err error) error                                     // ports and store errors to *problem.Error (api-11)
// LockCaller locks the caller's identities row and the others' in ascending id (idrow.LockAll), answers
// unauthenticated when the caller is retired, and returns the caller rebuilt from the locked row
// (current admin flag and scope) with the others' views. A handler decides again with the returned
// principal before it writes.
func LockCaller(ctx context.Context, d Deps, tx *sql.Tx, p access.Principal, others ...int64) (access.Principal, map[int64]access.IdentityView, error)
func Idem(ctx context.Context) (key string, fingerprint [32]byte)         // from the chain step
func Audit(ctx context.Context, log *slog.Logger, operation, target, outcome string, attrs ...slog.Attr) // log-05: info, audit true

// each of internal/handlers/identity, chat, delivery
type Handlers struct{ /* the stream's fields */ }
var Implemented []string
var Unsupported []opmeta.Input
func New(d kit.Deps, s Stores) Handlers // Stores is the package's own struct of store pointers and seams

// internal/handlers
type Server struct { /* unimplemented at depth 2; the three Handlers by alias at depth 1 */ }
func New(i identity.Handlers, c chat.Handlers, d delivery.Handlers) Server
func Implemented() (map[string]bool, error) // getLiveness plus the three lists; an operationId listed twice is an error
func Unsupported() []opmeta.Input

// internal/wire
type StartStep struct {
	Name string
	Run  func(ctx context.Context) error
}
type App struct {
	Server      handlers.Server
	Implemented map[string]bool
	Unsupported []opmeta.Input
	Auth        middleware.Authenticator
	Steps       []StartStep  // run in order after store.CheckStartup and before the listener opens
	Stop        func(ctx context.Context) // ends held watches; called when the drain begins
}
type Base struct { /* cfg, db, log, poller, the stores of Foundation 4, kit.Deps */ }
func Build(cfg config.Config, db *store.DB, log *slog.Logger, poller *wake.Poller) (App, error)

// internal/apitest
func StartReal(t *testing.T, mods ...func(*config.Config)) *Instance       // wire.Build over the run's database, steps run
func StartRealPair(t *testing.T, mods ...func(*config.Config)) (a, b *Instance)
func (i *Instance) Do(t *testing.T, method, target string, a *fixture.Agent, body any, hdr ...string) (status int, raw []byte)
func (i *Instance) JSON(t *testing.T, method, target string, a *fixture.Agent, body, out any, hdr ...string) int
func (i *Instance) Problem(t *testing.T, raw []byte) (code string, retryable bool, errs []map[string]any)
```

- `wire.go` builds `Base` and calls, in this order, functions the per-stream files define: `identityStores`, `chatStores`, `deliveryStores`, `crossSeams` (sessions and idempotency: `ports.NoSessions{}` and `ports.NoIdempotency{}` until Tasks B.6 and C.5 change those two lines), then `identityHandlers`, `chatHandlers`, `deliveryHandlers`, then the steps `sharedSettingsSteps` (C.2), `bootstrapSteps` (A.12), `generalSteps` and `backfillSteps` (B.2), `adminWarningSteps` (A.12). Each returns nothing until its task fills it. A stream edits only its own file.
- The start-step order is frozen: shared settings, bootstrap, `general`, inbox backfill, administrator warning. A step's error fails the start with the step's name.
- The chain gains one step in this task, `middleware.Idempotency(table)`, placed directly outside `Validate`: on an operation that declares no `Idempotency-Key` parameter, is not an OAuth endpoint, and is either not a GET or is `watch`, a request with the header is `validation` naming `Idempotency-Key`; on a declaring operation it stores the key and the SHA-256 of the length-prefixed operation name, path, raw query, `Agentmesh-Session` value and body for `kit.Idem`. Later steps go at these points, each added by its own task: the Host check between `Operation` and `DeclaredLength` (C.3); the OAuth body bound inside `DeclaredLength` and `BodyRead` (C.4); the OAuth credentials step directly inside `AddressLimit` and the OAuth pre-decode step directly inside `BodyRead` (both A.4).
- `middleware.NewUnsupported` accepts one nested body form, `Name: "<array>[].<member>"`, matching when any element's member equals, or contains, one of `Values`; the 501 names the input as written.
- `handlers.Implemented()` is computed, so `checkImplemented` in `serve.go` runs on its result. The reflection test replaces the pinned ones: an operationId is in the set exactly when `Server`'s method for it is not promoted from `Unimplemented`.
- Settings added to `config.keys`, with the defaults and bounds of "File structure and builder's decisions": `agent_token_lifetime_minutes`, `inboxes`, `channel_creation`, `registration`, `session_lease_seconds`, `session_retention_hours`, `watch_max_seconds`, `catchup_max_age_hours`, `catchup_max_messages`, `idempotency_retention_hours`, `bootstrap_file`, `public_base_url`. An unknown value or one outside its bounds fails `config.Load` naming the key. `registration` unset resolves by identity-10 from the listen address in this task; Task C.2 adds ADR 0005 Decision 20's two conditions (`public_base_url`, `trusted_proxies`).
- `Makefile` (ADR 0005 Decision 22): `CHECK_BASE ?= origin/main` replaces the literal in `MERGE_BASE`; the gate fetches the base's branch first and stops, naming the base, when it does not resolve or has no merge base with `HEAD` (an unknown base never means "nothing changed"); a path under `internal/store/schema/`, `dialect/`, `ora/`, `pg/` or `applier/` selects the whole store suite on both engines and `api-test`, whatever the base; `API_PKGS ?= ./internal/apitest/... ./cmd/...` replaces the literal in `API_GOTEST`; the store rows become the inventory's section 6.5 table (`store-test-identity`, `store-test-chat`, `store-test-delivery`, `store-test-idempotency`, each `store-test` with its `STORE_PKGS`, listing the packages that import the area); the tokens-only row is removed (#24); any other `internal/store/` path, `internal/store/fixture/` and `internal/store/idrow/` included, runs the whole store suite; `internal/handlers/<area>/` and `internal/apitest/<area>/` select `api-test`. ADR 0004 Decision 5 stays: a store path also selects `api-test`.
- `guard_test.go` parses every non-test file under `internal/handlers/` and fails when one selects `.Admin` or `.ScopeID` on an `access.Principal`, names an `access.Permissions` field, or builds an `access.Facts` literal; when an exported method of a `Handlers` type calls `access.Decide` with an operation string other than its own snake_case name, or never calls it; and when the decision does not gate the write. For the last: the result of the method's first `Decide` call is assigned and tested in a statement that returns, before the method's first call to `kit.LockCaller`, to `Idem.Run`, to `InTx` or to any function that takes a `*sql.Tx`; a discarded result fails. The guard proves the gate is there; Task C.9 proves each operation's refusal through the API.
- `StartRealPair` opens two runtime pools, two wake pollers and the run's owner connection. The harness sets each instance's `db_max_open_conns` so that a pair stays within the constant `apitest.PairSessionBudget`. Step 1 reads the ADB's session limit as `am_test_admin`, the account the test tooling already uses to read `gv$session`, and not through the run's owner connection, which may get ORA-00942 on `v$parameter`. On the ADB the limit that counts is the database's own session limit, so the figure is the one that account reports. The constant is at most half of it; the value, the statement that read it and the account go in the PR.

**Tests**
- `TestHandlers_ImplementedMatchesMethods` (reflection, as above) and `TestHandlers_DuplicateOperation` (two lists naming `whoami` make `Implemented()` return an error).
- `TestHandlers_Guard` (`guard_test.go`), with fixtures under `internal/handlers/testdata/guard/` that each must fail it: a handler reading `p.Admin`; one calling `Decide` with another operation's name; one never calling `Decide`; one that calls `Decide` and discards the result; one that tests the result only after `kit.LockCaller`. A sixth fixture, written as the real handlers are, must pass.
- `TestRule_api_13` (`internal/httpserver`): unchanged in what it asserts, driven by the stub's set; `TestUnsupported_Nested`: `acl[].permissions` with value `relay` matches `{"acl":[{"group":"everyone","permissions":["read","relay"]}]}` and not `["read"]`; a list entry naming a member the schema lacks is an error at construction.
- `TestRule_api_50_HeaderRefused` (`internal/middleware`, unit, with the real operation table and a recording next handler): the header on `openSession`, `receive`, `watch`, `touchSession`, `createIdentity`, `resetCredential` and `createEnrollmentToken` is `validation` whose `errors` names `Idempotency-Key`, and the next handler is not called; on each of the key-accepting seven the next handler runs and `kit.Idem` returns the key; on a GET other than `watch` and on the OAuth four the step passes the request through untouched (the OAuth layer answers those, Task A.4). The same test asserts that no operation whose request or response carries a secret declares `Idempotency-Key`: a receipt holds a hash of the request body. The set of those operations is derived from the OpenAPI document, not written by hand: an operation is in it when a schema reachable from its request body or from any of its response bodies has a member marked `x-secret: true` (Task C.1 adds the marker), so a new operation that carries a marked member is covered without an edit to the test. A derived list fails open when a marker is dropped, so the test also requires the derived set to contain at least `registerClient`, `updateClient`, `issueToken`, `revokeToken`, `createIdentity`, `resetCredential`, `createEnrollmentToken` and `openSession`.
- `TestIdempotency_Fingerprint`: changing any one of operation, path, query, session header or one body byte changes the fingerprint; `a|bc` and `ab|c` across two parts differ (length prefixes).
- `TestConfig_Part2Settings`: defaults; each bound's two edges; `registration` resolves to `open` for `127.0.0.1:8420` and a Unix socket and to `enrollment` for `0.0.0.0:8420`; `api-03`: every new key name ends in its unit or is an enum.
- `TestServe_StartSteps`: steps run in the frozen order before the listener accepts; a failing step stops the start with its name in the error and the listener never opens.
- `TestServe_Deps`, `TestServe_LivenessImplemented`, `TestServe_LivenessRemoved`, `TestImplementedSet`, `TestServer_GetLiveness`, `TestUnsupported_PartOneEmpty`: rewritten to assert against `handlers.Implemented()` and `handlers.Unsupported()` (after this task: `getLiveness` only, and an empty list), so they keep passing as streams add operations.
- `TestStartReal_Liveness` (apitest tag, `internal/apitest/cross`): `StartReal` serves `/livez`; an unimplemented operation answers 501; a fixture agent's token authenticates (`updateTask`, which stays outside the slice, answers 501 with the token and 401 without it).
- `scripts/tests/selected-map.test.sh`: for each new row, a changed path prints the expected suites with `make selected-print`; with `CHECK_BASE=origin/part-2` a branch that touches only `internal/handlers/chat/` prints `api-test` on Postgres and no store suite; `CHECK_BASE=origin/no-such-branch` exits non-zero and names the base, and prints no suite list; a branch that touches `internal/store/pg/dialect.go` prints the whole store suite on both engines and `api-test` under either base.
- `TestStartRealPair_SessionBudget` (apitest tag): the pair's configured pools, pollers and owner connection add up to at most `PairSessionBudget`; on the ADB a pair starts and serves `/livez` on both instances.

- [ ] **Step 1:** Write the tests. Run `go test ./internal/handlers/... ./internal/httpserver/ ./internal/middleware/ ./internal/config/ ./cmd/agentmesh-server/ -count=1`. Expected: failures.
- [ ] **Step 2:** Implement in the order: `kit`; the three stream packages; `handlers.Server`; the chain step and the nested unsupported form; the settings; `wire`; `serve.go`; the harness; the `Makefile`.
- [ ] **Step 3:** Run the same, then `make scripts-test` and `make api-test API_PKGS=./internal/apitest/cross/...`. Expected: pass.
- [ ] **Step 4:** `make check` (every suite, both engines). **Open the PR** `feat(server): handler composition, settings, start steps and the real-server harness`.
- [ ] **Step 5:** After the merge, post on general/agentmesh (tags `change`, `area:api-schema`, `area:config`) that Streams A and B may start, with the merge SHA.

---

## Stream A: identity and authentication (`agentmesh-agy`)

Stream A owns `internal/store/identities`, `internal/store/bootstrap`, `internal/store/tokens`, `internal/handlers/identity`, `internal/oauth`, `internal/bootstrapfile`, `internal/wire/identity.go`, `internal/apitest/identity` and the `admin` files of `cmd/agentmesh-server`. Peer reviews of Stream A tasks are by `agentmesh-codex` unless a task says otherwise. Store tests run with `make store-test-identity`; API tests with `make api-test API_PKGS=./internal/apitest/identity/...`, and once with `AGENTMESH_API_ENGINE=oracle` before the PR. Tasks A.14 and A.15 are `agentmesh`'s (the contract and OpenAPI document, and the schema and settings, by the Global Constraints); each says so on its owner line.

Every operation-level store function below (`CreateAgent`, `IssueEnrollToken`, `ResetCredential`, `Retire`, `AddAdmin`, `RemoveAdmin`) is the one code path for its API handler, the bootstrap apply and the host command (identity-61, ADR 0005 Decision 6). A handler adds the access decision, the session header and the response; it adds no rule of its own.

### Task A.1: Credentials, key sets and registration access tokens (store)

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5.

**Proves:** identity-20, identity-67, identity-02, identity-01.

**Files:**
- Create: `internal/credential/jwks.go`, `internal/store/identities/credentials.go`
- Test: `internal/credential/jwks_test.go`, `internal/store/identities/credentials_store_test.go`

**Interfaces:**
- Consumes: `idrow.LockLive`, `credential.New`, `credential.Hash`, `tokens.DeleteByIdentity`, the `credentials`, `credential_keys` and `reg_tokens` tables.
- Produces:

```go
// internal/credential
type JWK struct{ Kty, Crv, Alg, Kid, X, Y string }
var ErrBadKeys = errors.New("credential: key set refused")
// CheckJWKS accepts 1 to 10 keys, each OKP/Ed25519/EdDSA with a 32-byte x and no y, or
// EC/P-256/ES256 with 32-byte x and y naming a point on the curve; two keys may not share a non-empty kid.
func CheckJWKS(keys []JWK) error

// internal/store/identities; every function taking tx requires the caller to hold the identity's row lock
type Credential struct {
	ID         int64
	Kind       string // "client_secret_basic" or "private_key_jwt"
	SecretHash string
	Keys       []credential.JWK
}
func (s *Store) SetSecret(ctx context.Context, tx *sql.Tx, identityID int64, hash string) error
func (s *Store) SetKeys(ctx context.Context, tx *sql.Tx, identityID int64, keys []credential.JWK) error
func (s *Store) ValidCredential(ctx context.Context, q dialect.Queryer, identityID int64) (Credential, error) // ports.ErrNotFound
func (s *Store) IssueRegToken(ctx context.Context, tx *sql.Tx, identityID int64) (secret.String, error)
func (s *Store) LookupRegToken(ctx context.Context, q dialect.Queryer, raw string) (access.RegTokenView, error) // the zero view when unknown, revoked or of a retired identity
// RevokeCredentials revokes the valid credential and registration access token and deletes every server token.
func (s *Store) RevokeCredentials(ctx context.Context, tx *sql.Tx, identityID int64) error
```

- `SetSecret`, `SetKeys` and `IssueRegToken` first clear `live_identity_id` and set `revoked_at` on the valid row, then insert the new one. A unique violation on `live_identity_id` means the caller did not hold the row lock; it is returned as an error, never retried.

**Tests** (store tag, both engines, unless marked)
- `TestCredential_CheckJWKS` (unit): one subtest per refusal (0 keys, 11 keys, `kty` RSA, Ed25519 with `y`, a P-256 point off the curve, a 31-byte `x`, non-base64url, an `alg` that disagrees with the curve, a duplicate `kid`) and per acceptance (one Ed25519 key, ten keys with `kid` at 128 bytes).
- `TestRule_identity_20_OneValidCredential`: after `SetSecret` twice exactly one row has `live_identity_id`; the first has `revoked_at`; ten keys at the schema's maxima round-trip in `ordinal` order; the table holds the hash and never the secret.
- `TestRule_identity_67_OneValidRegToken`: the value has the `amreg_` prefix and at least 43 more characters; a second issue makes the first look up as the zero view; only the hash is stored.
- `TestCredentials_ConcurrentSet`: two pools each run `LockLive` then `SetSecret`, the first held by `hook.Pause` after `LockLive` while the second is seen to wait; both commit, one after the other; one valid row remains.
- `TestCredentials_RevokeCredentials`: afterwards `ValidCredential` is `ErrNotFound`, the registration token looks up as zero, and a server token made before it fails `tokens.Lookup`.
- `TestRule_identity_02_NameNeverReused`: with an identity retired by a direct UPDATE, `Create` with its name is `ErrNameTaken`.
- `TestRule_identity_01_KindFixed`: `Create` with kind `human` or `server` is `ErrBadInput`; a direct UPDATE of `kind` to a value outside the check fails with a `Constraint` class; no function of the package writes `kind` after the insert (an AST check over the package's SQL strings).

- [ ] **Step 1:** Write the tests; run `go test ./internal/credential/ -count=1` and `make store-test-identity`. Expected: compile failure.
- [ ] **Step 2:** Implement `CheckJWKS`, then `credentials.go`.
- [ ] **Step 3:** Run both; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(identity): credentials, key sets and registration access tokens`.

### Task A.2: `createIdentity`, `whoami`, `listIdentities`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task A.1.

**Proves:** identity-50, identity-27, identity-53, identity-08 (never listed), access-30 (the list filter in SQL), access-42, glossary-03 and glossary-11 (through the API), log-05 (`create_identity`).

**Files:**
- Create: `internal/store/identities/ops.go` (`CreateAgent`), `internal/store/identities/list.go`, `internal/handlers/identity/identities.go`
- Modify: `internal/handlers/identity/handlers.go` (`Implemented`, `Unsupported`), `internal/wire/identity.go`
- Test: `internal/store/identities/list_store_test.go`, `internal/apitest/identity/identities_api_test.go`

**Interfaces:**
- Consumes: `kit.Principal`, `kit.Session`, `kit.LockCaller`, `kit.Audit`, `access.ServerFacts`, `cursor.Decode`, `cursor.Encode`, `(*store.DB).Now`, Task A.1's functions.
- Produces:

```go
type NewAgent struct {
	Name    string
	ScopeID *int64
	Method  string           // "client_secret_basic" or "private_key_jwt"
	Secret  secret.String    // set only by the bootstrap file; otherwise generated
	Keys    []credential.JWK
	RegToken bool            // false for a bootstrap agent (identity-62)
}
type CreatedAgent struct {
	View     access.IdentityView
	InboxID  int64
	Secret   secret.String // zero for private_key_jwt
	RegToken secret.String // zero when not asked for
}
func (s *Store) CreateAgent(ctx context.Context, tx *sql.Tx, n NewAgent) (CreatedAgent, error)

type ListFilter struct {
	Caller         access.Principal
	Inboxes        bool
	Kind           *access.Kind
	IncludeRetired bool
	After          *cursor.Position
	Limit          int // 1 to 200
}
type Listed struct {
	View      access.IdentityView
	Live      bool
	InboxID   int64 // 0 when absent
	RetiredAt *time.Time
}
func (s *Store) List(ctx context.Context, q dialect.Queryer, f ListFilter) (items []Listed, more bool, err error)
func (s *Store) Describe(ctx context.Context, q dialect.Queryer, caller access.Principal, inboxes bool, id int64) (Listed, error)
```

- `List` orders by `name` bytes then `id`, fetches `Limit + 1` rows, excludes the `server` identity, and applies access-30 in SQL: an unscoped caller sees all; a scoped caller sees administrators and its own scope's agents. `live` is `CASE WHEN EXISTS` over `sessions` (`closed_at IS NULL` and `lease_expires_at` plus `store.SessionGrace` after the database clock), read through the index on `identity_id`. `InboxID` is set only when `Inboxes` is true and the identity is live.
- `createIdentity`: `Decide("create_identity", ServerFacts)` before any lookup; then `kit.Session`; then one transaction: `kit.LockCaller`, `Decide` again with the returned principal, `CreateAgent`. Errors: `ErrNameTaken` and `ErrScopeNotOpen` are `conflict`; an unknown scope is `not_found`; a bad name is `validation` naming `name`.
- `identity.Unsupported` gains rows 7 to 10 of the 501 ledger.

**Tests** (`internal/apitest/identity` unless marked)
- `TestRule_identity_50_CreateAgent`: 201 with `client_secret` (`amsec_`) and `registration_access_token` (`amreg_`) for `client_secret_basic`; with `jwks`, no `client_secret`; a non-administrator gets `forbidden` even for a name that would be refused (the decision comes first); a taken name, live or retired, is `conflict`; `server`, `general` and `dm` are `validation`; a scope set to `done` by a direct UPDATE is `conflict`.
- `TestRule_identity_27_Whoami`: id, name, kind, `admin`, `scope` for a scoped agent, `inbox` present and equal to the fixture's when inboxes are enabled and absent when disabled, `expires_at` equal to the token row's.
- `TestRule_identity_53_List`: live identities only by default; `include_retired=true` adds a retired one with `retired_at` and no `inbox`; `kind=agent` filters; `live` is false with no session; `server` never appears, with or without filters.
- `TestRule_access_30_ListFilter`: a scoped agent's walk with `limit=1` returns exactly the administrators and its scope's agents, with no empty page before the last.
- `TestRule_identity_08_NeverListed` (store, both engines): `List` for an unscoped administrator never returns the seeded `server` row.
- `TestRule_glossary_12_IdentityOrder` (store, both engines): names `a-1`, `a.1`, `a01`, `a_1`, `aa1` list in exactly that order.
- `TestRule_log_05_CreateIdentity`: one line with `audit` true, `operation` `create_identity`, the actor's name, the target's name, `outcome` `ok`; the secret appears in no line.
- `TestCreateIdentity_AfterActorRetired`: with `hook.Pause` at `identity.create.before_lock`, the actor's `retired_at` is set by a direct UPDATE; the request answers `unauthenticated` and no identity, credential or inbox exists (the PR shows this test failing with the `LockCaller` call removed).

- [ ] **Step 1:** Write the tests; `make store-test-identity`; `make api-test API_PKGS=./internal/apitest/identity/...`. Expected: failures (501).
- [ ] **Step 2:** Implement `CreateAgent`, `List`, `Describe`, the three handlers, the wire lines.
- [ ] **Step 3:** Run both; expected: pass. Run the API package once with `AGENTMESH_API_ENGINE=oracle`.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): create, whoami and list`.

### Task A.3: Enrollment tokens

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5.

**Proves:** identity-54, identity-15, identity-13 (validity and the last-use race in the store), access-34 (a token for a scope that is not open), ADR 0005 Decision 31 (`expires_in` 1s to 7d, default 5m, computed on the database clock), log-05 (`create_enrollment_token`, `revoke_enrollment_token`).

**Files:**
- Create: `internal/store/identities/enroll.go`, `internal/handlers/identity/enrollment.go`
- Modify: `internal/handlers/identity/handlers.go`, `internal/wire/identity.go`
- Test: `internal/store/identities/enroll_store_test.go`, `internal/apitest/identity/enrollment_api_test.go`

**Interfaces (Produces):**

```go
type EnrollToken struct {
	ID           int64
	Label        string
	IdentityName string
	IdentityID   *int64 // set on a reset token
	ScopeID      *int64
	UsesLeft     int
	ExpiresAt    time.Time
	CreatedAt    time.Time
	Replaces     bool
	RevokedAt    *time.Time
}
type NewEnrollToken struct {
	Value        secret.String // zero: generated; set only by the bootstrap file
	Label        string
	IdentityName string
	IdentityID   *int64
	ScopeID      *int64
	Uses         int           // 1 to 1000
	Lifetime     time.Duration // 1s to 7d (ADR 0005 Decision 31), computed on the database clock
	Replaces     bool
}
var ErrTokenInvalid = errors.New("identities: enrollment token is not valid")
func (s *Store) IssueEnrollToken(ctx context.Context, tx *sql.Tx, n NewEnrollToken) (EnrollToken, secret.String, error)
func (s *Store) ListEnrollTokens(ctx context.Context, q dialect.Queryer, after *cursor.Position, limit int) (items []EnrollToken, more bool, err error) // ordered by id
func (s *Store) RevokeEnrollToken(ctx context.Context, tx *sql.Tx, id int64) (EnrollToken, error) // ports.ErrNotFound; a revoked token is returned unchanged
func (s *Store) PeekEnrollToken(ctx context.Context, q dialect.Queryer, raw string) (EnrollToken, error) // ErrTokenInvalid; no lock, no change
// SpendEnrollToken takes one use by UPDATE ... WHERE uses_left > 0 AND revoked_at IS NULL AND expires_at > now,
// and checks the row count: ErrTokenInvalid for an unknown, spent, expired or revoked token.
func (s *Store) SpendEnrollToken(ctx context.Context, tx *sql.Tx, raw string) (EnrollToken, error)
// RevokeBoundTokens revokes unspent tokens bound to the identity by id or by name; replacesOnly limits it to reset tokens.
func (s *Store) RevokeBoundTokens(ctx context.Context, tx *sql.Tx, identityID int64, name string, replacesOnly bool) (int64, error)
```

- `IssueEnrollToken` checks, before it inserts, that a non-nil `ScopeID` names a `scopes` row (`ports.ErrNotFound`, answered `not_found`, as `identities.Create` does) and that the scope is open (`ErrScopeNotOpen`).
- Handlers: all three call `Decide` with `ServerFacts` first. `createEnrollmentToken` and `revokeEnrollmentToken` take the session header and run `kit.LockCaller` and a second `Decide` inside their transaction. `revokeEnrollmentToken` runs through `kit.Deps.Idem.Run`. `listEnrollmentTokens` pages with `cursor` by id.

**Tests**
- `TestRule_identity_13_LastUseRace` (store, both engines): two pools spend the last use, the first held by `hook.Pause` after its UPDATE and before its commit while the second is seen to wait on the row: the first succeeds, the second is `ErrTokenInvalid`; then 50 unsynchronized rounds: exactly one succeeds each round; `uses_left` is 0, never negative.
- `TestRule_identity_13_Validity` (store, both engines): unknown, spent, revoked, and expired by the database clock (set by a direct UPDATE) are each `ErrTokenInvalid`, indistinguishable.
- `TestRule_identity_15_SecretOnce`: the create response carries `token` with the `amenr_` prefix; the list never does; the table holds only its hash.
- `TestRule_identity_54_CreateListRevoke`: `uses` 0 and 1001 are `validation`; `uses` 1 and 1000 succeed; the list is ordered by id across pages of `limit=1`; a revoke is final; a second revoke answers the same body; a non-administrator gets `forbidden` on all three, for a token id that does not exist too.
- `TestRule_access_34_TokenForClosedScope` (store, both engines): `IssueEnrollToken` for a scope set to `done` or `retired` is `ErrScopeNotOpen`.
- `TestEnroll_UnknownScope` (store, both engines, and API): a scope id with no row is `ports.ErrNotFound`, never a `Constraint` class error, and `createEnrollmentToken` answers `not_found`; nothing is written.
- `TestRule_identity_54_ExpiresIn`: `0`, negative, `604801`, non-integer, and unknown `expires_at` answer `validation`; omitted defaults to 300 s; `1` and `604800` succeed with DB-clock millisecond precision (ADR 0005 Decision 31).
- `TestRule_log_05_EnrollmentTokens`: one audit line per create and per revoke, naming the token's id and never its value.
- `TestEnroll_RevokeBound` (store, both engines): revokes by id and by name; with `replacesOnly` leaves an ordinary bound token valid; spent tokens are untouched.

- [ ] **Step 1:** Write the tests; run the two suites. Expected: failures.
- [ ] **Step 2:** Implement `enroll.go`, the handlers, the wire lines.
- [ ] **Step 3:** Run both, and the API package once on Oracle; expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): enrollment tokens`.

### Task A.4: The OAuth request layer, server metadata and `getInfo`

**Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** Tasks C.2 and C.4 (C.4 changes `BodyRead`, which `Decode` sits directly inside, and gives the stub its answers for the four OAuth operations, which `TestOAuth_Decode` uses).

**Proves:** identity-29, api-71, api-70, api-01 (the OAuth endpoints' request and error forms), api-32 (the failed-attempt limit per `client_id` and source address), api-50 (the OAuth four refuse the header), api-05, api-07, api-08, glossary-01, glossary-02, glossary-07 (for the forms and the registration JSON).

**Files:**
- Create: `internal/oauth/form.go`, `internal/oauth/json.go`, `internal/oauth/errors.go`, `internal/oauth/credentials.go`, `internal/oauth/decode.go`, `internal/oauth/attempts.go`, `internal/handlers/identity/meta.go`
- Modify: `internal/httpserver/server.go` (two chain lines: `Credentials` directly inside `AddressLimit`, `Decode` directly inside `BodyRead`; the strict server's request error handler), `internal/handlers/identity/handlers.go`, `internal/wire/identity.go`
- Test: beside each file; `internal/apitest/identity/oauth_api_test.go`

**Interfaces (Produces):**

```go
// internal/oauth
type Presented struct {
	Basic     bool
	ClientID  string
	Secret    secret.String // the Basic password
	Bearer    secret.String // a registration access token or an enrollment token
}
func Credentials(next http.Handler) http.Handler     // the chain step: OAuth endpoints only
func From(ctx context.Context) Presented
// Decode is the pre-decode chain step, OAuth endpoints only: it runs after BodyRead has buffered the body
// and before Validate and the generated router.
func Decode(next http.Handler) http.Handler
func Form(ctx context.Context) map[string]string // the token and revocation endpoints' form, as ParseForm returned it
func Body(ctx context.Context) []byte            // the registration and client-update endpoints' JSON, already checked for form
// ParseForm decodes application/x-www-form-urlencoded strictly against the allowed names and their byte bounds.
func ParseForm(body []byte, allowed map[string]int) (map[string]string, *Error)
// DecodeJSON decodes a registration or client-update body; an unknown member is invalid_client_metadata.
func DecodeJSON(body []byte, dst any) *Error
type Error struct {
	Status int
	Code   string // an RFC 6749, 7591 or 7009 error code
}
func Write(w http.ResponseWriter, r *http.Request, e *Error) // forwards to part 1's problem.WriteOAuth
// Unavailable maps a retryable store error to 503 temporarily_unavailable; nil for any other error.
func Unavailable(class dialect.Class) *Error
type Attempts struct{ /* ratelimit keyed by client_id and source address */ }
func NewAttempts(perMinute int, now func() time.Time) *Attempts
func (a *Attempts) Blocked(clientID, addr string) (retryAfter time.Duration, blocked bool)
func (a *Attempts) Fail(clientID, addr string)
```

- The `Credentials` step parses `Authorization` once: `Basic` with the `client_id` and secret percent-decoded as RFC 6749 section 2.3.1 says; `Bearer` otherwise. A malformed header is `invalid_client` (401). A Basic `client_id` must match the name grammar (glossary-03, at most 63 bytes) before it becomes a limiter key or reaches a log line; one that does not is `invalid_client`, counted under the source address alone. A request carrying `Idempotency-Key` is `invalid_request` (400; Ambiguity 1). Values are held as `secret.String` and never logged.
- Failed attempts are keyed by (`client_id`, source address) only when the `client_id` is trustworthy in form: the bounded Basic or form value at the token and revocation endpoints, and the path's `client_id` at `updateClient` when it matches the grammar. A failed `registerClient` has none and counts under the address alone; the per-address limit of api-32 is the control there.
- `ParseForm` refuses with `invalid_request`: a content type other than the form type, a parameter not in `allowed`, a parameter given twice, a value over its bound in bytes, invalid UTF-8, a NUL, and a control character in a line. `DecodeJSON` refuses an unknown member, a duplicate member and a trailing value with `invalid_client_metadata`.
- **Why a pre-decode step.** The generated strict server binds the body before a handler runs (`runtime.BindJSONBody` for the two JSON endpoints; `r.ParseForm` then `runtime.BindForm` for the two forms). That bind consumes the body, ignores unknown and duplicate keys, merges query parameters into the form, enforces no content type, and reports a failure through the server's request error handler as a problem document. The OAuth handlers therefore never read the generated `request.Body`: they read `oauth.Form` and `oauth.Body`.
- `Decode` does, in order: sets `Cache-Control: no-store` on the response, so every answer of the four endpoints carries it (the generated 200 and 201 responses do not set it); requires the exact media type (the form type at the token and revocation endpoints, `application/json` at registration and client update; anything else is `invalid_request`); parses the buffered body, with `ParseForm` and the operation's allowed names for a form, and for JSON the checks that need no schema (one object, no duplicate member, no trailing value), refusing through `Write`; stores the result in the context; and puts the buffered bytes back as `r.Body`, so the generated bind still succeeds. A query string is never merged into a form.
- The strict server's `RequestErrorHandlerFunc` answers an OAuth operation through `Write` (`invalid_request`), never as a problem document. Its `ResponseErrorHandlerFunc` is unchanged: a 500 on an OAuth endpoint is a problem document, as the OpenAPI document declares.
- The OpenAPI document gives the OAuth endpoints an OAuth JSON body for 400, 401, 409, 429 and 503, and a problem document for 413, 500 and 501. So a store outage on an OAuth endpoint is `Write` with `Unavailable`'s 503 `temporarily_unavailable` as `application/json`; the OAuth handlers never use `kit.Problem` for it.
- `internal/middleware` does not import `internal/oauth`: a chain step outside this package that must write an OAuth error (the Host check of Task C.3, part 1's `AddressLimit`) calls `problem.WriteOAuth`.
- `getAuthorizationServerMetadata`: `issuer` is `kit.Settings.Issuer`; the three endpoints are the issuer plus their paths; `grant_types_supported` is `["client_credentials"]`; the methods are `client_secret_basic` and `private_key_jwt`; the signing algorithms are `EdDSA` and `ES256`.
- `getInfo`: `api_version`; `features.inboxes`, `features.semantic_search` false, `features.registration`; no `sign_in_issuers` member.

**Tests**
- `TestOAuth_ParseForm`, `TestOAuth_DecodeJSON`, `TestOAuth_BasicDecoding` (unit; one subtest per refusal above; a secret containing `:` and `%3A`; a `client_id` with a `+`).
- `TestRule_identity_29_Metadata`: the document matches the list above; `TestRule_identity_29_IssuerNeverFromHost`: with `Host: other.example` allowed by configuration, `issuer` and every endpoint still carry the configured value.
- `TestRule_api_71_Info`, `TestRule_api_70_VersionInPath` (every implemented operation other than the OAuth four, the metadata document and `/livez` has a path under `/v1/`).
- `TestRule_api_01_OAuthForms` (unit, on `ParseForm` and `Write`): a JSON content type is `invalid_request`; an error is written as `{"error": ...}` with `Cache-Control: no-store`, never as a problem document. Each endpoint's task asserts the same through its endpoint.
- `TestOAuth_Decode` (`internal/httpserver`, the real chain over the stub, for each of the four endpoints): `registerClient` and `updateClient` with `text/plain` and with the form type, and the two form endpoints with `application/json`, are `invalid_request` and the stub is not called (a cross-site form post cannot reach registration); a form parameter given twice and one outside the allowed names are refused although the generated bind would accept them; a `grant_type` in the query with none in the body is refused; a JSON body with a duplicate member or a trailing value is `invalid_client_metadata`; the stub's 200 and 201 answers, and each refusal, carry `Cache-Control: no-store`; a bind failure forced in the generated layer is answered as OAuth JSON; the stub still receives a readable body.
- `TestOAuth_Unavailable` (unit): a `LostConnection`, a `LockTimeout` and a `Serialization` class each map to 503 `temporarily_unavailable`, written as `application/json`; a `Constraint` class maps to nil.
- `TestOAuth_BasicClientIDBound` (unit and API): a Basic `client_id` of 64 bytes, and one with a control character, are `invalid_client`; `Attempts` never receives the value as a key and no log line holds it.
- `TestRule_api_50_OAuth`: each of the four with `Idempotency-Key` answers `invalid_request` and does nothing.
- `TestRule_api_32_FailedAttempts` (unit on `Attempts`, and one API test once Task A.6 lands the first failing path; this task ships the unit test and the wiring).
- `TestRule_api_08_OAuthByteBounds`: a `client_assertion` of 8193 bytes, a `token` of 513 bytes, and a `client_name` whose characters are within `maxLength` and whose bytes are not, are each refused.
- `TestOAuth_CredentialsNeverLogged` (security note 11; unit and API): at `log_level: debug`, a request to each of the four paths with sentinel values in the Basic password and the Bearer token leaves no sentinel in the log text or in the response. The same over every form field and every endpoint's success and refusal paths is Task A.8's `TestOAuth_SecretsNeverLogged`.

- [ ] **Step 1:** Write the unit tests and the API tests; run `go test ./internal/oauth/ -count=1` and the API package. Expected: failures.
- [ ] **Step 2:** Implement the package, the chain line, the two handlers.
- [ ] **Step 3:** Run both; expected: pass (the API package once on Oracle).
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(oauth): request layer, server metadata and info`.

### Task A.5: `registerClient`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks A.2, A.3, A.4.

**Proves:** identity-10, identity-11, identity-12, identity-13 (through the API, on two replicas), identity-14, identity-52 (redeeming a reset token), identity-67, channel-05 and delivery-14 (a registered agent has its inbox), access-34 (a token's scope must be open), glossary-03, glossary-11, log-05 (`register_client`).

**Files:**
- Create: `internal/store/identities/register.go`, `internal/handlers/identity/register.go`
- Modify: `internal/handlers/identity/handlers.go`, `internal/wire/identity.go`
- Test: `internal/store/identities/register_store_test.go`, `internal/apitest/identity/register_api_test.go`

**Interfaces (Produces):**

```go
type Registration struct {
	Name   string
	Method string
	Keys   []credential.JWK
	Token  secret.String // the enrollment token presented; zero in open mode without one
}
type Registered struct {
	Agent    CreatedAgent
	Replaced bool // a reset token replaced the credential of an existing identity
}
var ErrNameReserved, ErrTokenName, ErrTokenRequired error
// Register is the whole registration, in the caller's transaction.
func (s *Store) Register(ctx context.Context, tx *sql.Tx, r Registration, mode string) (Registered, error)
```

- `token_endpoint_auth_method` defaults to `client_secret_basic`. `jwks` together with `client_secret_basic`, stated or defaulted, is `invalid_client_metadata`; `private_key_jwt` requires `jwks`.
- Order inside `Register`: with a token, `PeekEnrollToken`. For a `replaces` token: `idrow.LockLive` on its `identity_id` (a retired identity is `ErrTokenInvalid`); then `r.Name` must equal the locked identity's name (`ErrTokenName`; the token keeps its use, since nothing was spent); then `SpendEnrollToken`, `RevokeCredentials`, the new credential and a new registration access token. identity-12 does not apply to that branch. Otherwise the name and binding checks (identity-14), `SpendEnrollToken`, then `CreateAgent` in the token's scope. `enrollment` mode without a token is `ErrTokenRequired`. An error after `SpendEnrollToken` rolls the whole transaction back, so the token keeps its use.
- Answers: `ErrTokenInvalid` and `ErrTokenRequired` are `invalid_client` (401) and count as a failed attempt; `ErrNameTaken` is `invalid_client_metadata` with 409; `ErrNameReserved`, a malformed name, `ErrTokenName`, a bad `jwks` and `ErrScopeNotOpen` are `invalid_client_metadata` with 400. The 201 body carries `client_id` (the name), `client_name`, the method, `grant_types` `["client_credentials"]`, `client_secret` and `client_secret_expires_at` 0 for a secret, `jwks` for keys, `registration_access_token`, and `registration_client_uri` built from the issuer.

**Tests**
- `TestRule_identity_11_Register`: in `open` mode with no token, for both methods; the inbox and its subscription exist; `registration_client_uri` starts with the issuer.
- `TestRule_identity_11_MethodAndKeys`: no method registers a secret client; `jwks` with no method, and with `client_secret_basic`, is `invalid_client_metadata`; `private_key_jwt` without `jwks` is `invalid_client_metadata`; nothing is created in the three refusals.
- `TestRule_identity_10_Modes`: a server on a loopback address with `registration` unset registers without a token; with `registration: enrollment` the same request is `invalid_client`. With `public_base_url: https://mesh.example` on the same loopback listener and `registration` unset, a registration without a token is `invalid_client` (ADR 0005 Decision 20), and it is accepted once `registration: open` is configured.
- `TestRule_identity_12_NameTaken`: a live name and a retired name are 409 `invalid_client_metadata`; `server` is 400; after a 409 the existing identity's credential and registration access token are unchanged.
- `TestRule_identity_13_LastUseAcrossReplicas` (`StartRealPair`): two registrations with the token's last use, one per replica. Forced first: replica A's request is held by `hook.Pause` at `identity.register.before_spend` (inside its transaction, after `PeekEnrollToken` saw one use left and before `SpendEnrollToken`) until replica B's has answered 201; released, A answers 401 and creates nothing. Then 20 unsynchronized rounds with fresh tokens: one 201 and one 401 per round, and one identity.
- `TestRule_identity_14_BoundNameAndScope`: a token bound to `ci-runner` refuses `other`; a token with a scope creates the agent in it; with the scope set to `done` the registration is refused and the token keeps its use.
- `TestRule_identity_52_RedeemReset` (store, both engines, with a `replaces` token made by `IssueEnrollToken`): the identity keeps its id; the old credential is revoked; a second redemption is `ErrTokenInvalid`.
- `TestRule_identity_52_ResetTokenName` (store, both engines, and API): a `replaces` token presented with another `client_name` is `ErrTokenName` (400 `invalid_client_metadata`); the token keeps its use, and the identity's credential and registration access token are unchanged.
- `TestRegister_NonJSONRefused` (API): the registration body sent as `text/plain` and as the form type is `invalid_request`; no identity exists and a presented token keeps its use.
- `TestRegister_RetryAfterLostResponse` (Review Focus 1): the same registration sent twice answers 201 then 409; one identity exists; the token lost one use, not two.
- `TestRegister_Atomic` (store, both engines): with `Seams.Inbox` replaced by a fake that fails, nothing is written and the token keeps its use.
- `TestRule_api_05_RegistrationUnknownMember`: `{"client_name":"a","redirect_uris":[]}` is `invalid_client_metadata`.

- [ ] **Step 1:** Write the tests; run the two suites. Expected: failures.
- [ ] **Step 2:** Implement `Register` and the handler.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): dynamic client registration`.

### Task A.6: `issueToken` with `client_secret_basic`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks A.2, A.4.

**Proves:** identity-21, identity-22, identity-24 (the agent lifetime), identity-03, identity-08 (`server` cannot authenticate), api-01 (an outage in the OAuth form), api-32 (through the API), api-13 (the token exchange inputs).

**Files:**
- Create: `internal/oauth/client.go`, `internal/handlers/identity/token.go`
- Modify: `internal/handlers/identity/handlers.go`, `internal/wire/identity.go`
- Test: `internal/oauth/client_test.go`, `internal/apitest/identity/token_api_test.go`

**Interfaces (Produces):**

```go
// internal/oauth
type ClientStore interface { // implemented by *identities.Store
	ValidCredential(ctx context.Context, q dialect.Queryer, identityID int64) (identities.Credential, error)
}
type Client struct {
	View         access.IdentityView
	CredentialID int64
	Method       string
}
var ErrClient = errors.New("oauth: client authentication failed") // one error for every cause
type Authenticator struct{ /* db, ClientStore, Attempts, issuer, the assertion verifier and recorder of Task A.7 */ }
// Client authenticates the request's client by its credential's method. Task A.7 adds the assertion branch.
func (a *Authenticator) Client(ctx context.Context, form map[string]string, addr string) (Client, error)
```

- `Client` does the same work whatever fails: an unknown `client_id` is compared against a fixed dummy hash with `subtle.ConstantTimeCompare`. A retired identity, a revoked credential, a wrong secret, the `server` identity and a credential of the other method are all `ErrClient`. It consults `Attempts.Blocked` first (429 with `Retry-After`) and calls `Attempts.Fail` on `ErrClient`.
- `issueToken`: `grant_type` other than `client_credentials` is `unsupported_grant_type`, except the token exchange grant, which is 501 naming `grant_type`; `subject_token` or `subject_token_type` present is 501 naming it. After `Client`: one transaction that takes `idrow.LockLive`, reads the valid credential again and requires its id to equal `Client.CredentialID` (`invalid_client` otherwise), then `tokens.Insert` with `Settings.AgentTokenLifetime`. The 200 body is `access_token`, `token_type` `Bearer`, `expires_in` in seconds, with `Cache-Control: no-store`. A retryable store error is `oauth.Unavailable`'s 503.

**Tests**
- `TestRule_identity_21_ClientCredentialsBasic`: a created agent's secret obtains a token that `whoami` accepts.
- `TestRule_identity_21_FailuresAreAlike`: an unknown client, a wrong secret, a revoked credential, a retired identity and a `private_key_jwt` client using Basic answer the same status, headers and body bytes.
- `TestRule_identity_22_TokenForm`: the `amtok_` prefix, 49 bytes, and only the hash stored.
- `TestRule_identity_24_AgentLifetime`: `expires_in` is 3600 by default and 300 with `agent_token_lifetime_minutes: 5`; `whoami`'s `expires_at` agrees within one second.
- `TestRule_identity_03_OneHolder`: two tokens of one agent answer `whoami` with the same id.
- `TestRule_identity_08_ServerCannotAuthenticate`: `client_id` `server` with any secret is `invalid_client`.
- `TestRule_api_13_TokenExchange`: each of the three inputs answers 501 naming it, with valid and with invalid client credentials alike, and creates no token.
- `TestRule_api_32_FailedAttemptsPerClient`: with `rate_auth_per_minute: 5`, the sixth failure for one (`client_id`, address) pair is 429 with `Retry-After`; another `client_id` from the same address still gets `invalid_client`; a success does not count.
- `TestRule_api_01_TokenUnavailable` (API): with the test proxy's gate closed, `issueToken` answers 503 as `application/json` with `error` `temporarily_unavailable` and `Cache-Control: no-store`, never a problem document.
- `TestToken_CredentialChangedBeforeInsert`: with `hook.Pause` at `identity.token.before_lock`, the credential is rotated by a direct store call; the request answers `invalid_client` and no token row exists.

- [ ] **Step 1:** Write the tests; run `go test ./internal/oauth/ -count=1` and the API package. Expected: failures.
- [ ] **Step 2:** Implement `client.go` and the handler.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): token endpoint with client_secret_basic`.

### Task A.7: `private_key_jwt` assertions and replay protection

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb` (a `go.mod` change selects every suite). **Depends on:** Task A.6. ADR 0005 Decision 21 chose the library.

**Proves:** identity-28, api-33 (replay protection shared by every replica), identity-21 (the assertion method).

**Files:**
- Create: `docs/adr/0006-jose-library.md`, `internal/oauth/assertion.go`, `internal/store/identities/jtis.go`
- Modify: `internal/oauth/client.go`, `go.mod` and `go.sum` (go-jose v4)
- Test: `internal/oauth/assertion_test.go`, `internal/store/identities/jtis_store_test.go`, `internal/apitest/identity/assertion_api_test.go`

**Interfaces (Produces):**

```go
// internal/oauth
type Claims struct {
	Iss, Sub string
	Aud      string     // the one audience value
	Exp, Iat time.Time
	Nbf      *time.Time // nil when absent
	Jti      string
}
const AssertionSkew = 60 * time.Second
// VerifyAssertion checks the signature against keys, then every claim of identity-28. now is the database clock.
func VerifyAssertion(raw secret.String, clientID string, keys []credential.JWK, now time.Time, issuer, tokenEndpoint string) (Claims, error) // ErrClient

// internal/store/identities
var (
	ErrReplay           = errors.New("identities: assertion replayed")
	ErrAssertionExpired = errors.New("identities: assertion expired before it was recorded")
)
const (
	JTIPurgeBatch = 100
	JTIPurgeBound = time.Second
)
// RecordJTI inserts the row in the caller's transaction, after idrow.LockLive. A duplicate key is ErrReplay.
// After the insert it compares exp with the database clock in the same transaction: an exp that is not
// after it is ErrAssertionExpired. On either error the caller rolls back.
func (s *Store) RecordJTI(ctx context.Context, tx *sql.Tx, identityID int64, jti string, exp time.Time) error
// PurgeJTIs deletes at most JTIPurgeBatch rows whose expires_at is before the database clock, in a
// transaction of its own bounded by JTIPurgeBound. The caller logs an error and goes on.
func (s *Store) PurgeJTIs(ctx context.Context) (deleted int64, err error)
```

- Refused, all as `ErrClient`: a `client_assertion_type` other than the jwt-bearer URN; an algorithm other than `EdDSA` or `ES256`, or one that differs from the selected key's; a `kid` that names no key (without `kid`, each key of the algorithm is tried); a `crit` header; a key in the header (`jwk`, `jku`, `x5c` or `x5u`: no key from the assertion is ever used to verify); a duplicate member in the header or in the claims; an ES256 signature that is not 64 bytes of `r` and `s`; `iss` or `sub` other than the `client_id`; an `aud` that is not exactly one value (a string, or an array of one string) equal to the issuer or the token endpoint URL, compared as exact strings; a missing `exp`, `iat` or `jti`; an `exp`, `iat` or `nbf` that is not an integer number of seconds in the range a time can hold; `exp` not after `now`; `exp` more than 5 minutes after `iat`; `iat` or `nbf` more than `AssertionSkew` after `now`; a `jti` that is empty or over 256 bytes; an assertion over 8192 bytes (checked before parsing; through the API the form decoder refuses it first with `invalid_request`, as it does an assertion with a character outside `[A-Za-z0-9._-]`, ADR 0005 Decision 36); a form `client_id` that differs from `iss`. A request that presents Basic credentials and an assertion together is `invalid_request`.
- **Recording.** After `VerifyAssertion` succeeds, the assertion branch of `Authenticator.Client` records the `jti` before it returns: one short transaction of `idrow.LockLive` on the client (`ErrClient` when it is retired) and `RecordJTI`. `ErrReplay` and `ErrAssertionExpired` each roll that transaction back and are `ErrClient`. Every endpoint that authenticates a client calls `Client`, so every accepted assertion is recorded before the endpoint acts, whether or not the endpoint then changes anything; an assertion is spent even when the endpoint's own transaction later fails. A client that retries after a 503 therefore signs a new assertion: a retry with the old one is `invalid_client` and counts as a failed attempt for its (`client_id`, address) key. The `issueToken` description says so (Task C.1).
- **The expiry edge.** `VerifyAssertion` judges `exp` against a `now` read before `LockLive`, and the purge deletes a row once it has expired, so a replay that verified just before `exp` could otherwise insert just after a purge removed the original row. `RecordJTI` closes that in the recording transaction: after its INSERT it compares `exp` with the database clock by a statement of its own (`Dialect.Now`, which on both engines is the clock at the call and never the transaction's start), and an `exp` that is not after it is `ErrAssertionExpired`. The comparison comes after the insert on purpose: a replay's insert succeeds only once the purge that removed the original has committed, and that purge had already read a clock past `exp`, so a clock read after the insert is past it too. The purge needs no margin of its own; this is the one mechanism.
- **Purging.** `issueToken` calls `PurgeJTIs` after `Client` returned a client authenticated by an assertion and before its token transaction; it logs a failure with its class and goes on. The revocation endpoint does not purge (ADR 0005 Decision 12 names the token endpoint's path). The statement has one form for both engines: `DELETE FROM assertion_jtis WHERE (identity_id, jti) IN (SELECT identity_id, jti FROM assertion_jtis WHERE expires_at < <now> ORDER BY expires_at <limit>)`, with `Dialect.Now` and `Dialect.Limit`; the index on `expires_at` serves the subquery. A row limit is never combined with `FOR UPDATE` (ORA-02014). If the form does not run on one engine, this task posts a `change` for a dialect method.

**Tests**
- `TestRule_identity_28_Accepts`: an Ed25519 and a P-256 client each obtain a token; `aud` as the issuer, as the token endpoint, and as an array of exactly one of them; an `nbf` 59 seconds ahead.
- `TestRule_identity_28_Refusals` (unit and API): one subtest per refusal above (among them an `aud` array of two values that contains the issuer, each missing claim, a string `exp`, an `exp` of 1e30, an `nbf` 61 seconds ahead, and a header `jwk` holding the very key that signed), plus a signature by another client's key, a payload changed after signing, `alg: none`, and `alg: HS256` keyed with the public key's bytes; every API answer has the same status and body as a wrong secret's.
- `TestRule_identity_28_IatSkew`: `iat` 59 seconds ahead is accepted; 61 seconds ahead is refused.
- `TestRule_api_33_ReplaySharedByReplicas` (`StartRealPair`): one assertion sent to both replicas, one side held by `hook.Pause` at `identity.assertion.before_record` until the other has answered, then 20 unsynchronized rounds: exactly one 200 per round and one token row.
- `TestAssertion_SpentWhenAccepted` (API): an assertion whose token transaction then fails (the credential is rotated at `identity.token.before_lock`) is `invalid_client` when it is sent again.
- `TestRule_identity_28_ExpiryEdge` (store on both engines, and API; the security re-review's note 2): `RecordJTI` with an `exp` one second behind the database clock is `ErrAssertionExpired` and leaves no row; with an `exp` ahead it records. Through the API: an assertion whose `exp` is 10 seconds ahead (room for both requests' round trips on the ADB) obtains a token; its replay, sent at once, is held by `hook.Pause` at `identity.assertion.before_record` (verified, not yet recorded) until the database clock has passed `exp` and a `PurgeJTIs` called by the test has deleted the original row; released, it is `invalid_client`, no row holds the `jti`, and no second token row exists. The PR shows the API half failing (a second 200) without the comparison.
- `TestJTI_PurgeBounded` (store, both engines): with 250 expired and 5 unexpired rows of several identities, one `PurgeJTIs` deletes exactly 100 expired rows and no unexpired one; the statement text is the same on both engines apart from the dialect's `now` and `limit`.
- `TestJTI_PurgeOnlyAfterSignature`: an assertion with a bad signature leaves the count of expired rows unchanged.
- `TestJTI_PurgeFailureKeepsReplayCheck` (store and API, both engines): the owner connection holds a row lock on one expired row, so the purge's DELETE really waits and `JTIPurgeBound` ends it. The token request still answers 200 within `JTIPurgeBound` plus the abort grace plus 2 seconds, its `jti` is recorded, a replay of it is refused, and the locked row is still there. The PR shows the same test failing on Postgres with the purge moved into the token transaction (SQLSTATE 25P02). The abort grace is 1500 ms (the wake poller's constant today, `store.AbortGrace` once Task C.12 has merged), and the bound holds in either merge order: before Task C.12 go-ora's break ends the DELETE at `JTIPurgeBound`, and after it an abort may take the grace longer, which 3 seconds did not leave room for on the ADB.
- `TestJTI_PurgeConcurrent` (store, both engines): two pools purge with the first held by `hook.Pause` before its commit: neither call panics or blocks past `JTIPurgeBound` plus the same abort grace plus 2 seconds, and at most 200 rows are deleted.
- The replay of one assertion across endpoints is proved in Task A.8 (`TestRule_identity_28_ReplayAcrossEndpoints`), where the second endpoint that accepts an assertion lands.
- `FuzzVerifyAssertion`: never panics; never accepts an input the seed corpus marks as refused.

- [ ] **Step 1: Record the library** (ADR 0005 Decision 21). Read the current go-jose v4 documentation for `ParseSignedCompact` and `Verify` and its latest release; run `govulncheck` on a scratch module that imports it. Write `docs/adr/0006-jose-library.md`: the version ("that version or newer"), the dependency review, and the conditions the code keeps (the explicit two-algorithm list; verification only against a key built from the stored `x` and `y`; the 8192-byte bound before parsing; claims decoded by our own strict decoder; `govulncheck` in the gate). Post it as a `change` (tag `area:deps`). If the library's current API cannot meet a condition, stop and post that instead of working around it.
- [ ] **Step 2:** Write the tests; run the three suites. Expected: failures.
- [ ] **Step 3:** Implement `VerifyAssertion`, `RecordJTI`, `PurgeJTIs`, the assertion branch of `Authenticator.Client` and the purge call in `issueToken`.
- [ ] **Step 4:** Run the three suites (the API package once on Oracle); expected: pass.
- [ ] **Step 5:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): private_key_jwt client assertions with shared replay protection`.

### Task A.8: `updateClient` and `revokeToken`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task A.7.

**Proves:** identity-25, identity-26, identity-28 (an assertion is spent at whichever endpoint accepts it), identity-67 (rotation replaces the token), identity-23 (revocation reaches every replica), log-05 (`update_client`).

**Files:**
- Create: `internal/store/identities/rotate.go`, `internal/handlers/identity/client.go`
- Modify: `internal/store/tokens/store.go` (`View`), `internal/handlers/identity/handlers.go`, `internal/wire/identity.go`
- Test: `internal/store/identities/rotate_store_test.go`, `internal/apitest/identity/client_api_test.go`

**Interfaces (Produces):**

```go
// internal/store/tokens
// View looks a server token up for revocation: Found only for a stored, unexpired token.
func (s *Store) View(ctx context.Context, q dialect.Queryer, hash string) (access.ServerTokenView, error)

// internal/store/identities
var ErrMethodFixed = errors.New("identities: the credential's method cannot change")
// RotateCredential checks the registration access token again under the identity's row lock, then replaces
// the credential and the registration access token and deletes the identity's server tokens.
func (s *Store) RotateCredential(ctx context.Context, tx *sql.Tx, identityID int64, regToken secret.String, method string, keys []credential.JWK) (CreatedAgent, error)
```

- `updateClient`: the Bearer value is looked up with `LookupRegToken`; the path's `client_id` with `idrow.ViewByName`; `access.Decide(nil, "update_client", ClientUpdateFacts(...))`; a denial is `invalid_client` (401) and a failed attempt, with one status, one set of headers and one body whatever the cause (an unknown `client_id`, a retired identity, another agent's token, a revoked token). The body's `client_id` must equal the path's, a `client_name` must equal the current name, and a `token_endpoint_auth_method` must equal the current kind; each violation, and a bad or missing `jwks` for a key client, is `invalid_client_metadata`. Then one transaction: `idrow.LockLive`, `RotateCredential`.
- `revokeToken`: when the request presents client credentials of either method, `Authenticator.Client` must succeed, else `invalid_client` and nothing is revoked (Ambiguity 16). `Client` has recorded an accepted assertion's `jti` before it returns (Task A.7), so the assertion is spent here whatever the `token` value turns out to be. A `token` that is not well formed as a server token answers 200 with no lookup. Otherwise `tokens.View`, then `access.Decide(nil, "revoke_token", RevocationFacts(...))`: allowed deletes the row with `tokens.Delete`; denied answers 200 and changes nothing. The body is empty.

**Tests**
- `TestRule_identity_25_Rotate`: for a secret client a new secret is returned, and the old secret, every old server token and the old registration access token fail; for a key client the new `jwks` verifies and the old key does not; a request naming the other method, or a key client's request without `jwks`, is `invalid_client_metadata` and changes nothing.
- `TestRule_identity_67_RotationReplacesRegToken`: the response's token works for a second rotation; the first no longer does.
- `TestUpdateClient_TokenOfAnotherIdentity`: agent B's registration access token on agent A's URI is `invalid_client`; neither agent changes.
- `TestUpdateClient_FailuresAreAlike`: an unknown `client_id`, a retired identity, another agent's token and a revoked token answer the same status, headers and body bytes.
- `TestUpdateClient_NonJSONRefused`: the body sent as `text/plain` and as the form type is `invalid_request` and changes nothing.
- `TestUpdateClient_ConcurrentRotations` (`StartRealPair`): two rotations with one registration access token, one per replica. Forced first: replica A's request is held by `hook.Pause` at `identity.update_client.before_lock` (after its token lookup and its `Decide`, before `idrow.LockLive`) until replica B's has answered 200; released, A answers `invalid_client` and changes nothing, because `RotateCredential` checks the token again under the row lock. Then 20 unsynchronized rounds: exactly one 200 per round; one valid credential and one valid registration access token remain.
- `TestRule_identity_26_Revoke`: a server token is revoked by its holder with no client authentication and then fails `whoami`; an unknown value, an expired token, the caller's own agent secret, the caller's own registration access token and another agent's each answer 200 and keep working.
- `TestRule_identity_28_ReplayAcrossEndpoints` (`StartRealPair`; the blocking finding of the plan's security review): one assertion sent to the revocation endpoint and then to the token endpoint; to the token endpoint and then to the revocation endpoint; to the revocation endpoint twice; and to the revocation endpoint with a `token` value that revokes nothing, then to the token endpoint. In each case the first request succeeds and the second is `invalid_client`, with the two requests on different replicas, and no second token row exists.
- `TestRule_identity_26_PresentedAuthMustPass`: a valid server token with a wrong Basic secret is `invalid_client`, the token still works, and the attempt is counted.
- `TestRule_identity_23_RevokedOnEveryReplica` (`StartRealPair`): revoked on replica A, the token's next request on replica B is `unauthenticated`.
- `TestRule_log_05_UpdateClient`: one audit line; no secret in it.
- `TestOAuth_SecretsNeverLogged` (security note 11; this is the last OAuth endpoint task): at `log_level: debug`, requests to all four endpoints carry distinct sentinel values in the Basic password, the Bearer token, `client_assertion`, `token` and `subject_token`, on success paths and on each refusal; no sentinel appears in the instance's log text, in any response body other than the one that issues it, or in the test's artifact files.

- [ ] **Step 1:** Write the tests; run the two suites. Expected: failures.
- [ ] **Step 2:** Implement `tokens.View`, `RotateCredential`, the two handlers.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): client update and token revocation`.

### Task A.9: `resetCredential`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks A.3, A.5, A.6.

**Proves:** identity-52, identity-23, log-05 (`reset_credential`).

**Files:**
- Modify: `internal/store/identities/ops.go` (`ResetCredential`), `internal/handlers/identity/identities.go`, `internal/handlers/identity/handlers.go`
- Test: `internal/store/identities/reset_store_test.go`, `internal/apitest/identity/reset_api_test.go`

**Interfaces (Produces):**

```go
var ErrReserved = errors.New("identities: the server identity") // conflict
const ResetTokenLifetime = 24 * time.Hour
// ResetCredential requires the target's row lock. It revokes the target's credentials, registration access token,
// server tokens and earlier unspent reset tokens, and issues a single-use reset token bound to the target.
func (s *Store) ResetCredential(ctx context.Context, tx *sql.Tx, target access.IdentityView) (EnrollToken, secret.String, error)
```

- Handler: `Decide("reset_credential", ServerFacts)` first; `kit.Session`; one transaction: `kit.LockCaller(p, targetID)`, `Decide` again, then: no row for the target is `not_found`; a retired target and the `server` identity are `conflict`, not retryable (ADR 0005 Decision 16); else `ResetCredential`. The body is `enrollment_token` and `expires_at`.

**Tests**
- `TestRule_identity_52_Reset` (`StartRealPair`): after a reset on replica A, the old secret, registration access token and server token fail on replica B; the returned token has the `amenr_` prefix, one use and an expiry 5 minutes ahead by default by the database clock (ADR 0005 Decision 31); registering with it under the agent's name answers 201, keeps the identity's id and replaces the credential; a second registration with it is `invalid_client`.
- `TestRule_identity_52_TwoResets`: after two resets only the second token registers.
- `TestRule_identity_52_RetiredConflict`: `conflict`, not retryable, for a target retired by a direct UPDATE; the same for the `server` identity; `not_found` for an id with no row; `forbidden` for a non-administrator in all three cases.
- `TestRule_identity_52_RedeemRacesReset` (store, both engines; `hook.Pause` forces each order): a redemption and a new reset of one agent never leave two valid credentials, and afterwards exactly the latest token is redeemable or the agent has the credential the redemption set, never both an old token and a new credential it did not set.
- `TestRule_log_05_ResetCredential`.

- [ ] **Step 1:** Write the tests; run the two suites. Expected: failures.
- [ ] **Step 2:** Implement `ResetCredential` and the handler.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): reset credential`.

A watch armed before a reset runs until its timeout: ADR 0005 Decision 24 accepts that, Task C.1 records it with its bound, and Task C.9's `TestWatch_HeldAfterTokenDies` pins it. Nothing in this task ends a held watch.

### Task A.10: The `admins` list and the last-administrator guard (store)

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5.

**Proves:** identity-06, identity-40 (the `{identity}` form), identity-41, identity-42, identity-43, access-04.

**Files:**
- Create: `internal/store/identities/admins.go`
- Modify: `internal/store/identities/store.go` (`GrantAdmin` becomes unexported and is called only from `AddAdmin`), `internal/store/fixture/fixture.go` (`WithAdmin` calls `AddAdmin`; one line, agreed with `agentmesh`)
- Test: `internal/store/identities/admins_store_test.go`

**Interfaces (Produces):**

```go
var ErrLastAdmin, ErrScoped error
// AddAdmin and RemoveAdmin take the admins lock row, then the identity's row.
func (s *Store) AddAdmin(ctx context.Context, tx *sql.Tx, identityID int64) error    // ports.ErrNotFound; ports.ErrRetired; ErrScoped; a present reference changes nothing
func (s *Store) RemoveAdmin(ctx context.Context, tx *sql.Tx, identityID int64, host bool) error // ErrLastAdmin unless host; an absent reference changes nothing
func (s *Store) LiveAdminCount(ctx context.Context, q dialect.Queryer) (int, error)
```

- A caller that already holds identity rows (a handler after `kit.LockCaller`) must take the `admins` lock row first; `AddAdmin` and `RemoveAdmin` therefore start their own lock sequence and are called before any identity row is locked in the transaction. The bootstrap apply takes `bootstrap` before them.

**Tests** (store tag, both engines)
- `TestRule_identity_40_IdentityReference`: an `{identity}` reference is one `admin_refs` row holding the identity's id; it is the only form of reference the store accepts.
- `TestRule_identity_41_AddRules`: an id with no row is `ports.ErrNotFound`; a retired identity is `ports.ErrRetired`; adding twice leaves one `admin_refs` row.
- `TestRule_identity_42_FlagFollowsReference`: the flag and the reference change in one transaction; a rollback leaves neither.
- `TestRule_identity_43_LastAdminGuard`: removing the only live administrator is `ErrLastAdmin`; with `host` true it succeeds; a retired administrator does not count as live.
- `TestRule_identity_43_ConcurrentRemovals`: with two administrators, two pools each remove a different one, the first held by `hook.Pause` after it takes the `admins` lock row while the second is seen to wait; then 50 unsynchronized rounds: exactly one removal succeeds each round and one live administrator remains.
- `TestRule_access_04_ScopedAdminRefused`: `AddAdmin` for a scoped agent is `ErrScoped`.
- `TestRule_identity_06_OnlyThroughList`: an AST check that the only SQL in the repository's non-test code that writes `identities.admin` is in `admins.go` and in the retirement of Joint 2.

- [ ] **Step 1:** Write the tests; `make store-test-identity`. Expected: failures.
- [ ] **Step 2:** Implement `admins.go`.
- [ ] **Step 3:** Run; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(identity): the admins list and its guard`.

### Task A.11: The bootstrap file's parser

**Database-touching:** no. **Locks:** none. **Depends on:** Task A.1 (`credential.CheckJWKS`).

**Proves:** identity-64, identity-65 (unknown keys and invalid values).

**Files:**
- Create: `internal/bootstrapfile/file.go`
- Modify: `internal/secret/secret.go` (`ReadLine`), `internal/config/config.go` (`readPassword` calls it)
- Test: `internal/bootstrapfile/file_test.go`, `internal/bootstrapfile/testdata/`, `internal/secret/secret_test.go`

**Interfaces (Produces):**

```go
// internal/secret
// ReadLine reads a one-line secret file: one trailing LF or CRLF is removed; an empty value or a second line is an error.
func ReadLine(path string) (String, error)

// internal/bootstrapfile
type File struct {
	Label      string // the configured path; log-05's label
	Scopes     []string
	Identities []Identity
	Admins     []string // identity names
	Tokens     []Token
	Channels   []Channel
}
type Identity struct {
	Name, Scope string
	Secret      secret.String // read from secret_file
	Keys        []credential.JWK
}
type Token struct {
	Label                string
	Value                secret.String
	Uses                 int
	ExpiresAt            time.Time
	Scope, IdentityName  string
}
type ACLEntry struct {
	Principal   string
	Group       bool
	Permissions access.Permissions
}
type Channel struct {
	Name       string
	DefaultACL bool
	ACL        []ACLEntry
}
type EntryError struct{ Entry, Reason string } // Entry is for example `identities[2] "orchestrator"`
func Load(path string) (File, error)
```

- `Load` reads at most 1 MiB, decodes one YAML document with known fields only, and refuses aliases, anchors, merge keys and duplicate keys. It checks every row of the key table in `docs/contract/identity.md`, and that names are unique per list, a channel ACL's `principal` is a group or a declared identity, a declared scope or an existing one is left to the apply, and `general` is not declared.
- It fails, naming the entry, for what the slice does not implement: a `users` key; an `admins` reference with `issuer`, `email`, `group` or `subject`; an identity of kind `human` (or with `issuer` or `email`); a channel of kind `tasks` or `memory`; `relay` in a channel's `acl`.
- A token entry's `label` is required, as the key table says: it identifies the entry, and it is the binding's `entry_name`, which is NOT NULL (Oracle stores `""` as NULL).
- A secret value must be `amsec_` (a token: `amenr_`) followed by at least 43 base64url characters. No error text carries a secret's value or any part of it.

**Tests** (unit)
- `TestRule_identity_64_SecretsByPath`: a missing file, an unreadable file and an inline `secret:` key each fail; a good file's value arrives as a `secret.String`.
- `TestRule_identity_65_UnknownKeyFails`: at the top level, in each entry kind, in a reference and in an ACL entry; each error names the entry.
- `TestBootstrap_UnimplementedEntriesFail`: one case per bullet above.
- `TestBootstrap_TokenLabelRequired`: a token entry with no `label`, and one with `label: ""`, fail naming the entry.
- `TestBootstrap_SecretFileTrailingNewline` (Review Focus 3): `value\n` and `value\r\n` load as `value`; `value\n\n`, ` value` and `value ` fail naming the entry.
- `TestBootstrap_Bounds`: each bound of the key table at its edge and one past it; `version: 2`; a 4097-byte path.
- `TestBootstrap_ErrorsNeverCarrySecrets`: for every failing case whose secret file holds a sentinel, the error text lacks it.
- `TestBootstrap_YAMLHardening`: an alias expansion, a duplicate key, two documents and a 2 MiB file each fail.
- `FuzzLoad`: never panics.

- [ ] **Step 1:** Write the tests; `go test ./internal/bootstrapfile/ ./internal/secret/ ./internal/config/ -count=1`. Expected: failures.
- [ ] **Step 2:** Implement `secret.ReadLine` (moving `readPassword`'s logic) and `Load`.
- [ ] **Step 3:** Run; expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(bootstrap): the bootstrap file's parser`.

### Task A.12: The bootstrap apply, its start step and the administrator warning

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks A.3, A.6, A.10, A.11, B.1.

**Proves:** identity-61, identity-62, identity-63, identity-65 (conflicts), identity-66, identity-68 (never adopts; an `admins` reference is added again), access-33 (scopes come from the file), log-05 (each bootstrap apply).

**Files:**
- Create: `internal/store/bootstrap/apply.go`
- Modify: `internal/wire/identity.go` (`bootstrapSteps`, `adminWarningSteps`), `docs/deployment.md`
- Test: `internal/store/bootstrap/apply_store_test.go`, `internal/apitest/identity/bootstrap_api_test.go`

**Interfaces:**
- Consumes: `bootstrapfile.File`, `CreateAgent`, `IssueEnrollToken`, `AddAdmin`, `CreateScope`, `ScopeByName`, `ports.ChannelCreator` (all three methods), `locks.Acquire`.
- Produces:

```go
type Store struct{ /* db, *identities.Store, ports.ChannelCreator */ }
func NewStore(db *store.DB, ids *identities.Store, ch ports.ChannelCreator) *Store
type Result struct {
	Created   []string // "identity orchestrator", "channel ops", ...
	Readded   []string // admins references added again to an identity bound earlier
	Skipped   []string // admins references whose identity is retired
	Unchanged int
}
// Apply runs the whole file in one transaction under the bootstrap lock row.
func (s *Store) Apply(ctx context.Context, f bootstrapfile.File) (Result, error) // *bootstrapfile.EntryError for a conflict
```

- Order inside the transaction: lock row `bootstrap`; lock row `admins` when the file has `admins` entries; scopes; identities (`CreateAgent` with `RegToken` false); one `idrow.LockAll` over every identity that an `admins` reference or a channel's ACL names, in ascending id (the precondition of `CreateChannel`, and the one order in which this transaction and a handler's `kit.LockCaller` take identity rows); `admins` references; enrollment tokens; channels. Each created object gets its `bootstrap_bindings` row in the same transaction.
- An entry with a binding is left as it is, whatever the file now says, except the conflicts of the key table: a bound identity of another scope or credential kind, and a bound channel whose live name differs from the entry's name. An entry with no binding whose name is held (an identity, live or retired; a live channel; a scope; a token label is never matched by anything but its binding) is a conflict. Any conflict rolls the whole transaction back.
- `admins` (ADR 0005 Decision 17): a reference is applied only to an identity bound to the file. At every start, when that identity is not an administrator the reference is added through `AddAdmin`, and when it is one nothing happens. A reference added to an identity that an earlier apply bound is a re-add: it is logged at `warn` with `audit` true, naming the entry, because it restores an administrator that someone removed. `AddAdmin` answers `ports.ErrRetired` for a bound identity retired since: the apply logs that at `warn` with `audit` true, skips the reference and continues; it does not fail the start, since the path exists for recovery and the operator's remedy is to edit the file. A scoped identity named by a reference is a conflict, as before.
- The apply never queries `channels`: a bound channel's live name comes from `ChannelCreator.LiveName`, and the access-33 check of a new scope's name against existing channels from `ChannelCreator.HasFirstComponent`.
- The start step loads the file when `bootstrap_file` is set, applies it, and logs one audit line for the apply with the file's label and one per created entry. The warning step runs after it and logs `no administrator exists` at `warn` on every start while `LiveAdminCount` is 0, which is the case when every reference was skipped.

**Tests** (store tag, both engines, unless marked)
- `TestRule_identity_62_Idempotent`: with every reference still in place, a second apply, and a third with `uses`, an ACL and a `secret_file` changed, leave every table's rows byte-identical and report nothing created or added again; a bootstrap agent has no registration access token; a spent token entry is not issued again.
- `TestRule_identity_63_OneTransaction`: a file whose last channel conflicts leaves no scope, identity, token, channel or binding of the file.
- `TestBootstrap_TwoReplicasStartTogether` (Review Focus 2): two pools apply one file at once, 20 rounds with fresh names: every declared object exists once and both calls return without error.
- `TestRule_identity_65_ConflictFailsStart` (apitest): `StartReal` with a conflicting file fails with the entry named and the listener never accepts.
- `TestRule_identity_68_NeverAdopts`: a declared identity name held by an identity made through `CreateAgent`, live and retired; a declared channel name held by a channel made through `CreateChannel`; a bound identity in another scope and with the other credential kind; an `admins` reference to an identity the file did not create; each is a conflict. With the bound channel's row hidden and its binding removed by direct statements, the next apply creates the channel again with a new binding.
- `TestRule_identity_68_AdminReferenceReAdded` (store, both engines, and one apitest): after `RemoveAdmin` on a bound identity, the next apply adds the reference and the flag again, reports it in `Readded`, and the start logs one `warn` line with `audit` true naming the entry; an apply with the reference in place logs none; a third apply after the re-add changes nothing.
- `TestBootstrap_AdminReferenceOfRetiredIdentity` (store, both engines, and one apitest): with the bound identity retired by a direct UPDATE, the apply reports the reference in `Skipped`, adds nothing, returns no error, the start logs one `warn` audit line for it and the `no administrator exists` warning, and the listener opens.
- `TestBootstrap_ChannelReadsThroughPort` (unit, with the `portstest` fake): a bound channel renamed since is a conflict found through `LiveName`; an AST check finds no SQL text naming `channels` in `internal/store/bootstrap`.
- `TestRule_identity_61_AppliedBeforeRequests` (apitest): the first request after `StartReal` with a file obtains a token with the declared agent's secret.
- `TestRule_identity_66_NoAdminWarning` (apitest): the `warn` line appears on each of two starts with no administrator, counts a retired administrator as none, and is absent once the file declares one.
- `TestRule_access_33_ScopesFromFile`: a declared scope exists and is `open`; a reserved scope name fails; a scope whose name is the first component of an existing channel fails (`HasFirstComponent`).
- `TestRule_log_05_BootstrapApply` (apitest): the lines carry `audit` true and the label.
- `TestBootstrap_LockOrder` (security note 10): an apply with `admins` entries against concurrent `RemoveAdmin` and `AddAdmin` calls on another pool, 50 rounds: no error of class `Deadlock`.

- [ ] **Step 1:** Write the tests; `make store-test-identity`; the API package. Expected: failures.
- [ ] **Step 2:** Implement `Apply`, the two start steps, the deployment note.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(bootstrap): apply the bootstrap file at start`.

**State:** a second run changes nothing unless an administrator reference was removed in between, which it adds again (`TestRule_identity_62_Idempotent`, `TestRule_identity_68_AdminReferenceReAdded`); overlapping runs serialize on the lock row (`TestBootstrap_TwoReplicasStartTogether`); a failed run leaves nothing (`TestRule_identity_63_OneTransaction`).

### Task A.13: The host `admin` subcommands

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks A.2, A.3, A.9, A.10, A.12, Joint 2.

**Proves:** identity-60, identity-43 (the host exemption), log-05 (host actions).

**Files:**
- Modify: `cmd/agentmesh-server/admin.go`; create `cmd/agentmesh-server/admin_identity.go`, `admin_tokens.go`, `admin_admins.go`
- Modify: `docs/deployment.md`
- Test: `cmd/agentmesh-server/admin_test.go` (unit: parsing), `cmd/agentmesh-server/admin_api_test.go` (apitest tag)

**Interfaces (Produces):** the commands, each `agentmesh-server admin <group> <verb> [flags]` with the server's configuration file:

| Command | Calls | Prints on standard output |
|---|---|---|
| `identity create --name N [--scope S] [--jwks-file F]` | `ScopeByName`, `CreateAgent` | the identity, and the secret and registration access token once |
| `identity retire --name N` | `Retire` with `host` true | the identity |
| `identity reset-credential --name N` | `ResetCredential` | the enrollment token once, and its expiry |
| `enrollment-token create --uses U [--expires-in S] [--label L] [--identity-name N] [--scope S]` | `ScopeByName`, `IssueEnrollToken` | the token once, and its record |
| `enrollment-token list` | `ListEnrollTokens`, every page | all the records |
| `enrollment-token revoke --id I` | `RevokeEnrollToken` | the record |
| `admins add --name N` | `AddAdmin` | nothing |
| `admins remove --name N` | `RemoveAdmin` with `host` true | nothing |

- Output is one JSON document in the API's response form. Log lines, the audit line (`actor` `host`) included, go to standard error. Exit status: 0 done, 1 refused (the reason on standard error, in the API's problem code words), 2 usage.
- Each command opens the store as `serve` does, runs `store.CheckStartup`, and runs one transaction with the same lock order as the API path.
- `--scope` takes a scope's name, resolved with `identities.ScopeByName`; an unknown name exits 1 naming it. `enrollment-token list` walks every page with the cursor and prints one document. For `identity retire`, `admins add` and `admins remove`, the `--name` lookup runs inside the transaction, after the `admins` lock row is taken, so the name resolves to the row the command then locks.

**Tests**
- `TestAdmin_Parse` (unit): an unknown group, verb or flag, a missing required flag and a repeated flag exit 2 and name the offender.
- `TestRule_identity_60_HostCommands`: each command's effect is visible in the database and through a running replica's API, with no server token used; `--scope` by name creates the agent in that scope and an unknown scope name exits 1; `enrollment-token list` over 201 tokens prints all 201.
- `TestRule_identity_43_HostExempt`: `admins remove` and `identity retire` of the last live administrator exit 0.
- `TestAdmin_WhileServing` (Review Focus 5): with a replica serving, `identity retire` makes that identity's next request `unauthenticated`; `admins add` makes that identity's next administrator request succeed; `admins remove` makes it `forbidden`.
- `TestAdmin_SecondRun`: `identity create` twice exits 1 naming the conflict; `identity retire`, `enrollment-token revoke`, `admins add` and `admins remove` twice exit 0 and change nothing the second time.
- `TestAdmin_SecretsOnStdoutOnly`: the issued secret appears once on standard output and not on standard error.
- `TestRule_log_05_HostActions`: one audit line per changing command.

- [ ] **Step 1:** Write the tests; `go test ./cmd/agentmesh-server/ -run TestAdmin_Parse -count=1`; `make api-test API_PKGS=./cmd/...`. Expected: failures.
- [ ] **Step 2:** Implement the commands and the deployment section.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(admin): host subcommands for identities, enrollment tokens and admins`.

### Task A.14: Contract and OpenAPI edits for the registration access token's window

**Owner:** `agentmesh`. **Peer review:** `agentmesh-codex`. **Database-touching:** yes (no code; identity-72 and the glossary row dictate storage, so it gets the `oracle-db-admin` review, as Task C.1 did). **Locks:** `dev-stack` (an `api/` change selects the API suite). **Depends on:** Task A.8 merged: before that, the new identity-25 and identity-67 would contradict the tests Task A.8 merges with. Blocks Task A.16: the rule must exist before `TestRule_identity_72_*`.

Tasks A.14 to A.16 build the window of issue #123 (ADR 0005 Decisions 41 to 47). "The design" in these three tasks is `docs/superpowers/specs/2026-12-16-registration-token-overlap-design.md`. It is frozen, and its source references are to commit `61a243c` (Task A.8, on `part-2` at `16049f9`). Task A.8 merges as it is (Decision 45). Every text of this task is in the design's section "Contract edits (proposed text)" and is copied from there, not paraphrased; the task writes a sentence of its own only where a row below says so.

**Proves:** nothing by test; it changes text. Each row below names the task whose tests cover it, where a test can.

**Files:**
- Modify: `docs/contract/identity.md` (identity-25 at `:57`, identity-67 at `:131`, the new identity-72, the choice record at `:251`), `docs/contract/access.md` (`:98`), `docs/contract/glossary.md` ("Registration access token", `:71`)
- Modify: `api/openapi.yaml` (the descriptions of `updateClient`, `registerClient`, `issueToken` and `openSession`; the `OAuthUnavailable` response; the security scheme `registrationToken`; `registration_access_token` in the client information response); regenerate `internal/api/api.gen.go` with `make generate`
- Test: none new. `internal/opmeta` keeps passing over the edited document.
- Outside the repository: the three accepted risks of ADR 0005 Decision 43 in `.local/ACCEPTED-RISKS.md` (the two of "window on", the one of "window off"), in the words of the design's section "The two configurations and their accepted risks", verbatim, since the file records what Eric accepted. The reading recorded below of its sentence on a key client ("it is always the full window, after every update") is added after it, labeled as a reading and not as Eric's words. Decision 43 requires the entries and the design's task list names no task for them; they are placed here as Task C.1 placed its three.

**The edits.** "Proof" is the task whose tests cover the row. Line numbers are those of `61a243c`, where the three files are the same as on `part-2` at `16049f9`.

| Source | Where | Change | Proof |
|---|---|---|---|
| Decisions 41, 42 and 46 | identity-25 | The rule's text is replaced by the design's block **identity-25**. It adds: the response's token becomes the agent's current one and the token that authorized the update stays valid for a limited time so that the update can be repeated (identity-72); the client's rule (a client keeps the registration access token it sent until the new credential has worked once, and repeats the update with that token when the update fails, is not answered, or returns a credential that is then refused); and, among the failures, `temporarily_unavailable` when the store is unavailable or the outcome of the update is unknown | A.16 |
| Decisions 41 and 43 | identity-67 | The rule's text is replaced by the design's block **identity-67**: at most one current registration access token per agent; the token that authorized a call stays valid only as identity-72 allows; `reset_credential` and retirement revoke every valid registration access token of the agent | A.16 |
| Decisions 42, 43 and 44 | new rule **identity-72** | The design's block **identity-72**, whole, as one rule. It holds the setting `registration_token_grace_minutes` (default 10, from 0 to 15; with 0 the token stops working at the update), the database clock, the stored limit that every replica applies, the repeat that starts the time again, the four events that end the token early, "at most two registration access tokens of an agent are valid at once", two updates with one token, what an owner does when the token may be stolen and the limit of the second update, and as its last sentences the sentence of Decision 44 on the other once-only secrets with the sentence that a `temporarily_unavailable` answer to a registration does not mean that nothing happened | A.15 (a value outside the range fails the start), A.16 |
| The design, "Contract edits" | `docs/contract/glossary.md`, "Registration access token" | Two rows change and one is added, as the design's table gives them: `identity` ("An agent; at most one current token per agent"), `revoked_at` ("absent while current"), and the new `grace_until` (time; "absent unless the token authorized the agent's latest client update"; "Until when the token is still accepted for client update (identity-72)") | A.15 (the column), A.16 |
| Decisions 41, 43 and 46 | `updateClient`, operation description | The rules list gains identity-72. The sentence "The old credential and every server token issued from it are revoked in the same transaction, and the response carries a new registration access token; the old one stops working." is replaced by the design's block for this description, which carries the client's rule, the 503 clause ("503 `temporarily_unavailable` included, which is also the answer when the outcome is unknown") and what to do when the registration access token may be stolen. No schema, parameter or status changes: 503 is already declared for the operation | A.16 |
| Decision 44 | `registerClient`, operation description | One sentence is added: "A 503 `temporarily_unavailable` does not mean that nothing happened: the name may now be held by an agent whose secret nobody holds, and an enrollment token's use may be spent; an administrator then resets the credential or issues a new token (identity-72)." The rules list gains identity-72 | A.16 (the unit test of the 503 mapping; no API test, as that task says) |
| Decision 42 | `issueToken`, operation description | The rules list gains identity-72, and one sentence: "A server token issued to a `client_secret_basic` secret ends the time in which the registration access token that authorized the agent's latest client update is still accepted (identity-72)." | A.16 |
| Decision 46 | `OAuthUnavailable` response description (`api/openapi.yaml:5215`) | "A dependency is unavailable, or the outcome of the request is unknown (temporarily_unavailable; HTTP 503, identity-25, identity-31)." The response's example repeats the old sentence in its `error_description` (`:5227`); the design names the description only, so the PR says what was done with the example | A.16 |
| Security review of the design, note 6 | `docs/contract/identity.md:251` (the choice record of "Registration access token") | "identity-67: one per agent, ... replaced at each registration-management call, revoked by reset and retirement" becomes "identity-67 and identity-72: one current token per agent, ... replaced at each registration-management call, the replaced one valid for a limited time so the call can be repeated, all revoked by reset and retirement" | none (text) |
| The same | `docs/contract/access.md:98` (the row "client update (RFC 7592)") | "the registration access token" becomes "a valid registration access token of the agent (identity-67, identity-72)" | A.16 |
| The same | `api/openapi.yaml:211` (`updateClient`, the Access and Rules line) | The Access text follows the `access.md:98` cell; the rules list gains identity-72 (the `updateClient` row above) | A.16 |
| The same | `api/openapi.yaml:4703` (security scheme `registrationToken`) | "The RFC 7592 registration access token (identity-67)." becomes "The RFC 7592 registration access token: the agent's current one, or the one that authorized its latest client update while identity-72 allows (identity-67, identity-72)." | none (text) |
| The same | `api/openapi.yaml:6202-6203` (`registration_access_token` in the client information response) | "returned once; replaced by every management call (identity-67)" becomes "returned once; the agent's current token from this response on. Every management call replaces it, and the replaced token stays valid only as identity-72 allows (identity-67)." | none (text) |
| The Task B.6 review, in the design's "Open design changes" | `openSession`, operation description | The description says what delivery-04 already rules: when the response to a resume is lost, the old resume token no longer matches and the next `open_session` opens a fresh session with `resumed` false. It needs no mechanism and no rule text, like the other once-only secrets of Decision 44. The design gives the content and no sentence; this one sentence is the task's own | B.6 (delivery-04's tests) |

**Unchanged, checked by the design:** identity-21, identity-23, identity-26, identity-52 and identity-57 (their texts already say "every ... registration access token"; their tests gain the token in its window), api-32 and api-50. identity-10 keeps its three shared settings: the new setting is not in the shared settings record (ADR 0005 Decision 19 is not changed).

**A reading from the peer review (`agentmesh-codex`).** For a `private_key_jwt` client, "always the full window" (ADR 0005 Decision 43; the first accepted risk of the design) means the token presented in the agent's latest update, and it holds absent a reset, a retirement or a later update authorized by the current token. No sentence this task writes, in the contract, in the OpenAPI document or in the accepted-risk entries, says that nothing ends a key client's window early without naming those three. The design's blocks for identity-72 and `updateClient` already name them and are copied as they are.

**The rule count.** identity-72 is a new rule of the slice. The contract holds 321 rules at `16049f9` (Task C.1 left 320; api-74 has landed since) and 322 after this task: `rg --no-filename -o '^\*\*[a-z]+-[0-9]+\*\*' docs/contract | sort -u | wc -l`. The slice's count in Close 1 Step 2 is already written as 182 with identity-72. That figure does not include api-74, which landed after Task C.1 and which this plan's ledger never counted; Close 1 Step 2's comparison will show it. `docs/contract/README.md` lists areas, not rules, so it needs no line.

- [ ] **Step 1: Check the anchors.** `sed -n` each of the five lines of the table (`identity.md:251`, `access.md:98`, `openapi.yaml:211`, `:4703`, `:6202-6203`) and `rg -n 'the old one stops working' api/openapi.yaml`. Each must still read as its row quotes it. A line that has moved is found by its text; a text that differs is posted before anything is edited.
- [ ] **Step 2: Make the edits of the table**, then `make generate`. Only descriptions change, so no Go type or signature is expected to change in `internal/api/api.gen.go`; one that does is posted before it is committed. Write the three accepted-risk entries.
- [ ] **Step 3:** `go test ./internal/opmeta/ -count=1` (pass); the count command above (322); `make generate-check` (clean); `rg -n 'identity-72' docs/contract api/openapi.yaml` shows the rule, the choice record, the access row, the glossary row, the three operations' rules lists, the security scheme and the response member.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` for identity-72 and the glossary row); **open the PR** `docs(contract): the registration access token's window (identity-72)`, with the table above in its body and each text beside its decision (ADR 0005 Decisions 41 to 47).

**State (second run, overlap, leftovers):** text only. A second `make generate` changes nothing, which `make generate-check` shows.

### Task A.15: The `0003` schema pair and the setting `registration_token_grace_minutes`

**Owner:** `agentmesh` (the Global Constraints give it every schema pair after Foundation 1, and Foundation 5, which it owns, made `internal/config`, `kit.Settings`, `internal/wire/wire.go` and the real-server harness). **Peer review:** `agentmesh-codex`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** nothing: a nullable column, an index and a setting nobody reads yet change no behavior, so it may merge before Task A.8 and before Task A.14. Blocks Task A.16. If another `0003` pair merges first, this one takes the next free number.

**Proves:** no rule by a `TestRule_` name. The settings tests cover identity-72's sentence "A value outside that range fails the start"; the other tests are the non-rule tests listed.

**Files:**
- Create: `internal/store/schema/postgres/0003_reg_token_grace.sql`, `internal/store/schema/oracle/0003_reg_token_grace.sql`
- Modify: `internal/config/config.go` (the `keys` table at `:86`, the bounds at `:322`), `internal/handlers/kit/kit.go` (`Settings`: a duration beside `AgentTokenLifetime`), `internal/wire/wire.go` (`SettingsOf`), `internal/apitest/real.go` (`realConfig`, `:47-72`, is a literal and not `Load`'s defaults: it gains the default of 10 minutes, or the API suite would run with the window off)
- Modify: every test that pins the schema version at 2 or the embedded files at two: `rg -n 'Version\(\)|ToVersion|FromVersion|want 2|0002_part2' internal cmd --glob '*.go'`. At `16049f9` those are `TestLoad_Product` (`internal/store/schema/schema_test.go:34-61`) and `TestSchema_0002ApplyTwice` (`internal/store/applier/part2_store_test.go:51-92`)
- Modify: `docs/deployment.md`
- Test: `internal/store/schema/schema_test.go`, `internal/store/applier/part2_store_test.go`, `internal/config/config_test.go`, `internal/wire/build_test.go`

**Interfaces (Produces):**

The two files, two statements per engine, exactly as the design's section "Schema" gives them. Postgres (`internal/store/schema/postgres/0003_reg_token_grace.sql`):

```sql
-- +stmt column reg_tokens.grace_until time
ALTER TABLE reg_tokens ADD COLUMN grace_until timestamptz(3)

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)
```

Oracle (`internal/store/schema/oracle/0003_reg_token_grace.sql`):

```sql
-- +stmt column reg_tokens.grace_until time
ALTER TABLE reg_tokens ADD (grace_until TIMESTAMP(3))

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)
```

- The column's header kind and its two forms are those of `counters.last_created_at` in `0002_part2.sql`; the types are those of the table's other times (`created_at`, `revoked_at`). The index statement is the same text on both engines, and its header is the plain column list the applier's index kind takes (`internal/store/schema/schema.go:276`).
- Nothing else changes, and the review checks the file against this list: no CHECK changes (a token in its window keeps the shape of a revoked row, so `regt_live_ck` holds as written); no key changes; no schema guard on the number of windows ("at most one row of an agent has `grace_until` set" is enforced by code and by tests only, in Task A.16); no default and no NOT NULL (existing rows have no window); nothing on `credentials` or `server_tokens`. `regt_identity_id_ix` stays, although `regt_grace_ix` makes it redundant: the applier has no header kind that drops an index. The design considered and dropped a variant with no DDL (a `revoked_at` in the future as the deadline) and says the `oracle-db-admin` review of this task may still rule on it.
- The setting `registration_token_grace_minutes`: default 10, an integer from 0 to 15, 0 turns the overlap off (ADR 0005 Decision 43). It is validated at start with the other settings: a value that is not an integer or lies outside 0 to 15 fails the start with the setting's name. It reaches the handler as a duration beside `AgentTokenLifetime` (`kit.Settings`, `internal/wire/wire.go`). The Go field's name is the builder's. `kit.Settings` is in a frozen Interfaces block (Foundation 5), so the added field is a `change` post, made here by the foundation's owner. Nothing reads it until Task A.16, where it governs only what an update writes, on the replica that handles the update; reading a token and ending a window never consult it. It is not added to the shared settings record (`sharedSettings`, `internal/wire/cross.go:26-38`): identity-10 and ADR 0005 Decision 19 keep their three settings.

**The `docs/deployment.md` text.** Copied from the design, not paraphrased.

- The row, in the table of "Configuration":

  | Setting | Default | Meaning |
  |---|---|---|
  | `registration_token_grace_minutes` | 10 | 0 to 15; 0 turns it off. How long the registration access token that authorized a client update stays valid for repeating that update (identity-72). Set the same value on every replica: a replica at 0 still honors a window another replica wrote, so the overlap is off only when every replica is at 0 and the windows already written have run out, at most 15 minutes later. To end an agent's window at once, reset its credential. |

- The accepted risks of the two configurations: the design's section "The two configurations and their accepted risks", whole, from "Window on (the default, 10 minutes; at most 15)." through the last item of "Accepted in both".
- The owner's remedy with its limit, from "Rotating because the token may be stolen" in the design's section "The client's rule": the three remedies (one token request with the new secret; a second update with the new registration access token; an administrator's `reset_credential`), and the paragraph on what the second update does not help against.
- The recovery sentence. The design's task list asks for "the recovery sentence" from those two sections and does not say which sentence it is. The candidate is "The owner sees its credential refused and asks an administrator for a reset.", in the paragraph after the two numbered risks, which the copy above already brings in. The builder names that reading in the PR and does not write a sentence of its own. Close 1 Step 4 checks for it.
- Where a copied sentence says that for a key client nothing ends the window early ("it is always the full window, after every update"), the reading recorded in Task A.14 applies. The sentence is copied whole and the reading follows it as a sentence of its own, labeled as a clarification (the lead's ruling when the plan was written, the same as for the accepted-risk entries in Task A.14).

**Tests**
- `TestLoad_Product` (`internal/store/schema/schema_test.go`): the file names and `Version()` (three files, version 3); the two engines' header sequences still match, now with the column and the index of `0003`.
- `TestSchema_0003ApplyTwice` (`internal/store/applier/part2_store_test.go`, beside `TestSchema_0002ApplyTwice`; both engines): a second apply runs nothing. The done gate's comparison of the two engines' catalogs (`make check-parity`) then includes `regt_grace_ix`.
- `TestSchema_0002ApplyTwice` asserts version 2 for the embedded files and fails once `0003` is embedded. The design names only the new test; what the older one asserts afterwards is the builder's, and the PR says what changed in it.
- `TestConfig_Part2Settings` and `TestConfig_Bounds` (`internal/config/config_test.go`): default 10; 0 and 15 accepted; -1, 16 and a non-integer refused with the setting's name. The same file's `part2Keys` gains the key with its unit, `minutes` (api-03).
- `TestSettingsOf` (`internal/wire/build_test.go:37`): `SettingsOf` carries the new duration.

- [ ] **Step 1:** Write the schema tests and the settings tests. Run `go test ./internal/store/schema/ ./internal/config/ ./internal/wire/ -count=1` and `make store-test STORE_PKGS=./internal/store/applier/`. Expected: failures (two files, version 2; an unknown key).
- [ ] **Step 2:** Write the two `0003_reg_token_grace.sql` files with the text above. Add the setting to `config.keys` with its bounds, to `kit.Settings`, to `SettingsOf` and to `realConfig`. Run the pin search of the Files list and move each pin.
- [ ] **Step 3:** Run the same commands, then `make store-test`; expected: pass on both engines, and `make check-parity` compares `regt_grace_ix`.
- [ ] **Step 4:** Write the `docs/deployment.md` text, with the key client's sentence handled as ruled above. Run `scripts/public-scan.sh`.
- [ ] **Step 5:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included; it checks the two files against the list under Interfaces and may rule on the variant with no DDL; a rejection changes this task, not Task A.16).
- [ ] **Step 6: Open the PR** `feat(schema): the registration access token's window column and its setting`. The PR states the rollout order, which is the existing rule of `docs/deployment.md` ("Stop every replica first"; no rolling schema upgrades before the first release): stop every replica, apply `0003`, start the new build. The design's sentence about a replica of the earlier build that keeps serving after `0003` describes what that rule prevents, not a supported state; the lead ruled so when the plan was written, and `docs/deployment.md` does not change. A replica of the earlier build refuses to start on the new schema (`internal/store/startup.go:50`). The PR also states that every development and test schema is applied again when the pair merges, for the same reason.

**State (second run, overlap, leftovers):** the `0003` pair applied again runs nothing: the applier finds the file recorded as complete (`internal/store/applier/applier.go:402-405`), and `TestSchema_0003ApplyTwice` applies it twice. Overlapping applies are the applier's lease, part 1's. An apply that stopped leaves nothing, the column alone, or the column and the index: each statement is recorded when it is done, and the next apply runs the statements not yet recorded. If the stopped run had executed one without recording it, that statement answers that its object exists; the applier then checks the catalog for what the statement's header names and counts it done (`applier.go:406-407`, `:572-591`). A server of the new build does not start until the file is complete. The setting holds no state.

### Task A.16: The window in the store and the handlers

**Owner:** `agentmesh-agy`. **Peer review:** `agentmesh-codex`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task A.8 merged; Tasks A.14 and A.15. Closes #123 and #98 item 2; rewords #125 item 5.

**Proves:** identity-72, identity-25 and identity-67 (as Task A.14 rewrites them), identity-52 (a reset ends the window), log-05 (`update_client`: which token authorized the update).

**Files** (source references at `61a243c`):
- Modify: `internal/store/identities/credentials.go` (`LookupRegToken`, `:259-280`; `RevokeCredentials`, `:285-305`; the new `EndRegTokenGrace`), `internal/store/identities/rotate.go` (`RotateCredential`)
- Modify: `internal/handlers/identity/client.go`, `internal/handlers/identity/token.go`, `internal/handlers/identity/oauth_resp.go`, `internal/oauth/errors.go`, and the callers of the two helpers that become one (`internal/handlers/identity/register.go:147` among them)
- Test (new): `internal/store/identities/grace_store_test.go`, `internal/apitest/identity/grace_api_test.go`
- Test (changed): `internal/store/identities/rotate_store_test.go`, `internal/store/identities/credentials_store_test.go`, `internal/apitest/identity/client_api_test.go`, `internal/apitest/identity/reset_api_test.go`
- Test (unit): the test of the one 503 mapping goes beside the helper; `internal/oauth/oauth_test.go` holds today's tests of `oauth.Unavailable` (`:217`) and `oauth.StoreError` (`:316`). `internal/handlers/identity` has no test file at `61a243c`, so the test of the audit step is a new file beside `client.go`, and its name is the builder's.

**Interfaces (Produces).** The SQL is the design's. Go signatures, the attribute's name and values, the marker's name and the lookup's exact second expression are the builder's.

- `LookupRegToken` stays one statement by the token's hash. Its condition gains the window, compared with the database clock (`Dialect.Now()`), strictly, as `tokens.Lookup` compares `expires_at`:

  ```sql
  SELECT r.identity_id,
         CASE WHEN r.live_identity_id IS NOT NULL THEN 1 ELSE 0 END
    FROM reg_tokens r JOIN identities i ON i.id = r.identity_id
   WHERE r.token_hash = :1
     AND ((r.live_identity_id IS NOT NULL AND r.revoked_at IS NULL)
          OR r.grace_until > <Dialect.Now()>)
     AND i.kind = 'agent' AND i.retired_at IS NULL
  ```

  A current token and one in its window are equally valid: the view answers `Valid()` for both, and `access.ClientUpdateFacts` does not change. The second column says which of the two the row is; it exists for the audit attribute, and nothing decides access by it. `access.RegTokenView` is in Foundation 3's frozen Interfaces block: carrying that fact on the view is a `change` post that `agentmesh` makes, and returning it beside the view needs none. A token past its deadline, one whose window was ended, an unknown one and a retired agent's all return the zero view, in one statement of the same shape (identity-21). The lookup does not read the setting: a replica configured with 0 honors a window that another replica wrote.
- `RotateCredential` gains the window as an argument and returns, with its result, which token authorized the update. In order, under the identity row lock: (1) it looks the presented token up again (`rotate.go:37`); current or in its window passes, anything else is `ErrTokenInvalid`, and this lookup is the one that reports which of the two it was; (2) it reads the one valid credential and refuses a changed method, as today; (3) `RevokeCredentials`, which now also ends every window of the agent; (4) it stores the new credential and issues the new current token, as today; (5) when the window argument is above zero, it opens the presented token's window:

  ```sql
  UPDATE reg_tokens SET grace_until = <Dialect.NowPlusMillis(:1)>
   WHERE token_hash = :2 AND identity_id = :3
  ```

  Exactly one row must change; anything else is an internal error and the transaction rolls back. The deadline is an absolute time written from the database clock, as `tokens.Insert` writes `expires_at`.
- `EndRegTokenGrace` (the design's working name) holds one statement:

  ```sql
  UPDATE reg_tokens SET grace_until = NULL
   WHERE identity_id = :1 AND grace_until IS NOT NULL
  ```

  It takes no window argument: nothing that ends a window consults the setting. It has two callers. `RevokeCredentials` calls it with its other revocations, so `ResetCredential` (`ops.go:241`), registration with a reset token (`register.go:131`), `RotateCredential` (`rotate.go:84`) and, when Joint 2 lands, `Retire` end the window without changing. `IssueToken` calls it in its existing transaction (`internal/handlers/identity/token.go:112-129`), after the identity row lock (`:113`) and after the credential check under that lock (`:120-123`), before `Tokens.Insert` (`:127`): when that credential's kind is `client_secret_basic`, never for `private_key_jwt`, and whatever this replica's setting is, 0 included. No new transaction, no read before it. Every refusal returns before it, and on success it runs for every secret client, with or without an open window, so the number of statements does not depend on one (identity-21). `revokeToken` does not touch `reg_tokens`.
- **The writers' lock rule**, written as a comment on every store function that writes `reg_tokens`: a transaction that inserts, updates or deletes a `reg_tokens` row first takes the `identities` row lock of the agent the row belongs to, and touches `reg_tokens` only after it. It binds the writers that exist and every later one: Joint 2's `Retire`, and any purge of the table. The reason is Oracle: an `UPDATE` or `DELETE` that meets a row another transaction has changed waits there with no limit, and the identity row lock is the one bounded wait (`store.LockWait`).
- `updateClient` keeps its shape (`client.go`: the lookup outside the transaction at `:46`, the decision at `:63`, one transaction at `:139-150`). It passes the setting's duration (Task A.15) to `RotateCredential`. The client's rule goes into the handler comments: a client keeps the registration access token it sent until the new credential has worked once, and repeats the update with that token when the update fails, is not answered, or returns a credential that is then refused.
- **The audit attribute (ADR 0005 Decision 47).** The `update_client` audit line (log-05) gains one attribute saying whether the update was authorized by the current token or by one in its window. Its value is the one `RotateCredential` returned, from the lookup under the identity row lock, and never the handler's lookup before the lock (`client.go:46`). It is on every line written after `RotateCredential` returned without an error: outcome `ok`, and the line of a commit whose outcome is unknown. On every other line it is absent.
- **One 503 mapping (ADR 0005 Decision 46).** An error that is `store.ErrCommitUnknown` answers 503 `temporarily_unavailable` on the OAuth endpoints, whatever its class. The rule goes into the shared mapping, and `oauthStoreError` (`oauth_resp.go:49-63`) and `oauth.StoreError` (`errors.go:95-112`) become one helper, so it holds for `issueToken`, `registerClient`, `updateClient` and `revokeToken`. When the helper answers 503 for an unknown commit outcome it writes one log line at error level with the request id, the operation and `error_class`: the class's name, as the two existing lines log it (`token.go:96`, `client.go:234`), and never the driver's text. The body stays `temporarily_unavailable`.
- **The marker of an unknown commit outcome.** The `update_client` audit line of an update whose commit outcome is unknown keeps its outcome, `temporarily_unavailable` (the code answered; ADR 0005 Decision 34), and gains one attribute that marks the commit's outcome as unknown. It also carries the attribute of Decision 47. The step that turns the transaction's error into the audit outcome and attributes is shaped so that it can be called without a store. Of the four OAuth operations only `updateClient` writes an audit line on a failure.

Two builder's notes from the `oracle-db-admin` review of the design:

- That `EndRegTokenGrace`'s statement selects through `regt_grace_ix` and visits no table row when no window is open is the expected plan: a likelihood, not a guarantee. No test asserts a query plan.
- The lookup's `CASE` column is a `NUMBER` on Oracle. Scan it into an `int64`, not into a `bool`.

**Tests**
- Every new or changed test in this task follows the rule of PR #135: a failure message never prints a response body, a token, a secret or a registration access token; it prints the status, a named boolean and safe headers.

Global Constraints say a later task never edits another task's test function. This task is the exception the design makes: ADR 0005 Decision 45 has it invert five tests of Task A.8, and the design extends three more by name (`TestCredentials_RevokeCredentials`, `TestRule_identity_52_Reset`, `TestRule_log_05_UpdateClient`). The PR lists each edited function.

**The clock in tests** (`oracle-db-admin` review of the design, notes 5 and 6). A deadline is tested by moving `grace_until` with SQL, never by sleeping, and always with the database clock expression: `SET grace_until = <Dialect.NowPlusMillis(:1)>` with a negative bound value puts it into the past, the same expression and bind type as step 5 uses. No test binds a Go time into `grace_until`, and no test compares the column with a deadline computed in Go. What a test asserts about a deadline it asserts in SQL against the database clock, or by comparing two values read from the column. No assertion is exact: the upper bound on a fresh deadline is the clock plus the window plus one second.

Store (`internal/store/identities/grace_store_test.go`; both engines, in the done gate):
- `TestRule_identity_72_Window`: after `RotateCredential` with a window, the presented token and the new token both look up valid, and the stored deadline is later than the database clock and within the bound above; with the window argument 0 the presented token is invalid; with `grace_until` moved into the past it is invalid; with it NULL it is invalid.
- `TestRule_identity_72_RepeatRestarts`: a second `RotateCredential` with the same token succeeds under the lock; the first one's credential is revoked and its token is invalid; the presented token's `grace_until` is not earlier than the value read before; the agent has one valid credential, one current token and one row with `grace_until` set.
- `TestRule_identity_72_CurrentTokenEndsWindow`: an update with the new token leaves the first token invalid and the second in its window.
- `TestRule_identity_72_WhichToken`: `RotateCredential` reports "current" for an update with the current token and "in its window" for a repeat (the source of the audit attribute).
- `TestEndRegTokenGrace`: ends the window; a second call changes nothing; another agent's window is untouched.
- `TestRule_identity_72_SettingZeroStillEnds`: the store half of "a replica set to 0 still ends a window another replica wrote". A window is written by `RotateCredential` with a window. Then, each from that state: `RotateCredential` with the same token and the window argument 0 succeeds, and afterwards no row of the agent has `grace_until` set and the token is invalid; `EndRegTokenGrace` ends it; `RevokeCredentials` ends it. The last two take no window argument at all, which is the point.
- `TestGraceStore_TwoUpdatesOneToken` (two transactions at once): two transactions each take `LockLive` and call `RotateCredential` with one token. With a window: the waiter succeeds after the holder commits and reports "in its window"; afterwards the agent has one valid credential, one current token and exactly one row with `grace_until` set, and the holder's new token is invalid. With the window argument 0: the waiter gets `ErrTokenInvalid`.
- `TestGraceStore_EndRacesRepeat` (two transactions at once): one transaction is the token request's sequence (`LockLive`, the credential check, `EndRegTokenGrace`), the other a repeat (`LockLive`, `RotateCredential` with the token in its window), in both orders. Token request first: the repeat gets `ErrTokenInvalid` and the credential is unchanged. Repeat first: the token request's credential check fails, `EndRegTokenGrace` is not called, and the repeat's window stays open.
- The two tests above put the races into the store suite so that they run on Oracle in the done gate (`oracle-db-admin` review of the design, note 10; `make check` selects Oracle for the store suites only, `Makefile:115-117`). Each uses a second pool (`env.SecondPool`) and `env.WaitForLockWaiter`, as `TestSharedSettings_Record_WaitsForUncommittedInsert` does: one transaction holds the identity row lock, the other is seen waiting for it, then the holder commits.
- `TestCredentials_RevokeCredentials` (`credentials_store_test.go:475`, extended): afterwards neither the current token nor the one in its window is valid; a second call changes nothing.
- `TestRotateCredential_WindowEndedBeforeLock`: a token whose window is ended between the handler's lookup and the lock is `ErrTokenInvalid`.
- `TestRule_identity_72_RetiredAgent`: a token in its window of a retired agent looks up as the zero view.
- `TestRule_identity_67_OneValidRegToken` (`credentials_store_test.go:275`) stands: `IssueRegToken` opens no window.

API (`internal/apitest/identity/grace_api_test.go`):
- `TestRule_identity_72_RepeatAfterLostResponse`, for each auth method: update, ignore the answer, repeat with the same token: 200 with a different token (and secret); the first answer's secret and token are refused; the second's work.
- `TestRule_identity_72_FirstTokenEndsWindow`: a secret client updates, gets a server token with the new secret, and its old registration access token is then 401; a key client updates, gets a server token with the new key, and its old registration access token still succeeds.
- `TestRule_identity_72_Deadline`: with `grace_until` moved into the past by the database clock expression, the old token is 401.
- `TestRule_identity_72_WindowOff`: with the setting at 0, the old token is 401 right after the update, and of two concurrent updates with one token exactly one answers 200.
- `TestRule_identity_72_SettingZeroHonorsAndEnds`: the API half of "a replica set to 0 still ends a window another replica wrote". `StartRealPair` gives both instances one configuration (`internal/apitest/real.go:108-121`), so the other replica's write is made in SQL: on a server with the setting at 0, the test opens a window on the agent's superseded token with the database clock expression. Then, each from that state: a repeat with that token answers 200 and leaves no window; a token request with the secret ends it and the token is then 401; `resetCredential` ends it.
- `TestRule_identity_72_ResetEndsWindow`: after `resetCredential`, and again after registration with the reset token, the token that was in its window is 401; `TestRule_identity_52_Reset` (`reset_api_test.go:62`) gains the same assertion.
- `TestRule_log_05_UpdateClient` (`client_api_test.go:822`) keeps its assertions and gains these: the audit attribute says "current" on an ordinary update and "in its window" on a repeat, and is absent on a refused update's line.

Two replicas (`StartRealPair`; the design names no file for them; "both orders" means `hook.Pause` holds one side at its `before_lock` point while the other commits, then the reverse). These are the two-replica tests that need no retirement:
- `TestGrace_TwoUpdatesOneToken`: both orders through `identity.update_client.before_lock`, then 20 unsynchronized rounds: both answer 200; the later commit's secret gets a server token and the earlier one's is refused; one valid credential, one current token, at most one row with `grace_until` set. In the forced orders, the audit line of the update that committed second says "in its window", though its lookup before the lock saw the current token: the test that the attribute comes from the lookup under the lock.
- `TestGrace_RepeatRacesTokenIssue`: both orders through `identity.token.before_lock` and `identity.update_client.before_lock`: exactly one of the two succeeds; when the token request loses it leaves the window open; when the repeat loses the credential is unchanged.
- `TestGrace_ResetRacesRepeat`: both orders through `identity.reset.before_lock` and `identity.update_client.before_lock`: afterwards the agent has no valid credential and no valid registration access token. With issue #125 item 3 (rotation against reset).
- `TestGrace_EndsOnEveryReplica`: a window ended on replica A (by a token request, and by an update with the current token) is refused on replica B at the next request.
- `TestRule_identity_57_Revocations` (Joint 2's) and `TestRetire_RacesUpdateClient` and `TestRule_identity_57_RevokedOnEveryReplica` (Joint 3's) each gain a token in its window: afterwards it is not valid. Each case is written by whichever merges second, the joint task or this one. Neither joint task waits for this one (ADR 0005 Decision 45).

Unit:
- The 503: a unit test of the one mapping with `store.ErrCommitUnknown` wrapping a cause of class `Other`, for both former helpers' callers. The same test captures the log: one line at error level with `error_class`, and the cause's own text, which the test makes recognizable, appears nowhere in it.
- The audit marker: a unit test of the step that turns the transaction's error into the audit outcome and attributes. For an unknown commit outcome the line has outcome `temporarily_unavailable`, the marker and the Decision 47 attribute; for a store that was down it has the same outcome and neither.
- No seam forces a commit failure through the API at `61a243c` (`internal/store/hook` has none), so there is no API test of the 503 or of the marker; the builder says so in the PR.

The five Task A.8 tests that invert (at `61a243c`). Each keeps its Task A.8 assertions under the setting 0 and gains the new ones under the default:
1. `TestRule_identity_25_Rotate` (`internal/apitest/identity/client_api_test.go:194`): "old reg token = 401" right after the rotation becomes 200, a repeat. The test must then use the repeat's secret, or get a server token with the new secret first, after which the old token is 401 again.
2. `TestRule_identity_67_RotationReplacesRegToken` (`:335`): "First reg token no longer works" becomes: it works again and revokes the first rotation's token.
3. `TestUpdateClient_FailuresAreAlike` (`:384`): its "revoked token" case is made by rotating once, which now leaves the token valid. It is made instead by ending the window (a token request with the new secret), and the test gains a case for a token past its deadline; all cases still answer the same bytes.
4. `TestUpdateClient_ConcurrentRotations` (`:470`): both halves. Forced order: replica A after the release answers 200, not 401, and replica B's secret no longer gets a token. The 20 rounds: two 200s, not one 200 and one 401. It becomes `TestGrace_TwoUpdatesOneToken`.
5. `TestRotateCredential_SecretAndKeys` (`internal/store/identities/rotate_store_test.go:37`): "old reg token after rotate ... want invalid" (`:148`) and "stale reg token ... want ErrTokenInvalid" (`:155-164`) hold only with the window argument 0.

Checked by the design and unaffected: `TestUpdateClient_TokenOfAnotherIdentity`, `TestUpdateClient_NonJSONRefused`, `TestUpdateClient_FailedAttemptsRateLimited` and `TestOAuth_SecretsNeverLogged`. None presents a token after an update it authorized, and no other test of the file sends a client update.

- [ ] **Step 1:** Write the store tests; extend `TestCredentials_RevokeCredentials` and invert `TestRotateCredential_SecretAndKeys`; `make store-test-identity`. Expected: failures.
- [ ] **Step 2:** Implement `LookupRegToken`'s new condition and column, `EndRegTokenGrace`, its call in `RevokeCredentials`, and `RotateCredential`'s argument, step 5 and result; write the lock rule on each function that writes `reg_tokens`. Run the same; expected: pass on both engines.
- [ ] **Step 3:** Write the API tests, the two-replica tests and the two unit tests; invert the four API tests of the five; extend `TestRule_identity_52_Reset` and `TestRule_log_05_UpdateClient`. Run `make api-test API_PKGS=./internal/apitest/identity/...` and the unit packages. Expected: failures.
- [ ] **Step 4:** Implement the handler half: the window passed from `kit.Settings`, the audit attribute, the marker, `EndRegTokenGrace` in `IssueToken`, the one 503 mapping with its log line, the client's rule in the handler comments. Run the same; expected: pass.
- [ ] **Step 5: The Oracle run, once and explicitly** (lock `test-adb`): `make api-test AGENTMESH_API_ENGINE=oracle API_PKGS=./internal/apitest/identity/...`. The done gate runs the API suite on Postgres only (`Makefile:115-117`, `:157`), and the two-replica races are API tests. The PR reports the SHA, the counts and the failed test names.
- [ ] **Step 6: The neighbors.** If Task C.9 is already written, check that its `updateClient` cases present no token after an update that token authorized. If Joint 2 or Joint 3 has merged, write its cases with a token in its window (above).
- [ ] **Step 7:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(identity): the registration access token's window after a client update`. Its body gives the Oracle run's result, says that no API test covers the 503 or the marker and why, lists the edited test functions of Task A.8, and closes #123 and #98 item 2.

**State (second run, overlap, leftovers):** The same update again inside the window: a new credential and token, the earlier ones revoked, the window restarted, any number of times (`TestRule_identity_72_RepeatRestarts`). The same update after the deadline or after an event that ended the window: 401 `invalid_client`, nothing changes. `EndRegTokenGrace` and `RevokeCredentials` again: no row matches, nothing changes. Overlapping runs are ordered by the identity row lock: two updates with one token both succeed with the window on and exactly one with it off; a repeat against a token request, a reset or a retirement is decided in either order as the tests above assert. A transaction that rolled back leaves nothing: the window is opened in the same transaction as the revocations, so there is no state in which the old token is revoked without its window. A commit of unknown outcome that landed is the case the window covers. A window whose deadline has passed stays in its row until the agent's next update, token request, reset or retirement clears it; it is inert, because every reader compares it with the clock, and no maintenance pass exists in this slice. `reg_tokens` grows by one row per rotation and per registration with a reset token; a purge written later follows the writers' lock rule and skips every row whose `grace_until` is later than the database clock.

---

## Stream B: channels, messages, sessions, receive and watch (`agentmesh-codex`)

Stream B owns `internal/store/channels`, `internal/store/messages`, `internal/store/delivery`, `internal/handlers/chat`, `internal/handlers/delivery`, `internal/wire/chat.go`, `internal/wire/delivery.go`, `internal/apitest/chat` and `internal/apitest/delivery`. Peer reviews of Stream B tasks are by `agentmesh-agy` unless a task says otherwise. Store tests run with `make store-test-chat` or `make store-test-delivery`; API tests with `make api-test API_PKGS=./internal/apitest/chat/...` or `.../delivery/...`, and once with `AGENTMESH_API_ENGINE=oracle` before the PR.

Decisions that hold across the stream:

- A session's id in the API is the decimal form of `sessions.id`. A value that does not parse names no session (`not_found`).
- A batch token is `<session id>.<batch number>` in decimal. It is not a credential: the session's own-identity check authenticates.
- A resume token is `credential.ResumeToken` (`amres_` and 256 random bits), stored as its hash.
- A message's size, for the 1 MiB bound of delivery-22, is `messages.size_bytes`: the bytes of its content, subject and metadata keys and values, stored by `Append`. So 16 messages of 65536 content bytes with no subject and no metadata fill a batch exactly, and one more byte anywhere makes it 15.
- `receive` joins `delivery.Implemented` in Task B.8, and only after Tasks B.11 and B.12 have merged (ADR 0005 Decisions 48 and 49), not in Task B.7: no client can ask for a batch before a pending batch is rebuilt for current access.
- Tests that must change a channel's ACL (no operation of the slice does) use `channels.SetACLForTest`, in a file built only with the `store` or `apitest` tag.

### Task B.1: Channels and ACLs (store)

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5.

**Proves:** channel-01, channel-10, channel-15, access-02 (`humans` is stored and matches nobody), access-03 (permissions from stored entries), access-13 (the list filter in SQL), access-17, access-18, access-20 (the scoped-agent clause), access-22 (an inbox outside the caller's scope is not listed), access-25, access-31, access-32, access-34 (a channel in a scope that is not open), access-35, glossary-04, glossary-12.

**Files:**
- Modify: `internal/store/channels/store.go`; create `internal/store/channels/list.go`, `internal/store/channels/general.go`, `internal/store/channels/acl_test_hook.go` (`//go:build store || apitest`)
- Modify: `internal/store/fixture/fixture.go` (the body of `NewChannel`; agreed with `agentmesh`), `internal/wire/chat.go`
- Test: `internal/store/channels/channels_store_test.go`

**Interfaces (Produces):**

```go
type Channel struct {
	View      access.ChannelView
	CreatorID *int64
	CreatedAt time.Time
}
var ErrNameTaken, ErrBadName, ErrScopeName, ErrScopeNotOpen, ErrACL error
func (s *Store) CreateChannel(ctx context.Context, tx *sql.Tx, c ports.NewChannel) (int64, error) // ports.ChannelCreator; kind chat
func (s *Store) LiveName(ctx context.Context, q dialect.Queryer, id int64) (string, error)        // ports.ChannelCreator
func (s *Store) HasFirstComponent(ctx context.Context, q dialect.Queryer, first string) (bool, error) // ports.ChannelCreator
func (s *Store) Get(ctx context.Context, q dialect.Queryer, id int64) (Channel, error)            // ports.ErrNotFound for a missing or hidden channel
func (s *Store) ACL(ctx context.Context, q dialect.Queryer, channelID int64) ([]access.Entry, error) // stored entries; none for an inbox
// LockLive locks the channels row and returns it; a hidden channel is ports.ErrNotFound.
func (s *Store) LockLive(ctx context.Context, tx *sql.Tx, id int64) (Channel, error)
// Hide sets deleted_at and clears live_name. Used by Joint 1.
func (s *Store) Hide(ctx context.Context, tx *sql.Tx, id int64) error
type ListFilter struct {
	Caller     access.Principal
	Settings   access.Settings
	Kind       *access.ChannelKind
	ScopeID    *int64
	Subscribed *bool
	After      *cursor.Position
	Limit      int
}
type Listed struct {
	View       access.ChannelView
	Subscribed bool
}
func (s *Store) List(ctx context.Context, q dialect.Queryer, f ListFilter) (items []Listed, more bool, err error)
// EnsureGeneral creates general once, in one transaction with its marker row. It is the only writer of markers.
func (s *Store) EnsureGeneral(ctx context.Context) (created bool, err error)
```

- `CreateChannel` checks, in order: the name's form (glossary-04) and that its first component is not `dm` (channel-05), both `ErrBadName`; the scope rule (access-31, access-32, access-35: a name whose first component is a scope's name belongs to that scope and to no other; `ErrScopeName`); the scope's state (`ErrScopeNotOpen`); at most 100 entries and no entry for a retired or missing identity (`ErrACL`). An entry that names a scoped agent on a channel outside that agent's scope is accepted and stored, and has no effect, because the scope gate runs first (access-20). The caller holds the row locks of the identities the ACL names (Task B.2 takes them), so the retired test cannot be passed by a retirement that commits a moment later. It writes the channel with `live_name`, then the ACL: with `DefaultACL`, `everyone` with `read` and `write`, `admins` with `admin`, and the creator, when there is one, with `read`, `write` and `admin`. A unique violation on `live_name` is `ErrNameTaken`, returned for the caller to roll back.
- `List` orders by `live_name` bytes then `id` (the unique index: a listed row is live, and the CHECK makes its `live_name` equal its `name`), fetches `Limit + 1`, and applies access-01's steps in SQL, in their order. The scope gate comes first: a scoped caller is offered only the channels of its own scope, inboxes included. access-22 opens `send` alone, so an administrator's inbox is not listed to a scoped agent that may send to it. Then visibility: an administrator sees every live channel left; otherwise a stored entry must apply (the caller's id, `everyone`, `admins` when an administrator), and an inbox is visible to its owner and to whoever may see the owner (access-30 as SQL) while `Settings.Inboxes` is true. `subscribed` is `CASE WHEN EXISTS` over `subscriptions`.
- `EnsureGeneral` inserts the marker `general` first; a unique violation means another replica did it: the transaction is rolled back and the call returns false with no error.

**Tests** (store tag, both engines)
- `TestRule_channel_10_NameTaken`: a second live channel of one name is `ErrNameTaken`, from one pool and from two with the first held by `hook.Pause` after its insert; after the loser's rollback its connection creates a channel of another name (the Postgres half fails if the transaction went on); after `Hide` the name is free.
- `TestRule_glossary_04_ChannelNames`: five components, an empty component, 257 bytes and an uppercase letter are `ErrBadName`; `dm/x` is `ErrBadName`.
- `TestRule_access_17_DefaultACL`, `TestRule_access_17_ExplicitAndEmptyACL` (an empty ACL stores no row), `TestRule_access_18_CreatorConfersNothing` (a creator absent from an explicit ACL holds nothing).
- `TestRule_access_25_EntryBound`: 100 entries succeed; 101 are `ErrACL`.
- `TestRule_access_31_ScopeOwnsNames`, `TestRule_access_32_ScopedCreator`, `TestRule_access_35_OutsideEveryScope`, `TestRule_access_34_ChannelInClosedScope` (state set by a direct UPDATE).
- `TestRule_access_20_ScopedAgentOutsideScope`: an entry that names a scoped agent on a channel outside its scope is stored (the `acl_identities` row exists) and gives that agent nothing: `ChannelFacts` for it is `not_found` (access-01 step 2). The same entry on a channel inside its scope takes effect. An entry for a retired identity, or for an id with no row, is `ErrACL`.
- `TestRule_access_22_InboxNotListed`: a scoped agent's `List` holds its own inbox and no inbox outside its scope, an administrator's included.
- `TestChannels_PortReads`: `LiveName` of a live channel, and `ports.ErrNotFound` for a hidden and for a missing one; `HasFirstComponent` is true for `ops/a` given `ops`, false given `op`, and false once the channel is hidden.
- `TestRule_access_02_HumansStored`: an entry for `humans` is stored and `access.Effective` gives an agent nothing from it.
- `TestRule_access_03_StoredEntriesUnion`: `ACL` feeds `access.Effective` to the union the rule states.
- `TestRule_access_13_ListVisibility`: a walk with `limit=1` returns exactly the visible channels, with no empty page before the last, for an administrator, an ordinary agent, a scoped agent and an inbox owner.
- `TestRule_glossary_12_ChannelOrder`: `a-b`, `a.b`, `a/b`, `a_b`, `ab` list in byte order.
- `TestRule_channel_15_FirstStartRace`: with the marker and `general` removed by the owner connection, two pools call `EnsureGeneral`, the first held by `hook.Pause` after its marker insert: one returns true, one channel named `general` exists, with the default ACL, no creator and no scope.
- `TestRule_channel_15_NotRecreated`: with the marker present and `general` hidden, `EnsureGeneral` returns false and creates nothing.
- `TestRule_channel_01_KindFixed`: `CreateChannel` writes kind `chat`; no function of the package updates `kind`.

- [ ] **Step 1:** Write the tests; `make store-test-chat`. Expected: failures.
- [ ] **Step 2:** Implement the store, `SetACLForTest`, the fixture body.
- [ ] **Step 3:** Run; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(channels): channels, ACLs and the general channel`. Post the merge to `agentmesh-agy`: Task A.12 waits for `ports.ChannelCreator`.

### Task B.2: `createChannel`, `getChannel`, `listChannels` and the channel start steps

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.1.

**Proves:** channel-18, channel-06 (hidden while disabled; the backfill), channel-19, access-16, access-20 (naming an identity the caller may not see), access-13 (through the API), api-04 (`acl: []` is kept).

**Files:**
- Create: `internal/handlers/chat/channels.go`, `internal/handlers/chat/common.go` (the one channel load: `Get`, `ACL`, the subscription flag and `ChannelFacts`; Task B.4 uses it and adds no second copy), `internal/store/delivery/backfill.go`
- Modify: `internal/handlers/chat/handlers.go` (`Implemented`; `Unsupported` rows 1 to 4 and 19), `internal/wire/chat.go` (`generalSteps`), `internal/wire/delivery.go` (`backfillSteps`)
- Test: `internal/apitest/chat/channels_api_test.go`, `internal/store/delivery/backfill_store_test.go`

**Interfaces (Produces):**

```go
// internal/store/delivery
// BackfillInboxes creates the missing inbox and subscription of every live identity other than server,
// under the bootstrap lock row, one identity per transaction after the lock. It does nothing when inboxes are disabled.
func (s *Store) BackfillInboxes(ctx context.Context) (created int, err error)

// internal/handlers/chat
// channelBody builds the Channel response for the caller now, or the receipt {id} when the caller may not
// see the channel or it is hidden. A fresh create and a replay both use it (api-51).
func (h Handlers) channelBody(ctx context.Context, p access.Principal, id int64) (any, error)
```

- `createChannel`: `Decide("create_channel", CreationFacts)`; `kit.Session`; each ACL entry naming an identity is looked up with `idrow.View` and checked with `access.CanSeeIdentity` (`not_found` naming the entry otherwise; this is access-20's refusal, and it is apart from the scoped-agent entry that `CreateChannel` accepts); then `kit.Deps.Idem.Run` with an `authorize` that repeats the decision and the session check, and a `do` that calls `kit.LockCaller(p, aclIDs...)` (the caller's row and the row of every identity the ACL names, one statement per row in ascending id), decides again and calls `CreateChannel`. `ErrNameTaken` and `ErrScopeNotOpen` are `conflict`, returned as `IdemResult.Problem`; `ErrBadName`, `ErrScopeName` and `ErrACL` are `validation` naming the member.
- `getChannel`: `Get`, `ACL`, the subscription flag, then `Decide("get_channel", ChannelFacts)`; `not_found` for anything not visible.
- `listChannels`: `Decide`, the cursor, `List`.

**Tests**
- `TestRule_channel_18_ListAndGet`: the members of each; the three filters; `get` of a channel the caller cannot see, of a hidden one, and of an id with no row all answer the same `not_found`.
- `TestRule_access_16_CreationSetting`: with `channel_creation: admins` an ordinary agent is `forbidden` and an administrator creates.
- `TestRule_access_17_API`: no `acl` member gives the default; `acl: []` gives none, and the body shows `acl`-dependent visibility: the creator then gets `not_found` on `get` unless it is an administrator.
- `TestRule_access_20_EntryVisibility`: a scoped agent naming an agent of another scope gets `not_found`. An unscoped creator naming a scoped agent on a channel outside that agent's scope gets 201, and that agent is then `not_found` on the channel (access-01 step 2).
- `TestCreateChannel_ACLIdentityRetiresMeanwhile`: with `hook.Pause` at `chat.create_channel.before_lock`, an identity the ACL names is retired by a direct UPDATE: the request is `validation` naming the entry, and no channel and no ACL row exist.
- `TestRule_channel_06_InboxesDisabled`: with `inboxes: disabled`, no inbox appears in `listChannels`, and `getChannel` of a stored inbox is `not_found`.
- `TestRule_channel_06_BackfillAtStart` (store, both engines, and one apitest): identities created with inboxes disabled each gain an inbox and a subscription at a start with inboxes enabled; a retired identity and `server` gain none; a second call creates none; two pools calling at once create each inbox once.
- `TestRule_channel_19_InboxScopeInList`: a scoped agent's inbox lists under the agent's scope.
- `TestRule_channel_15_GeneralExists` (apitest): after `StartReal`, `general` is listed with no creator and no scope.
- `TestCreateChannel_AfterActorRetired`: `hook.Pause` at `chat.create_channel.before_lock`, then a direct UPDATE of `retired_at`: `unauthenticated`, and no channel.

- [ ] **Step 1:** Write the tests; run the store and API suites. Expected: failures.
- [ ] **Step 2:** Implement the handlers, `BackfillInboxes`, the two start steps.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(chat): create, get and list channels`.

**State:** `EnsureGeneral` and `BackfillInboxes` run on every start; a second run and an overlapping run change nothing (the tests above); a start that failed between them leaves only committed, complete objects, and the next start finishes the rest.

### Task B.3: Messages (store)

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.1.

**Proves:** message-01, message-02, message-03, message-10, message-22, message-30, message-31, message-32, message-33, message-50, message-51, glossary-05, glossary-06.

**Files:**
- Create: `internal/store/messages/store.go`, `internal/store/messages/history.go`
- Modify: `internal/wire/chat.go`
- Test: `internal/store/messages/messages_store_test.go`

**Interfaces (Produces):**

```go
type Store struct{ /* db */ }
func NewStore(db *store.DB) *Store
type NewMessage struct {
	ChannelID  int64
	Sender     access.IdentityView
	Session    *access.SessionView // nil: no session and no display name (delivery-08)
	Subject    string
	Content    string
	Metadata   map[string]string
	ReplyTo    *int64
	SenderMayRead bool // message-30's read test, decided by the caller with access.MayRead
}
type Appended struct {
	Seq        int64
	CreatedAt  time.Time
	ThreadRoot int64
}
var ErrReplyTarget, ErrBadMessage, ErrChannelGone error
// Append writes one chat message. The caller holds the sender's identity row lock. Append then locks the
// channel's live row (channels.LockLive; hidden or missing is ErrChannelGone) and takes the commit-order
// counter last (counters.NextSeq); after it come the message insert and its metadata statement, nothing else.
func (s *Store) Append(ctx context.Context, tx *sql.Tx, m NewMessage) (Appended, error)
type Message struct {
	Seq, ChannelID, SenderID int64
	SenderName               string
	SenderKind               access.Kind
	SessionID                *int64
	DisplayName              string
	CreatedAt                time.Time
	Type, Subject, Content   string
	Metadata                 map[string]string
	ReplyTo                  *int64
	ThreadRoot               int64
	Redacted                 bool
	SizeBytes                int
}
type HistoryQuery struct {
	ChannelID     int64
	Before, After *int64 // not both
	Limit         int    // 1 to 200
	ThreadRoot    *int64
	SenderID      *int64
	Since, Until  *time.Time
}
type HistoryPage struct {
	Items              []Message
	HasOlder, HasNewer *bool
	LowestRetained     *int64
}
func (s *Store) History(ctx context.Context, q dialect.Queryer, h HistoryQuery) (HistoryPage, error)
// BySeqs returns the listed messages that still exist on live channels, in seq order. keep is required (nil is
// ErrBadQuery) and is applied to each row's channel before the row is returned.
func (s *Store) BySeqs(ctx context.Context, q dialect.Queryer, seqs []int64, keep func(channelID int64) bool) ([]Message, error)
```

- `Append` checks before it takes the counter: `store.CheckText` on the content (`ErrBadMessage`); the subject, the session display name and the metadata keys and values are lines (glossary-02: control and bidi characters are `ErrBadMessage`) within their bounds; a `ReplyTo` target that exists, is on the same channel and is readable by the sender (`SenderMayRead`) or was sent by it (`ErrReplyTarget` otherwise). `thread_root` is the target's, or the new seq. An entry with an empty value is not stored. The type is always `chat`. It computes `size_bytes` from the content, the subject and the stored metadata keys and values, and binds the content through `Dialect.Text`.
- **The channel lock** (database review): on Postgres the insert's foreign-key check takes a key-share lock on the channel row, which waits behind a hide or rename that holds it; taken after the counter that would stall every send, and against a rename it deadlocks. So `Append` locks the channel before the counter on every send, for every channel kind, and the global lock order gains "channels, then counters" for messages as it already has it elsewhere.
- Reads: a redacted row's subject and content are not selected (`CASE WHEN redacted`); `LowestRetained` is one row ordered by seq, not `MIN`; the `IN` lists of `BySeqs` and of the metadata read are padded to 8, 16, 32 and so on up to 512 by repeating the last value, so Oracle sees few statement texts.
- Every read joins `channels` with `deleted_at IS NULL`, so a hidden channel's messages leave every API at once.

**Tests** (store tag, both engines)
- `TestRule_message_01_CommitOrder`: four writers on two pools append 50 messages each with random pauses before commit, while a reader lists visible seqs every few milliseconds: no read ever shows a seq N while a seq below N appears only in a later read.
- `TestRule_message_02_SeqOrder`, `TestRule_message_50_History`: newest first with `has_older` and no `has_newer`; with `After`, ascending with `has_newer`; `Before` and `After` together are an error; the four filters; `Limit + 1` decides the flags.
- `TestRule_message_51_LowestRetained`: the channel's lowest seq, absent on an empty channel.
- `TestRule_message_30_ReplyTarget`: another channel's message, a missing seq, and a message the sender can neither read nor sent are `ErrReplyTarget`; the sender's own message is accepted without `read`.
- `TestRule_message_31_ThreadRoot` (a reply to a reply carries the first message's seq), `TestRule_message_33_ThreadFilter`, `TestRule_message_32_TargetGone` (the target row deleted by the owner connection: the reply keeps both values and the filter returns the replies without the root).
- `TestRule_message_22_Metadata`: 32 entries at the bounds round-trip unchanged; an empty value is not stored; `TestRule_glossary_06_EmptySubject`: an empty subject is stored as NULL.
- `TestRule_message_10_TypeChat`, `TestRule_message_03_NoUpdatePath` (an AST check: no SQL of the package updates `messages`).
- `TestRule_glossary_05_TextContent`: line breaks, tabs and the characters glossary-02 lists are stored unchanged; a NUL is `ErrBadMessage`.
- `TestMessages_SizeBytes`: content of 10 bytes, a 3-byte subject and metadata `a`=`bc` store 16; a 3-byte character counts 3; an entry with an empty value counts nothing.
- `TestMessages_64KiBBoundary`: 65536 bytes of multi-byte content round-trip; 65537 bytes are `ErrBadMessage` and the `commit_order` value is unchanged.
- `TestAppend_ChannelLockedBeforeCounter` (both engines): with an uncommitted `Hide` of the channel, an `Append` on it waits before the counter (an `Append` on another channel commits meanwhile) and is `ErrChannelGone` once the hide commits; `TestAppend_HiddenChannel`.
- `TestMessages_BySeqsKeep` (a nil `keep` is `ErrBadQuery`; `keep` is applied to every row), `TestMessages_PaddedLists` (no row repeats), `TestRule_glossary_02_LinesRefused` and the unit test `TestRule_glossary_02_Line`.
- `TestMessages_CounterTakenLast`: with one `Append` paused at `messages.append.before_counter`, a second `Append` on another pool commits.

- [ ] **Step 1:** Write the tests; `make store-test-chat`. Expected: failures.
- [ ] **Step 2:** Implement the store.
- [ ] **Step 3:** Run; expected: pass on both engines. On the ADB, measure and report in the PR the time of a `History` page of 200 messages of 65536 bytes and of `BySeqs` for 100 such messages (each large object can cost a round trip through go-ora). A time above 2 seconds is posted as a `change` before the task merges.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(messages): append and history`.

### Task B.4: `sendMessage` and `getHistory`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks B.2 (the chat handler package's shared channel load and its wiring) and B.3.

**Proves:** message-04, message-11, message-20, message-23, channel-02, channel-07 and access-22 (through the API), channel-14, access-10, access-11, access-14, glossary-09 (a message's `created_at`), api-30 (the write-bytes charge on the one content write).

**Files:**
- Create: `internal/handlers/chat/messages.go`
- Modify: `internal/handlers/chat/handlers.go` (`Unsupported` rows 5, 6, 11, 15, 16)
- Test: `internal/apitest/chat/messages_api_test.go`

**Interfaces:**
- Consumes: `messages.Append`, `messages.History`, `channels.Get`, `channels.ACL`, `channels.LockLive`, `access.ChannelFacts`, `access.MayRead`, `kit.Session`, `kit.LockCaller`, `kit.Deps.Idem`.
- Produces: `sendBody(ctx, p, res ports.IdemResult) (any, error)`, which builds the `SendResult` for the caller now: `seq`, `created_at`, and `thread_root` only under message-30's read test.

- `sendMessage`: the channel, its ACL and the subscription flag; `Decide("send_message", ChannelFacts)`; `kit.Session` (which renews the lease before the append); `Idem.Run` with a `do` of: `kit.LockCaller`; for an inbox, `channels.LockLive` on the channel (`not_found` when it was hidden meanwhile); `Decide` again; `Append`. `ErrReplyTarget` is `validation` naming `reply_to`. A lock timeout on the counter is a retryable `unavailable`.
- `getHistory`: `Decide("get_history", ChannelFacts)`, then `History`. `before` with `after` is `validation`.

**Tests**
- `TestRule_message_20_Send`: 201 with `seq` and `created_at`; `thread_root` equals `seq` for a message that is not a reply; content of 65536 bytes is accepted and 65537 is `validation`.
- `TestRule_message_04_ServerSetFields`: without `Agentmesh-Session`, history shows neither `session` nor `display_name`; `sender`, `sender_kind`, `created_at` and `seq` are the server's; a body carrying `sender` or `created_at` is `validation`. The stamped session and display name are proved by Task B.6's `TestRule_delivery_08_SendNamesSession`, once sessions exist.
- `TestRule_message_11_TypeRefused`: a body carrying `type` is `validation`.
- `TestRule_message_23_SubjectOptional`: no `subject` member is returned when none was sent.
- `TestRule_access_14_SendAndHistory`: on a visible channel, without `write` the send is `forbidden` naming `write`; without `read` the history is `forbidden` naming `read`; an unseen channel is `not_found` for both.
- `TestRule_access_10_ReadAndWrite`: `read` alone reads and cannot send; `write` alone sends and cannot read.
- `TestRule_access_11_AdminHoldsNothing`: an administrator outside the ACL gets `forbidden` on send and history and can `getChannel`.
- `TestRule_access_22_ScopedSendToInbox`, `TestRule_channel_07_InboxThroughAPI`: a scoped agent sends to the inbox of an administrator and of an agent in its scope, gets `not_found` for an agent of another scope, and gets `forbidden` naming `read` on the inbox's history; the owner reads it.
- `TestRule_channel_02_ChatHoldsMessages`, `TestRule_channel_14_HiddenChannelMessages` (after `channels.Hide` through the owner connection, history and `reply_to` to its messages answer `not_found`).
- `TestRule_glossary_09_MessageTimes`: `created_at` values of 50 messages are non-decreasing in seq order and have millisecond precision.
- `TestRule_api_30_SendCharged`: with `rate_write_bytes_per_minute` below two sends' bytes, the second is `rate_limited` and writes nothing.
- `TestSend_AfterSenderRetired`: `hook.Pause` at `chat.send.before_lock` and a direct UPDATE: `unauthenticated`, no message, and `commit_order` unchanged.
- `TestSend_CounterLockTimeout`: with the `commit_order` row held by the owner connection past `store.LockWait`, the send is 503 `unavailable` with `retryable` true, and a retry after the release succeeds.

- [ ] **Step 1:** Write the tests; run the API suite. Expected: failures.
- [ ] **Step 2:** Implement the two handlers.
- [ ] **Step 3:** Run (once on Oracle too); expected: pass. On the ADB, report the sends per second with one writer and with four: the commit-order row is held for at least three round trips per send, which is part 1's accepted design, and Close 1 records the figure in `docs/deployment.md`.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(chat): send and history`.

### Task B.5: Subscriptions, `subscribe` and `unsubscribe`

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.3.

**Proves:** delivery-11, delivery-13, channel-09 (the owner's unsubscribe), access-15 (`unsubscribe`).

**Files:**
- Create: `internal/store/delivery/subscriptions.go`, `internal/handlers/delivery/subscriptions.go`
- Modify: `internal/handlers/delivery/handlers.go`, `internal/wire/delivery.go`
- Test: `internal/store/delivery/subscriptions_store_test.go`, `internal/apitest/delivery/subscriptions_api_test.go`

**Interfaces (Produces):**

```go
type Subscription struct {
	ID, IdentityID, ChannelID int64
	CreatedAt                 time.Time
	StartSeq                  int64
	AckedSeq                  *int64
}
var ErrOwnInbox = errors.New("delivery: the owner cannot unsubscribe from its inbox")
// Subscribe requires the identity's row lock. It locks the channel row (channels.LockLive: a channel hidden
// meanwhile is ports.ErrNotFound), then checks for an existing row before it inserts. A new subscription
// starts at 0 (fromOldest) or at the committed commit-order value, and every open or resumable session of
// the identity gets its cursor there.
func (s *Store) Subscribe(ctx context.Context, tx *sql.Tx, identityID, channelID int64, fromOldest bool) (sub Subscription, created bool, err error)
// Unsubscribe requires the identity's row lock. It deletes the cursors of every session on the channel, then the row.
func (s *Store) Unsubscribe(ctx context.Context, tx *sql.Tx, identityID, channelID int64) (removed bool, err error)
func (s *Store) IsSubscribed(ctx context.Context, q dialect.Queryer, identityID, channelID int64) (bool, error)
```

- The committed value of `commit_order` is read without a lock: every seq at or below it is committed, because an appender holds the counter row until its commit.
- `subscribe`: `Decide("subscribe", ChannelFacts)`; `kit.Session`; `Idem.Run` with an `authorize` that repeats the decision and the session check, and a `do` of `kit.LockCaller`, the decision again, `Subscribe`.
- `unsubscribe`: `Decide("unsubscribe", ChannelFacts)`; `kit.Session` (the operation takes the header as every mutating operation does, delivery-08); `Idem.Run` with the same kind of `authorize`, and a `do` of `kit.LockCaller`, the decision again, then: the owner's own inbox is `conflict`, not retryable, returned as `IdemResult.Problem` so that it is stored and replayed (channel-09, api-52); otherwise `Unsubscribe`. The inbox test sits inside `do`, after the decision, so another identity naming that inbox is decided by access first.

**Tests**
- `TestRule_delivery_11_Subscribe` (store, both engines): `from: now` starts at the committed counter value; `oldest` at 0; a second subscribe returns the first row unchanged, `from` included.
- `TestRule_delivery_11_NeedsRead` (API): `forbidden` naming `read`.
- `TestRule_delivery_13_Unsubscribe` (store, both engines): cursors of two sessions (session rows inserted directly) are deleted with the row; a later `Subscribe` from oldest gets a new id and start 0; unsubscribing an unsubscribed visible channel returns false.
- `TestRule_access_15_Unsubscribe` (API): an unseen, unsubscribed channel is `not_found`; a channel that became invisible but is still subscribed can be unsubscribed.
- `TestRule_channel_09_OwnInbox` (API): `conflict` with `retryable` false; another identity naming that inbox is decided by access first.
- `TestSubscribe_ConcurrentSame` (store, both engines): two pools, the first held by `hook.Pause` after `LockLive` on the identity while the second is seen to wait, leave one row; both calls succeed and neither statement fails.
- `TestSubscribe_ChannelHiddenMeanwhile` (store, both engines): with the subscribe held at `delivery.subscribe.before_channel_lock`, the channel is hidden on another pool: `ports.ErrNotFound`, and no subscription and no cursor row exist.
- `TestUnsubscribe_AuthorizeAndProblem` (unit, with the `portstest` fakes of `Idempotency` and `SessionResolver`, since sessions and receipts land later): the `authorize` the handler passes to `Idem.Run` refuses when the fake session is lapsed and when the decision has changed; the own-inbox conflict comes back from `do` as an `IdemResult.Problem`, not from the handler before `Run`. The header through the API is Task C.9's `TestRule_delivery_08_HeaderOnNine`, and the replay Task C.6's.
- `TestUnsubscribe_AfterCallerRetired` (API, `hook.Pause` at `delivery.unsubscribe.before_lock`): `unauthenticated`, and the subscription row is gone only through the retirement.
- `TestSubscribe_AfterCallerRetired` (API, `hook.Pause` at `delivery.subscribe.before_lock`): `unauthenticated` and no row.

- [ ] **Step 1:** Write the tests; `make store-test-delivery`; the API suite. Expected: failures.
- [ ] **Step 2:** Implement the store functions and the two handlers.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(delivery): subscribe and unsubscribe`.

### Task B.6: Sessions: open, resume, close, touch and the session resolver

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Tasks B.4 (`TestRule_delivery_08_SendNamesSession` sends a message) and B.5.

**Proves:** delivery-01, delivery-02, delivery-03, delivery-04, delivery-05 (close), delivery-06, delivery-07, delivery-08, delivery-20, delivery-21, delivery-37, delivery-38, delivery-39, delivery-40, delivery-41, delivery-42, delivery-43, delivery-44, access-40.

**Files:**
- Create: `internal/store/delivery/sessions.go`, `internal/store/delivery/catchup.go`, `internal/handlers/delivery/sessions.go`
- Modify: `internal/store/delivery/store.go` (`Options` gains the lease, retention and catch-up settings), `internal/handlers/delivery/handlers.go` (`Unsupported` row 20), `internal/wire/delivery.go`, `internal/wire/cross.go` (the sessions line: `ports.NoSessions{}` becomes the delivery store; one line, agreed with `agentmesh`), `internal/store/fixture/fixture.go` (the body of `OpenSession`)
- Test: `internal/store/delivery/sessions_store_test.go`, `internal/store/delivery/catchup_store_test.go`, `internal/apitest/delivery/sessions_api_test.go`

**Interfaces (Produces):**

```go
func FormatSessionID(id int64) string
func ParseSessionID(s string) (int64, bool)
type OpenParams struct {
	Identity        access.IdentityView
	Hint            string
	ResumeToken     secret.String
	Backlog         string // "recent", "none", "all"
	CatchupMessages int    // 0: not given
}
type Opened struct {
	View           access.SessionView
	ResumeToken    secret.String
	LeaseExpiresAt time.Time
	Resumed        bool
}
// Open requires the identity's row lock. With a resume token of an open or resumable session of this
// identity it resumes; otherwise it opens a new session with its cursors.
func (s *Store) Open(ctx context.Context, tx *sql.Tx, p OpenParams) (Opened, error)
// Close ends the session: closed_at, its cursors and pending batch deleted, its watch generation and the
// watch counter bumped. A closed, lapsed or gone session of the identity changes nothing.
func (s *Store) Close(ctx context.Context, tx *sql.Tx, identityID, sessionID int64) (closed bool, err error)
func (s *Store) Touch(ctx context.Context, identityID, sessionID int64) (leaseExpiresAt time.Time, err error) // ports.ErrSessionNotFound, ports.ErrSessionLapsed
// SessionView reads without renewing: another identity's or an unknown id is ports.ErrSessionNotFound;
// otherwise the view with its state by the database clock.
func (s *Store) SessionView(ctx context.Context, q dialect.Queryer, identityID int64, sessionID string) (access.SessionView, error)
func (s *Store) ResolveSession(ctx context.Context, identityID int64, sessionID string) (access.SessionView, error) // ports.SessionResolver
```

- States by the database clock: live while `closed_at` is NULL and `lease_expires_at` plus `store.SessionGrace` is ahead; lapsed after that for `session_retention_hours`; gone afterward or once closed.
- Display names (delivery-02) are chosen under the identity's row lock from the names of the identity's open and resumable sessions.
- A new session's cursor on each subscribed channel is computed by `catchup.go`, from the subscription's `acked_seq` or `start_seq` (the start of delivery-21), the server's `catchup_max_age_hours`, and N, the lower of `catchup_max_messages` and the request's `catchup_messages` (delivery-43):
  - `backlog: recent` (the default): the latest of three starts (delivery-38): the start of delivery-21; just below the oldest message younger than the age bound; just below the N most recent messages. When the channel holds no message young enough, the age start is the channel's newest committed seq, so nothing is delivered from before the open.
  - `backlog: none`: the committed commit-order value read at the open, on every channel, whatever the acked mark (delivery-39).
  - `backlog: all`: the start of delivery-21 with no age limit, still limited to the N most recent (delivery-39, delivery-41).
  - In every mode, when the cursor ends above the start of delivery-21 and a message lies between the two, `gap_from_seq` records the first skipped seq; with no message between, no gap is recorded.
- `ResolveSession` renews by a conditional UPDATE in its own transaction and checks the row count; it never extends a closed or lapsed session. Every renewal (`ResolveSession`, `Touch`, `Receive`, a resume) sets the lease to the later of its stored value and the clock plus the lease, so a write during an armed watch never shortens what `ArmWatch` set; only `EndWatch` lowers a lease.
- Handlers: `openSession` decides, then one transaction with `kit.LockCaller` and `Open` (201 for a new session, 200 for a resume, `resumed` false when a presented token was ignored). `closeSession` and `touchSession` read `SessionView`, call `Decide` with `SessionFacts` before the lapsed test, then act; `closeSession` runs through `Idem.Run`.

**Tests** (store tag, both engines, unless marked)
- `TestRule_delivery_02_DisplayNames`: `name`, `name-2`, `name-3`; with a hint `name/hint`, `name/hint-2`; a closed session's name is free; a lapsed, resumable one's is not; two pools opening at once get distinct names.
- `TestRule_delivery_03_LeaseAndStates`: with `lease_expires_at` moved by the owner connection, 4 seconds past is live, 6 seconds past is lapsed, past the retention is gone.
- `TestRule_delivery_04_Resume`: the same id, display name, cursors and pending batch; a new token; the old token then opens a new session with `Resumed` false; another identity's token, a closed session's and a gone session's are ignored the same way.
- `TestRule_delivery_05_Close`: cursors and batch rows are gone; `subscriptions.acked_seq` stays; closing again returns false.
- `TestRule_delivery_07_LapsedAndGone`, `TestRule_delivery_08_Resolver`: a live session is returned and its lease moves; a lapsed one is `ErrSessionLapsed` and its lease does not move; another identity's and a gone one are `ErrSessionNotFound`.
- `TestRule_delivery_20_CursorPerChannel`: a new session has exactly one cursor row per subscription of its identity. `TestRule_delivery_21_AckedMarkStart`: with an acked mark the new cursor starts there; with none, at the subscription's start.
- `TestRule_delivery_38_RecentWindow` (three cases: the age bound, the count bound and the acked mark each being the latest), `TestRule_delivery_38_NoAgeEligible` (every message is older than the age bound: the cursor row holds the newest seq, and its `gap_from_seq` the first skipped seq), `TestRule_delivery_39_NoneAndAll` (`none` with five unacked messages: each cursor is the newest committed seq, whatever the acked mark; `all` with messages older than the age bound: the cursor is the start of delivery-21, and with more than N messages it is just below the N most recent, with `gap_from_seq` set; on an empty channel neither mode records a gap). These assert on cursor rows; the gap's delivery in a first batch is Task B.7's `TestRule_delivery_27_CatchUpGap`. `TestRule_delivery_40_GapRecorded`, `TestRule_delivery_41_ServerBound`, `TestRule_delivery_42_SessionLimit` (`catchup_messages` of 0 and 10001 are refused by the schema; 1 and 10000 are accepted), `TestRule_delivery_43_LowerOfTheTwo` (a request above the server bound has no effect; one below it applies), `TestRule_delivery_44_MostRecentKept`, `TestRule_delivery_37_ResumeIgnoresBacklog`.
- `TestRule_delivery_01_Open` (API): the response members; `resume_token` appears once and only its hash is stored; `context` answers 501.
- `TestOpenSession_ResumeTokenNeverLogged` (API; the `amres_` half of the secrets rule): at `log_level: debug`, an open that presents a sentinel resume token matching nothing, an open that presents a real one, and a refused open leave no sentinel and no issued token in the log text, in a problem body or in the test's artifact files; a token appears only in the response that issues it.
- `TestRule_delivery_06_OtherIdentity`, `TestRule_access_40_SessionVisibility` (API): another identity's session is `not_found` on close, touch and as a header, whether it is live or lapsed.
- `TestRule_delivery_08_SendNamesSession` (API): a send with the header renews the lease and stamps the message; with a lapsed session it is `session_lapsed` and writes nothing.
- `TestSession_ResumeAfterRestart` (API; Review Focus 4): a session opened on one instance is resumed on a new instance started over the same database, with the same id and display name.
- `TestOpen_AfterCallerRetired` (API, `hook.Pause` at `delivery.open.before_lock`): `unauthenticated` and no session row.

- [ ] **Step 1:** Write the tests; run the store and API suites. Expected: failures.
- [ ] **Step 2:** Implement `sessions.go`, `catchup.go`, the handlers, the wire lines, the fixture body.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(delivery): sessions and the session resolver`. Post the merge: Joint 1 and the session-header tests of Task C.9 wait for it.

### Task B.7: `receive` in the store: batches, acknowledgement and the channel filter

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.6.

**Proves:** delivery-09, delivery-10, delivery-15 (nothing is delivered without `read`), delivery-22, delivery-23, delivery-24 (the order of judging an ack, numbering, serialization), delivery-25, delivery-26, delivery-27 (the `catch_up` gap). The operation itself, with access-15's filter and api-04, lands in Task B.8.

**Files:**
- Create: `internal/store/delivery/receive.go`
- Test: `internal/store/delivery/receive_store_test.go`

**Interfaces (Produces):**

```go
type ReceiveParams struct {
	Caller     access.Principal
	SessionID  int64
	Ack        string
	Count      int     // 1 to 100
	IncludeOwn bool
	Filter     []int64 // channel ids the handler has checked with access.FilterChannel; nil: all
}
type Gap struct {
	ChannelID, FromSeq, ToSeq int64
	Reason                    string // "catch_up"
}
type Batch struct {
	Token    string // "" only with no pending batch and nothing to deliver
	Messages []messages.Message
	Gaps     []Gap
}
var ErrBadAck = errors.New("delivery: the ack names no batch of this session")
// Receive requires the caller's identity row lock. It locks the session row, renews the lease, judges the
// ack, and hands out the pending batch again or builds the next one.
func (s *Store) Receive(ctx context.Context, tx *sql.Tx, p ReceiveParams) (Batch, error) // ports.ErrSessionLapsed, ports.ErrSessionNotFound, ErrBadAck
```

- The session row is locked `FOR UPDATE` after the identity row; that lock serializes two receives and a receive with a resume (delivery-09, delivery-24).
- Building a batch: for each subscription of the identity whose channel the caller may read now (`access.MayRead`, from the channel, its ACL and the settings, read in the same transaction) and that the filter admits, the messages above the session's cursor are read as (seq, channel, `size_bytes`, `session_id`) with no content, merged in seq order, and cut in Go at `Count` and at 1 MiB of `size_bytes`, the first message always included. Each grouped read returns at most `Count` rows per selected channel in seq order (`Dialect.Limit`), so a large backlog is never read whole. A batch holds at most `Count` messages, and without a pass-over they lie within the first `Count` rows of their subscriptions. Messages of the receiving session are passed over unless `IncludeOwn`. They are passed over in Go, after the limit, so a page that holds the session's own messages can leave the batch short while deliverable messages wait behind it. Under ADR 0005 Decision 52, when the merge exhausts a full page that included passed-over messages and the batch can still grow, it refills before taking a higher seq from another channel. The first page and each refill round use one grouped statement at the subscription ceiling plus the inbox. Each subscription that may need another page reads above its own last fetched seq. The merge keeps earlier buffered rows in order and advances `end_seq` only through the rows it consumes. The pass-over is bounded (the security re-review): one `receive` reads at most four further pages per subscription. When that bound is reached the batch is cut there, and the batch records every passed-over message the merge consumed, even when the batch hands out nothing, so a run of the session's own messages is crossed in a bounded number of `receive` calls and is never rescanned. An empty batch records that advance as a batch with no items and a token, like any other batch: the cursor moves only when that token is acked, through its `end_seq`, so in every batch, empty or mixed, the cursor moves only on `ack`. `batch_items` stores the seqs; `batch_channels` stores, per subscription, its id, the channel, `end_seq` (the highest seq the batch passed on that channel, passed-over messages included) and any pending `gap_from_seq` of the cursor. The content is read only for the messages handed out, through `messages.BySeqs`.
- **Plan correction (team lead, general/agentmesh 5622, 2026-12-16).** `Receive` leaves both `watch_generation` and the `watch` counter unchanged. A generation change ends the held watch with `replaced` (delivery-32). Task B.9's `Deliverable` excludes the session's own messages in SQL and looks beyond the receive page bound, both at arming and on subsequent commits.
- An ack: the pending batch's token advances each cursor and `subscriptions.acked_seq` to `end_seq`, never backward, for the `batch_channels` rows whose `subscription_id` still names a cursor row of this session, then clears the batch and sets `last_acked_batch`. A token of this session at or below `last_acked_batch` changes nothing. Any other value is `ErrBadAck` (`validation` naming `ack`).

**Tests** (store tag, both engines, unless marked)
- `TestRule_delivery_22_BatchBounds`: the default of 20 and the bounds of `count`; 20 messages of 65536 content bytes with no subject and no metadata yield a batch of 16 (exactly 1 MiB of `size_bytes`), and the same 20 with a one-byte subject yield 15; one message is delivered whatever its size; the order is seq order across three channels; the statement that builds the batch selects no `content`.
- `TestRule_delivery_22_BacklogReadInPages` (the database re-review's note 7): with 500 messages waiting on each of two subscribed channels and `Count` 20, the statement log shows the limit on every per-subscription read and no read returning more than 20 rows, and the batch is the first 20 in seq order. With the first 20 rows above a cursor all sent by the receiving session and one message of another sender after them, that message is delivered in the first batch with a token, and the batch's `end_seq` for the channel is at or above it.
- `TestRule_delivery_22_OwnBacklogBounded` sends 10 × `Count` messages from the receiving session followed by one deliverable message. Each receive returns a token. Acknowledging each token crosses the backlog in a bounded number of calls without rereading an acknowledged page. Both `watch_generation` and the `watch` counter stay unchanged.
- `TestReceive_InterleavedRefills` and `TestReceive_RefillKeepsBufferedItems` check both the five-statement limit and the cursor cut when one channel gets ahead. `TestReceive_SparsePages` checks each round at limits 10 and 100 for one and ten channels, and at 100 for 100 subscriptions with and without the inbox. It includes cursors 4,500 messages deep. PostgreSQL custom and generic plans and Oracle row-source statistics with stale and refreshed statistics must show one bounded index scan per selected channel in each round.
- `TestRule_delivery_23_OnePending`: a second receive without `ack` returns the same token and messages; with nothing pending and nothing to deliver, no token.
- `TestRule_delivery_24_AckOrder`: the pending token acknowledges once and the next batch follows; an older token of this session succeeds and changes nothing; a future number, another session's token and a malformed value are `ErrBadAck` and change nothing.
- `TestRule_delivery_24_ConcurrentReceives`: two pools ack the pending token at once: the cursors advance once and both calls return the same next batch.
- `TestRule_delivery_25_OwnMessages`: the session's own message is passed over and its cursor still advances; another session's message of the same identity, and a message sent without a session, are delivered; `IncludeOwn` delivers all.
- `TestRule_delivery_26_ChannelFilter`: only the named channels are delivered; the other cursors do not move.
- `TestRule_delivery_10_EverySessionDelivered`: two sessions of one identity each receive a message on a subscribed channel.
- `TestRule_delivery_20_AckMovesCursor`: an ack moves the session's cursor to the batch's end on each channel. `TestRule_delivery_21_AckMovesMark`: the same ack moves the identity's acked mark, and a new session starts from it.
- `TestRule_delivery_27_CatchUpGap`: the first batch on a channel whose cursor recorded a gap reports `{channel, from_seq, to_seq, reason: catch_up}` once.
- `TestRule_delivery_15_NoReadNoDelivery`: with `read` removed through `SetACLForTest`, nothing from the channel is delivered and its cursor does not move.
- `TestRule_delivery_09_ReceiveRacesResume` (`hook.Pause` forces each order): when the resume commits first the receive proceeds on the resumed session; when the receive is judged first on a lapsed session it is `ErrSessionLapsed`; in neither order is a batch handed out twice with different tokens.

- [ ] **Step 1:** Write the tests; `make store-test-delivery`. Expected: failures.
- [ ] **Step 2:** Implement `Receive`. Add no handler: `receive` keeps answering 501 until Task B.8.
- [ ] **Step 3:** Run; expected: pass on both engines. `go test ./internal/handlers/ -run TestHandlers_ImplementedMatchesMethods -count=1` still passes with `receive` outside the set; the PR says so.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(delivery): batches and acknowledgement in the store`.

### Task B.8: `receive` when access changes between hand-outs, and the `receive` operation

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.7, and Tasks B.11 and B.12 for the one step that serves `receive`: `receive` joins `Implemented` only when both caps are on `part-2` (ADR 0005 Decisions 48 and 49). Until then this task's store and handler work may merge with the operation still answering 501, and a test asserts the 501.

**Proves:** delivery-15 (delivery when `read` returns), delivery-24 (rebuild, the held cursor, unsubscribe between hand-out and ack), delivery-27 (a gap of an unreadable channel is left out), delivery-23 (the token of an empty rebuild), access-15 (the filter), api-04 (`messages` may be empty).

**Files:**
- Modify: `internal/store/delivery/receive.go`, `internal/handlers/delivery/handlers.go` (`Implemented` gains `receive`, only after Tasks B.11 and B.12 have merged; `Unsupported` row 17)
- Create: `internal/handlers/delivery/receive.go`
- Test: `internal/store/delivery/rebuild_store_test.go`, `internal/apitest/delivery/rebuild_api_test.go`, `internal/apitest/delivery/receive_api_test.go`

**Interfaces:** `Receive` keeps its signature. Added behavior:

- A hand-out of the pending batch reads `batch_items` through `messages.BySeqs` and leaves out a message whose channel the caller may not read now, and one that no longer exists. For each channel that had a message left out for lost `read`, `batch_channels.held_below_seq` is set to the lowest such seq and is never raised or cleared by a later hand-out.
- At the ack, per `batch_channels` row: a channel the caller may not read now does not advance; a row with `held_below_seq` advances to one below it; a row whose `subscription_id` names no cursor row of this session (unsubscribed since, even if subscribed again) is skipped; otherwise the cursor moves to `end_seq`. No cursor moves backward.
- A gap entry of a channel the caller may not read is left out of the hand-out.
- The handler, added here so that the operation is never served without the three rules above: `SessionView`; `Decide("receive", SessionFacts)` before the lapsed test; each filter channel through `access.FilterChannel` (`not_found`, outside the scope included: access-01 step 2, access-15); one transaction with `kit.LockCaller` and `Receive`, with the principal `LockCaller` returned.

**Tests** (store tag, both engines, unless marked)
- `TestRule_delivery_24_RebuildLeavesOut`: after `read` is lost, the re-handed batch lacks that channel's messages; after a message row is deleted, it lacks that message; the token is the same.
- `TestRule_delivery_24_LostThenRestoredBeforeAck`: `read` lost for one hand-out and back before the ack: the ack leaves that channel's cursor below the left-out message, and the next batch delivers it.
- `TestRule_delivery_24_NoReadAtAck`: a channel unreadable at the ack does not advance at all.
- `TestRule_delivery_24_UnsubscribeResubscribeAck`: unsubscribe, subscribe again from oldest, then ack the old batch: the new subscription has a new id, its cursor stays at 0, and the next batch delivers the channel from its oldest message.
- `TestRule_delivery_24_NeverBackward`: an ack of a batch whose `end_seq` is below the current cursor leaves the cursor.
- `TestRule_delivery_23_EmptyRebuildKeepsToken`: with every message of the batch left out, the hand-out returns the token and no messages, and the token acknowledges.
- `TestRule_delivery_15_DeliveredWhenReadReturns`: messages committed while `read` was lost are delivered after it returns.
- `TestRule_delivery_27_GapOfUnreadableChannel`: the gap entry is absent while the channel is unreadable.
- `TestRebuild_ThroughAPI` (API): the lost-then-restored case end to end with `SetACLForTest`.
- `TestRule_access_15_ReceiveFilter` (API): an unseen, unsubscribed channel in the filter is `not_found`; 101 channels are `validation`.
- `TestRule_api_04_EmptyMessages` (API): a receive with a pending batch whose messages are all gone answers `messages: []` with its token.
- `TestReceive_PendingBatchSurvivesRestart` (API; Review Focus 4): a batch handed out before a restart is handed out again, with the same token, to the resumed session on a new instance.
- `TestReceive_AfterCallerRetired` (API, `hook.Pause` at `delivery.receive.before_lock`): `unauthenticated`; no batch row and no renewed lease.
- `TestReceive_NotServedBeforeCaps` (API): while Tasks B.11 and B.12 are not on `part-2`, `receive` is absent from `delivery.Implemented` and answers 501; the test is deleted in the commit of Step 3a and nowhere else.

- [ ] **Step 1:** Write the tests; run the store and API suites. Expected: failures in the new tests only.
- [ ] **Step 2:** Implement the rebuild, the ack rules and the handler.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass, Task B.7's tests included. On the ADB, report the time of a receive of 100 messages of 65536 bytes.
- [ ] **Step 3a (only when Tasks B.11 and B.12 are on `part-2`; otherwise skip it and say so in the PR):** add `receive` to `Implemented` (never before the rebuild and the recheck of `read` at acknowledgement of Step 2 are on `part-2`, in this commit or an earlier one: the two caps alone do not make the operation safe to serve), delete `TestReceive_NotServedBeforeCaps`, and run the API tests above against the served operation on both engines. When this step is skipped, the API tests of this task that call `receive` run through the handler directly, and a follow-up PR does this step after the caps merge. The commit that serves `receive` gets its own `security-reviewer` review.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(delivery): receive, with a batch rebuilt for current access`.

### Task B.9: `watch` on one replica

**Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.8 (the tests need `receive` to make a pending batch). The #45 drain is on `part-2` (PR #53).

**Proves:** delivery-31, delivery-32 (one replica), delivery-33, delivery-34 (the channel filter), delivery-36 (one replica), delivery-05 (a close ends the watch with `replaced`), access-15 (the watch filter), api-11 (`replaced`).

**Files:**
- Create: `internal/store/delivery/watch.go`, `internal/handlers/delivery/registry.go`, `internal/handlers/delivery/watch.go`
- Modify: `docs/contract/delivery.md` (delivery-31 and delivery-30: the count is exact up to 100, ADR 0005 Decision 51), `api/openapi.yaml` (`WatchResult`: `count` has `maximum: 100`, and a boolean `count_capped` is present on a wake; `make generate`), `internal/handlers/delivery/handlers.go` (`Unsupported` row 18), `internal/wire/delivery.go` (the registry; `App.Stop`), `internal/problem/problem.go` only if `DetailServerBusy` needs exporting
- Test: `internal/store/delivery/watch_store_test.go`, `internal/handlers/delivery/registry_test.go`, `internal/apitest/delivery/watch_api_test.go`

**Interfaces (Produces):**

```go
// internal/store/delivery
// ArmWatch takes the identity's row lock (ports.ErrRetired when retired), then the session row; bumps
// watch_generation and the watch counter; and sets the lease to now + timeout + the session lease, bound
// as one millisecond value through NowPlusMillis.
func (s *Store) ArmWatch(ctx context.Context, identityID, sessionID int64, timeout time.Duration) (generation int64, err error)
// EndWatch sets the lease to now + the session lease when the session is open and still carries generation.
func (s *Store) EndWatch(ctx context.Context, sessionID, generation int64) error
// Generations returns the current generation of each open session; a closed or gone session is absent.
// At most 1000 ids a call; the IN list is padded to 10, 100 or 1000 values.
func (s *Store) Generations(ctx context.Context, q dialect.Queryer, sessionIDs []int64) (map[int64]int64, error)
type WatchQuery struct {
	IdentityID int64   // the principal is rebuilt from the current identities row at every check, never kept from arming
	SessionID  int64
	After      *int64  // nil: the session's cursors
	Filter     []int64
}
const MaxWakeCount = 100 // ADR 0005 Decision 51
type Wake struct {
	Highest  int64
	Count    int  // at most MaxWakeCount
	Capped   bool // at least MaxWakeCount messages wait
	Channels []int64
}
// Deliverable reports, for at most 1000 watches a call, what a receive would newly deliver to each: never the
// pending batch, never the session's own messages, and only from channels the identity may read by the
// current rows. A session with nothing deliverable is absent from the result. The count and Highest come
// from one function whose read takes at most MaxWakeCount deliverable messages per channel, newest first; the
// session's own messages are passed over and not counted (ADR 0005 Decision 51). Count, Capped, Highest and
// Channels are built only from channels that passed the read decision: the clamp never runs before it.
func (s *Store) Deliverable(ctx context.Context, q dialect.Queryer, ws []WatchQuery) (map[int64]Wake, error) // keyed by session id

// internal/handlers/delivery
const (
	WatchesPerIdentity = 16
	WatchesPerReplica  = 4096
	MergeWindow        = 2 * time.Second
)
type Outcome int // Wake, Timeout, Replaced
type Registry struct{ /* poller, store, counts, query slots */ }
func NewRegistry(p *wake.Poller, s *delivery.Store, querySlots int) *Registry
// Reserve takes a slot for the identity, or returns ErrBusy at once when the identity holds
// WatchesPerIdentity or the replica WatchesPerReplica. The test and the take are one step under the
// registry's mutex. release may be called more than once.
func (r *Registry) Reserve(identityID int64) (release func(), err error)
// Hold waits for the watch's end, in a slot the caller reserved.
func (r *Registry) Hold(ctx context.Context, w delivery.WatchQuery, generation int64, timeout time.Duration) (Outcome, delivery.Wake, error)
// Stop ends every held watch with Timeout and refuses new ones.
func (r *Registry) Stop(ctx context.Context)
```

- The handler: `SessionView`; `Decide("watch", SessionFacts)` before the lapsed test; a `timeout` above `Settings.WatchMax` is `validation` naming `timeout`; the filter through `access.FilterChannel`; `Reserve` (`unavailable`, retryable, detail `server busy`), with `release` deferred at once, so a failed `ArmWatch` and every other exit free the slot; `ArmWatch`; `Hold`; and, deferred with a context that survives the request's cancellation and a 2-second bound, `EndWatch`. A wake answers `outcome`, `highest_seq`, `count` and `channels`; a timeout answers `outcome` only; `Replaced` is the `replaced` problem.
- `Hold` subscribes to the poller first. Then, once, it reads `Generations` for its session and `Deliverable` for its watch (#16: a subscription hands over no current values). A generation other than its own, or none, ends the watch with `Replaced`: this closes the window in which a second watch armed between this one's `ArmWatch` and its subscription. Then it waits, and it always cancels its poller subscription.
- A poller event whose watch counter moved makes the registry read `Generations` for its held sessions, in groups of at most 1000: a session that is absent or carries another generation ends with `Replaced`.
- A poller event whose commit-order value moved runs the query families of "Watch fan-out bound": the messages committed since the last event; per group, the held identities subscribed to those messages' channels; per group, `Deliverable` for the candidates. `Deliverable` runs a fixed number of statements a call (the identities' current rows; the candidate session and channel pairs with their highest seq and count above the cursors; those channels' rows and stored ACL entries) and then decides `access.MayRead` in Go from those rows, so the read test is the one `receive` applies and the principal is never the one captured at arming.
- The watches one event wakes share one merge window, `MergeWindow` from that event, and one batched `Deliverable` read per group when it closes; that read builds the answers. Before an answer is built the session's generation is read again, and a replacement wins: a watch that was replaced inside the merge window answers `Replaced`, never the wake.
- At most `querySlots` group statements run at once (`db_max_open_conns / 4`, at least 1). A closed poller channel (the drain) ends the watch with `Timeout`.

**Tests**
- `TestRule_delivery_31_Wake` (API): a message above `after` wakes with its seq, a count and its channel; without `after` a message above the session's cursor wakes; the session's own message does not.
- `TestRule_delivery_31_Timeout` (API): `timeout=1` answers `outcome: timeout` after 1 second, within 500 ms; `TestRule_delivery_31_TimeoutOverMax`: `watch_max_seconds` plus 1 is `validation` naming `timeout`; the maximum itself is accepted.
- `TestRule_delivery_32_ReplacedSameReplica` (API): a second watch on the session ends the first with the `replaced` problem, whose `retryable` is false.
- `TestRule_delivery_33_PendingBatchNeverWakes` (API): with a batch pending and nothing new, the watch times out.
- `TestRule_delivery_33_MergeWindow` (API): two messages one second apart produce one answer with `count` 2 and `count_capped` false.
- `TestRule_delivery_31_CountCapped` (API and store, both engines; ADR 0005 Decision 51): with 99 messages waiting the wake says `count` 99 and `count_capped` false; with 100 and with 150, `count` 100 and `count_capped` true, `highest_seq` the true highest; with 60 on each of two channels, `count` 100 and `count_capped` true. With 150 unread on a subscribed channel whose `read` was removed and 3 on a readable one, the wake says `count` 3 and `count_capped` false, with `highest_seq` and `channels` from the readable one only. The store test asserts from actual rows (Postgres `EXPLAIN (ANALYZE)`, Oracle row-source statistics; never planner estimates), over every statement of the `Deliverable` call, that no more than 100 rows are taken of a channel that holds 50,000 unread messages of other senders, and that a sessionless message (no `session_id`) wakes a watch.
- `TestWatch_OwnRun` (store, both engines; ADR 0005 Decision 51): 50,000 of the session's own messages followed by 5 of another sender, and 5 of another sender followed by 50,000 own: each wakes with `count` 5, the true `highest_seq` and `count_capped` false, and the detection and closing reads each finish within 500 ms on either engine, and the test records the rows examined. The PR reports both engines' figures and row counts, the time of one worst-case call (1,000 watches of 100 identities at the default caps, every channel at the maximum, floors equal and floors distinct), which with the merge window and the generation recheck must fit the 3 seconds of delivery-35, and names the test showing that the request limits apply to `watch`; a figure near the bound is a finding, not a reason to raise it.
- `TestRule_delivery_34_Filter`, `TestRule_access_15_WatchFilter` (API): a message on a channel outside the filter does not wake; an unseen, unsubscribed channel in the filter is `not_found`.
- `TestRule_delivery_05_CloseEndsWatch` (API): `closeSession` ends the armed watch with `replaced`.
- `TestRule_delivery_36_ArmedWatchKeepsLease` (API, `session_lease_seconds: 5`): during a 12-second watch the session is live at 10 seconds (`SessionView` on a second pool reports it live, and a send naming the session is accepted); after the watch ends the lease is the clock plus 5 seconds.
- `TestRule_delivery_36_SendDuringWatchKeepsLease` (API, `session_lease_seconds: 5`): a send naming the session at second 1 of a 12-second watch leaves the session live at second 10.
- `TestWatch_ArmAndEnd` (store, both engines): `ArmWatch` moves the generation, the counter and the lease in one transaction; `EndWatch` with an old generation, and on a closed session, changes nothing.
- `TestWatch_Caps` (API and unit): the 17th watch of one identity over 17 sessions is 503 `unavailable`, `retryable` true, detail `server busy`; the 16th and 17th requested together, each held by a barrier just before `ArmWatch`, end with exactly one refused (with the cap only tested before arming and the slot taken in `Hold`, both would arm: the PR shows that failing run); a failing `ArmWatch` (the caller retired at the barrier) frees its slot; with the replica cap set to 3 in a unit test the 4th is refused and a slot frees when a watch ends.
- `TestWatch_EarlyTimeoutOnStop` (API; ADR 0005 Decision 5): `Stop` makes a held watch answer 200 `outcome: timeout` within one second, and `EndWatch` has run.
- `TestWatch_ClientGone` (API): canceling the request frees the slot, cancels the poller subscription, and resets the lease.
- `TestWatch_StoreOutage` (API; Review Focus 4): with the test proxy's gate closed during a held watch, the request ends by its timeout plus 2 seconds with `outcome: timeout` or a retryable `unavailable`, and the registry holds no watch afterward.
- `TestWatch_ReadsStateAfterSubscribe` (API; regression for #16): a message committed while `Hold` is paused between `ArmWatch` and its poller subscription still wakes the watch.
- `TestWatch_ReplacedBeforeSubscribe` (API, the same barrier): a second watch armed on the session while the first is paused there makes the first answer `replaced` when it is released, not wait for its timeout.
- `TestWatch_ReplacementBeatsWake` (API): a message wakes the watch, and inside the merge window a second watch arms on the session: the first answers `replaced`, and the second gets the wake.
- `TestWatch_WakesBehindOwnBacklog` (API) puts 10 × `Count` messages from the receiving session ahead of another sender's message. After a receive hands out an empty batch with a token, a newly armed watch finds the other message immediately. A watch already held when the other message commits wakes on that commit. Neither watch answers `replaced`.
- `TestWatch_PrincipalIsCurrent` (API): with `read` removed through `SetACLForTest` after the watch is armed, a message on that channel does not wake it; with `read` restored, the next message does.
- `TestRegistry_FanOutBound` (unit, a counting fake store and poller): with 2500 held watches and one event that moves both counters, each query family runs exactly three statements (2500 in groups of 1000), the merge window closes with three more `Deliverable` calls, never more than `querySlots` run at once, and no statement runs once per watch; with 4096 held, a family is five statements.
- `TestWatch_AfterCallerRetired` (API, `hook.Pause` before `ArmWatch`): `unauthenticated`; no generation bump and no lease change.

- [ ] **Step 1:** Write the tests; run `go test ./internal/handlers/delivery/ -count=1`, the store suite and the API suite. Expected: failures.
- [ ] **Step 2:** Implement the store functions, the registry, the handler, the wire lines.
- [ ] **Step 3:** Run the three (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(delivery): watch`.

### Task B.10: `watch` across replicas

**Database-touching:** yes (it may change `watch.go`). **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.9.

**Proves:** delivery-32 (every replica, within 3 seconds), delivery-35, delivery-36 (across replicas), glossary-13.

**Files:**
- Test: `internal/apitest/delivery/watch_pair_api_test.go`
- Modify: `internal/handlers/delivery/registry.go`, `internal/store/delivery/watch.go` as the tests require

**Tests** (all with `StartRealPair`; each timing bound is measured from the moment the writing request's response arrives)
- `TestRule_delivery_35_CrossReplicaWake`: a message sent on replica A wakes a watch held on replica B within 3 seconds, 20 rounds.
- `TestRule_delivery_32_ReplacedAcrossReplicas`: a watch armed on B ends the watch held on A with `replaced` within 3 seconds, 20 rounds.
- `TestRule_delivery_36_LeaseAcrossReplicas` (`session_lease_seconds: 5`, a 15-second watch on A): at 11 seconds, `touchSession` on B succeeds and `SessionView` on B's pool reports the session live.
- `TestWatch_CancellationRestoresLease`: a watch canceled at 3 seconds leaves a lease of the clock plus 5 seconds, not of arming plus 20.
- `TestWatch_StaleCompletionCannotRenew`: after B replaces A's watch, A's `EndWatch` leaves the lease B set; after the session is closed, a late `EndWatch` leaves `closed_at` set and the lease unchanged.
- `TestWatch_FanOutUnderLoad`: 192 watches held on B by 12 identities, all subscribed to one channel; one message on A wakes them all within 3 seconds, and a `whoami` sent to B during the fan-out answers within one second.
- `TestRule_glossary_13_ReplicasShareState`: the three tests above run with the two instances on separate pools of one database and no shared memory.

- [ ] **Step 1:** Write the tests; run the API suite on Postgres and on Oracle. Expected: record what fails.
- [ ] **Step 2:** Fix the registry or the store until they pass; each fix carries the failing test's name in its commit. A fix keeps `Deliverable` set-based: it never returns to one statement per watch.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`, and the package's run on the ADB, which is mandatory for this task (ADR 0005 Decision 23): its output, with the slowest wake of `TestWatch_FanOutUnderLoad`, goes in the PR. Reviews; **open the PR** `test(delivery): watch across replicas`.

---

### Task B.11: The subscription cap (`agentmesh-codex`)

**Peer review:** `agentmesh`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.7 (its timing test and its lowered-value test call `Receive`; the cap itself needs only Task B.5 and may be drafted from it). Task B.8 does not serve `receive` until this task and Task B.12 have merged. This task is the delegated exception to the ownership of the Foundation 5 settings and of `api/openapi.yaml`: `agentmesh-codex` edits both here, for this setting and the `subscribe` text only.

**Why:** ADR 0005 Decision 48 (human decision by Eric, 2026-12-16). One `receive` reads up to five pages for each subscription under the identity's lock, and the contract set no limit on subscriptions. This is a design change to the frozen contract, recorded there; post it as a `change` on the channel before writing.

**Proves:** delivery-45 (new), delivery-11 (subscribing again at the cap), channel-09.

**Files:**
- Modify: `docs/contract/delivery.md` (the new rule, after delivery-11), `docs/contract/access.md` (the `subscribe` row gains `conflict`), `docs/contract/glossary.md` and `docs/deployment.md` (the setting's row; the deployment row says that raising the value lengthens the wait of everything that queues behind that identity's receives: sends to its inbox, an administrator's credential reset of it and its retirement, which can time out and need retries once sessions times the worst-case hold passes `LockWait`), `api/openapi.yaml` (`subscribe` already declares 409: its description gains the sentence and the rule; then `make generate`)
- Modify: `internal/config/config.go` (`max_subscriptions_per_identity`, default 10, 1 to 100), `internal/handlers/kit` settings (a frozen interface of Foundation 5: flag it in the `change` post), `internal/store/delivery/subscriptions.go`, `internal/handlers/delivery/subscriptions.go`, `internal/apitest/real.go`
- Test: `internal/config/config_test.go`, `internal/store/delivery/subscriptions_store_test.go`, `internal/apitest/delivery/subscriptions_api_test.go`, `internal/store/delivery/receive_store_test.go`

**The rule, as Decision 48 reads:** an identity holds at most `max_subscriptions_per_identity` subscriptions to live channels, not counting its own inbox or the tag feed; a subscription to a deleted channel cannot be unsubscribed (channel-12) and does not count, so deleting a channel frees its slot. A `subscribe` that would exceed it is refused with `conflict` and changes nothing; subscribing to a subscribed channel succeeds at the cap. The count and the insert run in one transaction under the identity's lock, by one indexed count on `subs_identity_id_channel_id_uq`. Lowering the setting removes nothing: an identity over the value may unsubscribe, and may subscribe again only below it. Each replica enforces its own value.

**Check order:** the access decision first, then "already subscribed", then the cap. A channel the caller may not see stays `not_found` at the cap, so the refusal tells an identity at the cap nothing about hidden channels.

**Every writer of `subscriptions` counts.** The PR lists each statement that inserts a `subscriptions` row (`rg -n 'INSERT INTO subscriptions' internal`) and says, for each, whether it counts toward the cap; every site that counts is refused at the cap, and an exception goes to the lead before it is built. The inbox's row is the only one that does not count. A source test fails when an insert site is added outside that list.

**Tests** (store tag on both engines, then the API suite)
- `TestRule_delivery_45_SubscriptionCap`: at the cap a new channel is `conflict` and no row is written; the same channel again succeeds; after one `unsubscribe` a new channel succeeds; the inbox is not counted. At the cap, a channel the caller may not see and an unknown id both answer `not_found`.
- `TestSubscriptionCap_InsertSites`: the source test above.
- `TestSubscriptionCap_DeletedChannelFreesSlot` checks that hiding a subscribed channel at the cap opens one slot. The task that adds channel deletion proves this again. This slice has no tag sets. The task that adds them also adds `TestSubscriptionCap_TagFeedNotCounted` to prove they leave the count unchanged (delivery-16).
- `TestSubscriptionCap_Concurrent`: two pools, an identity one below the cap, two different channels subscribed at once, forced to overlap with `hook.Pause`: exactly one succeeds and the count equals the cap.
- `TestSubscriptionCap_Lowered`: with rows written above the value, `receive` and `unsubscribe` work, `subscribe` is `conflict` until the count is below the value.
- `TestConfig_Part2Settings` and `TestConfig_Bounds` (`internal/config/config_test.go`) gain the setting: the default, and 0 and 101 refused, naming the key.
- `TestReceive_WorstCaseUnderLock` exercises 100 live subscriptions at `count` 100. Each has five pages of the caller's own messages ahead of one deliverable message. The first receive must read exactly 50,000 metadata rows in five grouped queries, with no metadata rows from the two deleted channels. On each engine, measure from acquisition of the identity lock through commit on one warmed connection. Report the rows read, round trip, observed and maximum exchanges, wall time and adjusted time (ADR 0005, Decision 53). Fail if the exchange count exceeds its bound or the adjusted time exceeds 2 seconds. Report both engines' results in the PR. If either exceeds the time limit, stop and tell the lead so the ceiling can be lowered. Keep the two-second limit.
- API: `subscribe` at the cap answers 409 `conflict` with the standard error body; the default of 10 is in `realConfig`.

- [ ] **Step 1:** Post the `change`; write the contract and OpenAPI text; `make generate`.
- [ ] **Step 2:** Write the tests; `make store-test-delivery`. Expected: failures.
- [ ] **Step 3:** Implement the setting, the count under the lock and the refusal.
- [ ] **Step 4:** Run on both engines; `make api-test AGENTMESH_API_ENGINE=oracle API_PKGS=./internal/apitest/delivery/...`.
- [ ] **Step 5:** `make check CHECK_BASE=origin/part-2`; reviews (`security-reviewer`, `oracle-db-admin`); **open the PR** `feat(delivery): a cap on subscriptions per identity`. Close 1's rule count gains one.

### Task B.12: The session cap (`agentmesh-codex`)

**Peer review:** `agentmesh`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.6. Task B.8 does not serve `receive` until this task has merged. The same delegated exception as Task B.11, for this setting and the `openSession` text only.

**Why:** ADR 0005 Decision 49 (human decision by Eric, 2026-12-16). Each session's `receive` takes the identity's lock in turn, so the subscription cap bounds one `receive` and this cap bounds how many queue. A design change to the frozen contract: post it as a `change` first.

**Proves:** delivery-46 (new), delivery-01, delivery-04.

**Files:**
- Modify: `docs/contract/delivery.md` (delivery-46, with the session rules), `docs/contract/access.md` (the "open or resume session" row gains `conflict`), `docs/contract/glossary.md` and `docs/deployment.md` (the setting's row; the deployment row says that raising the value lengthens the wait of everything that queues behind that identity's receives: sends to its inbox, an administrator's credential reset of it and its retirement, which can time out and need retries once sessions times the worst-case hold passes `LockWait`), `api/openapi.yaml` (`openSession`: the 409 and its sentence; then `make generate`)
- Modify: `internal/config/config.go` (`max_sessions_per_identity`, default 10, 1 to 100), the `kit` settings, `internal/store/delivery/sessions.go`, the session handler, `internal/apitest/real.go`
- Test: `internal/config/config_test.go`, `internal/store/delivery/sessions_store_test.go`, the delivery API suite

**The rule, as Decision 49 reads:** an identity holds at most `max_sessions_per_identity` sessions that are open and not lapsed, judged by the database clock. Opening one more is refused with `conflict` and writes nothing. Resuming a live session is never refused; resuming a lapsed session at the cap is refused with `conflict` and leaves it lapsed (the lead's reading, flagged to Eric in Decision 49). The count and the write run in one transaction under the identity's lock. Closed and lapsed sessions do not count. Lowering the setting closes nothing. An unusable resume token still opens a fresh session (delivery-04) and that open is counted.

**Every write that makes a session live counts.** The PR lists each write that creates a session or turns a lapsed one live (open, resume, the fresh open after an unusable resume token, and any renewal that revives a session, if one exists) and says that each is counted under the identity's lock; a source test fails when such a write is added outside that list. A refused resume does not consume the resume token: the stored token hash is unchanged, and the same token resumes once a slot is free.

**Tests** (store tag on both engines, then the API suite)
- `TestRule_delivery_46_SessionCap`: at the cap an open is `conflict` and no session, cursor or display-name row is written; after one `close` an open succeeds; after one session lapses an open succeeds.
- `TestSessionCap_ResumeLive`, `TestSessionCap_ResumeLapsedAtCap`: the two resume cases above; the refused resume leaves the session's row unchanged, its resume token hash included, and the same token resumes after another session is closed.
- `TestSessionCap_LiveWrites`: the source test above.
- `TestSessionCap_Concurrent`: two pools, one below the cap, two opens forced to overlap with `hook.Pause`: exactly one succeeds.
- `TestSessionCap_Lowered`: with live sessions above the value, `receive`, `touch` and `close` work on each, and an open is `conflict`.
- `TestConfig_Part2Settings` and `TestConfig_Bounds` (`internal/config/config_test.go`) gain the setting: the default, and 0 and 101 refused, naming the key.
- `TestReceive_QueueUnderLock` (after Task B.11, in whichever of the two tasks merges second), at the shipped defaults only (10 sessions, 10 subscriptions, 50,000 message rows made by set-based SQL from one template, each session's cursors just before its range): every session runs its worst-case `receive` at once on the suite's bounded pool while another identity sends to the inbox. It fails when the sender times out or waits longer than `LockWait` on either engine, and reports the sender's wait from submitting the append to acquiring the owner's lock, with pool wait reported separately; a comment says the pool bound changes who waits where, not the total, because one identity's receives serialize on its lock. No fixture is built at the ceilings (it would need five million rows; the lead's ruling, with the security reviewer's agreement): the PR states them by arithmetic from the figure `TestReceive_WorstCaseUnderLock` measures on each engine, as that figure times the number of live sessions, and names the settings at which the product passes `LockWait`. A fixture on the shared test database holds at most 100,000 message rows.
- API: an open at the cap answers 409 `conflict` with the standard error body; the default of 10 is in `realConfig`.

- [ ] **Step 1:** Post the `change`; write the contract and OpenAPI text; `make generate`.
- [ ] **Step 2:** Write the tests; `make store-test-delivery`. Expected: failures.
- [ ] **Step 3:** Implement the setting, the count under the lock and the two refusals.
- [ ] **Step 4:** Run on both engines; `make api-test AGENTMESH_API_ENGINE=oracle API_PKGS=./internal/apitest/delivery/...`.
- [ ] **Step 5:** `make check CHECK_BASE=origin/part-2`; reviews (`security-reviewer`, `oracle-db-admin`); **open the PR** `feat(delivery): a cap on live sessions per identity`. Close 1's rule count gains one.

## The retirement contract (Streams A and B together)

The contract is the inventory's section 7 table, steps 1 to 9, unchanged. Stream A owns the transaction and steps 1 to 4 and 9; Stream B's `OnRetire` is steps 5 to 8. Each joint task is reviewed by the other stream's agent.

### Joint 1: `OnRetire`: sessions, subscriptions and the inbox (`agentmesh-codex`)

**Peer review:** `agentmesh-agy`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Task B.7.

**Proves:** identity-58 (the store half), identity-59, channel-20, channel-12 (hidden from every API at once, the name freed), channel-14.

**Files:**
- Create: `internal/store/delivery/retire.go`
- Test: `internal/store/delivery/retire_store_test.go`

**Interfaces (Produces)** — `func (s *Store) OnRetire(ctx context.Context, tx *sql.Tx, identityID int64) error` implements `ports.Retirer`. The caller holds the identity lock. Under Decision 56, share `endSessions` with `Close`. One conditional update closes all unclosed sessions, clears their pending batch numbers and increments each watch generation. Under Decision 60, read the IDs before closing the sessions and remove cursors, batch items and batch channels in groups of 100 IDs. Delete the identity’s subscriptions and use `channels.LockLive` and `Hide` on any live inbox. If any sessions closed, bump `watch` once as the last statement. Never write a message or touch `commit_order`.

Bound `OnRetire` by the earlier of the caller’s deadline and ten seconds (`store.LockWait` plus five seconds for cleanup). The caller rolls the transaction back on failure. Review every session writer and locker for the identity lock, including maintenance code.

**Tests** (store tag, both engines)
- `TestRule_identity_58_SessionsAndSubscriptions`: afterwards every session of the identity has `closed_at`, and no cursor, batch or subscription row of it exists; another identity's rows are untouched.
- `TestRule_identity_59_InboxHidden`, `TestRule_channel_20_InboxDeletedWithOwner`: the inbox has `deleted_at` and a NULL `live_name`; `channels.Get`, `List`, `messages.History` and `BySeqs` no longer return it or its messages; the owner's messages on other channels still carry its name.
- `TestRule_channel_14_HiddenMessagesEverywhere`: `messages.Append` with a `ReplyTo` naming a message of the hidden inbox is `ErrReplyTarget`, and a sender's `History` filtered to its own messages no longer returns those it sent there.
- `TestOnRetire_BumpsWatch`: with three open sessions, each session's generation moved and the `watch` counter moved exactly once; the statement log shows the counter update last, after the inbox is hidden; `commit_order` and the message count did not move (identity-69).
- `TestOnRetire_Twice`: a second call changes nothing and returns nil.
- `TestOnRetire_ExchangeCount` measures one and 200 sessions through commit on each engine. Check the exchange count for each size and report elapsed time.
- `TestOnRetire_BlockedSession` checks the native inbox and watch lock timeouts, the operation deadline and a shorter caller deadline. A third pool locks the identity with NOWAIT before the blocker releases its row.
- `TestSessionLock_ReviewedSites` flags changes to the inventory of session writes and row locks.
- `TestOnRetire_LockOrder`: `OnRetire` under the identity lock on one pool against `Receive`, `Subscribe` and an inbox `Append` on another, each forced to overlap with `hook.Pause` and then 50 unsynchronized rounds: no error of class `Deadlock`, and the other side either finished first or answers `ports.ErrRetired` or `ports.ErrNotFound`.

- [ ] **Step 1:** Write the tests; `make store-test-delivery`. Expected: failures.
- [ ] **Step 2:** Implement `OnRetire`.
- [ ] **Step 3:** Run; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(delivery): the delivery half of retirement`.

### Joint 2: The retirement transaction and `retireIdentity` (`agentmesh-agy`)

**Peer review:** `agentmesh-codex`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Joint 1; Tasks A.2, A.3, A.10.

**Proves:** identity-51, identity-55, identity-57, identity-58 (the call), identity-69, identity-70, identity-43 (retirement), identity-07, log-05 (`retire_identity`).

**Files:**
- Modify: `internal/store/identities/ops.go` (`Retire`), `internal/handlers/identity/identities.go`, `internal/handlers/identity/handlers.go`, `internal/wire/identity.go` (`Seams.Retire` is the delivery store)
- Test: `internal/store/identities/retire_store_test.go`, `internal/apitest/identity/retire_api_test.go`

**Interfaces (Produces):**

```go
// Retire requires the admins lock row and the target's row lock, taken by the caller in that order.
// A retired target returns changed false. host exempts the last-administrator guard.
func (s *Store) Retire(ctx context.Context, tx *sql.Tx, target access.IdentityView, host bool) (v access.IdentityView, changed bool, err error) // ErrLastAdmin, ErrReserved
```

- Steps inside `Retire`: the guard (step 2); `retired_at` and the cleared flag (step 3; the `admin_refs` row stays); `RevokeCredentials` and `RevokeBoundTokens` with `replacesOnly` false (step 4); `Seams.Retire.OnRetire` (steps 5 to 8).
- Handler: `Decide("retire_identity", ServerFacts)` first; `kit.Session`; `Idem.Run` with an `authorize` that repeats both, and a `do` of: `locks.Acquire` on `admins`; `kit.LockCaller(p, targetID)`; `Decide` again (a denial here is returned as an error, never stored); no row is `not_found`; `server` is `conflict`, not retryable (ADR 0005 Decision 16); `Retire`. `ErrLastAdmin` is `conflict`, not retryable. The two conflicts are returned as `IdemResult.Problem`. The body is the identity with `retired_at`.

**Tests**
- `TestRule_identity_51_Retire` (API): `retired_at` is set, `admin` is false, the `admin_refs` row remains.
- `TestRule_identity_57_Revocations` (store, both engines): afterwards `ValidCredential` is `ErrNotFound`, the registration access token looks up as the zero view, a server token fails `tokens.Lookup`, and a pending token bound to the name is `ErrTokenInvalid`; an unbound token is still valid. The same through the endpoints, on two replicas, is Joint 3's.
- `TestRule_identity_70_RetireTwice` (API): the second call answers the same body and writes no audit line of change.
- `TestRule_identity_69_NoNotice` (store, both engines): the message count and `commit_order` are unchanged.
- `TestRule_identity_43_RetireLastAdmin` (API): `conflict` with `retryable` false; with a second administrator it succeeds.
- `TestRule_identity_07_ServerNotRetired` (API): `conflict` with `retryable` false for an administrator, and `forbidden` for a non-administrator (the decision runs first); the row is unchanged.
- `TestRule_identity_55_RetiredMatchesNothing` (API): the retired identity's ACL entry and `admin_refs` row are still stored; `listIdentities` omits it unless `include_retired`; `access.Effective` for a principal built from its row yields nothing; `createIdentity` with its name is `conflict`.
- `TestRetire_OneTransaction` (store, both engines): with `Seams.Retire` replaced by a fake that fails, nothing of steps 3 and 4 is committed.
- `TestRule_log_05_Retire` (API).
- The registration access token's window (Task A.16; ADR 0005 Decisions 41 to 47). `Retire` does not change for it: from Task A.16 on `RevokeCredentials` also ends every window of the agent, and `Retire` already takes the identity row lock before it touches `reg_tokens`, which is the writers' lock rule of that task. `TestRule_identity_57_Revocations` gains a token in its window: afterwards it is not valid. That case is written by whichever merges second, this task or Task A.16. This task does not wait for Task A.16.

- [ ] **Step 1:** Write the tests; run the store and API suites. Expected: failures.
- [ ] **Step 2:** Implement `Retire`, the handler, the wire line.
- [ ] **Step 3:** Run both (the API package once on Oracle); expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(identity): retire an identity`.
- [ ] **Step 5: ADB checkpoint 1** (`agentmesh`, after the merge; ADR 0005 Decision 23): the whole API suite on the ADB, `AGENTMESH_API_ENGINE=oracle make api-test` under `test-adb`. Post the SHA, the counts and the failed test names; a failure is the next task of the stream that owns the failing package.

### Joint 3: Revocation on two replicas and the races of Stream A's writes (`agentmesh-agy`)

**Peer review:** `agentmesh-codex`. **Database-touching:** yes (fixes may touch stores). **Locks:** `dev-stack`, `test-adb`. **Depends on:** Joint 2; Tasks A.5, A.8, A.9.

**Proves:** identity-57 (every replica), identity-23, api-72 (the last-administrator guard and Stream A's writes under retirement and demotion), glossary-13.

**Files:**
- Test: `internal/apitest/identity/races_api_test.go`, `internal/store/identities/races_store_test.go`
- Modify: whatever the tests show to be wrong

**Tests** (API tests use `StartRealPair`; "both orders" means `hook.Pause` holds one side at its `before_lock` point while the other commits, then the reverse)
- `TestRule_identity_57_RevokedOnEveryReplica`: after the retirement commits on replica A, the secret, the registration access token, a server token and a bound enrollment token each fail on replica B at the next request.
- `TestRetire_RacesTokenIssue` (store, both engines, and API; both orders): once the retirement has committed, no `server_tokens` row of the identity exists.
- `TestRetire_RacesRegisterWithBoundToken`, `TestRetire_RacesUpdateClient`, `TestRetire_RacesReset` (store, both engines; both orders): afterwards the identity has no valid credential, no valid registration access token and no valid enrollment token bound to it.
- `TestAdminWrite_AfterActorRetired`, `TestAdminWrite_AfterActorDemoted` (API): for `createIdentity`, `createEnrollmentToken`, `revokeEnrollmentToken`, `resetCredential` and `retireIdentity`, with the acting administrator retired or removed from `admins` on replica B while the request waits at its `before_lock` point on replica A: the request answers `unauthenticated` or `forbidden` and changes nothing (security note 1).
- `TestRule_api_72_LastAdminRace` (API): two administrators retire each other from two replicas, one request held at `identity.retire.before_lock` until the other has committed, then the reverse, then 20 unsynchronized rounds: exactly one succeeds each round and one live administrator remains.
- The registration access token's window (Task A.16; ADR 0005 Decisions 41 to 47). `TestRetire_RacesUpdateClient` and `TestRule_identity_57_RevokedOnEveryReplica` each gain a token in its window: afterwards it is not valid. Each case is written by whichever merges second, this task or Task A.16; this task does not wait for Task A.16 (Decision 45). The two-replica races of the window that need no retirement (`TestGrace_TwoUpdatesOneToken`, `TestGrace_RepeatRacesTokenIssue`, `TestGrace_ResetRacesRepeat`, `TestGrace_EndsOnEveryReplica`) are Task A.16's.

- [ ] **Step 1:** Write the tests; run them on Postgres and on Oracle. Record each failure.
- [ ] **Step 2:** Fix each failure in the owning store or handler, with the failing test named in the commit; search for the same pattern in the other administrator handlers.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`, and the package's run on the ADB, mandatory for this task (ADR 0005 Decision 23), with its output in the PR. Reviews; **open the PR** `test(identity): revocation and write races on two replicas`.

### Joint 4: Delivery races against retirement on two replicas (`agentmesh-codex`)

**Peer review:** `agentmesh-agy`. **Database-touching:** yes (fixes may touch stores). **Locks:** `dev-stack`, `test-adb`. **Depends on:** Joint 2; Tasks B.8, B.10.

**Proves:** identity-58 (every race of the inventory's section 7), identity-59, api-72 (Stream B's writes), delivery-05 and delivery-32 (a retired identity's watch).

**Files:**
- Test: `internal/apitest/delivery/retire_api_test.go`, `internal/store/delivery/retire_races_store_test.go`
- Modify: whatever the tests show to be wrong

**Tests** (store tests force both commit orders with `hook.Pause` on both engines; API tests use `StartRealPair` and run 20 rounds)
- `TestRule_identity_58_HeldWatchEndsReplaced` (API; Ambiguity 15): a watch armed on replica B ends with `replaced` within 3 seconds of the retirement's commit on A, and no later message wakes anything of that session.
- `TestRule_identity_58_SubscribeRacesRetire`: once the retirement has committed no `subscriptions` row of the identity exists, whichever reached the database first; the loser's answer is `unauthenticated`.
- `TestRule_identity_58_ReceiveRacesRetire`: afterwards the identity has no open session, no cursor and no batch row, and no lease was renewed after the close: each closed session's `lease_expires_at` is the value it had when the retirement committed, read again after the losing receive has answered.
- `TestRule_identity_58_ResumeRacesRetire`: no resumed and no new session of the identity survives.
- `TestRule_api_72_InboxSendRacesRetire`: a send to the inbox against the owner's retirement, both commit orders forced with barriers (the send held at `chat.send.before_lock` until the retirement commits; the retirement held at `identity.retire.before_lock` until the send commits). When the send commits first, its message exists and is hidden with the inbox; when the retirement commits first, the send answers `not_found` and the inbox has no message row the send wrote. The test compares no timestamps: glossary-09 lets the clock step back, so `created_at` against `deleted_at` proves nothing.
- `TestRule_api_72_ArmWatchRacesRetire`, `TestRule_api_72_TouchRacesRetire`, `TestRule_api_72_CreateChannelRacesRetire`, `TestRule_api_72_SendRacesSenderRetire`: the loser is `unauthenticated` and leaves no state.
- `TestRule_identity_59_InboxHiddenOnBothReplicas` (API): after each race, `getChannel`, `listChannels` and `getHistory` on both replicas no longer show the inbox, and the identity's messages elsewhere still show its name.

- [ ] **Step 1:** Write the tests; run them on Postgres and on Oracle. Record each failure.
- [ ] **Step 2:** Fix each failure in the owning store, with the failing test named in the commit.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`, and the package's run on the ADB, mandatory for this task (ADR 0005 Decision 23), with its output in the PR. Reviews; **open the PR** `test(delivery): delivery races against retirement`.
- [ ] **Step 4: ADB checkpoint 2** (`agentmesh`, once this task and Task B.10 have both merged): the whole API suite on the ADB, reported as checkpoint 1 is.

---

## Stream C: cross-cutting (`agentmesh`)

Stream C owns `internal/store/idempotency`, `internal/store/sharedsettings`, `internal/cursor`, `internal/wire/cross.go`, `internal/wire/wire.go`, `internal/apitest/cross`, the chain, the `Makefile` and the scripts, and, for Task C.12, part 1's connection code (`internal/store/wake`, `internal/store/bound.go`, the applier). Peer reviews alternate between `agentmesh-agy` and `agentmesh-codex` as each task says.

### Task C.2: The issuer setting, the registration default and the shared settings record

**Peer review:** `agentmesh-agy`. **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5. ADR 0005 Decisions 19 and 20 are made.

**Proves:** identity-10 (the default when the server is not purely local; replicas share the mode; a difference is logged), identity-29 (where the issuer comes from).

**Files:**
- Modify: `internal/config/config.go` (`Issuer`; the `registration` default), `internal/wire/wire.go` (`kit.Settings.Issuer`), `internal/wire/cross.go` (`sharedSettingsSteps`), `docs/deployment.md`
- Create: `internal/store/sharedsettings/store.go`
- Test: `internal/config/issuer_test.go`, `internal/store/sharedsettings/store_store_test.go`, `internal/apitest/cross/settings_api_test.go`

**Interfaces (Produces):**

```go
// internal/config
// Issuer returns public_base_url when set. Unset, it returns the origin of the one listener when the server
// has exactly one, it is TCP on a loopback address, and TLS is off; otherwise an error that names public_base_url.
func (c Config) Issuer() (string, error)

// internal/store/sharedsettings
type Mismatch struct{ Name, Recorded, Mine string }
// Record stores each value and reports the ones that differed from the recorded value, which it overwrites.
func Record(ctx context.Context, db *store.DB, values map[string]string) ([]Mismatch, error)
```

- `public_base_url` must be an absolute `https` URL, or `http` with a loopback host; with no user information, query or fragment; with an empty path or `/`. It is stored without a trailing slash. Anything else fails `config.Load` naming the key.
- The start step records `registration`, `inboxes` and `channel_creation` and logs one line per mismatch at error level with `audit` true, the setting's name and both values (ADR 0005 Decision 19). It never fails the start, so a rolling change of a setting stays possible.
- `registration` unset (ADR 0005 Decision 20) resolves to `enrollment` when `public_base_url` is set to an origin that is not loopback, or when `trusted_proxies` is not empty, whatever the listen address; otherwise by the listen address as Foundation 5 resolves it. `open` is thus the default only for a server that listens on loopback or a Unix socket, has no public origin and trusts no proxy. A configured `registration` always wins.
- A configured `registration: open` on a server that is not local in all three respects (its listen address, its `public_base_url`, its `trusted_proxies`) is honored, and the start step logs one line for it at `warn`, naming the setting and the respect that is not local. A purely local server logs none.
- One case the default cannot see, which this task states in `docs/deployment.md`: a proxy on the same host that rewrites `Host` to a loopback name, with neither `public_base_url` nor `trusted_proxies` set, looks purely local, so the default stays `open`. Such a deployment sets `registration: enrollment`, or one of those two settings, itself.
- A test anywhere in the suite that sets a non-loopback `public_base_url` or `trusted_proxies` and registers without a token sets `registration: open` itself; `StartReal`'s default configuration sets neither.

**Tests**
- `TestConfig_Issuer` (unit): `127.0.0.1:8420` gives `http://127.0.0.1:8420`; `[::1]:8420` and `localhost:8420` default likewise; a Unix socket alone, two listeners, a loopback listener with TLS, and `0.0.0.0:8420` each fail naming `public_base_url`; a set value wins; `http://example.com`, a URL with a path, a query or user information, and a relative URL are refused.
- `TestSharedSettings_Record` (store, both engines): a first call reports nothing; the same values again report nothing; a changed value is reported once and then recorded; two pools recording at once return no error.
- `TestRule_identity_10_SharedAcrossReplicas` (API, `StartRealPair` with `inboxes` differing): the second replica's log has one line at error level with `audit` true naming `inboxes` and both values, and it serves. With `registration` differing the line names `registration`.
- `TestRule_identity_10_DefaultNotLocal` (unit, `config` and `wire`): on `127.0.0.1:8420`, `registration` unset resolves to `open` alone, to `enrollment` with `public_base_url: https://mesh.example`, to `enrollment` with `trusted_proxies` set, and to `open` with `public_base_url: http://127.0.0.1:8420`; a configured `open` wins in every row. The same four rows through `wire.Build`: `kit.Settings.Registration` carries the resolved value. The registration itself is Task A.5's `TestRule_identity_10_Modes`.
- `TestRule_identity_10_ExplicitOpenWarns` (unit for the condition; `StartReal` for the line): `registration: open` with `public_base_url: https://mesh.example`, with `trusted_proxies` set, and on `0.0.0.0:8420` each log exactly one `warn` line at start, naming `registration`; `open` on a purely local server, configured or defaulted, logs none, and so does `enrollment` anywhere.

- [ ] **Step 1:** Write the tests; run `go test ./internal/config/ -count=1`, the store suite, the API package. Expected: failures.
- [ ] **Step 2:** Implement `Issuer`, `sharedsettings`, the start step, the deployment note.
- [ ] **Step 3:** Run; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(config): the issuer setting and shared settings`.

### Task C.3: The Host check on a plain-HTTP loopback listener

**Peer review:** `agentmesh-codex`. **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** Tasks C.1, C.2.

**Proves:** api-35.

**Files:**
- Create: `internal/middleware/hostcheck.go`
- Modify: `internal/httpserver/server.go` (`Deps.IssuerHost`; the chain line between `Operation` and `DeclaredLength`), `cmd/agentmesh-server/serve.go` (each connection carries its listener's kind through `http.Server.ConnContext`)
- Test: `internal/middleware/hostcheck_test.go`, `internal/apitest/cross/hostcheck_api_test.go`

**Interfaces (Produces):**

```go
type ListenerKind int // Unknown (the zero value, checked like PlainLoopback: fails closed), PlainLoopback, Other (never checked: TLS, Unix socket, non-loopback)
func WithListenerKind(ctx context.Context, k ListenerKind) context.Context
// HostCheck refuses, on a PlainLoopback connection, a request whose Host is not allowed.
func HostCheck(issuerHost string) func(http.Handler) http.Handler
// AllowedHost reports whether host (with or without a port) is a loopback IP literal as netip parses it,
// "localhost" in any case, or issuerHost in any case.
func AllowedHost(host, issuerHost string) bool
```

- The refusal (ADR 0005 Decision 15): `validation` (400) with the fixed detail `host not allowed`; on an OAuth endpoint the OAuth error `invalid_request`, written with `problem.WriteOAuth`. The `Host` value is never put in the answer and never logged. It runs before `Bearer`, so no token lookup happens for a refused request.
- Two edges, stated in api-35 (Task C.1): a listener on a wildcard address is kind `Other`, so a connection that reaches `127.0.0.1` through it is not checked; and a path that matches no operation is answered by `Operation` before this step runs.

**Tests**
- `TestRule_api_35_AllowedHost` (unit table): allowed: `127.0.0.1`, `127.0.0.1:8420`, `127.9.9.9`, `[::1]:8420`, `localhost`, `LOCALHOST:1`, the issuer's host with another port. Refused: `evil.example`, `127.0.0.1.evil.example`, `localhost.evil.example`, `localhost.`, an empty value, `127.0.0.1@evil.example`, `0x7f.1`, `[::1`, `2130706433`.
- `TestRule_api_35_HostCheck` (API): on a loopback listener a refused Host gets the refusal on `/livez`, on a bearer operation (with a valid token), and on `/oauth/register` and `/oauth/token` (both as `invalid_request`), and the handler never runs: the refused registration creates no identity. An allowed Host is served.
- `TestRule_api_35_OnlyPlainLoopback` (unit, with `WithListenerKind`): a connection of kind `Other` is never refused; a listener on `0.0.0.0` is kind `Other`, and one on `127.0.0.1` or `[::1]` without TLS is `PlainLoopback`.
- `TestRule_api_35_RequestForms` (API, raw connections): an HTTP/1.0 request with no `Host` is refused; a request in absolute form (`GET http://evil.example/livez`) is judged by the host of its target and refused; the refusal's body and the log hold no byte of the refused value.
- `TestHostCheck_BeforeAuthentication` (unit): the recording authenticator is not called for a refused request.

- [ ] **Step 1:** Write the tests; run `go test ./internal/middleware/ -count=1` and the API package. Expected: failures.
- [ ] **Step 2:** Implement the step, the listener kind, the chain line.
- [ ] **Step 3:** Run; expected: pass.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `feat(server): refuse foreign Host values on a loopback listener`.

### Task C.4: The body bound of the OAuth endpoints

**Peer review:** `agentmesh-agy`. **Database-touching:** no. **Locks:** `dev-stack`. **Depends on:** Foundation 5.

**Proves:** api-20 (the OAuth endpoints' bound).

**Files:**
- Modify: `internal/middleware/bounds.go` (`DeclaredLength` and `BodyRead` take the bound from the operation), `internal/httpserver/server.go`
- Test: `internal/middleware/bounds_test.go`, `internal/httpserver/bodybound_test.go`; `internal/handlers/handlerstest/stub.go` gains fixed answers for the four OAuth operations

**Interfaces (Produces):** `const OAuthBodyBytes = 64 << 10` and `func BodyLimit(op *opmeta.Op, maxRequestBytes int64) int64`, which returns the lower of the two for an OAuth endpoint and `maxRequestBytes` otherwise. `DeclaredLength(maxBytes)` and `BodyRead(maxBytes, timeout)` keep their signatures and call it.

**Tests**
- `TestBodyLimit` (unit): the four cases of OAuth or not and `max_request_bytes` above or below 65536.
- `TestRule_api_20_OAuthBodyBound` (`internal/httpserver`, the real chain over the stub, so it does not wait for Stream A; for each of the four endpoints): a body of exactly 65536 bytes on the wire reaches the stub; 65537 bytes with a declared length are `payload_too_large` before any byte is read; 65537 bytes sent chunked are `payload_too_large`; with `max_request_bytes: 1024` the boundary is 1024 and 1025; `sendMessage` still takes a body above 65536 bytes. Task C.9 repeats the 65537-byte case against the four real endpoints.

- [ ] **Step 1:** Write the tests; run them. Expected: the 65537-byte cases fail.
- [ ] **Step 2:** Implement `BodyLimit`.
- [ ] **Step 3:** Run; expected: pass. The PR shows the failing run first (this closes #4's open point).
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `fix(server): bound the OAuth endpoints' bodies at 64 KiB`.

### Task C.5: Idempotency receipts and the seam's implementation

**Peer review:** `agentmesh-codex` (its note on takeover). **Database-touching:** yes. **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5.

**Proves:** api-51 (the store's rules), api-52, api-73. It carries the fix of the database review's first blocking finding, and of the re-reviews' one: the reclaim judges the row again under its lock.

**Files:**
- Create: `internal/store/idempotency/store.go`
- Modify: `internal/wire/cross.go` (the idempotency line: `ports.NoIdempotency{}` becomes the store), `internal/handlers/kit/kit.go` (`Problem` maps the two errors)
- Test: `internal/store/idempotency/store_store_test.go`, `internal/handlers/kit/kit_test.go`

**Interfaces (Produces):**

```go
const TakeoverAfter = 60 * time.Second // api-51; not a setting, and apart from the retention
type Store struct{ /* db, retention */ }
func NewStore(db *store.DB, retention time.Duration) *Store
func (s *Store) Run(ctx context.Context, r ports.IdemRequest, authorize func(ctx context.Context) error,
	do func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) // ports.Idempotency
```

The algorithm, which the tests pin:

1. `authorize`. Its error is returned and nothing else happens.
2. With no key: `do` in one transaction. A result without a `Problem` commits; a `Problem` or an error rolls back.
3. **The claim**, in a short transaction of its own: insert the receipt with a fresh random `attempt`, and commit. On a unique violation, roll that transaction back (after a failed statement nothing else runs in it), read the existing row in a new transaction, and judge it by these four cases, in this order:
   - *released*: completed longer ago than the retention, or in progress for longer than `TakeoverAfter`. A released key is free (api-51: "the next request with that key runs"), so its operation and request hash are not compared. Go to the reclaim below;
   - another operation or request hash: `ports.ErrKeyMismatch`;
   - completed: return the stored result with `replayed` true;
   - in progress for `TakeoverAfter` or less: `ports.ErrKeyInUse`.
   Both ages are computed in SQL on the database clock, by the statement that reads the row.

   **The reclaim**, in a short transaction of its own (the hook point `idempotency.before_reclaim` is just before its first statement). Lock the row by `id` through `ForUpdate` with `store.LockWait`; a lock timeout means its owner is still inside its mutation transaction, and that is `ports.ErrKeyInUse`. The locking read returns the row as it is now, with both ages computed again, and the row is **judged a second time by the same four cases in the same order**, because its owner may have committed while this request waited for the lock:
   - still released: reset the row to this request (a new `attempt`, this operation and request hash, `started_at` now, the result columns cleared), commit, and go to step 4;
   - completed within the retention (the owner finished during the wait, and step 5 does not change `attempt`): `ports.ErrKeyMismatch` for another operation or request hash, else the stored result with `replayed` true. `do` does not run;
   - in progress for `TakeoverAfter` or less (another request reset it during the wait): `ports.ErrKeyMismatch` for another operation or request hash, else `ports.ErrKeyInUse`.
   Nothing that was read before the lock decides anything, neither the `attempt` nor an age. The second judgment is made in Go on the columns the locking read returned; it does not rely on either engine evaluating a predicate again after a lock wait.

   **No row.** The read after the unique violation, and the locking read of the reclaim, can each find no row: the owner deleted its receipt (step 7) in between. The claim is then tried once more from its insert (the hook points `idempotency.before_claim` and `idempotency.after_conflict` sit before each insert and before each read after a violation). A request that finds no row a second time answers `ports.ErrKeyInUse`; there is no loop.
4. **The mutation transaction** (the hook point `idempotency.before_mutation` is just before it begins). Its first statement locks the request's own receipt through `ForUpdate`: `WHERE id = :id AND attempt = :mine AND completed_at IS NULL`. No row means another request took the key over: return `ports.ErrKeyInUse` without calling `do`. Taking this lock first keeps the Global lock order (the receipt row, then everything `do` locks, the counter last), and the closing update of step 5 then never waits while `commit_order` is held. Then `do`.
5. `do` returned a result without a `Problem`: complete the receipt in the same transaction, on the row already locked, and commit.
6. `do` returned a `Problem`: roll the mutation transaction back, because the refusal may be a failed statement (`ErrNameTaken` is a unique violation, after which Postgres runs nothing more). Then complete the receipt in a transaction of its own, with the problem's code and `errors`, by `UPDATE ... WHERE id = :id AND attempt = :mine AND completed_at IS NULL` and a row-count check; no row updated is `ports.ErrKeyInUse`. This statement and step 7's delete take no `ForUpdate` first: they are the exception the Global Constraint on conditional updates names, since the mutation transaction has ended and only a reclaim's short reset can hold the row. If that transaction fails with `store.ErrCommitUnknown`, the receipt is left as the database has it, as in step 8 (the commit may have landed, and a retry then replays the stored answer). Any other failure deletes the receipt as in step 7, only while it is still in progress, and the request answers the store's error, so no client holds a final answer that was not stored.
7. `do` returned an error (a retryable failure, or an authentication or authorization denial): roll back, then delete the receipt by `id` and `attempt` in a transaction of its own, so a retry runs again. A delete that fails leaves an in-progress receipt, which step 3 releases after `TakeoverAfter`.
8. A commit of unknown outcome leaves the receipt as the database has it: completed when the commit took effect, in progress otherwise, and then released by step 3.

- `kit.Problem` maps `ErrKeyInUse` to `conflict` with `retryable` true and `ErrKeyMismatch` to `conflict` with `retryable` false.
- The receipt stores ids, a seq, a time, a status and a problem code with its `errors`; never a response body. `errors` is a `text` column: it is written and read whole, and no statement compares, sorts or groups by it.
- Two readings of api-51 that this algorithm fixes, listed under "Gaps and contradictions": a released key runs the next request whatever its body; and a key whose owner still holds its receipt's row lock is in use however old it is, because that owner is still running. An owner that commits while a second request waits for that lock is not run again: the reclaim judges the row under the lock and replays the owner's result.

**Tests** (store tag, both engines; `do` inserts one row into a scratch table so its runs can be counted)
- `TestRule_api_51_ReplaySameRequest`: `do` ran once; the second call returns the stored result and `replayed` true.
- `TestRule_api_51_Mismatch`: another operation, and another fingerprint, are `ErrKeyMismatch` without running `do`, for a completed and for an in-progress receipt.
- `TestRule_api_51_ScopedPerIdentity`: two identities use one key independently.
- `TestRule_api_51_ConcurrentSameKey`: two pools, the first held by `hook.Pause` inside `do` until the second has answered `ErrKeyInUse`, then 50 unsynchronized rounds: `do` ran exactly once per round; the other call is `ErrKeyInUse` or a replay. On Postgres the loser's read of the existing row succeeds, which it does not when the claim's transaction goes on after its unique violation.
- `TestRule_api_51_TakeoverAfter60s`: with the first request held at `idempotency.before_mutation` (after its claim, before its mutation transaction) and `started_at` aged 61 seconds by the owner connection, a second request takes the key over and runs. The first, released, finds no row under its `attempt`, answers `ErrKeyInUse`, and its `do` never runs; the scratch table holds one row.
- `TestRule_api_51_OwnerStillRunning`: the first request is held at `idempotency.before_mutation` while the owner connection ages its `started_at` by 61 seconds (no lock is held yet), then released and held again inside `do`, where it holds its receipt's row lock. A second request answers `ErrKeyInUse` within `store.LockWait` plus 2 seconds and runs nothing; the first then completes, and a third request replays its result.
- `TestRule_api_51_OwnerFinishesDuringReclaimWait` (both engines; regression for the re-reviews' blocking finding): the first request is brought, as in the test above, to hold its receipt's row lock inside `do` with `started_at` aged 61 seconds. A second request with the same operation and body reads the row as released and waits for the lock, and the overlap is forced and checked in the terms of the Global Constraint on race tests. The second's hook point `idempotency.before_reclaim` is reached while the first still holds the lock, which fixes that the second judged the row released before the first committed. The first is released from `do` only 500 ms after that, well inside `store.LockWait`, and commits its completed receipt. The second's measured lock wait must then be above zero, so a run in which it did not block fails and does not pass by luck. The second returns the first's result with `replayed` true, the scratch table holds one row, and the receipt keeps the first's `attempt` and result. The same with another body for the second request: `ErrKeyMismatch`, and still one row. The PR shows the test failing (two rows) with the compare on `attempt` alone.
- `TestRule_api_51_ClaimFindsNoRow` (both engines; `hook.Pause` at `idempotency.before_claim` and `idempotency.after_conflict`, the owner connection playing an owner that deletes its receipt): the row deleted between a request's unique violation and its read makes the request try the claim again; it runs `do` once and completes. With the row put back before the second insert and deleted again before the second read, the request answers `ErrKeyInUse`, `do` never ran, and no third insert is tried. The same single retry when the row is deleted while a reclaim waits for its lock.
- `TestRule_api_51_StaleInFlightOtherBody`: a receipt with no live owner (inserted in progress by the owner connection, as a request that died after its claim leaves it) and aged 61 seconds, reused with another operation and body, runs fresh, and the row then holds the new operation and request hash; the same reuse at 59 seconds is `ErrKeyMismatch`.
- `TestRule_api_51_NoTakeoverBefore60s`: at 59 seconds the second request is `ErrKeyInUse`.
- `TestRule_api_51_AuthorizeFirst`: `authorize` runs before `do` on a fresh run and before the result is returned on a replay; when it fails on a replay no result is returned.
- `TestRule_api_51_ExpiredReceiptReclaimed`: with `completed_at` aged past the retention, the same key with another body runs fresh; the table still holds one row for the key. Two requests with one body that reclaim one expired receipt run `do` once in both forced cases: with the first held after it locks the row until the second has answered, the second is `ErrKeyInUse` when its lock wait ends; with the first released while the second waits, the second finds the row in progress under the lock and is `ErrKeyInUse`.
- `TestRule_api_52_RetryableStoresNothing`: after `do` returns an error the receipt is gone and the next call runs.
- `TestRule_api_52_NonRetryableStored`: a result with `Problem` is replayed with the same code and `errors`, and `do` does not run again; a row that `do` wrote before it returned the `Problem` is gone, and the receipt is completed.
- `TestRule_api_52_ProblemAfterFailedStatement` (both engines; regression for the database review's first blocking finding): a `do` whose INSERT fails with a unique violation and which returns a `Problem` gets its receipt stored; a second call replays the same code and `errors`; `do` ran once. The PR shows it failing on Postgres (SQLSTATE 25P02) with the receipt completed inside the mutation transaction.
- `TestRule_api_52_DenialNotStored`: a `do` that returns a `forbidden` or `unauthenticated` problem as its error leaves no receipt, and the next call with the key runs `do`.
- `TestIdempotency_ReceiptLockedFirst`: with a `do` that calls `counters.NextSeq`, the statement log shows the receipt's lock before every other lock and no lock statement after the counter; the closing update follows the counter and touches only the row already locked.
- `TestRule_api_73_ConflictRetryable` (unit, `kit.Problem`).
- `TestIdempotency_TakeoverApartFromRetention`: with a retention of one hour the takeover is still 60 seconds.
- `TestIdempotency_ErrorsOver4000Bytes`: 32 errors with 128-byte names round-trip.

- [ ] **Step 1:** Write the tests; `make store-test-idempotency`; `go test ./internal/handlers/kit/ -count=1`. Expected: failures.
- [ ] **Step 2:** Implement the store, the `kit.Problem` rows, the wire line.
- [ ] **Step 3:** Run; expected: pass on both engines.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `feat(idempotency): receipts with owned completion`.

**State:** a second run with one key is a replay; overlapping runs give one execution, an owner that finishes while a taker waits for its lock included (the taker replays it); a request that died mid-run leaves an in-progress receipt that the next request takes over after 60 seconds, and one that is still running keeps its key; a receipt deleted under a claim costs that claim one retry. All are tested above.

### Task C.6: Idempotent replay across the seven operations

**Peer review:** `agentmesh-agy`. **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** Tasks C.5, A.3, B.2, B.4, B.5, B.6; Joint 2.

**Proves:** api-50 (the seven accept the header), api-51 (replay for current access, through the API), api-52 (a stored refusal is replayed and a denial is not stored, through the API).

**Files:**
- Test: `internal/apitest/cross/idempotency_api_test.go`
- Modify: the seven handlers' `authorize` and body functions where a test fails (each fix reviewed by the handler's owner)

**Tests**
- `TestRule_api_50_AcceptedOnSeven`: each of `createChannel`, `sendMessage`, `subscribe`, `unsubscribe`, `closeSession`, `revokeEnrollmentToken` and `retireIdentity` answers a repeated request with the first status and an equal body, and the mutation happened once (one channel, one message, one audit line of change).
- `TestRule_api_51_FingerprintParts`: the same key with another body, another query, another path (a second channel) and another `Agentmesh-Session` value is `conflict` with `retryable` false.
- `TestRule_api_51_ReplayForCurrentAccess_CreateChannel`: after the creator's entry is removed with `SetACLForTest`, and after the channel is hidden, the replay answers the first status with the receipt `{id}`, the same bytes in both cases.
- `TestRule_api_51_ReplayForCurrentAccess_Send`: the replay carries `thread_root` while the caller may read the root and omits it after `read` is lost; with the message row deleted it still carries `seq` and `created_at`.
- `TestRule_api_51_ReplayAfterAuthorizationLost`: after the caller loses `write`, a replayed send is `forbidden`; with a lapsed session named, `session_lapsed`; from a retired caller, `unauthenticated`. None returns the stored result.
- `TestRule_api_51_ConcurrentSameKeyAPI` (`StartRealPair`): two sends with one new key, one per replica: one 201, and the other either the same 201 or `conflict` with `retryable` true; one message exists.
- `TestRule_api_52_StoredErrorReplayed`: the owner's `unsubscribe` from its inbox with a key answers `conflict` twice with equal bodies.
- `TestRule_api_52_NameConflictReplayed` (both engines; the database review's first blocking finding through the API): `createChannel` with a key and a name that is taken, sent twice, answers the same `conflict` both times, creates no channel, and leaves one completed receipt. The usual refusal that comes from a failed statement is exactly this one.
- `TestRule_api_51_ReplayByDemotedAdmin`: `retireIdentity` and `revokeEnrollmentToken`, each answered once and then replayed by the same administrator after it was removed from `admins`: `forbidden`, and the stored result is not returned.
- `TestRule_api_52_DenialNotStoredAPI`: a `retireIdentity` with a key whose actor is removed from `admins` while the request waits at `identity.retire.before_lock` answers `forbidden`; once the actor is an administrator again, the same key and body run and retire the target.
- `TestRule_api_50_HeaderForm`: a 129-byte key and a key with a control character are `validation`.

- [ ] **Step 1:** Write the tests; run the API package on Postgres and once on Oracle. Record failures.
- [ ] **Step 2:** Fix each in the owning handler.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`, and the package's run on the ADB, mandatory for this task (ADR 0005 Decision 23), with its output in the PR. Reviews; **open the PR** `test(api): idempotent replay across the key-accepting operations`.

### Task C.7: List cursors across the three paged lists

**Peer review:** `agentmesh-codex`. **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** Tasks A.2, A.3, B.2.

**Proves:** api-40, api-41, api-21, glossary-12 (through the API).

**Files:**
- Test: `internal/apitest/cross/paging_api_test.go`
- Modify: the three list handlers where a test fails

**Tests** (each over `listIdentities`, `listChannels` and `listEnrollmentTokens`)
- `TestRule_api_40_Walk`: with `limit=1` over 7 items every visible item appears once, in order; an item created or removed between two pages never makes an item repeat; the last page has no `next_cursor`; every cursor is at most 2048 bytes.
- `TestRule_api_40_PositionOnly`: a cursor issued to an unscoped administrator and presented by a scoped agent yields only what the agent may see; a `listChannels` cursor presented with another `kind` filter yields only that kind; a cursor of another list yields either `validation` or items of the called list that the caller may see, and never anything else.
- `TestRule_api_40_Expired`: a cursor built with `cursor.Encode` 61 minutes before the database clock is `validation` whose error carries `reason: cursor_expired`; one 59 minutes old is accepted.
- `TestRule_api_40_Invalid`: random bytes, a padded encoding, 2049 bytes and a cursor issued in the future are `validation` without that reason.
- `TestRule_api_41_Orders`: identities and channels by name bytes then id; enrollment tokens by id.
- `TestRule_api_21_PageBounds`: no `limit` returns at most 50; 200 is accepted; 0 and 201 are `validation`.

- [ ] **Step 1:** Write the tests; run the API package on Postgres and once on Oracle. Record failures.
- [ ] **Step 2:** Fix each in the owning handler or in `internal/cursor`.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `test(api): list cursors hold a position only`.

### Task C.8: Unsupported inputs against real objects

**Peer review:** `agentmesh-agy`. **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** Tasks A.2, A.6, B.2, B.4, B.6, B.8, B.9.

**Proves:** api-13.

**Files:**
- Test: `internal/apitest/cross/unsupported_api_test.go`

**Tests**
- `TestRule_api_13_Inputs`: one subtest per row of the 501 ledger, against a real channel, session and client: the answer is 501 `not_implemented` naming the input; the same request naming a channel or session that does not exist answers the same 501 (the check precedes every lookup); no row of any table changed.
- `TestRule_api_13_LedgerMatches`: `handlers.Unsupported()` covers exactly the seventeen list inputs of the ledger (an entry with two values counts twice), and the three token-exchange inputs are covered by `TestRule_api_13_TokenExchange`.
- `TestRule_api_13_Operations`: each of the 43 path operations outside the slice answers 501 naming the operation, with a valid token and a body that satisfies its schema.
- `TestRule_api_13_HumansGroupAccepted`: `createChannel` with `{group: humans, permissions: [read]}` answers 201.

- [ ] **Step 1:** Write the tests; run the API package on Postgres and once on Oracle. Record failures.
- [ ] **Step 2:** Fix each in the owning list.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `test(api): unsupported inputs against real objects`.

### Task C.9: The cross-cutting API suite

**Peer review:** `agentmesh-codex` and `agentmesh-agy` (each reads the tests of its own operations). **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (the one Oracle run of its API package). **Depends on:** every handler task (A.2 to A.9, B.2 to B.9, Joint 2).

**Proves:** access-01 (through the API; every operation's refusal), access-40 and access-42 (decision before lookup), delivery-08 (the nine operations), api-02, api-03, api-04 (responses), api-06, api-11, api-72 (name races), glossary-01, glossary-02, glossary-06, glossary-07, glossary-08, glossary-10, log-01, log-02, log-05 (coverage), api-20 (the real endpoints).

**Files:**
- Modify: `internal/apitest/harness.go` (`CheckShape`, called by `Do` on every JSON answer)
- Test: `internal/apitest/cross/access_api_test.go`, `shape_api_test.go`, `sessionheader_api_test.go`, `logging_api_test.go`, `strings_api_test.go`, `races_api_test.go`

**Interfaces (Produces):** `func CheckShape(t *testing.T, operationID string, status int, body []byte)`: fails the test when a JSON answer holds a `null`, an empty string, an empty array other than `items`, `messages` or `acl`, an integer member above 2^53-1, or a time not of the form `2026-12-06T14:03:07.123Z`.

**Tests** (#29's list of twelve is not in the repository; these are rebuilt from its bullets)
- `TestRule_access_42_ForbiddenBeforeLookup`: each of the six administrator operations answers `forbidden` to a non-administrator for a target that does not exist, never `not_found`.
- `TestRule_access_01_EveryOperationRefuses` (the API half of Foundation 5's guard): for each of the 26 operations that has a denial in `internal/access/table.go` (all but the open rows), a caller the table denies gets that operation's refusal, and a count of every table's rows before and after is equal. An operation missing from the test's table fails it.
- `TestRule_access_40_NotFoundBeforeLapsed`: another identity's lapsed session is `not_found`, not `session_lapsed`, on close, touch, receive and watch.
- `TestRule_access_01_Order`: for send, history, subscribe and `getChannel`: outside the scope is `not_found`, worded as an unknown channel, except `send` to an inbox (access-22); unseen is `not_found`; seen without the permission is `forbidden` naming it.
- `TestRule_access_01_ScopeGateOnAdminRows`: an identity made both scoped and administrator by direct statements is refused on every administrator operation.
- `TestRule_access_01_NoShortPages`: `listIdentities` and `listChannels` walked with `limit=1` by a scoped agent never return an empty page before the last.
- `TestRule_access_01_ReceiveWatchFilter`: one table over receive and watch for access-15's three cases.
- `TestRule_delivery_08_HeaderOnNine`: for each of the nine operations: another identity's session and a gone one are `not_found`; a lapsed one is `session_lapsed`; a live one's lease moves; without the header the operation succeeds.
- `TestRule_api_02_IntegerBounds`, `TestRule_api_03_Times`, `TestRule_api_04_Responses`: one request per implemented operation passes the matching part of `CheckShape`; `createChannel` with `acl: []`, an empty list page and a receive with no messages show the three permitted empty arrays.
- `TestRule_log_01_JSONLines`: every line the real server wrote to standard output during this package's requests parses as one JSON object.
- `TestRule_api_11_NewCodes`: `conflict`, `session_lapsed` and `replaced` each appear with the status and `retryable` of api-11's table.
- `TestRule_api_06_OperationNames`, `TestRule_log_02_Fields`: a send naming a session logs `operation` `send_message`, `identity`, `session`, `channel` and no email; a refused request logs its `code`.
- `TestRule_log_05_Coverage`: `create_identity`, `retire_identity`, `reset_credential`, `register_client`, `update_client`, `create_enrollment_token` and `revoke_enrollment_token` each write exactly one line with `audit` true, the actor, the target and the outcome; a refused attempt writes one with the refusing code.
- `TestRule_glossary_01_NoNul`, `TestRule_glossary_02_Lines`, `TestRule_glossary_07_ByteBounds`: a NUL, a control character in a line, and a value within `maxLength` but over its byte bound are each `validation`, never truncated, on one JSON operation of each stream.
- `TestRule_glossary_06_EmptyOptional`: `subject: ""` on a send and `hint: ""` on an open are stored as absent and never returned.
- `TestRule_glossary_10_IdsNeverReused`: after a retirement hides an inbox and a new identity takes a new inbox, no id of the hidden rows is issued again. `TestRule_glossary_08_ReferencesById`: messages and ACL entries refer to identities by id (a retired identity's messages still resolve to its name).
- `TestRule_api_20_OAuthBoundReal`: 65537 bytes to each of the four real OAuth endpoints are `payload_too_large`.
- `TestRule_api_72_NameRaces` (`StartRealPair`): two `createChannel`, two `createIdentity` and two `registerClient` requests for one name, one per replica, one side held at its `before_lock` point until the other has answered: exactly one succeeds each time.
- `TestWatch_HeldAfterTokenDies` (pins the bound of the accepted risk, ADR 0005 Decision 24): a watch is held with a server token that then dies, once by `resetCredential`, once by `updateClient` and once by `revokeToken`. The held watch still answers, with a `timeout` or with a wake that carries only `highest_seq`, `count` and `channels`; it never runs past its `timeout`; and the next `receive`, `watch` or `whoami` with that token is `unauthenticated`.

- [ ] **Step 1:** Write `CheckShape` with its own unit test (`TestCheckShape`, over recorded good and bad bodies), then the tests; run the API suite on Postgres and once on Oracle. Record failures.
- [ ] **Step 2:** Fix each in the owning handler; a shape failure found by `CheckShape` in another package's tests is fixed there.
- [ ] **Step 3:** `make check CHECK_BASE=origin/part-2`, and the package's run on the ADB, mandatory for this task (ADR 0005 Decision 23), with its output in the PR. Reviews; **open the PR** `test(api): cross-cutting rules through the API`.

### Task C.10: CATS joins the Done gate; `-count=1` in the suite recipes

**Peer review:** `agentmesh-agy` (it built the CATS scaffolding). **Database-touching:** no. **Locks:** `dev-stack`, `test-adb` (a `Makefile` change selects every suite). **Depends on:** the CATS scaffolding merged into `part-2`; Tasks A.6, A.12, B.2.

**Proves:** nothing by rule; the reset design's gate ("CATS for the changed operations").

**Files:**
- Modify: `Makefile` (the API row also runs `cats`; `-count=1` in the store and API `gotestsum` arguments), `scripts/cats.sh`, `api/cats.properties`, `scripts/tests/cats.test.sh`, `docs/deployment.md` or the gate's own document
- Create: `scripts/tests/testdata/cats/` (recorded CATS reports: one clean, one with an error, one empty; each scrubbed before it is staged, see below)

**What it does**
- `make cats` starts the server binary on the local Postgres with a run-scoped schema and a bootstrap file, generated for the run, that declares one administrator agent whose secret file is created with mode 600 in the run's temporary directory; obtains a token with `client_credentials`; runs CATS 15.6.0 or newer over the 26 operations; writes the full report to a file and prints run, passed and failed counts with the failing test names.
- A CATS report holds request headers, so the full report holds the administrator's bearer token and local paths. `make cats` writes it under the run's temporary directory with mode 600, or to an ignored path, and never under a tracked one.
- The three recorded reports are scrubbed of every secret of the Global Constraints' list (values of the five prefixes and client assertions), `Authorization` values, absolute home paths and host names before they are staged. CATS runs `registerClient`, `createIdentity` and `openSession`, so a report can hold `amreg_` and `amres_` values and a client assertion as well as the administrator's token. `scripts/public-scan.sh` and `scripts/sentinel-scan.sh` run over them, and the PR shows both results.
- A path operation outside the slice is run for its 501 only. Each ignored finding is a line in `api/cats.properties` with its reason.
- The selection map's API row runs `cats` after `api-test`, on Postgres only.

**Tests** (`make scripts-test`)
- The harness self-test over recorded output: the clean report exits 0; the report with an error exits non-zero and prints the failing name; the empty report (CATS ran nothing) exits non-zero; an interrupted run removes its temporary directory and stops its server (a `trap` test); the full report of a run has mode 600 and sits outside the tracked tree; no file under `scripts/tests/testdata/cats/` holds an `amtok_`, `amsec_`, `amenr_`, `amreg_` or `amres_` value, a client assertion (a `client_assertion` value, or a compact JWS that begins `eyJ`), a `Bearer ` header value, or a path under a home directory; and a scratch copy of the clean report with one planted value of each of those kinds fails that check, kind by kind, so the check is itself tested.
- `scripts/tests/selected-map.test.sh`: a change under `internal/handlers/chat/` prints `api-test` and `cats`.
- `scripts/tests/selected-map.test.sh` gains a case: the `gotestsum` arguments that `make -n store-test` and `make -n api-test` print contain `-count=1` (regression for #47: a gate log could show `(cached)` packages).

- [ ] **Step 1:** Extend the script tests; `make scripts-test`. Expected: failures.
- [ ] **Step 2:** Implement the script changes and the two `Makefile` edits.
- [ ] **Step 3:** `make scripts-test` (the harness self-test; report its result in the PR); `make cats` (report its three counts); `make check CHECK_BASE=origin/part-2`.
- [ ] **Step 4:** Reviews; **open the PR** `build(gate): CATS in the Done gate and uncached suite runs`.

**State:** a second run uses a new run id; an overlapping run is prevented by the `dev-stack` lock and, on one machine, by the run-scoped schema and a free port; a failed run's leftovers (schema, server process, temporary directory) are removed by the trap and by `make db-reset`.

### Task C.11: Refuse a bracketed host in the URL query form (#47)

**Peer review:** `agentmesh-codex`. **Database-touching:** yes (an engine module). **Locks:** `dev-stack`, `test-adb`. **Depends on:** nothing; it may run beside Foundation.

**Proves:** nothing by rule; a regression test for #47.

**Files:**
- Modify: `internal/store/pg/check.go`
- Test: `internal/store/pg/check_test.go`

**Tests**
- `TestCheckConnect_BracketedQueryHost` (regression; the PR shows it failing first): `postgres://u@/db?host=[::1]`, `?host=%5B::1%5D` and `?host=[::1]:5432` are refused by `CheckConnect` with the message the key=value form `host=[::1]` gets; `?host=::1` keeps its present answer.
- `TestCheckConnect_EmptyHostMessage`: `host= sslmode=verify-full` is refused with a message that names the empty `host` value (the second #47 note on this file).

- [ ] **Step 1:** Write the tests; `go test ./internal/store/pg/ -run TestCheckConnect_ -count=1`. Expected: the new cases fail.
- [ ] **Step 2:** Fix `queryPairs` and the message; search `internal/store/ora` for the same pattern and list the result in the PR.
- [ ] **Step 3:** Run; expected: pass. `make check`; reviews (`oracle-db-admin` included); **open the PR** `fix(store): refuse a bracketed host in a URL query`.

### Task C.12: The rest of #16: a visible outage and bounded reads on a silent peer

**Peer review:** `agentmesh-agy` (it changed the poller's stop for #45). **Database-touching:** yes (the store's connections, an engine module, the applier). **Locks:** `dev-stack`, `test-adb`. **Depends on:** Foundation 5 (its gate uses `CHECK_BASE`, and Foundation 2 edits `internal/store/store.go` before it). Only Close 1 waits for it; `agentmesh` starts it as soon as Foundation 5 has merged, because every handler task from then on puts queries on the runtime pool.

**Proves:** nothing by rule; regression tests for the four open items of #16. The outage becomes visible in the log: a health field for it waits for the health rules, which are outside the slice. Its two watch items (read state after subscribing; cap the subscriptions and always cancel) are Task B.9's.

**Files:**
- Modify: `internal/store/wake/wake.go` (the repeated warning), `internal/store/bound.go` and `internal/store/store.go` (the abort for a pooled call; `Open`'s ping), `internal/store/applier/applier.go`, `internal/store/ora/ora.go` (its comment says the abort is armed by the wake poller only)
- Move: `frozenConn` from `internal/store/wake/wake_store_test.go` to `internal/store/storetest` (a socket a test can freeze, passed through `store.OpenForTest`)
- Test: `internal/store/wake/wake_store_test.go`, new `internal/store/silentpeer_store_test.go`, `internal/store/applier/applier_store_test.go`

**What it does**
- **The outage warning repeats.** Today a failed poll logs one `warn` line and the poller then stays silent for as long as the outage lasts. It logs the line again every `wake.OutageRepeat` (60 seconds) while the outage lasts, with the number of failed polls and the outage's age, and one `info` line when a poll succeeds again.
- **A slow dial is tested inside the dial.** `TestWake_SlowConnect` delays before `Conn()`, not inside the driver's dial. The new test holds the first bytes of the connection in `frozenConn`.
- **The read abort covers the runtime pool.** go-ora reads the reply to a break with no deadline, so on a silent peer a call outlives its context; `store.SessionAbort` is armed today for the poller's pinned session only. After this task a call on the runtime pool whose context has ended closes its session's sockets once `store.AbortGrace` has passed (the poller's 1500 ms constant moves to `internal/store`): the call returns a `LostConnection` class error and the pool discards the session. No read or statement timeout is added to the DSN; part 1's comment on `ora.DSN` gives the reason. On Postgres nothing changes: pgx sets a socket deadline when a context ends.
- **What an abort does not do** (the database re-review). An abort closes the client's sockets only. The Oracle server session goes on with its statement, and keeps every lock its transaction holds, until the server notices the closed socket: at once when the close reaches it, and on a peer that is truly silent only through dead-connection detection. A session aborted while it holds `commit_order` or a receipt row therefore stalls the others for that long, and an orphaned server session counts against the ADB's session limit until the server cleans it up; the half that `PairSessionBudget` leaves free is the room for that. An aborted DDL statement of the applier may run to its end on the server after the abort.
- **The applier and `store.Open`'s ping are covered too.** `Open` pings after the connector has disarmed its handshake guard and before anything else is armed; the applier's statements run with no abort at all.

**Tests** (store tag, both engines; on Postgres the three silent-peer tests pass before the change and stay green, on Oracle they fail before it, and the PR shows that run)
- `TestWake_OutageWarningRepeats` (the interval shortened through the poller's test hooks): over an outage of three intervals the line appears at least three times with a rising count and never faster than the interval; one recovery line follows.
- `TestWake_SlowDial`: with the first bytes of a new connection held longer than `QueryTimeout` and shorter than `ConnectTimeout`, the poller connects and delivers the next event; held past `ConnectTimeout`, the connect fails within `ConnectTimeout` plus `AbortGrace` plus one second.
- `TestStore_ReadEndsOnSilentPeer`: with the runtime pool's sockets frozen during a query, a call under a 1-second context returns within 1 second plus `AbortGrace` plus one second, with a `LostConnection` class on Oracle; after the thaw the next call on the pool succeeds on a new session.
- `TestOpen_PingOnSilentPeer`: with the sockets frozen after the handshake, `store.Open` returns an error within its ping bound plus `AbortGrace` plus one second.
- `TestApplier_SilentPeer`: the same bound for an applier statement; the lease it held is left to expire. After the thaw and the lease's expiry the test runs the apply again, and it ends with the catalog of a fresh apply. The orphaned statement may still hold its lock then (ORA-00054) or may have created its object (ORA-00955): the first must end as the applier's own lock-wait error and succeed on a further run, and the second must count as done at the resume point once the catalog confirms the object, which is part 1's catalog-checked resume. The test freezes the sockets during a table or an index statement. Part 1's refusals at the resume point stay as they are and are not weakened here: an object the catalog shows differing from its statement (`CatalogMismatchError`) and a check constraint whose predicate cannot be compared (`UnverifiedCheckError`) still stop the apply and name the statement, so an orphaned check-constraint statement that completed is left to the operator, and the PR says so. Any other lasting failure of the rerun is this task's to fix.
- `TestStore_AbortOnce`: aborting a session twice closes it once; a call that ended in time arms nothing, and its session returns to the pool.

- [ ] **Step 1:** Read `store.SessionAbort`, the connector and the pool's use of contexts, and post where the abort is armed for a pooled call (the connector is the expected place) before writing it. Confirm dead-connection detection in the same post, since this plan did not check it: how the test ADB notices a client whose socket closed and one that went silent, whether go-ora honors an `EXPIRE_TIME` in the connect descriptor the operator supplies and whether that changes the answer, and the time measured from an abort until another session can lock a row the aborted session held. The outcome is recorded and not acted on here: the PR, #16 and `docs/deployment.md` state the measured bound and whether a descriptor setting shortens it, and this task adds nothing to the DSN. Write the tests; `make store-test`. Expected: the Oracle halves of the three silent-peer tests and both wake tests fail.
- [ ] **Step 2:** Implement the four items.
- [ ] **Step 3:** Run; expected: pass on both engines. Search for the pattern elsewhere: `rg -n 'PingContext|\.Conn\(' internal cmd`, and list every connection that is still outside the abort in the PR.
- [ ] **Step 4:** `make check CHECK_BASE=origin/part-2`; reviews (`oracle-db-admin` included); **open the PR** `fix(store): bound reads on a silent peer and repeat the outage warning (#16)`.

**State:** an abort closes one session's sockets and the pool replaces the session; a second abort of the same session does nothing (`TestStore_AbortOnce`); aborts of different sessions are independent; what a failed run leaves is a discarded session and, for the applier, a lease that expires. On Oracle it can also leave a server session that holds its locks until the server notices the closed socket, and a DDL statement that completes after the abort; the next apply resumes over either (`TestApplier_SilentPeer` runs it).

---

## Close (`agentmesh`)

### Close 1: Housekeeping before the branch review

**Peer review:** `agentmesh-agy`. **Database-touching:** no. **Locks:** `dev-stack`. **Depends on:** every task above.

**Files:**
- Create: `internal/wire/wire_test.go`
- Modify: `docs/deployment.md`, `README.md` where they describe what the server does

- [ ] **Step 1: Nothing is left unwired.** Write `TestWire_NothingUnwired`: the `App` that `wire.Build` returns holds neither `ports.NoSessions` nor `ports.NoIdempotency`, `handlers.Implemented()` has exactly the 26 operationIds and `getLiveness`, and `handlers.Unsupported()` covers the ledger's seventeen list inputs. `rg -n 't.Fatal\("fixture:' internal/store/fixture` prints nothing.
- [ ] **Step 2: The rule ledger.** Run `rg -o --no-filename 'func (TestRule_[a-z]+_[0-9]+)' -r '$1' --glob '*_test.go' . | sort -u` and compare it with the 182 rules of the slice (the inventory's IN and PART lists, api-35 and identity-72): every rule has a test; every test name's rule exists in `docs/contract/`. Post the two lists' difference, which must be empty except `TestRule_access_50` and `TestRule_health_03`, which part 1 left as unit tests of rules outside the slice.
- [ ] **Step 3: Issues.** Open one issue for the rows that grow until the maintenance slice (expired server tokens, gone sessions, hidden inboxes and their messages, completed receipts, revoked credentials and enrollment tokens), citing ADR 0005 Decision 12 and #23. Sessions and subscriptions per identity are capped by Tasks B.11 and B.12 (ADR 0005 Decisions 48 and 49); the same issue records what stays unbounded: lapsed and closed session rows until the maintenance slice, and subscriptions to deleted channels, which are not counted and cannot be unsubscribed. Move #2's notes on tables outside the slice (tasks, memories, search, statuses, origin, retention) to a new issue and close #2 with a link. Close #4, #16, #24, #26, #27, #29, #52 with the PRs that resolved each, once those are on `part-2` (#16: Tasks B.9 and C.12).
- [ ] **Step 4: Documents.** `docs/deployment.md` lists every setting of Foundation 5 with its default and bounds, the bootstrap file, the `admin` commands, that replicas must share `registration`, `inboxes` and `channel_creation` and what a mismatch logs, the default of `registration` when the server is not purely local, that a bootstrap `admins` reference is added again at every start and how to turn that off, that the removal of a bootstrap administrator therefore does not survive the next start of any replica, and that what makes a removal stick is retiring the identity, resetting its credential, or removing the reference from every replica's file; the row of `registration_token_grace_minutes` and the recovery sentence (Task A.15); Task C.2's note on a same-host proxy that rewrites `Host` (the default of `registration` stays `open` there, so the deployment sets it); and the send rate measured on the ADB in Task B.4. Check each statement against the code (`config.keys`, the command table) or the measured output; run `scripts/public-scan.sh`.
- [ ] **Step 5:** `make check CHECK_BASE=origin/part-2`; reviews; **open the PR** `chore(part-2): wiring check, ledger check and documents`.

### Close 2: The whole-branch review and the release check

**Depends on:** Close 1. **Locks:** `merge-main`, `dev-stack`, `test-adb`, claimed in that order and released in reverse.

- [ ] **Step 1:** Freeze `part-2`: post the SHA and its tree on general/agentmesh; no merge into `part-2` until this task ends.
- [ ] **Step 2:** `git fetch origin && git merge origin/main` into `part-2` if `main` moved; resolve with the owners; re-freeze.
- [ ] **Step 3:** `make release-check` on the frozen SHA: every suite on both engines, the API suite on Postgres and on the ADB, CATS, and the live shutdown test (ADR 0004). Report the SHA, the suites, the exit code and the summary.
- [ ] **Step 4:** Dispatch the whole-branch review once (`branch-reviewer`), with the file list, `git diff --stat origin/main...part-2`, the diff split per task at no more than 15 KB a file, this plan, the inventory and ADR 0005; and the canonical `security-reviewer` and `oracle-db-admin` over the same frozen diff. Ask each for at most 90 lines of `file:line` findings with the long form written to a file.
- [ ] **Step 5:** Fix blocking findings as new task PRs into `part-2` under the usual flow; re-run Step 3 on the new SHA; re-review only what changed.
- [ ] **Step 6:** Report to Eric: the SHA, the release-check result, the three verdicts, the open findings he must rule on, the issues opened in Close 1, the two accepted risks (unsigned cursors, ADR 0005 Decision 10; a watch held after its token dies, Decision 24), the accepted risks of the two configurations of the registration access token's window (Decision 43: the two of "window on" and the one of "window off"), and that mixed settings log an error and do not refuse (Decision 19). Eric decides the merge into `main`; no agent merges it.

---

## Self-Review

**Spec coverage.** The part 2 section of the spec, line by line:

| Spec statement | Task |
|---|---|
| The 26 operations | the Operations ledger |
| `openapi.yaml` unchanged except where a ruling changes it; other operations answer 501 | C.1; Foundation 5; C.8 |
| Unimplemented inputs answer 501 naming the input | the 501 ledger; C.8 |
| `general` created once behind a marker; the bootstrap apply guards the same race | B.1, B.2; A.12 |
| Retirement revokes credentials, registration access tokens, server tokens and bound enrollment tokens, tested on two replicas | Joint 2, Joint 3 |
| The store for identities, channels, messages, sessions and delivery on both engines | Foundation 1, A.1 to A.3, B.1, B.3, B.5 to B.9 |
| The bootstrap file's entries and the entries that fail the start | A.11, A.12 |
| The bootstrap file and the `admin` command share one code path | the operation-level store functions; A.12, A.13 |
| Rule tests on both engines, CATS in the gate, the security and Oracle reviews | "Rule tests and engines"; C.10; every task's review line |
| A whole-branch review and release-check before the merge | Close 2 |

**Rule coverage.** Checked by script when this plan was written, and again after its revision for the reviews: each of the 116 IN rules, the 64 PART rules and api-35 appears on a **Proves** line or in the list of rules part 1's tests keep proving; each has a test named `TestRule_<area>_<NN>` in this plan or in part 1; and no rule of the 139 out-of-slice list appears on a **Proves** line. identity-72 was added afterwards (ADR 0005 Decisions 41 to 47) and is on the **Proves** line of Task A.16.

**Type consistency.** Names used across tasks and defined once: `kit.LockCaller`, `kit.Session`, `kit.Deps.Idem`, `idrow.LockLive`, `ports.IdemRequest`, `ports.IdemResult`, `ports.NewChannel`, `access.ChannelFacts`, `access.MayRead`, `access.FilterChannel`, `cursor.Position`, `CreatedAgent`, `EnrollToken`, `delivery.WatchQuery`, `delivery.Wake`, `messages.Message`, `store.SessionGrace`, `ports.ChannelCreator`. Hook point names are `<area>.<operation>.before_lock`, and the named ones: `messages.append.before_counter`, `identity.assertion.before_record`, `delivery.subscribe.before_channel_lock`, `identity.register.before_spend`, `idempotency.before_mutation`, `idempotency.before_claim`, `idempotency.after_conflict`, `idempotency.before_reclaim`.

**Proportion.** The plan is long because 26 operations, 182 rules and three agents in three harnesses each need self-contained tasks; code blocks hold signatures and types only, and no function body is written out.

### Gaps and contradictions found in the frozen inputs (listed, not resolved)

- Resolved by the lead, for Eric to overrule: the #123 design says a replica of the earlier build may keep serving after `0003` is applied; `docs/deployment.md` says to stop every replica before an apply. Task A.15 follows `docs/deployment.md`.
- Resolved by the lead, for Eric to overrule (ADR 0005 Decision 49): resuming a lapsed session at the session cap is refused, though the option put to Eric said resuming is never refused.

Items 2 to 8 were confirmed by Eric on 2026-12-12 as ADR 0005 Decisions 25 to 28; where an item below says a PR "asks Eric", read it as citing that decision.

1. **The ten questions of the first draft are decided** (ADR 0005 Decisions 15 to 24; "Decided" above). They are no longer gaps.
2. **identity-28's `aud`, required claims and `nbf`.** The plan's security review asked for them and no ADR decision covers them. Task C.1 writes the sentence and its PR asks Eric to confirm it. The plan reads "its `aud` is the issuer identifier or token endpoint URL" as exactly one value, so an array that also lists another audience is refused; narrowing further, to the issuer alone, would need a ruling.
3. **api-51, a released key and a different body.** The rule says a key in progress for more than 60 seconds "is released, and the next request with that key runs". This plan reads a released key (stale in flight, or completed past the retention) as free, so the next request runs whatever its operation or body. Before 60 seconds a different body is a mismatch.
4. **api-51, a request still running after 60 seconds.** The mutation transaction holds its receipt's row lock (the database review's lock order), so a second request cannot take the key while the first still runs; it answers `conflict`, retryable. The rule's letter would let it run. When the first request commits while the second waits for that lock, the second is answered with the first's result (Task C.5 judges the row again under the lock).
5. **ADR 0005 Decision 12 says an expired receipt is reclaimable "inside the request transaction"** and the purge runs "on the token endpoint's path". The receipt is reclaimed in the claim step's own short transaction, on the request's path. The purge stays on the token endpoint's path only, although assertions are now also recorded at the revocation endpoint. Task C.1's PR asks Eric to confirm both departures; confirmed, they become a line under Decision 12 in that PR.
6. **An assertion is spent when it is accepted,** even when the endpoint's own transaction then fails. identity-28 says only that a seen `jti` is refused. A client that retries after a 503 must therefore sign a new assertion; Task C.1 writes that into the `issueToken` description and its PR asks Eric to confirm the reading.
7. **ADR 0005 Decision 17 leaves two things open.** What the start does when a file's `admins` reference names an identity retired since: chosen here, log it at `warn` with `audit` true, skip it and continue. And the rule text: identity-62 says a second start changes nothing, so Task C.1 writes the exception into identity-62 and identity-68 and its PR shows Eric both sentences.
8. **A denial inside `do` is never stored** (the Stream A review, item 5). api-52 says a non-retryable error is stored for a key; this plan reads authentication and authorization denials as outside that, because a stored `forbidden` would outlive the access change that caused it. Task C.1 adds the sentence to api-52 and its PR asks Eric to confirm it, as it does for the two api-51 readings above.
9. **#29's list of twelve API tests is in a file outside the repository.** Task C.9 rebuilds it from the issue's bullets; whoever holds the file should compare.
10. **The inventory's reference to the part 1 plan says the human columns arrive in part 2;** Ambiguity 6, confirmed, leaves them out. Followed.
11. **Numbers no input rules on,** chosen here: `iat` and `nbf` skew 60 seconds; 16 watches per identity and 4096 per replica; `store.LockWait` 5 seconds; `jti` purge batch 100 and bound one second; the bounds of the new settings; a 1 MiB bootstrap file; `tokens.MaxLifetime` 24 hours; the outage warning's repeat of 60 seconds; IN lists padded to 10, 100 and 1000; the 2-second threshold of the ADB measurements; a pair's session budget at half the ADB's limit.
12. **Forms no input rules on,** chosen here: the session id as the decimal row id; the batch token as `<session>.<batch>`; the `amres_` prefix of a resume token; the setting names `registration`, `bootstrap_file` and `public_base_url`; exit statuses 0, 1 and 2 of the `admin` commands; the host commands' JSON output; a message's size for the 1 MiB batch bound, stored as `messages.size_bytes`; the OpenAPI extension `x-secret` that marks a schema member as a secret.
13. **The schema departs from the inventory's proposal** in the ways listed under Foundation 1, and from #2's notes on expression indexes and binary hashes. The `oracle-db-admin` review of this plan accepted the departures, with the CHECKs and the index change it asked for.
14. **`FOR NO KEY UPDATE` on Postgres.** The database review said to consider it. It is adopted in Foundation 2, so that a held row blocks a child insert on neither engine; it changes part 1's `ForUpdate`.
15. **Lease renewal and an armed watch.** delivery-03 says the lease runs from the last activity and delivery-36 says an armed watch is activity for as long as it is armed; this plan reads the two together as "a renewal never shortens a lease an armed watch set" (Task B.6).
