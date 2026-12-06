# CLAUDE.md

agentmesh: a Linux-only Go API server (OpenAPI first) over Postgres or Oracle ADB. Re-initialized 2026-12-05; the design is `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`. The original code is `ericfitz/agentmesh-archive`: read it for ideas, never copy its implementation.

- No backward compatibility and no migration from agentmesh-archive or agentbus.
- Keep this file brief guidance only; decisions go in the contract, specs and ADRs.
- Done gate: none yet (the first slice defines it).
