# Operations

What the server tells people and tools about itself and its agents: the
agent status board, health, the write-inspection webhook, and metrics.

## Agent statuses

**status-01** An agent's status is a `tag`, a `text` (a line, 1 to 200 bytes), an optional `problem` (a line, at most 200 bytes), an optional `context` (as task-62), the session that set it and the time. There is one current status per identity.

**status-02** The settable tags are `idle`, `planning`, `implementing`, `reviewing`, `waiting`, `blocked` and `needs-human`. `offline` is reported by the server only. A missing or unknown tag, or `offline`, is refused with `validation`.

**status-03** `set_status` sets the calling agent's own status from one of its sessions (access-41). Every call writes a new revision, even when nothing changed. When it gives no `context`, the session's default context (delivery-01) is used.

**status-04** An identity with no live session (delivery-03) is reported as `offline`, with its last stored status kept beside it (`last_tag`, `last_text`) and `since` the time that status was set. Nothing is written when a session closes or lapses.

**status-05** `list_statuses` returns the current status of every agent the caller may see (access-30), with `live` true or false; agents that never set a status appear with no status. `status_history` returns one agent's revisions, newest first.

**status-06** Each identity keeps its newest `status_history_count` revisions (1 to 1000, default 20), counting the current one; the oldest beyond that are deleted by the same write. Status revisions are deleted with their identity and never by time.

**status-07** Status changes are not delivered as messages; clients read the board.

## Health

**health-01** `GET /livez` answers 200 with no body while the process is running. It needs no authentication, never touches the database and never fails because of a dependency, so a liveness probe never restarts a replica for a database outage.

**health-02** `health` reports readiness. It answers 503 with a fixed `unavailable` problem ("store unreachable") when the database cannot be reached; the cause goes only to the server log. Otherwise it answers 200 with a document whose detail depends on the caller:
- no credentials: `status` only (`ok` or `degraded`);
- any identity: also the server version, `started_at`, the database engine and schema version, and the embedding state (search-33, search-34: configured or not, the last pass's outcome and time, pending and rejected counts);
- an administrator: also this replica's maintenance state (last run, its outcome, whether it holds the maintenance lock), the inspection state (health-04) and every current warning (for example "no administrator exists", identity-66).

**health-03** A request to `health` that presents an invalid or expired token is refused with `unauthenticated`, not answered at the no-credentials tier, so a client with a stale token sees the failure.

**health-04** `status` is `degraded` when any of these holds: the embedding provider's last pass failed; the inspector's last call failed; maintenance has not completed on any replica for three maintenance intervals; no administrator exists. The no-credentials tier says only that something is wrong, not what.

## Write inspection

**inspect-01** When `inspection_endpoint` is configured, every content write is sent to that webhook before it is stored: `send` (relayed sends included), `create_memory`, `edit_memory`, `create_task` (comments included), and `update_task` when it changes the subject, description or metadata. Claims, releases, status and owner changes, moves, deferrals, deletes, reads and administration are not inspected. No identity or channel is exempt.

**inspect-02** The request carries the content exactly as it would be stored (subject, content or description, tags, metadata, context, origin, thread root), the sender's name and kind, the session, the channel's name and kind, the operation, and a new `request_id` for each call. It carries no ACL, administrator flag or scope. The server authenticates to the webhook with a bearer key given as the path of a file that holds it.

**inspect-03** The webhook answers `allow` or `refuse` (with an optional `code` and `reason`, and an optional `notify` flag). Nothing else is accepted: no redaction and no hold. An `allow` that carries a `code` or `reason` is treated as a failure (inspect-05).

**inspect-04** A refused write is not stored and is answered `inspection_rejected` (HTTP 422, not retryable); the inspector's `code` and `reason` go to the server log with the `request_id`, not to the sender.

**inspect-05** A failure (no answer within `inspection_timeout`, default 5 seconds; a non-2xx answer; an answer that is not one of inspect-03's) follows `inspection_on_failure`: `closed` (the default) refuses the write with `unavailable` (HTTP 503, retryable) and stores nothing; `open` stores the write uninspected. Either way the failure is logged at warn and marks health `degraded` until an inspection succeeds.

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

## Decisions

### Agent statuses from the archive and agentbus
- Sources: archive ADR 0014 (Eric, 2026-10-27: per identity, offline derived at read, agents set only their own, eight tags with `offline` server-only, prune to 20 at write, pull only, a revision on every call, `problem` optional) and agentbus ADR 0026 (the same decisions).
- Choice: adopted, status-01 to status-07.
- Call: Eric (carried over)

### Context on status reports (#97)
- Sources: #97 (context on status reports, with a session default); task-62.
- Choice: status-01 and status-03.
- Call: proposal

### Health tiers and probes
- Sources: archive ADR 0010 (Eric, 2026-10-25: one tiered operation; an invalid bearer is 401; 503 is a fixed problem; the probe tier sees `degraded`; the identity tier sees engine, schema and embedding state; liveness separate from readiness).
- Options: liveness on discover (archive) or a dedicated `/livez`.
- Choice: health-01 to health-04; liveness is a dedicated `/livez` that touches nothing, since this contract has no discover operation.
- Call: Eric (carried over); proposal (`/livez`, the `degraded` conditions)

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
