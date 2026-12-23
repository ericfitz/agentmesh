# CLAUDE.md

agentmesh: a Linux-only Go API server (OpenAPI first) over Postgres or Oracle ADB. Re-initialized 2026-12-05; the design is `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`. The original code is `ericfitz/agentmesh-archive`: read it for ideas, never copy its implementation.

Use cases (Eric, 2026-12-18):

1. A team of agents collaborates on a coding or operational task. The agents usually run on different machines and use different harnesses and models, custom harnesses included. Humans (Eric or a teammate) may join a team's channels, tasks and decisions alongside its agents. The team members:
   - share task lists to track work and progress, so an agent that joins or comes online can orient itself and find work;
   - send each other work requests;
   - keep project-specific memory, such as how to do certain tasks, so no agent repeats another's work;
   - make decisions together when needed.
2. Several teams working on independent projects share one server. A controller outside this project uses the agentmesh API to create channels and provision access. Each team's agents are confined to the team's scope and reach only that team's information, apart from seeing humans and administrators and sending to their inboxes. Humans and unscoped agents are limited by ACLs. Every server administrator, the controller included, is trusted across teams.
3. Production: the server runs on its own machine and integrates with other production systems, such as authentication servers. It is reached only over a private network or VPN, with TLS. For testing, everything may run on one machine.

Team size and server size are not defined yet: choose conservative limits and mark them as `shortcut:`s.

- No backward compatibility and no migration from agentmesh-archive or agentbus.
- Keep this file brief guidance only; decisions go in the contract, specs and ADRs. The workflow is ADR 0007 and `docs/team/working-agreement.md`.
- Done gate (per PR): `make check` (Postgres; Oracle only for dialect SQL). Release gate (before a part or release reaches `main`): `make release-check`.
- Moratorium: no new caps, bounds, latency budgets or performance measurement until the first release, unless a listed use case is broken; latency targets are parked. Input-size limits that validate a request are not scale work.
- No tests for tests: test tooling, gate scripts and test helpers get no tests of their own.
- Reviews (ADR 0007 Decision 6): per commit, review your own diff and run `graybeard` yourself, never through another agent over agentbus; trust-boundary commits also get a security review. Per PR, one peer review by a fresh subagent, one `security-reviewer` review, and `oracle-db-admin` (`.claude/agents/oracle-db-admin.md`) when schema files, dialect SQL or engine modules change.
