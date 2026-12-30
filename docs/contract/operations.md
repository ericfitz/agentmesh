# Operations

What the server tells people and tools about itself and its agents: the
agent status board, health, the write-inspection webhook, and metrics.

## Agent statuses

**status-01** An agent's status is a `tag`, a `text` (a line, 1 to 200 bytes), an optional `problem` (a line, at most 200 bytes), an optional `context` (as task-62), the session that set it and the time. There is one current status per identity.

**status-02** The settable tags are `idle`, `planning`, `implementing`, `reviewing`, `waiting`, `blocked` and `needs-human`. `offline` is reported by the server only. A missing or unknown tag, or `offline`, is refused with `validation`.

**status-03** `set_status` sets the calling agent's own status from one of its sessions, which the request names with the header `Agentmesh-Session` (access-41, delivery-08). Every call writes a new revision, even when nothing changed. When it gives no `context`, the named session's default context (delivery-01) is used.

**status-04** An identity with no live session (delivery-03) is reported as `offline`, with its last stored status kept beside it (`last_tag`, `last_text`) and `since` the time that status was set. Nothing is written when a session closes or lapses.

**status-05** An agent's current status is served on its `list_identities` entry (identity-53), as `status`, in the form status-04 gives (`offline` with `last_tag`, `last_text` and `since` when the agent has no live session); an agent that never set a status has no `status`. There is no separate status list. `status_history` returns one agent's revisions, newest first; for a human, who has no status, it answers an empty list.

**status-06** Each identity keeps its newest `status_history_count` revisions (1 to 1000, default 20), counting the current one; the oldest beyond that are deleted by the same write. Status revisions are kept for as long as the identity exists, a retired identity included (identities are never deleted), and are never deleted by time.

**status-07** Status changes are not delivered as messages; clients read the board.

## Health

**health-01** `GET /livez` answers 200 with no body while the process is running. It needs no authentication, never touches the database and never fails because of a dependency, so a liveness probe never restarts a replica for a database outage.

