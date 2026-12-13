# Contract sources

Material each area is mined from, for ideas only. Nothing here is kept
because it exists; each idea is adopted, adapted or declined in the
owning area's Decisions section.

- `archive/` is `ericfitz/agentmesh-archive`, the original agentmesh.
- `agentbus/` is the agentbus repository (v1, in daily use).
- `#N` is an issue of `ericfitz/agentmesh-archive`.

## Every area

- archive/docs/superpowers/specs/2026-10-19-agentbus2-design.md
- archive/docs/journeys.md
- archive/internal/conformance/bus (the Bus suite and its ACL matrix)
- docs/adr/0005-part-2-inventory-rulings.md (Eric's rulings on the part 2 inventory; each rule it changed cites it)

## glossary

- archive/internal/names (the name rules)
- agentbus/docs/adr/0027-one-line-text-character-rule.md
- archive/docs/adr/0004-store-contract-and-storage.md

## identity

- archive/docs/adr/0002-authentication-and-credentials.md
- archive/docs/adr/0003-identity-sessions-and-delivery.md
- archive/docs/superpowers/specs/2026-10-23-federated-identity-design.md
- archive/internal/core/identities
- agentbus/docs/adr/0016-subagent-registration.md
- agentbus/docs/adr/0017-identity-from-harness-process.md

## access

- archive/docs/adr/0008-channel-access-control-lists.md
- archive/docs/adr/0011-one-access-check.md
- archive/docs/superpowers/specs/2026-10-25-accesscheck-design.md
- archive/docs/superpowers/specs/2026-10-25-channel-visibility-design.md
- archive/internal/core/access/decide.go
- archive/internal/core/scopes
- archive/docs/adr/0009-scopes-and-slack-bridge.md (scopes)

## channel, message

- archive/docs/adr/0001-transport-and-api.md
- archive/docs/adr/0006-no-direct-messages.md
- archive/docs/adr/0009-scopes-and-slack-bridge.md (bridge behaviors)
- archive/docs/superpowers/specs/2026-10-23-slack-bridge-design.md
- archive/internal/core/channels, archive/internal/core/messaging
- agentbus/docs/adr/0004-direct-messages-and-session-end.md
- agentbus/docs/adr/0009-message-tags-and-tag-subscriptions.md
- agentbus/docs/adr/0010-message-subjects.md
- agentbus/docs/adr/0019-drop-message-refs.md
- agentbus/docs/adr/0024-rail-sections.md
- agentbus/docs/superpowers/specs/2026-09-24-message-subjects-design.md
- agentbus/docs/superpowers/specs/2026-10-06-structured-tags-design.md
- agentbus/docs/superpowers/specs/2026-09-29-tag-conventions-design.md
- #96 (a backlog-shaped channel kind)

## delivery

- archive/docs/adr/0003-identity-sessions-and-delivery.md
- archive/docs/adr/0016-mcp-events.md
- archive/internal/core/delivery, archive/internal/core/sessions
- agentbus/docs/adr/0012-stop-hook-and-idle-wake.md
- agentbus/docs/adr/0022-sessions-survive-sleep.md
- agentbus/docs/adr/0023-wake-grace.md
- agentbus/docs/adr/0025-wake-park-and-session-names.md
- agentbus/docs/superpowers/specs/2026-09-09-persistent-subscriptions-design.md
- agentbus/docs/superpowers/specs/2026-11-28-maintenance-lease-takeover-design.md
- agentbus/docs/adr/0034-maintenance-lease-rank.md

## task

- archive/internal/core/tasks
- agentbus/docs/adr/0005-task-lists.md
- agentbus/docs/adr/0007-default-tasks-channel.md
- agentbus/docs/adr/0013-per-effort-task-channels-and-expiry.md
- agentbus/docs/superpowers/specs/2026-09-17-task-lists-design.md
- agentbus/docs/superpowers/specs/2026-09-27-task-channel-and-memory-expiry-design.md
- #92 (ready filter), #93 (typed references), #94 (deferral), #95 (compaction)

## memory

- archive/internal/core/memories
- agentbus/docs/adr/0008-memory-channels-are-search-only.md
- agentbus/docs/adr/0033-memory-hygiene.md
- agentbus/docs/superpowers/specs/2026-11-27-memory-hygiene-design.md

## search

- archive/internal/core/search
- agentbus/docs/adr/0018-embedding-failures-visible-and-isolated.md
- agentbus/docs/adr/0030-search-default-kinds-and-semantic-scope.md
- agentbus/docs/adr/0031-tag-filters-match-all.md
- agentbus/docs/adr/0032-embed-every-kind.md
- agentbus/docs/superpowers/specs/2026-11-27-search-kinds-scope-semantic-design.md
- agentbus/docs/superpowers/specs/2026-11-27-search-tags-all-of-design.md

## status, health, inspect, metrics

- archive/docs/adr/0010-server-health.md
- archive/docs/adr/0013-write-inspection.md
- archive/docs/adr/0014-agent-status.md
- archive/docs/adr/0023-server-observability.md
- archive/docs/adr/0024-server-metrics-endpoint.md
- archive/docs/superpowers/specs/2026-10-25-health-design.md
- archive/docs/superpowers/specs/2026-10-27-agent-status-design.md
- archive/docs/superpowers/specs/2026-10-27-write-inspection-design.md
- archive/docs/superpowers/specs/2026-11-03-agent-board-and-status-nudge-design.md
- archive/internal/core/statuses, archive/internal/core/health
- agentbus/docs/adr/0026-agent-status.md
- agentbus/docs/superpowers/specs/2026-11-03-agent-status-design.md
- #97 (key/value context on status reports and task writes), #37 (Prometheus metrics)

## api

- archive/docs/adr/0001-transport-and-api.md (and its addenda: errors, bounds, validation, no-500 rule)
- archive/docs/adr/0007-openapi-code-generator.md
- archive/api/openapi.yaml
- archive/internal/core/rules/bounds.go

## Outside the server contract

Dispositioned here, specified elsewhere:

- #13 (MCP server-initiated notifications): the MCP repository.
- #21 (MCP sidecar mode): the MCP repository.
- #23 (Slack token rotation): the Slack bridge repository.
- #31 (load harness and seeding tool): the server's later tooling.
