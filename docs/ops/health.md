# Health

Two probes with different jobs, a tiered document, and four places to read it (HTTP, the TUI, the MCP tool and the CLI). The definitive description of the document is `api/openapi.yaml` (operation `health`, schema `Health`); this page explains how to use it. The design decisions are in ADR 0010.

## The two probes

| Probe | Request | Answers 200 when | Use it for |
| --- | --- | --- | --- |
| Liveness | `GET /v1/discover` | the process serves; it never touches the store | restarting a stuck process |
| Readiness | `GET /v1/health` | the store answers (`status` is `ok` or `degraded`) | taking a replica out of rotation |

A database outage fails readiness (503) and never fails liveness, so an orchestrator does not restart a healthy process because Postgres is down. A probe must send no `Authorization` header: a stale or invalid bearer on `/v1/health` is a 401, not the probe tier.

Kubernetes (`deploy.md`, section 6, has the complete Deployment and Service):

```yaml
startupProbe:            # a first start creates the schema and its first leaf
  httpGet: {path: /v1/discover, port: 8420}
  periodSeconds: 2
  failureThreshold: 30
livenessProbe:
  httpGet: {path: /v1/discover, port: 8420}
  periodSeconds: 10
  timeoutSeconds: 2
  failureThreshold: 3
readinessProbe:
  httpGet: {path: /v1/health, port: 8420}
  periodSeconds: 2
  timeoutSeconds: 2
  failureThreshold: 1
```

Readiness is also how a replica leaves the Service on shutdown. On SIGTERM `/v1/health` answers 503 (`detail` `shutting down`, `retryable` true) for `shutdown_delay_seconds` (default 5) while every other operation, `/v1/discover` included, keeps serving; then the listener closes and the drain starts (`configuration.md`, "Shutdown"). Keep the delay longer than `periodSeconds` times `failureThreshold` plus the time the endpoint change takes to reach your proxies, and set `terminationGracePeriodSeconds` to at least the delay plus `shutdown_timeout_seconds` plus 5. The image has no shell, so the drain lives in the server and there is no `preStop` exec hook.

A plain proxy (any health check that accepts a 2xx) points at `/v1/health`; a 503 removes the replica and the next 200 returns it. The image has no shell or `curl` and no Docker `HEALTHCHECK`, so probe from the host or the orchestrator, not from inside the container.

## The document

`GET /v1/health` answers one JSON document; what it contains depends on who asks (Decision 73). Members above the caller's tier are absent, never null.

| Caller | Sees |
| --- | --- |
| No `Authorization` header | the probe tier: `status`, `tier` (`probe`), `version`, `protocol_version`, `now` |
| A valid bearer for a registered identity | the identity tier (`tier` `identity`): the probe tier plus `started_at`, `store` and `embeddings` (state, backlog, rejected) |
| A valid bearer for an administrator | the admin tier (`tier` `admin`): everything, including the embedding model and last error, `storage`, `notices` and `maintenance` |
| A bearer the server rejects | 401 `unauthenticated`, no document |
| A valid bearer whose identity no longer exists | 403 `not_registered` |

The administrator flag is the one that gates `GET /v1/admin/status` (see `admin-bootstrap.md`).

