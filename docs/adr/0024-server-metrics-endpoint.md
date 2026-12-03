# ADR 0024: Server metrics for Prometheus and Kubernetes

Status: Accepted 2026-12-03 (issue #37; see Eric's decisions of 2026-12-03 at the end). Nothing here is built.

## Context

Issue #37 asks for a scrapeable metric set (HTTP by operation, long-polls, store, maintenance, delivery, auth, Slack bridge, rate limiter, process). `GET /v1/health` is a point-in-time document, not a time series. Issue #31 (the load harness) depends on this metric set.

## Eric's decisions of 2026-11-06 (issue #37, transcribed)

1. Library: `prometheus/client_golang`, always built into the default binary, off at runtime by default, behind a narrow internal port so an OpenTelemetry adapter could replace it later. Rejected then: OpenTelemetry with a Prometheus exporter (larger dependency tree that includes client_golang anyway) and a build tag.
2. Served on a separate listener `metrics_listen` (empty means off), outside `api/openapi.yaml`, authenticated: the OAuth2 client_credentials grant at `POST /token` on that listener only, metrics-only audience, scrapers are identities of a new kind `service` (`server admin create-service NAME`, a hashed 256-bit secret, `reset-credential` rotates it), `metrics_identities` lists who may use the grant.
3. Labels: operation id, status class, `bus.Code`, fixed enums, plus identity, channel, scope and session names with per-label caps and `_other` overflow.
4. Humans are reported as `_human`; no hostnames, DSNs or secrets; build info is allowed.

## What changed since (the open question)

ADR 0023 (accepted 2026-12-03) and issue #82 put the OpenTelemetry SDK in the server, off by default, with `otelhttp` request metrics already available when an exporter is configured. Decision 1's reason for rejecting OpenTelemetry (a larger dependency tree) no longer holds: the tree is in the binary already. Decision 1 also named OpenTelemetry as the later replacement behind the port.

## Open question for Eric

1. Build the #37 metric set on the OpenTelemetry metrics API already in the server, served to Prometheus through the OTel Prometheus exporter on `metrics_listen` (option A, recommended: one instrumentation API, no second metrics library, the `internal/server/telemetry` import rule already confines it), or keep decision 1 as written and add `prometheus/client_golang` beside OpenTelemetry (option B: two metric stacks in one binary, but the Prometheus text format and its cardinality controls are native, and OTel stays pure push)?

Decisions 2 to 4 are independent of the answer and need no change.

## Consequences

Option A drops the narrow port (OTel is the port) and changes the import rule from a new one to the existing `otel-confined`. Option B adds a dependency and a `prometheus-confined` rule. Either way #31 waits on this issue.

## Eric's decisions of 2026-12-03

1. Option A: build the #37 metric set on the OpenTelemetry metrics API already in the server, served to Prometheus through the OTel Prometheus exporter on `metrics_listen`. This supersedes decision 1 of 2026-11-06 (client_golang); no narrow port, the existing `otel-confined` import rule applies. Decisions 2 to 4 stand.
