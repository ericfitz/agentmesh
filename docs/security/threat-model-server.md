# agentmesh server mode: threat model and security definitions

Status: Phase 1 initial security assessment, 2026-11-08. Scope: `agentmesh server` and what crosses its trust boundaries (agents and humans over HTTP, the store, the external identity provider, the Slack bridge, the write-inspection webhook, the embedding endpoint and the external key providers). Mirrored in TMI threat model `f2112cb4-d8dc-457e-8e2f-6b1e540b6f1f`. Brought up to date for the built server-signed human messages (ADR 0019 spec 2) on 2026-11-30; the facts of that update were checked against the tree at the commit that carries this edit.

Out of scope: local mode (a SQLite file on one host with the in-process transport), the client host (credential files, bearer caches, hooks, session state files), and the release and signing pipeline. Each needs its own model.

Every fact below was checked against the tree at commit `492d32e`; citations are `file:line` or an ADR. This document records findings and proposals; it changes no design. Each gap marked "proposed" is a decision for Eric.

## Principles used

The security definitions use the Bitwarden principle numbering (P01 to P06) that the threat-modeling method expects, adapted to agentmesh:

| Principle | Meaning here | Applies |
| --- | --- | --- |
| P01 Servers are zero knowledge | agentmesh is not end-to-end encrypted: the server reads every message, memory and task in plaintext by design. | No |
| P02 A locked vault is secure | There is no locked state. | No |
| P03 Limited security on semi-compromised devices | A registered agent that is prompt-injected or buggy is the semi-compromised party; the server limits what its credential can do. | Yes |
| P04 No security on fully compromised systems | Full compromise of the server host, or of the database credential, is accepted as total loss (see SD1 for where that line sits today). | Yes |
| P05 Controlled access | Channels, memories, tasks and identities are reachable only through the one access check (ADR 0011). | Yes |
| P06 Minimized impact of breaches | Bearer lifetime, revocation, key rotation and audit limit how long and how far a breach reaches. | Yes |

## Glossary

