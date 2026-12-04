# ADR 0012: Signing key rotation and key providers

Status: Accepted (Eric, 2026-10-27, decisions 1 to 12 below); the controller rulings in "Controller rulings" are pending Eric's review. Partly superseded by ADR 0019 (Eric, 2026-11-11): the Store-row provider and the Store as the registry of keys (decision 2 and the default of decision 1), the key set and its rotation (decisions 3, 5 and 7 to 11), the "Key set trust addendum" and the two server key file addenda. Those parts are removed from the code (2026-11-16; `docs/superpowers/plans/2026-11-12-adr-0019-spec-1-certificate-hierarchy.md`, on branch `adr-0019-spec-1`, not yet merged to `main`; Decision 47): they are no longer "designed, not built" but gone, and their sections below are history. Decisions 4, 6 and 12 and the four backends stay, now holding the intermediate key. ADR 0019's "What this supersedes" has the detail.

Covers issues #6 (rotation) and #8 (key providers). The design is `docs/superpowers/specs/2026-10-27-signing-keys-design.md` (sections 4 and 5 are Eric's decisions); the plan is `docs/superpowers/plans/2026-10-27-signing-keys.md`; the operator guide is `docs/ops/signing-keys.md`.

Supersedes the singleton of ADR 0002 item 6 and ADR 0004's Milestone 5 addendum (`signing_keys` as a singleton row, `LoadOrCreateSigningKey`). Those texts stay as history and point here.

## Context

Until 2026-10-27 the server had one signing key: a single `signing_keys` row, created at the first start as plaintext PKCS#8 PEM, never rotated, with database read access equal to the administrator flag (Eric, 2026-10-21, Milestone 5 item 2). Issue #6 asked for rotation, including rotate now; issue #8 asked for the private part to live in a key service (AWS KMS, Google Cloud KMS, Azure Key Vault, HashiCorp Vault transit).

## Decisions (Eric, 2026-10-27)

Each of these is Eric's decision, recorded by the plan as "Eric's decisions of 2026-10-27".

1. **External keys are chosen by key URI** (`awskms://`, `gcpkms://`, `azurekms://`, `hashivault://`) over sigstore's CGO-free per-backend modules. No URI means the Store-row provider. The algorithm is ES256 whenever the key is held externally and Ed25519 for the Store-row key.
2. **The Store is the registry for every provider**; the provider holds only the private part. (Plan: a `signing_keys` row carries the state, the provider, the resolved provider reference and the SPKI public key.)
3. **The configured key URI (or an alias in it) is resolved at each rotation** and the resolved reference is recorded in the row. Replicas sign by the recorded reference.
4. **Replicas reload on an unknown `kid`** (single-flight, at most once per 5 s) **and every 30 s** (plan: `token.UnknownKeyReloadInterval`, `token.ReloadInterval`).
5. **`remove_after = retired_at + 30 s + 86400 s + 60 s`**: the reload interval, the configured bearer lifetime ceiling and the leeway.
6. **Rotate now is a host command and an admin API operation** (`Bus.Admin`, the client CLI), in protocol `1.0.0`. Eric: "Protocol version will be 1.0.0, end of discussion."
7. **`-revoke-previous` deletes the previous active key in the rotation transaction.** The cooldown never refuses it.
8. **Two states**, `active` and `retiring`.
9. **A configured provider that differs from the active row's provider refuses the start.** The operator rotates explicitly.
10. **A rotation inside the cooldown is refused with `conflict`** (`signing_key_rotation_cooldown_seconds`, default 3600), checked inside the rotation transaction with no extra lock.
11. **Scheduled rotation every 720 hours by default**, with a minimum of 48 hours (`signing_key_rotation_hours`).
12. **Each backend sits behind a build tag** (`awskms`, `gcpkms`, `azurekms`, `hashivault`). All four are in this delivery; the default binary stays lean.

## Consequences of those decisions

The brief's "Changes to existing decisions" were not individually decided by Eric. Each is recorded here as a consequence of the decisions above, not as a new decision:

