# Architecture decision records

Decisions for agentmesh (named agentbus2 before ADR 0017), numbered from 0001. Each record labels the
decisions as Eric's and cites the numbered decisions it transcribes:
1 to 63 from `HANDOFF.md` (2026-10-19), 64 to 96 from Eric's review
answers (`.local/review-answers-2026-10-20.md`, 2026-10-20; records
0001 to 0004, 0006 and 0007 carry them in a "Decisions of 2026-10-20
(Eric)" section, and 0008 is made of them).
The v1 records live in the agentbus repository
(`/Users/efitz/Projects/agentbus/docs/adr/`) and are cited as "v1 ADR
NNNN" to keep the two series apart.

| Number | Title | Status |
| --- | --- | --- |
| [0001](0001-transport-and-api.md) | Transport and API | Accepted (Eric, 2026-10-19) |
| [0002](0002-authentication-and-credentials.md) | Authentication and credentials | Accepted (Eric, 2026-10-19) |
| [0003](0003-identity-sessions-and-delivery.md) | Identity, sessions and delivery | Accepted (Eric, 2026-10-19) |
| [0004](0004-store-contract-and-storage.md) | Store contract and storage | Accepted (Eric, 2026-10-19) |
| [0005](0005-no-migration-from-v1-and-separate-product.md) | No migration from v1; agentbus2 is a separate product | Accepted (Eric, 2026-10-19) |
| [0006](0006-no-direct-messages.md) | No direct messages in v2 | Accepted (Eric, 2026-10-19) |
| [0007](0007-openapi-code-generator.md) | OpenAPI code generator | Accepted (Eric, 2026-10-20) |
| [0008](0008-channel-access-control-lists.md) | Channel access control lists | Accepted (Eric, 2026-10-20) |
| [0009](0009-scopes-and-slack-bridge.md) | Scopes and the Slack bridge | Accepted (Eric, 2026-10-23) |
| [0010](0010-server-health.md) | Server health | Accepted (agent proposal, ratified by Eric 2026-10-25) |
| [0011](0011-one-access-check.md) | One access check | Accepted (Eric, 2026-10-25) |
| [0012](0012-signing-key-rotation-and-key-providers.md) | Signing key rotation and key providers | Accepted (Eric, 2026-10-27); controller rulings pending his review; partly superseded by 0019 (the superseded parts are removed from the code, 2026-11-16) |
| [0013](0013-write-inspection.md) | Write inspection | Accepted (Eric, 2026-10-27) |
| [0014](0014-agent-status.md) | Agent status and history | Accepted (Eric, 2026-10-27) |
| [0015](0015-mcp-only-client.md) | The MCP-only client | Accepted (Eric, 2026-10-27); open notes are agent choices |
| [0016](0016-mcp-events.md) | MCP events (server-initiated notifications) | Accepted (Eric, 2026-10-27 and 2026-11-03); build deferred |
| [0017](0017-rename-to-agentmesh.md) | Rename agentbus2 to agentmesh | Accepted (Eric, 2026-11-03) |
| [0018](0018-api-fuzzing-with-cats.md) | API fuzzing with CATS | Accepted (Eric, 2026-11-06; decisions 1 to 3) |
| [0019](0019-certificate-hierarchy-and-signed-messages.md) | Certificate hierarchy and signed messages | Accepted (Eric, 2026-11-11 and 2026-11-12; decisions 1 to 50, seven of them superseded by decision 40, which reduces signed messages to human messages); plan rulings are not his; no open question; the extended key usage number is assigned (decision 50: 67669); spec 1 built and merged into `main` (2026-11-16), spec 2 built (2026-11-30); plan rulings 1 to 30 of the spec 2 plan and the controller's rulings are not his |
| [0020](0020-local-ci.md) | Local CI | Accepted (Eric, 2026-11-15; decisions 1 to 7 and the fresh-VM deviation); the builder's calls were ratified by him on 2026-11-19; six plan rulings pending his review; `windows.yml` was deleted on 2026-11-20 after `make windows-test` passed a real run |
| [0021](0021-atomic-file-replacement.md) | Atomic file replacement | Accepted (Eric, 2026-11-20 and 2026-11-21); the plan rulings of the write side ratified 2026-11-21; four of the reader side pending his review |
| [0022](0022-diagnostic-logging.md) | Diagnostic logging | Accepted (Eric, 2026-12-01; decisions 1 to 8); plan rulings 1 to 10 are the controller's and not his; supersedes the log passages of 0019, 0021 (the #71 addendum) and 0003 |
| [0023](0023-server-observability.md) | Server observability (OpenTelemetry bridge and event stream) | Proposed (issue #77); the survey and recommendation are the controller's, nothing is decided |
| [0024](0024-server-metrics-endpoint.md) | Server metrics for Prometheus and Kubernetes | Proposed (issue #37), blocked on Eric; nothing is decided |
| [0025](0025-client-log-mcp-tool-and-tui-view.md) | MCP tool and TUI view for the client diagnostic log | Proposed (issue #78), blocked on Eric; nothing is decided |
| [0026](0026-slack-token-rotation.md) | Slack bridge token rotation | Proposed (issue #23), blocked on Eric; nothing is decided |
| [0027](0027-mcp-sidecar-mode.md) | Sidecar mode for the mcp-only client | Proposed (issue #21), blocked on Eric; nothing is decided |
| [0028](0028-mcp-server-initiated-notifications.md) | MCP server-initiated notifications | Proposed (issue #13), blocked on Eric; nothing is decided |
| [0029](0029-load-testing-harness.md) | Load-testing harness and integrity verification | Proposed (issue #31), blocked on Eric; nothing is decided |
| [0030](0030-network-only-server-and-separate-engines.md) | Network-only server, container deployment and one engine per build | Accepted (Eric, 2026-12-03; decisions 1 to 11; he approved the controller's proposals the same day); issues #84 and #86, #85 closed as superseded |

Decisions 60 (TUI in a later milestone), 61 (release tooling in the
final milestone) and 87 (Scoop and winget in that tooling) are scheduling
decisions transcribed by no record; ADR 0005 cites Decision 61 only for
the Homebrew formula name and ADR 0006 cites Decision 60 only to place
the TUI inbox view out of scope.