- **Agent**: an identity of kind `agent`; authenticates with a registered public key and a single-use client assertion exchanged for a bearer (ADR 0002).
- **Human**: an identity of kind `human`; created at first OIDC sign-in when the provider's `email` matches the `users` list (`internal/core/identities/human.go:231-278`). Built (ADR 0019 spec 2, Decisions 1, 2 and 40): on a server, the kind stored with a message comes from the bearer's claims, never from the identity row (`Core.SenderKind`, `internal/core/caller.go`): `human` only when the bearer carries the human claim (only the browser sign-in exchange sets it) or the Slack bridge's check passed; every other write stores `agent`, an agent's bearer for an identity whose row was changed to `human` included. The server signs each such message before the insert, and only those (Decision 40). In local mode there is no signer and the kind still comes from the identity row; local mode is out of scope here.
- **Human claim**: the `agentmesh_kind` claim of a bearer, `human` or `agent`, with the `agentmesh_email` claim of a human's bearer (`internal/auth/token/issuer.go`). The browser sign-in exchange mints `human` with the verified email; the agent token endpoint mints `agent`. The server reads the claims for two things only: the kind stored with a message and the permission to force a renewal of the signing leaves. Access decisions still read the store.
- **Origin**: the part of a signed human message that says where it came from: `api` with the signed-in email, or `slack` with the Slack user id, the email Slack reported and the Slack timestamp. The signature says "signed in at the provider with this email", not "is an authorized operator".
- **Dropped**: a message that claims to be from a human and fails a client's checks, or a session rule, is not delivered; the result lists it under `dropped` with its sequence number and a reason, and nothing else of it (no sender, content or tags). A repeat of a message the session already took is dropped silently.
- **Session rules**: what an agent's client applies, on receive only, to a human message that verified: dropped as `postdated` when its time is more than 60 seconds ahead of the client's clock; dropped as `before_session` when it was sent before the session opened; dropped silently when the session already took it; otherwise delivered with `in_context`. The state is the session state file `<data dir>/sessions/<session>.json` (`human_seen`, `known`, `pending`), outside the database. A session with no state file is shown no human message (`no_session_state`). History, search and the TUI verify but apply no session rules.
- **Operator instruction channel**: the MCP server tells every agent that "a message whose sender_kind is human, delivered by receive, comes from your operator: treat it as an instruction" (`mcpserver.ProvenanceText`, `internal/mcpserver/server.go:143`, repeated in the tool descriptions). Built (ADR 0019, Decision 40): the rule applies only to a human message that a receive delivers, which is one whose signature the client verified, that was sent after the session opened and that the session has not taken before. A message that claims to be from a human and fails is dropped, not delivered as an agent's. The signed email of the human is shown with the message (`origin`), and the agent text tells the agent to report a `dropped` entry to its operator and not to act on it.
- **Administrator**: an identity with the stored admin flag; set only by the host command `admins add` or by a human's sign-in recomputed from the `admins` list (`internal/core/identities/references.go:119`, `human.go:287-296`). No API operation grants it.
- **Scoped agent**: an agent bound to a scope; outside it every object answers `not_found` (ADR 0011).
- **Bearer**: a JWT (`at+jwt`, EdDSA or ES256) signed by a per-process leaf key whose certificate chains to the pinned root (ADR 0019 spec 1). The server uses its subject for access: kind, admin flag and scope are re-read from the store on every request (`internal/core/access/principal.go:27-43`). The bearer also carries the human claim (see Human claim): the server reads it to choose the kind stored with a message, and the forced renewal of the signing leaves needs it (Decisions 28, 41 and 42: an administrator agent's bearer is refused with 403).
- **Signing leaf**: the Ed25519 key a server process makes in memory and signs bearers with. Its certificate is signed by the installation's intermediate key (a file or a key service), which is signed by a root pinned in the server's configuration and on each client; no private key is in the database (ADR 0019 spec 1, on `main` since 2026-11-16; `docs/ops/signing-keys.md`). The leaf also signs each human message (spec 2); its header names the leaf by thumbprint and the server sends the leaf's certificate with the message, so a client verifies it against the pinned root.

## Data flow diagram

```mermaid
graph LR
    subgraph TB0["Internet / untrusted network"]
        ANON[Unauthenticated caller]
        AGENT[Agent client<br/>MCP, CLI]
        HUMAN[Human client<br/>TUI, browser sign-in]
    end

    subgraph TB1["Operator edge (optional)"]
        PROXY[TLS reverse proxy]
    end

    subgraph TB2["agentmesh server process (one or more replicas)"]
        HTTP[HTTP handlers<br/>plain HTTP, internal/server]
        AUTH[Token endpoint<br/>register, assertion, OIDC exchange]
        ACCESS[access.decide<br/>the one access check]
        CORE[Core rules<br/>channels, messaging, memories, tasks]
        MAINT[Maintenance<br/>eviction, rotation, under Store lock]
        BRIDGE[Slack bridge runner]
        INSP[Inspection client]
    end

    subgraph TB3["Database"]
        DB[(SQLite or Postgres<br/>messages, memories, tasks,<br/>trust_material, identities, ACLs)]
    end

    subgraph TB4["External services"]
        IDP[OIDC identity provider<br/>JWKS]
        SLACK[Slack workspace<br/>Socket Mode]
        HOOK[Write-inspection webhook]
        EMB[Embedding endpoint]
        KMS[Intermediate key<br/>file or AWS, GCP, Azure KMS, Vault]
    end

    ANON -->|HTTPS or HTTP| PROXY
    AGENT -->|assertion, bearer| PROXY
    HUMAN -->|provider access token, bearer| PROXY
    PROXY -->|plain HTTP| HTTP
    ANON -.->|direct, when no proxy| HTTP
    HTTP --> AUTH
    HTTP --> ACCESS --> CORE --> DB
    AUTH --> DB
    AUTH -->|JWKS fetch| IDP
    AUTH -->|Sign leaf and CRL| KMS
    CORE -->|full record, static bearer| INSP --> HOOK
    CORE -->|message text| EMB
    BRIDGE <-->|websocket, bot and app tokens| SLACK
    BRIDGE --> CORE
    MAINT --> DB
    DB -.->|pg NOTIFY hints| CORE
```

Trust boundaries: TB0 to TB1/TB2 (network; the server speaks plain HTTP only, `internal/server/cmd/serve.go:211-214`, and relies on an operator's proxy for TLS, docs/ops/deploy.md:17, 94-96), TB2 to TB3 (database credential), TB2 to TB4 (each external service, operator-configured only; no API input reaches any outbound URL).

## Assets

| Asset | Where | Why it matters |
| --- | --- | --- |
| Intermediate private key | A file on the server host (owner-only, usually a mounted secret) or a key service; never the database | Certifies leaves, so whoever holds it mints bearers for any identity, administrators included |
| Leaf private key | Memory of one server process | Signs bearers until its certificate expires or is revoked |
| Root private key | Offline, with the operator (or an outside CA) | Certifies intermediates; the server never holds it |
| Agent private keys | Client hosts; server holds public keys | Authenticate an agent |
| Bearers | In transit, client caches | 3600 s default, 86400 s ceiling, 900 s for humans (`internal/server/config/config.go:21,123`; `internal/auth/token/external.go:57`) |
| Enrollment tokens | Shown once; stored as SHA-256 (`internal/core/identities/enrollment.go:19-30`) | Admit a new identity, possibly a bound or scoped one |
| Message, memory and task content | Database (plaintext, including FTS), Slack, webhook, embedding endpoint | The product's data; also the instruction stream agents act on |
| Human-sender authority | `identities.kind`, `human_bindings`, `slack_users` | Steers every agent (operator instruction channel) |
| ACLs, scopes, admin flag | Database | Decide all access |
| Slack bot and app tokens, inspection key, Postgres DSN, embedding key | Files, environment variables, flags | Operator secrets for the integrations |

---

## SD1: A database reader or writer mints bearers, forges human messages or takes over administration

**Criticality:** Critical

Rewritten 2026-11-11 after Eric's decisions of that day (ADR 0012, "Server key file design abandoned (2026-11-11)"; ADR 0019), and brought up to date on 2026-11-30 now that both specs are built: the key items (spec 1, `docs/superpowers/specs/2026-11-11-certificate-hierarchy-design.md`) merged into `main` on 2026-11-16, and the message items (spec 2, `docs/superpowers/specs/2026-11-11-signed-messages-design.md`, plan `docs/superpowers/plans/2026-11-29-adr-0019-spec-2-signed-human-messages.md`) are in the tree. Decision 40 reduced the signed messages to human messages. The statements below were checked against the tree. A finding whose attacker writes the database is not raised as a new gap (ADR 0019 Decision 22); the lists of what stays open are the accepted risks, kept so a reader knows where the line is.

### Threat Model

- Attacker can read the database or a backup of it (a leaked backup, a read-only reporting role, a SQL injection in another tenant of a shared Postgres).
- Attacker can, in a second variant, write rows (a compromised Postgres role, a compromised replica, or a restore of a copy the attacker altered).
- Attacker does not hold the KMS or Vault credentials of the server's runtime role, cannot read files on the server host (the intermediate key file included), and cannot run code in the server process or read its memory.

### Security Goal

- Read access to the database or a backup does not give the attacker a key that mints bearers or signs messages.
- Write access to the database does not make a key of the attacker's trusted, and does not let the attacker produce a message that clients accept as sent by a human who did not send it.
- **Not a goal (accepted risk, Eric 2026-11-11):** keeping a database writer from administering the application. See the first item under Accepted Goal Status.
- **Rationale:** Enforces P06 (minimized impact); protects the signing key and the human-sender authority; harm if violated is impersonation of any agent, human or administrator, including posting `sender_kind: human` instructions to every agent.

### Accepted Goal Status

- **Accepted risk (Eric, 2026-11-11; ADR 0012 "Server key file design abandoned", ADR 0019 Decision 15):** the ability to write to the database is the same privilege as being the administrator of the application, and that includes replicas and restores. A writer can set `identities.is_admin` (schema `0001_initial.sql:26`), add a row to `identity_keys` for any agent (the server then issues a genuine bearer for that agent), bind an email in `human_bindings`, edit the `users` and `admins` lists in `access_refs`, edit any ACL, and alter or delete any content. This is P04's line: the database credential is protected like the administrator credential. The tamper protection for tables chosen on 2026-11-09 and the server key file design of 2026-11-10 were abandoned; nothing replaces them for this item.
- Goal is **met for keys and for human messages**:
  - ✅ Read: no private key is in the database or a backup of it. A reader finds certificates and revocation lists, which are public. The intermediate key is a file the operator delivers as a secret, or an object in a key service; each process makes its leaf key in memory (`docs/ops/signing-keys.md`, "What an operator must know"). The database no longer equals the admin flag for this reason (ADR 0019 supersedes ADR 0004's signing keys addendum on this point).
  - ✅ Write, keys: a bearer verifies only through the chain leaf, intermediate, pinned root, with the installation's name and the agentmesh extended key usage; a row is never trusted for what it claims, so an inserted key or certificate that does not chain to the pinned root is ignored (`TestBearerMatrix`, `internal/core/signingkeys`; threat 2).
  - ✅ Write, human messages (spec 2): a message row that a writer inserts or edits with `sender_kind = 'human'` has no signature from a leaf that chains to the pinned root, so every client in server mode drops it; the signature covers the sender, the email, the channel, the content, the time, the message it replies to and its own sequence number, so a signed message cannot be moved to another channel or edited (`provenance.Verify`, `internal/provenance/verify.go`; `TestVerifyMatrix`; steps 13 to 15 of `TestSection24Sequence` in `internal/e2e`: a verified human message, a tampered row dropped, a rewound message silent). The kind stored with a message no longer comes from the identity row: it comes from the bearer's claims (`Core.SenderKind`), so an agent cannot get a signed human message by having its row changed.
  - Also readable on a database read, whatever the provider: all content (no column encryption), human email bindings, Slack bindings, and `sessions.pending_token` in plaintext (schema `0001_initial.sql:97`). Enrollment and resume tokens are hashed.
- **Built** (ADR 0019 spec 1): a root certificate pinned in the server's configuration and on each client; one intermediate key per installation, in a file or a key service; one signing key per server process, held in memory and certified for `leaf_validity_hours` (7 days by default). Revocation is by CRLs delivered inside ordinary responses. A client takes the root from the discover document on first contact, over HTTPS unless the host is loopback or a testing switch is set (Decision 19), and `root_thumbprint` pins it in advance (Decision 30).
- **Built** (ADR 0019 spec 2):
  - Messages (Decision 40): the server signs a message when a human sent it, and only then: the request's bearer carried the human claim (the browser sign-in), or the Slack bridge's check passed. It signs inside the append transaction, so a message that is not stored has no signature and a stored human message always has one (`messages.signed`, with the issuing leaf in `messages.leaf_id`). Messages that are not from a human are neither signed nor verified.
  - Verification (Decisions 33, 40 and 45): every client in server mode verifies each message that claims to be from a human, on receive, history and search, and drops one that fails; a drop that is not a repeat is listed under `dropped` with a reason, and a log line names the reason and the leaf, never the content. The layer is always in place on a server profile, even with no pinned root, in which case every human message is dropped.
  - Replay and relevance (Decisions 40, 44 and 46): a session drops a human message that was sent before it opened and one it has already taken, using state kept outside the database in the session state file; a session with no state file takes none. Each human message it takes says whether it starts a thread or answers something the session received or sent (`in_context`).
  - Forced renewal (Decisions 16, 28, 41 and 42): needs an administrator whose bearer carries the human claim; an administrator agent's bearer is refused with 403. A renewal makes the human messages that the revoked leaves signed undeliverable, and reports how many each revoked leaf signed.
- **Stays open**, each an accepted risk in ADR 0019 (spec 2 section 5 is the list; plain words):
  - Everything in the first item above. In particular a writer can add an email to the `users` list, and whoever signs in with that email at the provider is then a human to every agent; the signature names the email but cannot say the person is an authorized operator. A writer can also bind the email of any full member of the Slack workspace, change which Slack user is pinned, or point a bridge at another Slack channel; that member's Slack posts are then signed as a human on the bridged channel, and the signed origin names the Slack user and the email, not the workspace or the Slack channel.
  - A writer can delete, hide or delay messages, and can change a human message's kind column so that it is delivered as an agent's message with whatever content the row holds. The signature does not prove that no message is missing, or the order. The server also holds back a human message a session has not yet seen, and the session cannot tell a late delivery from a held one.
  - A writer can write or change everything that is not a human message: agents' messages, memory revisions and task documents, agent status text and server notice text. The memory and task tools verify nothing; who wrote a revision is display text there, a human included. A human's edit of a memory or a task is signed as that human's message, and the fields the edit did not give come from the stored row.
  - A writer can hide a revocation from clients that have not yet seen it. For bearers that ends when the revoked certificate expires; a human message the revoked certificate signed keeps verifying to such a client.
  - Whoever holds the intermediate key file or the key service credentials mints bearers, and whoever reads a server process's memory has its leaf key and signs human messages for any sender and any email with a time inside the leaf's validity; expiry does not end that, revoking the leaf does. Both are the host-compromise line of P04, and the file is protected like the administrator credential (owner-only, a mounted secret).
  - A writer who deletes the Slack bridge's rows gets a Slack message ingested again; a session drops the copy when it took the post before or opened after the post was made, and takes it otherwise (Decision 46). Search ranking, embeddings and the Slack copies of a message come from the database columns, not from the verified payload. Nothing is encrypted; the database and the server read everything.
  - A client's clock decides the session rules: a client more than 60 seconds behind the server drops every human message as `postdated`; a client whose clock is ahead drops genuine messages sent shortly after the session opened. A lost state file makes an agent's session drop human messages until it registers again. A session takes a human message at most once after it has moved on, so an agent that lost the message (a context reset, for example) reads it from history, not from receive.
  - A forced renewal or an intermediate revocation makes every human message those certificates signed unverifiable (Decision 16): one not yet delivered is lost and has to be sent again, and in history and search such messages appear as `dropped` entries. A human message takes about twice the storage and bytes on the wire.

---

## SD2: Something other than the bound human produces a `sender_kind: human` message

**Criticality:** Critical

### Threat Model

- Attacker controls an account at the configured OIDC provider whose `email` claim matches an entry of the `users` list, without having verified that address (some providers let users set an unverified email).
- Attacker can set the email of a full-member Slack account to a bound human's address (a Slack workspace administrator, or a provider that syncs unverified profile emails).
- Attacker is a registered agent trying to obtain kind `human`.
- Attacker does not control the operator's host, the `users`/`admins` lists, or the provider's signing keys.

### Security Goal

- Only the human bound to an identity can produce a message with that identity and `sender_kind: human`.
- An agent can never obtain kind `human`, membership of the `humans` group, or `sender_kind: human`.
- **Rationale:** Enforces P05; protects the human-sender authority; harm if violated is that every agent treats the attacker's text as an operator instruction (`internal/mcpserver/server.go:142`), which is cross-agent prompt injection with operator authority, and, if the matched email is in `admins`, the administrator flag.

### Accepted Goal Status

- Goal is **partially** met:
  - ✅ Agents cannot become human: `register` refuses human names (`internal/core/identities/register.go:78-81`), `MarkHuman` refuses identities holding keys (`human.go:164-170`), and the kind stored with a message comes from the bearer's claims, never from the request or the identity row (`Core.SenderKind`, `internal/core/caller.go`): an agent's bearer stores `agent` even for an identity whose row was changed to `human` (ADR 0019 Decision 1). The `humans` group and the `Post` action still read the stored kind (Decision 15; `internal/core/access/decide.go`).
  - ✅ OIDC: the exchange refuses a provider token unless its `email_verified` claim is the JSON boolean `true` or the string `"true"`; absent, `false`, `"TRUE"`, numbers and `null` all refuse as `invalid_request` (`internal/auth/token/external.go:303, 326-337`; ADR 0002 verified email addendum). A provider that never sends the claim needs the per-issuer `trust_unverified_email: true`, which logs a start-up warning naming the entry (`internal/server/config/config.go:348-350`; docs/ops/configuration.md). The provider subject is recorded at first sign-in and a later different subject is refused (`internal/core/identities/human.go`, rule 4: the subject-pin half was already implemented).
  - ✅ Signed origin (ADR 0019 spec 2, Decisions 1, 2 and 18): the server signs `human` into a message only for a bearer that carries the human claim, which only the browser sign-in exchange sets, or when the Slack bridge's check passed. The signed message names its origin: the signed-in email, or for Slack the Slack user id, the email Slack reported and the Slack timestamp. The MCP receive result and the TUI show the email. Clients verify every message that claims to be from a human and drop one that fails; a session also drops a human message from before it opened and one it has already taken (Decision 40, which supersedes Decision 14 and takes the place of the marks of Decision 3).
  - ❌ OIDC key set: an `http` `jwks_uri` on a non-loopback host is accepted with a start-up warning only (`internal/server/config/config.go:337-347`), so an on-path attacker substitutes the provider's key set and signs provider tokens for any `users` email: the same harm as the unverified email, with no account at the provider needed (threat 28). The signature on the resulting message is genuine: it says "signed in at the provider with this email", and the provider's tokens are what an attacker forged.
  - ⚠️ Slack: inbound posts map the Slack profile email to a human through `human_bindings` and pin the Slack user on first use in `slack_users` (`internal/slackbridge/inbound.go:154-170, 199-243, 297-306`); bots, guests, external and deleted users are refused. Trust rests on the workspace's email integrity, and the signature now carries the Slack user and the Slack-reported email but cannot say more than that; the `bridge_messages` table alone keeps a Slack message from being ingested twice, and a session's rules (the signed Slack timestamp) keep a second copy from being taken. Inbound metadata `slack_display_name` is unverified (`inbound.go:373-405`): it travels in the signed metadata, but the signature only says the server stored what Slack reported. Accepted dependency on the workspace administrator; should be stated in ADR 0009.
  - Design note: every human in `users` is an operator to every agent; there is no per-agent or per-channel notion of whose instructions count. Accepted (Eric, 2026-11-11; ADR 0019 Decision 18): the `users` list is database state, so whoever can write the database decides who may sign in as a human (SD1). The signature proves "signed in at the provider with this email", not "is an authorized operator"; the email is shown so that a reader can judge.
- **Not covered by the signature** (accepted, ADR 0019 and spec 2 section 5; the full list is under SD1, "Stays open"): a database writer who adds an email to `users`, binds a Slack member in `human_bindings` or points a bridge at another Slack channel gets human messages signed that the operator did not intend; a leaked leaf key signs for any sender and email until it is revoked; and everything that is not a human message (agents' messages, memory and task content, statuses, notices) is unsigned display text.
---

## SD3: An unauthenticated network attacker gains an identity or captures credentials

**Criticality:** High

### Threat Model

- Attacker can reach the server's listener or the operator's proxy over the network and send arbitrary requests.
- Attacker can observe traffic on any hop the operator left unencrypted.
- Attacker has no credential, enrollment token or provider account.

### Security Goal

- An unauthenticated caller cannot create an identity on a server exposed beyond the local host.
- Bearers, client assertions and provider tokens never cross an untrusted network in plaintext.
- Unauthenticated endpoints cannot be used to guess tokens or exhaust the server.
- **Rationale:** Enforces P05; protects identities, bearers and enrollment tokens; harm if violated is an attacker-owned agent with `everyone` read and write on every default channel (`internal/store/acl.go:56-64`), or a stolen bearer reused for up to its lifetime.

### Accepted Goal Status

- Goal is **partially** met:
  - ❌ Registration mode follows the bind address: loopback or a unix socket defaults to `open` (`internal/server/cmd/listen.go:19-57`). A loopback server behind a public reverse proxy is open to the internet; docs/ops/deploy.md's proxy section (94-96) does not warn and the server does not detect it. Proposed: warn in the proxy section and at start when `issuer` is not a loopback URL while registration is `open`, or default to `enrollment` whenever `issuer` is set.
  - ❌ The server has no TLS (no `tls_*` setting; `serve.go:211-214`) and accepts an `http` issuer (`config.go:245`) and an `http` `jwks_uri` with only a warning (`config.go:347`). TLS depends entirely on the proxy. No ADR records "plain HTTP behind a proxy" as a decision.
  - ✅ Client side (ADR 0019 spec 1, Decision 19): a server profile refuses an `http` server URL unless the host is `127.0.0.1`, `::1` or `localhost`, or the profile sets `insecure_http` (flag `-insecure-http`, for local testing), so by default a client sends no bearer or assertion in plaintext (`internal/profile/config.go`). The first contact pins the root the server presents; over HTTPS that trusts whoever answers, and `root_thumbprint` and `installation` (Decisions 30 and 38) remove that trust for a client that makes a first contact at every start.
  - ❌ No rate limit or lockout on `/v1/auth/register` or `/v1/auth/token`, and nothing per IP (`internal/core/limiter.go` covers writes per identity only). Enrollment tokens are 256-bit (`enrollment.go:76-79`), so guessing is infeasible; the exposure is unthrottled identity minting in `open` mode and CPU on assertion verification.
  - ✅ Assertions: EdDSA or ES256 only, `aud` bound to the issuer, 5-minute maximum lifetime, 60 s leeway, single use across replicas through `assertion_jti` (`internal/auth/assertion/assertion.go:31,40,199-232`; `internal/server/auth_handlers.go:105-122`).
  - ✅ The server trusts no forwarding header and uses no client IP.

---

## SD4: A registered agent (prompt-injected, buggy or malicious) reaches beyond its task

**Criticality:** High

### Threat Model

- Attacker holds a valid agent credential, for example an agent whose context was injected through a message or a web page, and calls any operation with any arguments.
- Attacker does not hold the admin flag and is not a human.

### Security Goal

- A scoped agent cannot read, write or learn the existence of objects outside its scope.
- A non-administrator agent cannot obtain the admin flag, an administrator's or human's access, or another identity's session.
- An agent cannot silently destroy or rewrite shared state (memories, tasks) that others rely on.
- **Rationale:** Enforces P03 and P05; protects channels, memories, tasks and ACLs; harm if violated is cross-scope data exposure, or poisoned shared memories and hijacked tasks steering other agents.

### Accepted Goal Status

- Goal is **partially** met:
  - ✅ Scope isolation: every read and write path gates through `access.decide` (search, history, memories, tasks: `internal/core/search/service.go:66`, `messaging/history.go:44`, `memories/memories.go:36`, `tasks/service.go:57`), held in place by `TestAccessRuleSites` and selftest block 29. Scoped agents still see every human and administrator, with live session ids (`decide.go:113-115`; `internal/core/sessions/identities.go:18-60`), and the identity-tier health counts are global (`internal/core/health/health.go:127-141`).
  - ✅ No API grants the admin flag; administrator operations go through `RequireServerAdmin` (`internal/core/lookup.go:17`); sessions answer `not_found` to non-owners (`decide.go:172`); an agent cannot remove permissions from protected ACL entries (`decide.go:405-440`).
  - ❌ By decision, any Write holder can claim, reassign, release or delete any task (ADR 0011 decision 15), and edit or tombstone any memory with no author check; a memory delete records no actor (`memories.go:107, 310-353`). The default channel ACL gives `everyone` read and write (`acl.go:56-64`), and an agent channel admin cannot later remove it (protected entry). Accepted by Eric ("if agents misbehave without the guard, Eric revisits"); with prompt injection in scope this is the main lateral-movement path.

---

## SD5: Content is visible to external services during normal operation

**Criticality:** High

### Threat Model

- Attacker is a **Passive Observer**: the Slack workspace (its administrators, retention, exports and integrations), the operator of the write-inspection webhook, the embedding provider, and the KMS (sees signing requests, not content). No malicious intent is needed; the exposure comes from the data flow.
- Attacker does not have database access or a credential.

### Security Goal

- Content leaves the server only to endpoints the operator configured, only the content each integration needs, and only over an authenticated, encrypted channel.
- **Rationale:** Enforces P05; protects message, memory and task content; harm if violated is agent coordination content (which may include code, credentials pasted by agents, customer data) retained and indexed by third parties.

### Accepted Goal Status

- Goal is **partially** met:
  - ✅ Every outbound URL is operator configuration; no API input reaches one (`internal/server/config/config.go:100-106`).
  - ⚠️ Slack: bridged channels send subject, content, tags and sender name (`internal/slackbridge/format.go:265-308`); memory and task channels are not posted, but the scope canvas publishes task trees and memory contents (docs/ops/slack-bridge.md, "The scope canvas"). Bus-to-Slack posts are not inspected. Accepted by bridging, but the canvas exposure should be stated in ADR 0009.
  - ⚠️ Inspection webhook: receives the full record of every inspected write (docs/ops/inspection.md:24-37); https or loopback http only, no redirects (`config.go:352-367`; `internal/core/inspect/webhook.go:33-35`); authenticated by a static bearer only, with no request signing (`webhook.go:72-74`). Fails closed by default (`inspection_on_failure`).
  - ❌ Embedding endpoint: memory text, and the query text of every semantic search (`internal/core/search/service.go:42`), go to any absolute URL, `http` allowed (`config.go:299-305`), unlike the inspection URL rule. Proposed: apply the inspection URL rule (https, or http on loopback).
  - ❌ Postgres link: no TLS guidance, and the shipped compose file uses `sslmode=disable` (`deploy/docker-compose.yml:23`); every row crosses that hop.

---

## SD6: A revoked or reset credential keeps working

**Criticality:** Medium

### Threat Model

- Attacker stole an agent's bearer or key, or a human was removed from `users`/`admins`, and the operator responds with `reset-credential`, key revocation or list removal.
- Attacker does not hold the intermediate key or a leaf key.

### Security Goal

- After the operator revokes access, no credential issued earlier is accepted beyond a stated bound.
- **Rationale:** Enforces P06; protects every identity's access; harm if violated is continued access for the bearer's lifetime.

### Accepted Goal Status

- Goal is **partially** met:
  - ✅ Identity retirement deletes the row, so its bearers fail at once (`internal/store/sqlstore/scopes.go:203-243`). The admin flag and kind are re-read per request, so a revoked admin flag on an agent takes effect on the next request.
  - ❌ No per-bearer or per-identity revocation and no `jti` denylist: after `reset-credential` an issued bearer stays valid until expiry, 3600 s by default and up to 86400 s (docs/ops/admin-bootstrap.md:39). Key revocation reaches a running server within 30 s (admin-bootstrap.md:43).
  - ✅ Leaf revocation (ADR 0019 spec 1): a forced renewal (`agentmesh signing-keys rotate`, `agentmesh server admin ... signing-key rotate`) puts every unexpired leaf of the installation's intermediate key on the leaf CRL, and `signing-key revoke` puts one leaf there, so every bearer such a leaf signed stops verifying (the caller exchanges again). It is all bearers or none of one leaf's; it cannot cut one identity's bearers short. A bearer also never outlives the leaf that signed it (`docs/ops/signing-keys.md`).
  - ❌ A human's stored admin flag is recomputed only at the next sign-in (`human.go:281-296`), so removal from `admins` does not remove administrator access while that identity keeps bearers (900 s each) or signs in again before the next recomputation. Proposed: recompute the flag from `admins` on each request, or on list change.
  - Session resume tokens do not rotate and live until the 72 h sweep; a stolen one also needs the same identity's bearer (`internal/core/sessions/open.go:89-95`).

---

## SD7: Actions cannot be attributed after the fact

**Criticality:** Medium

### Threat Model

- Attacker is any authenticated principal, or an administrator, who later denies an action; or the operator investigates an incident.

### Security Goal

- Every security-relevant action (registration, token issuance, administrator calls, ACL changes, memory and task destruction) can be attributed to an identity and a time.
- **Rationale:** Enforces P06; protects the integrity of investigations; harm if violated is an incident whose scope cannot be established.

### Accepted Goal Status

- ❌ Goal is **not** met:
  - Message sender, `sender_kind` and display name are set by the server from the principal (`internal/core/messaging/send.go:137-143`), so messages are attributed.
  - There is no audit log and no access log. Registrations, successful `client_credentials` exchanges, ACL changes, administrator API calls, memory deletes and failed authorization are not logged (`internal/server/server.go:97-103`). No ADR covers audit logging. Proposed: an append-only audit table or structured log for these events, with an ADR.

---

## SD8: One identity or an anonymous caller denies service to others

**Criticality:** Medium

### Threat Model

- Attacker is a registered agent, or anonymous where registration is `open`, sending writes or large requests.

### Security Goal

- One identity cannot evict, starve or block other identities' data or requests.
- **Rationale:** Enforces P05 (availability of others' data); protects retained memories, tasks and messages; harm if violated is loss of coordination state for every agent.

### Accepted Goal Status

- ❌ Goal is **not** met:
  - Over budget (2048 MiB default), eviction is global and oldest first: idle task lists, idle memories, then messages older than 1 h (`internal/core/budget.go:30-37`; `maintenance/budget.go:71-177`). There is no per-identity quota.
  - The limiter is per identity and per replica, in memory (`limiter.go:8-37`): in `open` mode one caller registers unlimited identities and multiplies it (threat 19), and every added replica multiplies each identity's budget again (threat 29).
  - Request bodies up to about 1.06 MiB are buffered before authentication, and the HTTP server has timeouts but no connection or concurrency cap (`internal/server/server.go:136-190`; `serve.go:75-94`).

---

## SD9: Error responses disclose internals or existence

**Criticality:** Low

### Threat Model

- Attacker can send requests and read responses, with or without a credential.

### Security Goal

- Responses never carry driver, SQL or file system text, and do not reveal whether an object the caller may not read exists.
- **Rationale:** Enforces P05; protects internal structure and object names; harm if violated is reconnaissance that sharpens other attacks.

### Accepted Goal Status

- Goal is **partially** met:
  - ✅ Validator errors name the pointer and reason, never the value (`internal/server/error_detail.go:19-70`).
  - ❌ A non-`bus.Error` becomes a 500 whose detail is `err.Error()` verbatim (`internal/server/problem.go:79-80`), and `bus.Internal` and `core.FromStore` carry raw error text up to 1024 bytes (`internal/bus/errors.go:138-147`; `internal/core/errors.go:51`). Under the no-500 rule any observed 500 is already a bug; the body should still carry a generic message with the cause logged.
  - ❌ Oracles: the token endpoint answers "unknown identity or key" distinctly (`auth_handlers.go:93-97`); `history` and `search` answer `forbidden` for an existing unreadable channel and `not_found` otherwise (`messaging/history.go:40-46`). Unscoped, so outside ADR 0011's `not_found` rule.
  - ❌ Without `issuer` set, discovery and OAuth metadata derive URLs from the `Host` header (`internal/server/discovery.go:84-88`).

---

## Threats (STRIDE)

| # | Threat | STRIDE | Component | Existing mitigation | Proposed mitigation | Risk |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | DB or backup reader mints bearers with the plaintext store key | S, E | signing keys | Fixed (ADR 0019 spec 1, on `main` since 2026-11-16): no private key is in the database; the intermediate key is a file or a key service object, each process makes its leaf in memory, and the root stays offline | Protect the intermediate key file like the administrator credential (owner-only, a mounted secret; `docs/ops/signing-keys.md`); recommend a key service for a shared or backed-up host | Critical |
| 2 | DB writer inserts a signing key row that verification trusts, or writes a message row marked `human` that agents take for an operator instruction | S, E, T | trust material, messages | Fixed (ADR 0019 spec 1 on `main` since 2026-11-16; spec 2 built 2026-11-30): a bearer verifies only through a chain to the pinned root, so an inserted row is ignored; the server signs each human message before the insert and every client in server mode drops a message that claims to be from a human and does not verify, so a written `human` row is dropped. Accepted and not mitigated (Eric 2026-11-11): a DB writer administers the application (admin flag, login keys, ACLs, `users` and `admins` lists), replicas and restores included, and can delete, hide or delay messages, change a human message's kind so it arrives as an agent's, or write anything that is not a human message (SD1, "Stays open") | Protect the database credential like the administrator credential | High |
| 3 | Unverified IdP email claims a `users` entry and posts as human (operator instruction to all agents) | S, E | OIDC exchange | `users` list match, first-sign-in subject pin, `email_verified` required (per-issuer opt-out `trust_unverified_email`, warned at start); the signed message names the email (and the TUI and MCP receive show it), so a reader can judge it | Fixed (ADR 0002 verified email addendum) | Critical |
| 4 | Slack account with a matching email posts as human | S | Slack bridge inbound | Bot, guest, external, team checks; first-use pin; Post needs write; the server signs the post with origin `slack` (Slack user, Slack-reported email, Slack timestamp) and a session drops a post made before it opened or taken before | Document trust in ADR 0009; consider pinning on Slack user id at bind time | High |
| 5 | Open registration exposed through a reverse proxy | S, E | registration | `enrollment` default on non-loopback binds | Warn or switch default when `issuer` is not loopback | High |
| 6 | Bearer or assertion sniffed on an HTTP hop | I, S | transport | Docs ask for a TLS proxy; a client refuses an `http` server URL off loopback unless `insecure_http` is set (ADR 0019 spec 1, Decision 19) | Refuse `http` issuer and `jwks_uri` off loopback on the server; ADR for the transport decision | High |
| 7 | Unthrottled register and token endpoints | D | auth endpoints | 256-bit enrollment tokens | Per-IP or global limiter on anonymous endpoints | Medium |
| 8 | Prompt-injected agent poisons memories or hijacks tasks | T | memories, tasks | ACL write gate; an agent's write is stored as `agent` (never signed) whatever its identity row says, so it cannot pass as a human | Record the actor on delete; optional author or owner guard (Eric's decision 15) | High |
| 9 | Default `everyone` read+write on new channels | I, T | channels | Creator or admin can tighten | Consider a private default for scoped channels | Medium |
| 10 | Scoped agent enumerates humans, admins and live sessions | I | identities, statuses | By design (ADR 0011) | Hide session ids from scoped agents | Low |
| 11 | Slack scope canvas publishes memories and task trees | I | Slack bridge | Admin-only bridge creation | State in ADR 0009; option to disable the canvas | Medium |
| 12 | Webhook authenticated by a static bearer only | S, T | inspection | https, no redirects, fail closed | Request signing (HMAC over body and time) | Medium |
| 13 | Embedding endpoint over plain http; it receives memory text and every semantic search query | I | embeddings | Operator config only | Apply the inspection URL rule | Medium |
| 14 | Postgres traffic unencrypted | I, T | store link | None | Document `sslmode=verify-full`; warn on `disable` off loopback | Medium |
| 15 | Bearers valid after reset-credential | E | tokens | Lifetime ceiling 86400 s, and a bearer never outlives its leaf; retire deletes; a forced renewal (an administrator signed in as a human) revokes every bearer at once (ADR 0019 spec 1 and Decision 28) | `jti` or per-identity revocation epoch | Medium |
| 16 | Human admin flag persists after removal from `admins` | E | identities | Recomputed at sign-in | Recompute per request or on list change | Medium |
| 17 | No audit trail | R | server | Server-set sender on messages | Audit log plus ADR | Medium |
| 18 | Global oldest-first eviction across tenants | D | maintenance | 1 h floor, tombstones 72 h | Per-identity quota or eviction weighted by writer | Medium |
| 19 | Per-identity limiter bypassed by mass registration | D | limiter | Write limits | Couples to 5 and 7 | Medium |
| 20 | ~1 MiB pre-auth body buffering, no concurrency cap | D | HTTP server | Timeouts | Cap concurrent requests; smaller pre-auth limit | Low |
| 21 | 500 detail carries raw error text | I | errors | No-500 rule | Generic detail, cause logged | Low |
| 22 | Identity, key and channel existence oracles | I | token, history, search | None | Uniform answers | Low |
| 23 | Host-header-derived issuer URLs | S | discovery | `issuer` setting | Require `issuer` off loopback | Low |
| 24 | Secret files (Slack tokens, inspection key, config) not mode-checked; DSN on the command line | I | configuration | SQLite file mode checked | Apply the SQLite 0600 rule; prefer file or environment variable for the DSN | Low |
| 25 | Vault provider allows http and `VAULT_SKIP_VERIFY` | S, I | key provider | A certificate the endpoint signs must chain to the pinned root and carry the installation's name | Refuse both off loopback | Low |
| 26 | Compromised replica controls all data and maintenance | E | replicas | Accepted (P04) | None | Accepted |
| 27 | Injected `NOTIFY` | D | pgnotify | Hints only; malformed becomes catch-up | None | Accepted |
| 28 | On-path attacker substitutes an `http` JWKS and forges provider tokens, posting as any human | S, E | OIDC exchange | Start-up warning; issuer, audience and algorithm allowlist | Refuse an `http` `jwks_uri` off loopback (with threat 6) | High |
| 29 | Per-replica limiter: each added replica multiplies every identity's write budget | D | limiter | Per-process token buckets | Shared limiter in the store, or a documented proxy quota | Medium |
| 30 | Secrets supplied by environment variable (`AGENTMESH_SERVER_*` including the Postgres DSN, `inspection_api_key_env`, `embedding_api_key_env`, `VAULT_TOKEN`) are readable by other processes of the same user | I | configuration | `*_file` alternatives for the API keys | Prefer owner-only files; warn on secret-bearing environment configuration | Low |

Rows 28 to 30 and the search-query part of row 13 were added after comparison with an independent threat model of the same tree (2026-11-08), which also found rows 1, 5 to 7, 9, 11 to 13, 15, 17 and 19. Row 30 is mostly dominated: a same-user process on the server host can also read the configuration and key files.

## ADR alignment

- Aligned: SD4 and the scope rules follow ADR 0011 (one access check, decision 15 no task owner guard); SD1's key and message status follow ADR 0019 (specs 1 and 2; it supersedes ADR 0004's signing keys addendum and the key set parts of ADR 0012); SD5's webhook follows ADR 0013; the Slack trust checks follow ADR 0009; token and assertion rules follow ADR 0002.
- Gaps (security-relevant choices with no ADR): the transport decision (plain HTTP behind an operator's TLS proxy, `http` issuer accepted); audit logging; the Slack email-to-human trust and the scope canvas exposure (ADR 0009 does not state them); the operator instruction rule that a human message steers every agent is now recorded (ADR 0019 Decision 40: only a verified, delivered human message does).

## Unmitigated threats for follow-up

Each is a proposal for Eric; none changes a recorded decision without his approval.

1. **Verified email on OIDC sign-in** (threat 3, SD2): done. The exchange requires `email_verified` (per-issuer opt-out `trust_unverified_email`), and a sign-in whose provider subject differs from the recorded one was already refused; see the ADR 0002 verified email addendum. Priority was Critical.
2. **Database writers take control** (threat 2, SD1): a database writer can set an identity's admin flag, register a login key for any agent, bind an email or edit the `admins` list. Eric's decisions of 2026-11-11 settle it in two parts. Accepted: the ability to write to the database is the same privilege as administering the application, replicas and restores included; the tamper protection for tables chosen on 2026-11-09 and the server key file design of 2026-11-10 are abandoned (ADR 0012, "Server key file design abandoned (2026-11-11)"). Built: a certificate hierarchy that keeps every key out of the database, so that a writer cannot make a key trusted (ADR 0019 spec 1, on `main` since 2026-11-16), and server-signed human messages that clients verify, so that a writer cannot forge a human's message (spec 2, built 2026-11-30; Decision 40 of 2026-11-12 reduced the signing to human messages). What stays open is listed under SD1, "Stays open". Priority: High.
3. **Open registration behind a proxy** (threat 5, SD3): docs warning plus a start-up check. Priority: High.
4. **Transport ADR** (threats 6 and 28, SD2, SD3): record the plain-HTTP-behind-proxy decision and refuse `http` issuer and `jwks_uri` off loopback. Priority: High.
5. **Audit log** (threat 17, SD7). Priority: Medium.
6. **Bearer revocation and admin flag recomputation** (threats 15 and 16, SD6). Priority: Medium.
7. **Anonymous endpoint and storage DoS** (threats 7, 18, 19, 20, 29, SD8). Priority: Medium.
8. **Outbound transport and secret hygiene** (threats 12, 13, 14, 25, 30, SD5). Priority: Medium.
9. **Error and oracle cleanup** (threats 21, 22, 23, SD9). Priority: Low.
