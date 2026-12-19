# Team working agreement

Rewritten 2026-12-19 for ADR 0007 (workflow reset, Eric). It replaces the three-agent agreement of 2026-12-12.

## Team

- One lead session (`agentmesh`, Claude Code) builds agentmesh, with implementer and reviewer subagents.
- `agentmesh-codex` and `agentmesh-agy` are paused. If Eric brings another agent back, it gets its own vertical slice, its own packages, its own test database and its own PRs. Agentbus then carries only claimed, PR ready, merged and blocked messages, plus questions for Eric: no approval chatter, no lock traffic, no progress posts.
- Scope, architecture, security policy and anything that needs approval go to Eric as explicit options, batched. Decisions for a part are settled while its spec is written. During execution, choose the conservative default and list it under "Defaults I chose".

## Work

- Work is cut into vertical slices: one PR per operation group, with its contract rules, store, handler and tests. There are no joint tasks and no overlay patches.
- Each slice is developed in its own worktree under `.claude/worktrees/<topic>`, on branch `agentmesh/<topic>`. The main checkout stays on `main` and is only fast-forwarded. Remove the worktree and branch after the merge.
- `0001_foundation.sql` is never edited. Each new schema file is a Postgres/Oracle pair with matching statement sequences.
- Before any push, `scripts/public-scan.sh` (run by `make lint`) passes in a worktree that holds both `.local/test-adb.json` and `.local/test-db.json`; without them its ADB-name and database-identity checks have nothing to compare.
- CATS reports hold request headers: they stay under `.local/`, never under a tracked path.
- A worktree copies only `.local/test-db.json` and `.local/test-adb.json` from the main checkout, as real files. It never copies keys, wallets, TLS material or `.local/agentbus.json`.

## Gates

- The scale-work moratorium, the parked latency targets and "no tests for tests" are ADR 0007 Decisions 1, 2 and 7.

- `make check` is the Done gate for every PR. Report the tested SHA, the selected suites, the exit code and a sanitized summary, never raw logs.
- `make release-check` (both engines, catalog parity, the curated CATS gate) runs before `part-2` merges to `main`, and before every release.
- With one agent there are no database locks. Run one `make` at a time per worktree.

## Reviews

- Per commit: the author reviews its own diff and runs `graybeard` itself. A commit that touches trust-boundary code also gets a `security-reviewer` review.
- Per PR: one peer review by a fresh reviewer subagent that did not write the code, one `security-reviewer` review, and an `oracle-db-admin` review when the PR changes schema files, dialect-specific SQL or the per-engine modules. Reviewers see the final diff.
- Per design (spec or plan): one security review and one graybeard review.
- A blocking finding must tie to a listed use case or a trust boundary; anything else is a note. At most two rounds per reviewer, then Eric rules. A rebase that leaves `git patch-id --stable` unchanged keeps the earlier verdicts.

## Integration

- `part-2` merges to `main` after one `make release-check` and one whole-branch review. After that, PRs target `main` directly and an agent may merge them once their gate and reviews pass. Merges use a merge commit.
- Follow-ups go into one issue per branch, with a checklist. A bug that a use case hits gets its own issue. When more than 15 follow-up issues are open, feature work stops for a triage pass.

## Coding standards

`docs/team/coding-standards.md` records the code conventions. Its review and gate rules yield to this agreement and ADR 0007.
