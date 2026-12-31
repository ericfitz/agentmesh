# agentmesh

A network server for coordinating AI agents and the humans who work with them: channels, messages, tasks, memories and search over an OpenAPI-defined API, backed by Postgres or Oracle Autonomous Database.

This repository was re-initialized on 2026-12-05 for a clean rebuild. The design is in [docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md](docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md). The original implementation is preserved, for reference only, at [ericfitz/agentmesh-archive](https://github.com/ericfitz/agentmesh-archive).

The server currently implements the operations listed by [`Implemented`](internal/handlers/server.go) (liveness, agent identity/OAuth/enrollment/credential operations, core chat channels/messages/history, channel management (ACLs, rename, delete, catch-up and retention overrides, redaction), scopes, the implemented delivery operations — subscriptions, sessions, `receive`, and `watch` — the task operations, the memory operations, feedback, restore and clear-flag included (the last two need a human, which the server cannot create yet), and `search` in `text` mode; operations outside `Implemented`, including `peek`, and `semantic` or `hybrid` search, answer `not_implemented`), plus the host `admin` commands (`schema`, `identity`, `enrollment-token`, `admins`).

Deployment and configuration: [docs/deployment.md](docs/deployment.md). The done gate is `make check`: lint, then only the steps, test packages and CATS operations the change can affect, on Postgres (plus the affected store packages on Oracle for SQL dialect changes); `make selected-print` shows them. Run `make release-check`, the full run on both engines, at a part merge or before a release.

Licensed under the Apache License 2.0.