1. The singleton becomes a key set (decision 8 and issue #6): the partial unique index `signing_keys_one_active` admits one active row and any number of retiring rows (ADR 0004, "Signing keys addendum").
2. The settings `signing_key_uri`, `signing_key_rotation_hours` and `signing_key_rotation_cooldown_seconds` (decisions 1, 11 and 10). Bounds: hours is 0 or 48 to 8760; cooldown is 1 to 86400, always below the 48-hour minimum, so a cooldown never delays a scheduled rotation.
3. "Database read access equals the administrator flag" holds only for the Store-row provider (decision 1 and the issue #8 acceptance criterion): an external provider's private key never reaches the database or a backup.
4. The external SDK dependencies sit behind build tags (decisions 1 and 12). The import rule that enforces it (`keyprovider-leaf`, `keyprovider-consumers` in `scripts/m7-exit-checks.sh`) is an agent choice.
5. The wire addition lands in `1.0.0` (decision 6): `GET /v1/admin/signing-keys` and `POST /v1/admin/signing-keys/rotate`. `api/openapi.yaml` now declares 54 operations, 8 open and 46 protected (ADR 0001 and ADR 0010 counted 52 and 44 protected before; 57 and 49 protected after the three agent-status operations, ADR 0014).

## Settled open notes

Each is reversible with one findable edit: `rg -n 'open note: signing-keys' .`. They are agent choices, settled in the plan and not Eric's. Note 1 is the one the spec left open for Eric; it awaits his review.

1. **Release archive build tags.** `release/build-archive.sh` builds with no tag; the Docker image (`Dockerfile`, the server deployment target) builds with all four through `ARG BUILD_TAGS=awskms,gcpkms,azurekms,hashivault` passed as `-tags "${BUILD_TAGS}"`. The archives are the brew, scoop and winget installs that run agents, the CLI and the TUI, where a cloud SDK is dead weight (decision 12's "lean"); the image is what `docs/ops/deploy.md` deploys. Markers: `Dockerfile`, `release/build-archive.sh`. `release/build-archive.sh --self-test` asserts the archive binary links no sigstore module; `scripts/docker-smoke.sh` step 2c asserts the image has all four backends.
2. **Where the build tag sits.** The adapter packages `internal/keyprovider/<backend>` carry no tag; only `internal/server/cmd/backend_<backend>.go` does. Every untagged gate (`vet`, `lint`, `test`, `vet-cross`, `windows.yml`, the m7 importer scan) then compiles every adapter on every GOOS (superseded for Windows and macOS by the ADR 0030 addendum of 2026-12-04: the untagged gates compile the server adapters for Linux only), while the binary links an SDK only when `main` reaches the tagged file. Markers: `internal/server/cmd/keyprovider.go`, `keyprovider_test.go`.
3. **Azure test coverage.** sigstore's Azure `LoadSignerVerifier` builds its own credential and client with no options, so its sign path cannot point at a fake. The adapter resolves the URI with its own `azkeys` client (injectable transport, tested against `httptest`), signs through sigstore by the pinned URI behind an unexported `signFunc` seam, and covers the sigstore sign path only in the opt-in live test. Eric may prefer signing through `azkeys` directly (a departure from decision 1 for Azure). Marker: `internal/keyprovider/azurekms/azurekms_test.go`.
4. **Scheduled rotation with an external provider** resolves the key URI on every maintenance tick while `signing_key_rotation_hours > 0`; 0 turns scheduled rotation off for every provider, and then only `rotate` adopts a repointed URI. Marker: `internal/core/signingkeys/schedule_test.go`.
5. **The two maintenance jobs** (`signing key rotation`, `signing key removal`) exist only when the server wires the port (`maintenance.Service.SigningKeys`); local mode has neither. They sit before `assertion replay expiry`, which stays last. Marker: `internal/core/maintenance/jobs_test.go`.
6. **Bounds** of the two settings (consequence 2). Marker: `internal/server/config/config_test.go`.
7. **External sign timeout.** `Issuer.Mint` bounds the sign call with `token.SignTimeout` (10 s) on the request context. Marker: `internal/auth/token/keyset_test.go`.
8. **Visibility of a stale external key and of a provider mismatch.** The lock holder's `signing key rotation` job returns them as its error, so health shows them; every replica's `Keyring` logs a warning when the condition first appears (the provider mismatch warning is logged once per distinct condition, not on every reload; only "signing key unusable" repeats on every reload). Marker: `internal/core/signingkeys/keyring_test.go`.
9. **Revoke propagation in the replica test** polls the other replica for up to `token.ReloadInterval + 5 s` (about 30 s per engine at worst). Marker: `internal/conformance/bus/replicas_test.go`.

## How the four backends work

Facts from the committed adapters (`internal/keyprovider/<backend>`):

- **Resolution.** Each backend calls its cloud client directly for `Next`, because sigstore hides the resolved version or ARN. For `awskms`, `Next` is `DescribeKey` then `GetPublicKey` on the resolved ARN. All four sign through sigstore's signer, by the pinned reference the row records.
- **`Next` is bounded centrally** by `signingkeys.NextTimeout` (30 s), whatever the backend.
- **Sign path.** `hashivault`, `gcpkms` and `azurekms` run the sign call in a goroutine bounded by the request context, with 16 slots (`signSlots`) and a `recover`; a call abandoned at the context's end finishes in the background. `awskms` has no goroutine, no slots and no `recover`: it passes the context to sigstore's `SignMessage` (`options.WithContext`), which honors it.
- **Verify after sign.** `hashivault`, `gcpkms` and `azurekms` verify the returned signature under the public key the row holds (`ecdsa.VerifyASN1`) and refuse one that does not verify. `awskms` does not, because a key ARN is globally unique.
- **Errors never quote the URI.** Messages name the key with `keyprovider.KeyName` (the URI without user info, query or fragment); provider text is redacted of known secrets (the token for `hashivault`, the access token for `gcpkms`, the credential secrets for `azurekms`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` for `awskms`) and capped at 256 bytes without splitting a rune, in all four backends; the classification by type is not changed by it.
- **Credentials come from the environment.** `azurekms` requires `AZURE_TOKEN_CREDENTIALS` and refuses to start without it (a configuration error, exit 2). `hashivault` reads `VAULT_ADDR` (or `BAO_ADDR`) and `VAULT_TOKEN` (or `BAO_TOKEN`) and refuses to start without a valid address, token and mount (a configuration error, exit 2); it does not use the Vault token helper and does not log in or renew.
- **Outage.** `keyprovider.ErrUnavailable` is how a provider reports its service being down: `rotate` answers a retryable `unavailable`, the token endpoint answers 503 `temporarily_unavailable` ("the signing key is unavailable"), and the server exits 1 at start (a configuration error exits 2).

## Controller rulings (pending Eric's review)

These were made during execution by the controller or an implementing agent. They are not Eric's decisions; each is reversible and awaits his review.

1. **Vault authentication is environment-only**: no token helper, no renewal.
2. **The central `signingkeys.NextTimeout`** of 30 s for every backend's `Next`.
3. **Verify-after-sign** in `hashivault`, `gcpkms` and `azurekms`, and not in `awskms`.
4. **The `gcpkms` project-segment tolerance**: when it checks that the version name the service returns belongs to the requested key, the adapter does not compare the project segment (the service may spell it with the project number instead of the project ID), and the pinned reference is the requested path plus the version number, never the service's spelling.
5. **`azurekms` fails closed** without `AZURE_TOKEN_CREDENTIALS`, so the default credential chain never runs `az`, `azd` or `pwsh` from the server's `PATH`; Azure Germany is not supported.
6. **Docker smoke assertion** (this task): `scripts/docker-smoke.sh` starts the image with `<scheme>://none` for each backend and asserts the backend's own refusal (exit 2 for all four: the three that validate the URI, and `hashivault`, whose `New` refuses the unset `VAULT_ADDR`), and that the log does not quote the URI, which proves the tags are in the image without a key service.
7. **An `awskms` credential failure is retryable `unavailable` only when its cause chain holds a net or timeout error** (the metadata service or a token endpoint unreachable); any other credential failure (no provider, invalid or expired credentials) is a non-retryable refusal.
8. **Provider text in `awskms` errors is redacted and capped** like the other three backends (Task 14 fix round 1): `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` from the environment are replaced and the SDK text is cut to 256 bytes; the original error stays in the chain, so `errors.Is` and `errors.As` classify as before.
9. **`hashivault` validates its environment in `New`** (Task 14 fix round 1): an unset or invalid `VAULT_ADDR` or `BAO_ADDR`, an unset `VAULT_TOKEN` or `BAO_TOKEN` and an invalid `TRANSIT_SECRET_ENGINE_PATH` are configuration errors, so the start and `server admin signing-key rotate` exit 2 like the other three backends. The environment is still read again on every use.

## Binary sizes

Measured at the commit before this one, `CGO_ENABLED=0 go build -trimpath` with no `-ldflags`, on darwin/arm64 (the Docker image is linux and its binary is stripped with `-s -w`):

| Tags | Bytes |
| --- | --- |
| none (lean) | 37461170 |
| `awskms` | 44047426 |
| `hashivault` | 41188738 |
| `gcpkms` | 56835250 |
| `azurekms` | 42113378 |
| all four | 67020274 |

The figures recorded in the task commits were 37527266, 44113426, 41254674, 56917858 and 42196066 (lean, awskms, hashivault, gcpkms, azurekms); they were built without `-trimpath`, and the difference of about 66000 bytes each is the embedded source paths that `-trimpath` removes (the lean figure was the same 37527266 bytes from Task 10 to Task 13).

## Alternatives not taken

- Sign through `azkeys` directly for Azure (open note 3): a departure from decision 1, left for Eric.
- A key-file setting (`signing_key_file`): rejected in ADR 0002; the Store row stays the default.

## Key set trust addendum (2026-11-09)

The forged signing-key row threat (threat 2 in `docs/security/threat-model-server.md`, SD1): `Keyring.LoadKeys` trusts the public key of every `signing_keys` row, so a database writer can add a row with a key of their own and forge bearers. Filtering rows by `provider` alone does not help, since the writer also writes that column.

### Decisions (Eric, 2026-11-09)

1. **Three kinds of signing-key mode.** Database mode (the `store` provider: local and development use; database read access equals the admin flag, and a forged row is accepted there too); Kubernetes secret mode; and the external key services (AWS KMS, Cloud KMS, Azure Key Vault, Vault/OpenBao) for cloud-native deployments.
2. **Tamper protection for the security-critical tables, not the key rows alone.** Signing-key rows are one of several paths a database writer has: they can also set an identity's admin flag, register a login key for any agent (the server then issues a genuine bearer), bind an email to a human or edit the `admins` and `users` lists. Confirming key rows with the key source (the first proposal) would close only the first. Eric chose a design that makes database write access stop equaling control, covering identities, login keys, human bindings, the admin and user lists, channel access lists and signing-key rows, over that standalone fix or accepting the risk. The design is a spec for Eric's review.
3. **Kubernetes secret mode has both forms.** A mounted Secret volume (a directory of key files; also serves Compose secrets and systemd credentials; no API credential; rotation by the operator) and a Kubernetes API provider (one named Secret, `get` and `update` on that resourceName; the server adds keys on rotation, so scheduled rotation works; behind a build tag like the key-service backends).
4. **Database mode stays the default** on every listener; the docs recommend another mode for a clustered or exposed server.
5. **No environment-variable key source** (Claude's advice, not objected to): environment values leak through `docker inspect`, `/proc/<pid>/environ` and child processes.

6. **One effort** (sequencing): the tamper protection and both Kubernetes secret providers are designed and land together; the push hold of 2026-11-08 waits on it.

The URI schemes, the file layout, the Secret layout and the tamper-protection mechanism (where its key lives, which rows it covers, how replicas and rotation interact) are for the design spec.

## Server key file addendum (2026-11-10)

Supersedes decisions 1, 3 and 6 of the key set trust addendum where they differ. Eric asked for one mechanism, a reasonable threat model (no nation-state goals) and two or three documented configurations with their accepted risks, for four scenarios: (1) local testing, (2) a lab with local and remote agents, (3) production on-prem, (4) production in a cloud. The design spec is still to be written.

### Decisions (Eric, 2026-11-10)

1. **One optional server key file** (`server_key_file`), outside the database. It seals (encrypts) the `store` provider's private keys and puts a MAC on every protected row. No Kubernetes API provider: a Kubernetes Secret, Compose secret, systemd credential or plain file delivers it. **File only**: no cloud secret-store source (a later issue if asked).
2. **Three configurations:** Local (no key file, the default; scenarios 1 and 2; database access equals control, accepted), Server (key file; scenarios 3 and 4), Server plus key service (key file plus `signing_key_uri`; the KMS backends stay as an option, Eric chose to keep them).
3. **Optional, warn:** never required; a non-loopback listener without a key file logs a start-up warning and the health document's administrator tier reports it.
4. **Messages are covered:** each message carries a MAC over channel, sender, sender_kind, seq and a content digest; a failing message is never delivered. *(Superseded in part by review decisions 8 and 9 below: the MAC covers fourteen message fields and the sorted tags.)*
5. **Rotation and rollback, seq epochs:** the key file holds several keys (one `current`). `resign` re-signs only the security rows and re-seals the private keys under the current key, then writes an epoch row per other key, `(key id, max seq)`, signed by the current key. A retired key is valid for messages with seq at most S and for no security row; a non-current key without an epoch row is valid until `resign` runs (mixed replicas during a roll). Rotation never rewrites messages. Bounded by seq, not time, because delivery follows seq and a forger can backdate a timestamp. *(Superseded in part by review decisions 2 and 18 below: retirement lives in the key file, `resign` marks the other keys retired there, and an epoch's seq bound is the highest message that verifies under the key. Decision 6's format gains `database` and `retired` by review decisions 7 and 2.)*
6. **Key file format:** one JSON file, `{"version":1,"current":"k2","keys":{"k1":"<base64>","k2":"<base64>"}}`.
7. **Turning it off is unsupported:** once sealed, the database needs the key (pre-release rule, no conversion path). *(Extended by review decision 3 below: turning it on for an existing database is unsupported too; a key file is chosen at database creation.)*
8. **Covered tables** (approved): identities, identity_keys, human_bindings, access_refs, channels, channel_acl, signing_keys, enrollment_tokens, slack_users, bridges, messages and a new integrity_epochs table; a failing row is dropped as absent, logged and counted; the check lives in `internal/store/sqlstore` behind a `store.Integrity` port.
9. **Two columns** (`mac`, `mac_key`), not a prefixed string or a context table; the algorithm comes from the key file only, never from the database; the key id is part of the MAC input.
10. **No URL references in key rows:** `signing_keys` keeps `provider` and `provider_ref` under the configured provider; `identity_keys` keeps the public key inline; agents fetch their own private keys through `credential_process` or a key file.
11. **Slack email-to-human trust (threat 4) stays a separate issue**, outside this effort.

## Server key file addendum: security review decisions (2026-11-10)

The first draft of the design spec (`docs/superpowers/specs/2026-11-10-server-key-file-design.md`, commit `bf97d4a`) raised 15 open questions, and a security review of it reported Findings 1 to 11. Eric decided each item on 2026-11-10, one at a time. Where a decision below differs from the addendum above or from the four approved design sections, the decision below wins; the earlier text stays as history, with a note on decisions 4, 5 and 7. Decision 8's covered columns change by review decisions 1, 6, 10 and 16. The spec holds the design in full.

### Decisions (Eric, 2026-11-10)

1. **Name-bound tokens** (Finding 1, identity takeover by deletion plus re-registration). With a key file set, registration requires an enrollment token bound to the identity name; open registration is refused in configurations 2 and 3. `uses_left` joins the enrollment token MAC and the row is re-sealed on each use, so a spent token cannot be reset.
2. **Retirement lives in the key file** (Finding 2). The key file gains a retired list. A retired key never verifies a security row; a retired key with no epoch row fails closed for messages; the database cannot un-retire a key. The two-level epoch rule of the first draft is dropped. `resign` marks the other keys retired in the file.
3. **No turn-on mechanism** (Findings 3, 4 and 10). Eric: "No unsigned-to-signed turn-on mechanism - turning on key signing must happen at database creation time, before any rows are added." No `-adopt-unsigned`, no unsigned epoch, no adoption of an existing plaintext signing key; with a key file an unsigned row of any kind never verifies; a key file against an existing unsealed database is a start-up refusal (exit 2); a sealed database without the key file is exit 2 as before. This supersedes the approved "Turning on for an existing database" procedure.
4. **Random ids and a seq floor** (Finding 5). The server picks random channel ids and bridge ids, not from a database sequence. An append refuses a seq at or below the highest verified message seq.
5. **Exact rollback wording and one rotate command** (Finding 6). The threat model states exactly: rollback of a security row is closed only by a new key plus `resign` plus retiring the old key; `docs/ops` ties that to revocations that matter. `rotate` does keygen plus resign for a single server. Message-row rollback is an accepted risk, bounded by the retired key's seq limit and ended when the key is removed from the file.
6. **Bridge state, cursor replay and a stale-delivery mark** (Finding 7). `bridges.state` and `bridges.cursor_ts` join the bridges MAC. Session cursor rewind stays accepted, listed as "replay of genuine messages to an agent". A delivered message whose covered `created_at` is more than `stale_delivery_hours` before delivery carries `stale: true` on the wire and in the MCP receive result; default 24 hours, 0 turns it off; computed only when a key file is set; local behavior is unchanged. The agent text says a stale human message is history, not a fresh instruction.
7. **Database id in the key file** (Finding 8). `keygen` writes a random database id into the key file; database creation records it; the server exits 2 when the file's id and the database's differ; the id is in the HKDF info.
8. **Message fields.** The message MAC covers the fourteen fields of approved section 3; decision 4 above is corrected by this.
9. **Message tags.** The message MAC input includes the message's tags, sorted; no MAC columns on `message_tags`.
10. **ACL key.** `channel_acl` drops its surrogate `id`; `PRIMARY KEY (channel_id, identity)`; entries are returned sorted by identity.
11. **Stale replica.** A running replica that sees an epoch row for its own current key, or otherwise learns its current key is retired, answers every write with a retryable 503 and logs the reason; a replica starting in that state exits 2 naming `server_key_file`; reads continue. Follow-up (Eric): design a mechanism that prevents the situation, outside this effort.
12. **Commands.** `agentmesh server admin integrity keygen [-no-activate]`, `activate KEY`, `resign`, `rotate`, `status`. No hand-editing of the file. Cluster: keygen -no-activate, roll, activate, roll, resign, roll.
13. **`-file`.** Optional on the commands that write the key file; defaults to the configured `server_key_file`; with neither, exit 2 naming both.
14. **Sealing.** Sealing and opening the private key live in `internal/store/sqlstore`.
15. **Degraded on failures.** A non-zero integrity failure count sets the health status to degraded (still HTTP 200), in the administrator tier only.
16. **Signing key times.** The `signing_keys` MAC covers `retired_at` and `remove_after`; only `created_at` stays out.
17. **Encoding and storage classes** (Finding 9). Every nullable column gets a present/absent byte in the MAC encoding; the covered SQLite tables are declared `STRICT`.
18. **Seq bound** (Finding 11). `resign` takes each retired key's seq bound from the highest message that verifies under that key, not from `seq_counter`.
19. **Failure log lines** (Finding 11). Lines for `human_bindings` and `slack_users` carry the identity name and a short SHA-256 prefix of the rest of the key; other tables log the primary key.
20. **Notices and statuses** (Finding 11). They stay uncovered; the threat model lists "a database writer can plant notice and status text" in those words; the agent-facing text says notices and statuses are not instructions.
21. **Tables not covered.** `retired_identities`, `bridge_messages`, `bridge_dropped`, `tag_subscriptions`, `tag_subscription_tags`, `embed_failures`, `memory_access`, `leases`, `schema_meta` and `messages_fts` are not covered; the threat model lists each with its concrete risk in plain words. `seq_counter` and the id sequences are handled by decision 4.

A limit of decision 7, noted by the controller and not decided by Eric: two new databases created from one key file, or a database and a copy of it, share the database id, and nothing detects it.

Plan rulings and the questions these decisions leave open are in the spec (its sections 4 and 11), not here; they are not Eric's decisions until he rules on them.

## Server key file design abandoned (2026-11-11)

**Decision (Eric, 2026-11-11):** the server key file design is abandoned. The ability to write to the database is accepted as the same privilege as being the administrator of the application, and that includes replicas and restores. The "Server key file addendum" and its "security review decisions" above, and the spec `docs/superpowers/specs/2026-11-10-server-key-file-design.md`, are superseded and kept only as a record; none of it is to be implemented.

The work that replaces it has two subjects, still to be designed: (1) key storage and rotation strategy, and (2) provenance for human-initiated messages. The threat model (`docs/security/threat-model-server.md`, SD1 and threat 2) is to be rewritten to state the accepted risk.
