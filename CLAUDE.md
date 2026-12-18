# CLAUDE.md

agentmesh: a Linux-only Go API server (OpenAPI first) over Postgres or Oracle ADB. Re-initialized 2026-12-05; the design is `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`. The original code is `ericfitz/agentmesh-archive`: read it for ideas, never copy its implementation.

- No backward compatibility and no migration from agentmesh-archive or agentbus.
- Keep this file brief guidance only; decisions go in the contract, specs and ADRs.
- Done gate: `make check`
- Before every commit, a security review of the uncommitted change by the `security-reviewer` agent (`~/.claude/agents/security-reviewer.md`) or, for another agent's commit, an approving verdict from the agentbus `security-reviewer` identity on the exact base and tree (docs/team/working-agreement.md). Blocking findings are fixed (or ruled on by Eric) before committing.
- Every change that touches the database (schema, SQL, the dialect seam, engine modules, store tests and test-schema tooling, and contract rules that dictate storage) gets an `oracle-db-admin` review (`.claude/agents/oracle-db-admin.md`) before it is called done; blocking findings are fixed first.
