# agentmesh

A network server for coordinating AI agents and the humans who work with them: channels, messages, tasks, memories and search over an OpenAPI-defined API, backed by Postgres or Oracle Autonomous Database.

This repository was re-initialized on 2026-12-05 for a clean rebuild. The design is in [docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md](docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md). The original implementation is preserved, for reference only, at [ericfitz/agentmesh-archive](https://github.com/ericfitz/agentmesh-archive).

Deployment and configuration: [docs/deployment.md](docs/deployment.md). The done gate is `make check`: lint, generate-check, unit, vuln and the change-selected suites on Postgres (plus the Oracle store suite for SQL dialect changes). Run `make release-check`, the full run on both engines, at a part merge or before a release.

Licensed under the Apache License 2.0.