| Member | Type | Tier | Meaning |
| --- | --- | --- | --- |
| `status` | `ok`, `degraded` | probe | see the status rule below |
| `tier` | `probe`, `identity`, `admin` | probe | what the caller got, so "healthy" and "I only got the probe view" differ |
| `version` | string | probe | the server's version; the same value as `server_version` in `/v1/discover` |
| `protocol_version` | string | probe | the wire protocol version (`info.version` of `api/openapi.yaml`; the same value as `protocol_version` in `/v1/discover`), independent of `version`: the major is the `/v1` path, the minor is bumped on every addition, the patch on a documentation-only change |
| `now` | integer, Unix ms | probe | the server's clock |
| `started_at` | integer, Unix ms | identity | when this process created its core |
| `store.engine` | `sqlite`, `postgres` | identity | the store engine |
| `store.schema_version` | integer | identity | the schema version the database holds |
| `embeddings.state` | `off`, `ok`, `failing` | identity | `off` with no embedder; `failing` while the `embedding` notice is set |
| `embeddings.backlog` | integer | identity | memories waiting for an embedding, capped at 1000 (`rules.SearchPageMax`), so 1000 means at least 1000 |
| `embeddings.rejected` | integer | identity | memories whose embedding was rejected |
| `embeddings.model` | string | admin | the embedding model (absent when `off`) |
| `embeddings.last_error`, `last_error_at` | string, integer | admin | the `embedding` notice's text and time (absent when unset) |
| `embeddings.rejected_last` | string | admin | the latest rejection reason (absent when none) |
| `storage` | object | admin | as in `GET /v1/admin/usage`: `bytes` (the enforced measure: used file bytes on SQLite, the logical sum of the rows' `size_bytes` on Postgres), `budget_bytes` (the budget of the store's engine), `evictable` (a budget is enforced: always `true`), `disk_bytes` (the physical size), `disk_ratio` (`disk_bytes / bytes`, 0 when `bytes` is 0), `tier` and, when set, the capacity `notice`. `tier` is `normal` at or below the sweep target (the budget less `cleanup_free_percent`), `approaching` above the target and at or below the budget, and above the budget `soft` while an orphaned bridge message, a tombstone past its floor or an expired enrollment token is still eligible for eviction, `hard` when only an idle task channel, an idle memory or an ordinary message is, and `exhausted` when nothing is |
| `notices` | array | admin | the `capacity`, `embedding` and `inspection` operator notices; `[]` when none |
| `maintenance.interval_seconds` | integer | admin | the maintenance tick period |
| `maintenance.owner` | string | admin | this process's lock owner |
| `maintenance.lock` | `held`, `held_elsewhere`, `unknown` | admin | the result of this process's last attempt to take the maintenance lock |
| `maintenance.last_tick_at` | integer, Unix ms | admin | when this process last ticked (absent before its first tick) |
| `maintenance.lock_error` | string | admin | the last lock error (absent when none) |
| `maintenance.jobs` | array | admin | the last tick's jobs: `name`, `changed`, `skipped`, and `error` when one failed; `[]` before the first tick or when the lock was held elsewhere |
| `signing` | object | admin | server mode only: `installation`; `intermediate` and `leaf` (`thumbprint`, `not_before`, `not_after`, whole `days_left`, negative once expired; each absent when the server holds none); `next_renewal_at` (Unix ms, 0 when none is scheduled); `trust_number`, `root_crl_number` and `leaf_crl_number` (0 when none); `last_failure_at` and `last_failure` (the last failed leaf renewal, cleared by the next success); `stopped` (`intermediate_expired`, `intermediate_revoked`, `root_expired` or `root_not_yet_valid`; absent while the server signs) |

### The status rule

- `degraded` when the `capacity`, the `embedding` or the `inspection` notice is set (an `inspection` notice that no replica has rewritten for `inspection_notice_ttl_seconds` no longer counts, and the next successful inspection on any replica clears it whatever its age), this process's last maintenance tick recorded a lock error or a failed job, or (server mode) the intermediate certificate has fewer than 30 days left, the last leaf renewal failed, the current leaf is missing or expired, or signing has stopped (`stopped` is set). Every tier sees the same `status`; only an administrator sees why.
- `ok` otherwise.
- Not a document (both this and the 401 are declared responses of the `health` operation in `api/openapi.yaml`): when the store does not answer, the response is a 503 problem (`application/problem+json`) with `code` `unavailable`, `retryable` true and `detail` exactly `store unreachable`. The cause (a driver error that names a host, user or file path) is logged on the server and never sent, because the probe tier is unauthenticated.
- Also not a document, and also a declared 503 of the `health` operation: from the moment the server is told to shut down (SIGTERM or SIGINT) until its listener closes (`shutdown_delay_seconds`, default 5; 0 skips the window), the response is a 503 problem with `code` `unavailable`, `retryable` true and `detail` exactly `shutting down`. Every other operation, `GET /v1/discover` included, keeps answering in that window.

## Examples

Output from a scratch server on loopback (`agentmesh server -listen 127.0.0.1:8431 -sqlite FILE`, with the three trust settings of `signing-keys.md`, "A first start").

Anonymous (the probe tier):

```
$ curl -sS -i http://127.0.0.1:8431/v1/health
HTTP/1.1 200 OK
Content-Type: application/json
...

{"now":1792911374927,"protocol_version":"1.0.0","status":"ok","tier":"probe","version":"2.0.0-dev"}
```

A rejected bearer:

```
$ curl -sS -i -H 'Authorization: Bearer bad' http://127.0.0.1:8431/v1/health
HTTP/1.1 401 Unauthorized
Content-Type: application/problem+json
...

{"code":"unauthenticated","detail":"invalid credential: invalid bearer token: malformed","instance":"/v1/health","retryable":false,"status":401,"title":"Unauthorized","type":"urn:agentmesh:problem:unauthenticated"}
```

With a bearer: `agentmesh login -profile P -identity I` on a server profile caches one in `<data dir>/tokens/P/I.json` (member `access_token`; mode 0600; it expires after `token_lifetime_seconds`, an hour by default):

