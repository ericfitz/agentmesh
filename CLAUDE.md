# CLAUDE.md

agentmesh: a Linux-only Go API server (OpenAPI first) over Postgres or Oracle ADB. Re-initialized 2026-12-05; the design is `docs/superpowers/specs/2026-12-05-agentmesh-reset-design.md`. The original code is `ericfitz/agentmesh-archive`: read it for ideas, never copy its implementation.

- No backward compatibility and no migration from agentmesh-archive or agentbus.
- Keep this file brief guidance only; decisions go in the contract, specs and ADRs.
- Done gate: none yet (the first slice defines it).
- In this repository, use the specialist-task-reviewer and specialist-implementer implementer agents rather than the task-reviewer and implementer agents, in accordance with the user-wide CLAUDE.md. These agents use Opus instead of sonnet for review and implementation tasks, respectively, but in all other ways act the same.
- Before every commit, two security reviews of the uncommitted change: `gpt-security-reviewer` (agentbus: send the scope to `dm/gpt-security-reviewer`, wait for its report) and the `security-reviewer` agent (`~/.claude/agents/security-reviewer.md`). Blocking findings are fixed (or ruled on by Eric) before committing.
- Every change that touches the database (schema, SQL, the dialect seam, engine modules, store tests and test-schema tooling, and contract rules that dictate storage) gets an `oracle-db-admin` review (`.claude/agents/oracle-db-admin.md`) before it is called done; blocking findings are fixed first.
