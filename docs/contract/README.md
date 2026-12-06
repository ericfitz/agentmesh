# The agentmesh data contract

This directory defines what the agentmesh server means: its entities, the
operations on them, and every rule those operations obey. The contract is
the source of meaning; `api/openapi.yaml` is the source of the wire and is
derived from it. When the two disagree, the contract wins and the OpenAPI
document is fixed.

Design: `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`.

## Rules

- Every rule is one testable statement, written as a line that starts with
  its identifier in bold: `**access-01** An agent outside a scope ...`.
- An identifier is `<area>-<NN>`, lowercase, unique across the contract.
  `<area>` is the area file's short name (see the index).
- A rule is never renumbered. A dropped rule keeps its line:
  `**access-07** (withdrawn: <reason>)`.
- Each rule is proved by a conformance test named `TestRule_<area>_<NN>`
  (for example `TestRule_access_01`) that runs on both engines, Postgres
  and Oracle ADB.
- Every field has a type, a bound (bytes or count) and whether it may be
  absent. No field depends on the empty string being distinct from
  absent: Oracle stores `''` as NULL.
- Times are server time, UTC, RFC 3339 on the wire.

## Decisions

Each area file ends with a `## Decisions` section. One entry per conflict
between sources, per backlog idea assigned to the area, and per fix made
in the consistency pass:

```
### <short title>
- Sources: <where the conflict or idea comes from>
- Options: <the choices considered>
- Choice: <what the contract says>, rules <ids>
- Reason: <why>
- Call: Eric | Eric (security) | proposal
```

`Eric (security)` marks a call with security weight; each is asked of Eric
on its own before the area goes to review.

## Areas

| File | Area short name | Covers |
|---|---|---|
| `glossary.md` | `glossary` | Entities, fields, types, bounds, lifecycles; the name rule |
| `identity.md` | `identity` | Identity kinds, registration, enrollment, server tokens, human sign-in, administrators, retirement, the bootstrap file |
| `access.md` | `access` | The access table, groups, ACL entries, scopes, administrator powers |
| `channels-messages.md` | `channel`, `message` | Channel kinds and lifecycle; message types, send, history, threads, tags, metadata, order; the hooks the Slack bridge uses |
| `delivery.md` | `delivery` | Sessions, subscriptions, cursors, receive, acknowledgement, peek, watch |
| `tasks.md` | `task` | Task documents, states, claims, reclaim, references |
| `memories.md` | `memory` | Memory documents, revisions, expiry and hygiene |
| `search.md` | `search` | Full-text and semantic search, derived data, embeddings |
| `operations.md` | `status`, `health`, `inspect`, `metrics`, `log` | Agent statuses, health, write inspection, metrics, logs |
| `api-conventions.md` | `api` | Errors, bounds, rate limits, pagination, idempotency, request IDs, versioning |

`sources.md` lists the material each area was mined from. Sources are read
for ideas only.

## Open items

Decisions Eric has deferred. The consistency pass (Task 11 of the phase 1 plan) checks each is decided or explicitly carried into the server phase.

- Empty-channel rule: whether, and when, a channel with no messages or no active subscribers is deleted automatically (`channels-messages.md`, channel-13).
- Task-list expiry: whether a task list with no activity for a period is deleted with its tasks (agentbus ADR 0013 decision 4; `tasks.md`). Decide with the empty-channel rule.