```
$ BEARER=$(jq -r .access_token "$AGENTMESH_DATA_DIR/tokens/P/I.json")
$ curl -sS -H "Authorization: Bearer $BEARER" http://127.0.0.1:8431/v1/health
{"embeddings":{"backlog":0,"rejected":0,"state":"off"},"maintenance":{"interval_seconds":60,"jobs":[],"lock":"unknown","owner":"a31950eb95b5c835988bcf17"},"notices":[],"now":1793207928667,"protocol_version":"1.0.0","started_at":1793207928294,"status":"ok","storage":{"budget_bytes":2147483648,"bytes":352256,"disk_bytes":352256,"disk_ratio":1,"evictable":true,"tier":"normal"},"store":{"engine":"sqlite","schema_version":1},"tier":"admin","version":"2.0.0-dev"}
```

The `signing` member (administrator tier, server mode), read from a server that has just started, with `last_failure_at` 0 because no renewal has failed:

```
$ curl -sS -H "Authorization: Bearer $BEARER" http://127.0.0.1:8461/v1/health | jq -c .signing
{"installation":"example-prod","intermediate":{"days_left":364,"not_after":1826342663000,"not_before":1794806663000,"thumbprint":"6PxZftaT82DOzCV0LwDXP7Da33SNceu3T7qsh1jNPvQ"},"last_failure_at":0,"leaf":{"days_left":6,"not_after":1795411528000,"not_before":1794806668000,"thumbprint":"sDzE-2EaKNvhn5IGj29i2ywog0uUR9Qyj0m8S8CSFXI"},"leaf_crl_number":0,"next_renewal_at":1795109128534,"root_crl_number":0,"trust_number":1794806663307}
```

`next_renewal_at` is W/2 after the leaf was issued. The leaf also signs every human message (ADR 0019), so while the server has no usable leaf a write by a human, and an inbound Slack post, answers `unavailable`: retryable while a renewal is pending, not retryable when `stopped` is set. Agents' messages are not signed and are unaffected. After a failed renewal the status is `degraded`, `last_failure` carries the message and `last_failure_at` its time; when the intermediate has expired, the root has expired or is not yet valid, or the intermediate's key is revoked, `stopped` names why the server no longer signs; with the leaf expired and no renewal the token endpoint answers 503, and the status is `degraded` (`signing-keys.md`).

`agentmesh health [-profile P] [-identity I]` prints the same document, indented, using the profile's own credential. On a server profile it adds two members the server does not send: `clock_skew_ms` (the server's `now` minus this machine's clock at the request's midpoint, half the round trip allowed for) and, when the absolute skew is above the 60 second leeway of the signed-message checks, `clock_warning` naming both clocks and the effect (exactly 60 seconds is no warning). `agentmesh status` prints the same as a `clock skew:` line and, above the leeway, a `warning:` line. A local profile has one clock and shows neither. The skew is diagnostic only: nothing is shifted by it (issue #81). It exits 0 for `ok` and `degraded`, 1 for a `bus.Error` (an unreachable store among them) and 2 for a flag or resolution error.

## Reading `maintenance`

The maintenance block is this process's view, kept in memory; nothing about a run is stored in the database. The loop ticks once per `maintenance_interval_seconds`, the first tick one interval after start on the server (in local mode, in `agentmesh mcp` and `agentmesh tui`, after a random delay of up to one interval), so `lock` is `unknown` and `jobs` is empty until then (and after a lock error). After a tick (here with an interval of 1 second):

```
"maintenance":{"interval_seconds":1,"jobs":[{"changed":0,"name":"lapsed sessions","skipped":false}, ...14 jobs, 15 on a server...],"last_tick_at":1792911399430,"lock":"held","owner":"724fe2f04ea92cd30e839391"}
```

The one extra job on a server, which runs just before the last job (`assertion replay expiry`), is `expired leaf removal`. It reports how many leaf certificate rows it deleted: those whose "not after" is more than an hour past, at most 500 a run. An intermediate row is never deleted, and a revoked leaf's serial number stays on the CRL.

With several replicas over Postgres exactly one holds the maintenance lock. Ask each replica: the one that answers `held` runs the jobs, the others answer `held_elsewhere` with no jobs. Two replicas both answering `held`, or none while every replica reports recent ticks, is worth investigating. `owner` is the answering process's own lock owner, not the holder's.

A process that does not run the maintenance loop (an `agentmesh health` or a hook over a local profile) reports `unknown` and no jobs. In local mode only `agentmesh mcp` and `agentmesh tui` run the loop.

## Other surfaces

- TUI: `h` opens the overlay; its server line (status, server version, engine, schema, embeddings) comes from this endpoint when the overlay opens, and an administrator also sees the maintenance line. A failing endpoint shows `server unavailable · <error>`, never a toast. See `docs/tui.md`.
- MCP: the `health` tool returns the document as the agent's identity may see it.
- Discovery: `GET /v1/discover` lists `health` among `capabilities`, so a client can tell a server with the operation from an older one. A new operation or member bumps the protocol minor (`protocol_version`) instead of adding a capability; the existing capabilities stay.
