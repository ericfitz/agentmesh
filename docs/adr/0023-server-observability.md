# ADR 0023: Server observability (OpenTelemetry bridge and event stream)

Status: Proposed (issue #77). Nothing here is decided: the options survey and the recommendation are the controller's (Claude, 2026-12-01), written for Eric to accept, change or reject. No code accompanies it.

## Context

ADR 0022 Decision 7 sends the server's `log/slog` JSON records to standard output (optionally also to `log_file`) and leaves persistence to the platform; Decision 8 keeps `slog` as the in-code API, says the client takes no OpenTelemetry (OTel), and defers two questions to this ADR:

1. Traces and metrics for the server (an `otelslog` bridge and OTel instrumentation).
2. A near-real-time event stream of what happens in the server (for example Kafka behind an OTel Collector, or a domain-event feature).

Constraints already in force: the client binaries (`agentmesh`, `agentmesh-mcponly`) stay thin and do not import OTel; `agentmesh-mcponly` has an exact 14-module allowlist (`scripts/m10-exit-checks.sh`); the default server binary links no cloud SDK (`CGO_ENABLED=0`, build tags for key providers); `internal/core` and `internal/store` import rules are checked by the m4 to m8 scripts; records never carry message content (ADR 0022 plan ruling 8); the database writer is an administrator (Decision 22), so a stream is not a new trust boundary for that attacker.

## Off-the-shelf survey (build versus adopt)

Question 1, traces and metrics:

- Adopt the OTel Go SDK in the server only, with the `go.opentelemetry.io/contrib/bridges/otelslog` bridge for logs and the standard `otelhttp` handler wrapper for request spans and RED metrics. Cost: a new dependency family in `go.mod` (server binary only), configured by the standard `OTEL_*` environment variables, off unless an exporter endpoint is set.
- Adopt nothing in the process; run an OTel Collector (or Fluent Bit, Vector) that tails the JSON stdout. Cost: no traces or metrics, only logs; no code change. This is already what ADR 0022 Decision 7 permits.
- Build metrics ourselves (expvar or a Prometheus text endpoint). Not recommended: it duplicates the OTel SDK and adds a surface to keep in the spec.

Question 2, event stream:

- Adopt: a Collector pipeline from the `slog` JSON (or OTLP logs) to Kafka. Cost: events are log records, not a contract; their shape is whatever `slog` attributes happen to be; no ordering or replay guarantees from our side.
- Reuse what exists: the Bus is already an append-only, sequenced message log with `receive`, `watch` and `history`. Operational events (a session opened, a task reclaimed, a bridge archived, a signing key rotated) could be posted by the server to a reserved system channel by a reserved identity, the way `slack-bridge` is. Consumers (agents, the TUI, a bridge to Kafka written outside this repository) then use the existing, access-controlled, signed-where-human API. Cost: new reserved channel and identity, ACL rules in `internal/core/access`, and a decision about which events exist.
- Build a dedicated domain-event feature (an outbox table plus a publisher port with Kafka and webhook adapters). Highest cost: new schema (allowed before the first release, ADR 0004 addendum), a port and adapters, delivery semantics to specify. Only justified by a concrete consumer that needs at-least-once delivery outside the Bus.

## Recommendation

1. Traces and metrics: adopt the OTel SDK in the server only, behind the standard `OTEL_*` variables and disabled by default, in a separate follow-up after Eric accepts this ADR. Keep `slog` JSON on stdout as the primary log path; the `otelslog` bridge is added as a second handler, not a replacement. Add an import rule: OTel packages are imported only by `internal/server/...` and `internal/server/cmd`, never by `internal/core`, `internal/bus`, `internal/store`, `internal/client`, `internal/cli`, `internal/mcpserver`, `internal/mcpcli`, `internal/tui` or `cmd/agentmesh-mcponly` (a new `scripts/m7-exit-checks.sh` rule with a mutation in `check-gates-selftest.sh`).
2. Event stream: do not build one now. If a consumer appears, start with the reserved system channel on the existing Bus (second option), which needs no new transport; adopt a Collector-to-Kafka pipeline for operators who want logs in Kafka. Revisit a dedicated outbox only for a stated at-least-once requirement.
3. Out of scope and unchanged: the client takes no OTel; ADR 0022 Decisions 1 to 7 stand.

## Open questions for Eric

1. Is there a concrete consumer of server traces, metrics or events today, or is this speculative? (If speculative, accept only the import rule and defer the rest.)
2. Do you accept a new third-party dependency family (OTel) in the server binary?
3. Which operational events, if any, belong on a system channel, and who may read it?
4. Should the Docker image and release archives ship the exporter enabled, or only configurable?

## Consequences if accepted as recommended

- No change to the wire protocol or schema now. A later issue adds the OTel dependency, the import rule and operator documentation in `docs/ops/`.