**health-02** `health` reports readiness. It answers 503 with a fixed `unavailable` problem ("store unreachable") when the database cannot be reached; the cause goes only to the server log. Otherwise it answers 200 with a document whose detail depends on the caller:
- no credentials: `status` only (`ok` or `degraded`);
- any identity: also the build (`build`: the server version, the full git commit id, the commit time, the Go version, and whether the tree had uncommitted changes), `started_at`, the database engine and schema version, and the embedding state (search-33, search-34: configured or not, the last pass's outcome and time, pending and rejected counts);
- an administrator: also this replica's maintenance state (last run, its outcome, whether it holds the maintenance lock), the inspection state (inspect-05) and every current warning (for example "no administrator exists", identity-66, or a bootstrap-bound channel whose name differs from its file entry, identity-68: the next start would fail).

**health-03** A request to `health` that presents an invalid or expired token is refused with `unauthenticated`, not answered at the no-credentials tier, so a client with a stale token sees the failure.

**health-04** `status` is `degraded` when any of these holds: the embedding provider's last pass failed; the inspector's last call failed; maintenance has not completed on any replica for three maintenance intervals (health-05); no administrator exists. A bootstrap-bound channel whose name differs from its file entry (identity-68) is a warning only and never makes `status` `degraded`. The no-credentials tier says only that something is wrong, not what.

**health-05** Maintenance runs on a replica every `maintenance_interval_seconds` (1 to 3600, default 60), under the maintenance lock (health-02). A *maintenance interval* is that period.

## Write inspection

**inspect-01** When `inspection_endpoint` is configured, every content write is sent to that webhook before it is stored: `send` (relayed sends included), `create_memory`, `edit_memory`, `create_task` (comments included), and `update_task` when it changes the subject, description or metadata. In addition, any operation whose request carries a `context` member (`open_session`'s default context, `claim`, `release`, `defer`, `undefer`, `set_status`, and the writes above) sends that context, with the same refusal (inspect-04) and failure (inspect-05) rules. An operation whose request carries no `context` and changes no content is not inspected: owner changes, moves, deletes, reads and administration. No identity or channel is exempt.

**inspect-02** The request is a JSON object whose members are named after what it carries: `request_id` (a new id for each call), `operation` (api-06), `sender_name` and `sender_kind`, `session` and `display_name` (the session the request names, delivery-08; both absent when it names none), `channel_name` and `channel_kind` (absent when the operation has no channel: `open_session`, `set_status`), and the content exactly as it would be stored: `subject`, `content` (message or memory), `description` (task), `tags`, `metadata`, `context`, `origin` and `thread_root`, each absent when the operation has none. It carries no ACL, administrator flag or scope. The server authenticates to the webhook with a bearer key given as the path of a file that holds it. The OpenAPI document describes the exchange as the webhook `inspectWrite` (InspectionRequest and InspectionVerdict).

**inspect-03** The webhook answers a JSON object with `verdict` (`allow` or `refuse`) and optionally `code` (a line, at most 64 bytes), `reason` (a text, at most 1024 bytes) and `notify` (a boolean). Nothing else is accepted: no redaction and no hold. An `allow` that carries a `code` or `reason` is treated as a failure (inspect-05).

**inspect-04** A refused write is not stored and is answered `inspection_rejected` (HTTP 422, not retryable); the inspector's `code` and `reason` go to the server log with the `request_id`, not to the sender.

**inspect-05** A failure (no answer within `inspection_timeout_seconds`, default 5; a non-2xx answer; an answer that is not one of inspect-03's) follows `inspection_on_failure`: `closed` (the default) refuses the write with `unavailable` (HTTP 503, retryable) and stores nothing; `open` stores the write uninspected. Either way the failure is logged at warn and marks health `degraded` until an inspection succeeds.

**inspect-06** What is stored is exactly what was inspected. If the content to be stored would differ from what the webhook saw (for example a concurrent edit changed the merged task metadata), the write is refused with `conflict` (retryable) and nothing is stored.

**inspect-07** Log lines about inspection never contain the payload. A verdict with `notify` set logs a warn line asking for operator attention.

**inspect-08** If the caller's request ends while the webhook is being called, nothing is stored.

## Metrics and traces

**metrics-01** Metrics are served for Prometheus on a separate listener, `metrics_listen` (empty, the default, means off), outside the API and its OpenAPI document. They are produced through the OpenTelemetry metrics API and its Prometheus exporter.

**metrics-05** Every request to the metrics listener needs a bearer token issued by one of the server's configured OIDC providers (identity-30), typically obtained by the scraper with the client_credentials grant at that provider. The server verifies it against the provider's published keys, its issuer, its expiry, and an audience equal to the server setting `metrics_audience`. It then requires the token's (`iss`, `sub`) pair to appear in the `metrics_readers` list. Any failure is answered 401 with no detail; the reason goes to the server log.

**metrics-06** `metrics_readers` is a list of zero or more {`issuer`, `subject`} pairs, set in server configuration. With none, every request to the metrics listener is refused. A metrics reader is not an identity: it gets no server token, cannot call the API, and appears in no identity list.

**metrics-02** The metric set covers at least: API requests by operation, status class and error code, with durations; open watches and sessions; delivered messages and batches; database query durations and connection pool use; maintenance runs and their outcomes; embedding passes, pending and rejected counts; inspection outcomes and durations; authentication outcomes by method; build information.

**metrics-03** Labels are drawn from fixed sets (operation ids, status classes, error codes, enums) plus identity, channel and scope names, each name label capped at `metrics_label_cap` distinct values (default 100) with the rest counted as `_other`. Human identities are reported as `_human`. No metric carries a host name, connection string, secret, content or email.

**metrics-04** Traces are exported through OpenTelemetry when an exporter is configured, and off otherwise. Spans carry the same labels as metrics-03 and never content.

## Logs

**log-01** The server writes its log to standard output, one JSON object per line. There is no logs endpoint; collecting and shipping the log is the platform's job.

**log-02** Every line has `time` (RFC 3339, UTC with the `Z` designator, millisecond precision, for example `2026-12-06T14:03:07.123Z`), `level` (`debug`, `info`, `warn` or `error`), `msg` and, when a request caused it, `request_id`; where they apply it also has `operation`, `identity` (the identity's name, never an email), `session`, `channel` and the error `code`. A request's line has its `status`; 499 there means the server saw that the client had left before it was answered, so no answer with that status is ever sent. `log_level` sets the lowest level written (default `info`).

**log-03** No log line contains message, memory or task content, metadata or context values, tokens, secrets, key material, connection strings or emails.

**log-04** When an OpenTelemetry exporter is configured, log records are also exported through it, carrying the trace and span ids of the request that caused them (metrics-04). Off otherwise.

**log-05** Administrative actions are logged at `info` with `audit: true`: the operation, the acting identity, the target, the outcome, and the bootstrap file's label when the bootstrap file caused it. Administrative actions are identity and credential changes, list changes (`users`, `admins`), scope changes, channel creation (by any caller allowed to create one), channel ACL changes, channel rename and deletion (by any caller allowed to rename or delete it), message redaction (by any caller allowed to redact), channel catch-up and retention overrides, enrollment tokens issued, and each bootstrap apply. Every attempt by a caller who passed the administrator check is logged, whatever its result, with the outcome set to match (ADR 0005 Decision 34 gives the team reading: one line, outcome `ok` or the problem code answered). A caller refused as a non-administrator (`forbidden`, `unauthenticated`) is not logged. There is no durable audit store in the server; ACL changes are also kept as `acl_change` messages (access-12) until chat retention removes them (channel-16).

## Decisions

### Agent statuses from the archive and agentbus
- Sources: archive ADR 0014 (Eric, 2026-10-27: per identity, offline derived at read, agents set only their own, eight tags with `offline` server-only, prune to 20 at write, pull only, a revision on every call, `problem` optional) and agentbus ADR 0026 (the same decisions).
- Choice: adopted, status-01 to status-07.
- Call: Eric (carried over)

### Maintenance interval and list order
- Sources: task-51 and health-04 used a "maintenance interval" with no setting; api-41 required every list to name its order and `list_statuses` did not.
- Choice: health-05 defines `maintenance_interval_seconds` (default 60); status-05 first ordered the status list by identity name, and its entries are now members of `list_identities`, ordered as identity-53 says (by name).
- Call: proposal

### Context on status reports (#97)
- Sources: #97 (context on status reports, with a session default); task-62.
- Choice: status-01 and status-03.
- Call: proposal

### Health tiers and probes
- Sources: archive ADR 0010 (Eric, 2026-10-25: one tiered operation; an invalid bearer is 401; 503 is a fixed problem; the probe tier sees `degraded`; the identity tier sees engine, schema and embedding state; liveness separate from readiness).
- Options: liveness on discover (archive) or a dedicated `/livez`.
- Choice: health-01 to health-04; liveness is a dedicated `/livez` that touches nothing, since this contract has no discover operation.
- Call: Eric (carried over); proposal (`/livez`, the `degraded` conditions)

### Build information in health
- Sources: Eric (2026-12-06): health must name the exact build (for example the commit id); a version alone is not enough.
- Choice: health-02's identity tier carries `build` (version, commit id, commit time, Go version, modified flag); the no-credentials tier does not, so an anonymous caller cannot fingerprint the build; api-71 drops the server version for the same reason.
- Call: Eric, 2026-12-06 (build information); proposal (identity tier only, the members, dropping the version from `info`)

### Status served on identities
- Sources: Eric (2026-12-06) asked why statuses had their own list beside `list_identities`; with a `kind` filter the two lists nearly duplicated each other.
- Options: fold the current status into identity entries; keep a separate status list; both.
- Choice: status-05: the current status is a member of each agent's `list_identities` entry; `list_statuses` is removed; `set_status` and `status_history` stay.
- Reason: one call for a who's-here view; one list instead of two.
- Call: Eric, 2026-12-06

### Write inspection
- Sources: archive ADR 0013 (Eric, 2026-10-27: allow and refuse only; webhook only; fail closed by default; 422 refusal and 503 failure; the request contents without ACLs; content writes only; no exemptions; warn log lines, never the payload; a digest check between inspection and write).
- Choice: adopted, inspect-01 to inspect-08. The Slack bridge is now an API client, so its posts are inspected as ordinary relayed sends.
- Call: Eric (carried over); proposal (the 5-second timeout, comments inspected as task creates)

### Metrics on OpenTelemetry, served to Prometheus (#37)
- Sources: archive ADR 0024 (Eric, 2026-11-06 and 2026-12-03: a separate `metrics_listen`, off by default; the OpenTelemetry metrics API with its Prometheus exporter; capped name labels with `_other`; humans as `_human`; no hosts, DSNs or secrets); ADR 0023 (Eric, 2026-12-03: OpenTelemetry in the server, off by default).
- Choice: adopted, metrics-01 to metrics-04, in the first release (the design's first release carries the full contract).
- Call: Eric (carried over); proposal (the label cap of 100, first release)

### Who may scrape metrics
- Sources: archive ADR 0024 decision 2 (Eric, 2026-11-06: the metrics listener is authenticated by a client_credentials grant on that listener, with a new `service` identity kind and a metrics-only audience).
- Options: a `service` identity kind with its own grant (the October decision); an agent identity on a list; network protection only; tokens from the configured OIDC providers, allowed by (issuer, subject).
- Choice: metrics-05 and metrics-06: tokens from the configured OIDC providers, checked against a `metrics_readers` list of (issuer, subject) pairs; no new identity kind.
- Reason: scrapers authenticate where the organization already manages workload identities, and Prometheus supports the client_credentials grant natively.
- Call: Eric (security), 2026-12-06; supersedes archive ADR 0024 decision 2. Proposal: `metrics_audience`, an empty list refusing everything, 401 with no detail.

### Logs to standard output, audit as log lines
- Sources: Eric (2026-12-06) asked whether logs need an endpoint like metrics; archive ADR 0023 (OpenTelemetry in the server, off by default).
- Options for audit: log lines marked `audit`; a durable audit table with an administrator read operation.
- Choice: log-01 to log-05: JSON lines to standard output, optional OTLP export, audit as marked log lines.
- Reason: logs are collected by the platform, not scraped; one mechanism, and retention for audit comes from the operator's log pipeline.
- Call: Eric, 2026-12-06 (approved as proposed); timestamps RFC 3339 UTC `Z` with milliseconds (Eric, 2026-12-06)

### Context is inspected wherever it is set
- Sources: review of the contract (2026-12-06): `claim`, `release`, `defer`, `undefer`, `set_status` and `open_session` stored a `context` (32 values of 1024 bytes) that was delivered to subscribers, and inspect-02 itself lists context as inspected content, yet those operations were never inspected.
- Options: inspect content writes only; inspect every operation whose request carries a `context`.
- Choice: inspect-01: any operation whose request carries a `context` sends it, with inspect-04 and inspect-05 unchanged. `set_status` `text` and `problem` stay uninspected.
- Reason: Eric's ruling covers `context`: no context a client can store and another identity reads travels on an uninspected path. `set_status` `text` and `problem` and the session `hint` stay uninspected by the carried-over decision (status is not content, archive ADR 0014).
- Call: Eric (security), 2026-12-06 (context)

### The inspection webhook has a wire format
- Sources: review of the contract (2026-12-06): inspect-02 and inspect-03 described the exchange and named no member; an operator writes the inspector against this text.
- Choice: inspect-02 and inspect-03 name the members; the OpenAPI document carries the webhook `inspectWrite`; operations are named by their `operationId` in snake_case (api-06).
- Call: proposal

### Status revisions outlive nothing but the count
- Sources: review of the contract (2026-12-06): status-06 said revisions are deleted with their identity, but identities are never deleted (identity-02, identity-51); `status_history` for a human was unstated.
- Choice: status-06: kept for as long as the identity exists, retired included, never deleted by time (only the count of status-06 trims); status-05: a human's `status_history` is an empty list.
- Call: proposal

### A warning for a renamed bootstrap channel
- Sources: security review of the contract (2026-12-06): renaming a bootstrap-created channel fails the next start (identity-68), which the operator may learn of only at a crash restart.
- Choice: health-02 (administrator tier) lists the mismatch as a warning, and health-04 counts it as degraded (superseded: health-04 now treats it as a warning only, so a channel admin cannot move the public `status`).
- Reason: the operator should be told while the server is still running.
- Call: proposal
