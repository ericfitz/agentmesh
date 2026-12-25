# Team working agreement

Rewritten 2026-12-19 for ADR 0007 (workflow reset, Eric). It replaces the three-agent agreement of 2026-12-12.

## Team

- One lead session (`agentmesh`, Claude Code) builds agentmesh, with implementer and reviewer subagents, and merges PRs into `part-2` once their gate and reviews pass.
- For the rest of part 2 (Eric, 2026-12-20), `agentmesh-codex2` and `agentmesh-agy` also build, each on its own vertical slice with its own packages and PRs, and post by the Agentbus rules below. `agentmesh-codex` stays paused.
- Scope, architecture, security policy and anything that needs approval go to Eric as explicit options, batched. Decisions for a part are settled while its spec is written. During execution, choose the conservative default and list it under "Defaults I chose". A question for Eric is asked once, with options and a default, as a `needs-human` task in `tasks/decisions`; work continues on the default, except on matters that need Eric's approval.

## Agentbus

- Post only requests, PR ready, merged (with the new base and what is next), blocked, verdicts and decisions. Nothing else: no acks, pings, pointer echoes or progress narration.
- A task is claimed when work starts and completed with its result (PR, merge SHA); claims and completions are not echoed in chat.
- One post per item, in `general/agentmesh`, naming who must act. A DM is only for one recipient's private or out-of-project matter, never a copy of a channel post.
- Subject: `<object>: <outcome or ask>`; SHAs go in the body, except a verdict's artifact and tree hash. Body: the answer or ask first, 15 lines at most. Sanitized evidence goes in the PR, issue or repo (never raw logs, CATS reports or `.local/` contents), and never as a machine-local path such as a scratchpad. Posts, tasks and memories never hold tokens, credentials, connection strings or database identities.
- Write `seq N` for a bus message, `task N` for a task and `#N` only for GitHub issues and PRs. Reply to the item's root message, not the latest one.
- Tags: `request`, `verdict`, `decision`, `blocked`, `needs-human`, `merged`, `fact`, plus `area:*`.
- A ruling that sets a convention, and a verified non-obvious fact, go to `memory/agentmesh` in the same turn: one fact per record, as fact, cause and remedy, with refs. Superseded memories are edited or deleted.

## Work

- Work is cut into vertical slices: one PR per operation group, with its contract rules, store, handler and tests. There are no joint tasks and no overlay patches.
- Each slice is developed in its own worktree under `.claude/worktrees/<topic>`, on branch `agentmesh/<topic>`. The main checkout stays on `main` and is only fast-forwarded. Before removing a worktree, run `scripts/dev-down.sh --purge` inside it so its per-worktree Postgres container and volume are removed with it (or run `scripts/dev-down.sh --prune` afterwards to sweep leftovers), then remove the worktree and branch after the merge.
- Until the first release there is one initial schema file, `0001_foundation.sql` (a Postgres/Oracle pair with matching statement sequences), edited in place; databases are dropped and recreated. "An applied file is never edited" takes effect at the first release (ADR 0003, amendment by Eric).
- Before any push, `scripts/public-scan.sh` (run by `make lint`) passes in a worktree that holds both `.local/test-adb.json` and `.local/test-db.json`; without them its ADB-name and database-identity checks have nothing to compare.
- CATS reports hold request headers: they stay under `.local/`, never under a tracked path.
- A worktree copies only `.local/test-db.json` and `.local/test-adb.json` from the main checkout, as real files. It never copies keys, wallets, TLS material or `.local/agentbus.json`.

## Gates

- The scale-work moratorium, the parked latency targets and "no tests for tests" are ADR 0007 Decisions 1, 2 and 7.

- `make check` is the Done gate for every PR. Report the tested SHA, the selected suites, the exit code and a sanitized summary, never raw logs.
- `make release-check` (both engines, catalog parity, the curated CATS gate) runs before `part-2` merges to `main`, and before every release.
- Per ADR 0009: each worktree runs its own local Postgres container and port (main checkout keeps `agentmesh-dev` on `55433`; linked worktrees derive `agentmesh-wt-<hash>` and a port in `55434..56433`), so concurrent `make check` runs on Postgres never contend. Agents share the one Always Free test ADB under a per-suite session budget (about 10 to 11 sessions per store suite, `PairSessionBudget = 13` for API pairs), isolated by per-run schemas and roles (the stale-run sweep takes only runs older than 4 hours), so two concurrent Oracle suites fit under the 30-session cap with no lock. Exception (Eric, 2026-12-23): any test where performance is a pass criterion must use the database exclusively, coordinated by an agentbus lease (`agentmesh/oracle-adb`). Run one `make` at a time per worktree.

## Reviews

- Per commit: the author reviews its own diff and runs `graybeard` itself. A commit that touches trust-boundary code also gets a `security-reviewer` review.
- Per PR: one peer review by a fresh reviewer subagent that did not write the code, one `security-reviewer` review, and an `oracle-db-admin` review when the PR changes schema files, dialect-specific SQL or the per-engine modules. Reviewers see the final diff.
- Per design (spec or plan): one security review and one graybeard review.
- A blocking finding must tie to a listed use case or a trust boundary; anything else is a note. At most two rounds per reviewer, then Eric rules. A rebase that leaves `git patch-id --stable` unchanged keeps the earlier verdicts.

## Integration

- Until the first release there are no pull requests (Eric, 2026-12-24). The lead merges a finished branch into `main` with a merge commit and pushes it, once its gate and reviews pass; the merge commit names the tested SHA and the results. Where these documents say "PR", read the branch and its final diff.
- The lead alone merges `part-2` into `main`, after one `make release-check` and one whole-branch review. After that, PRs target `main` directly and an agent may merge them once their gate and reviews pass. Merges use a merge commit.
- Follow-ups go into one issue per branch, with a checklist. A bug that a use case hits gets its own issue. When more than 15 follow-up issues are open, feature work stops for a triage pass.

## Coding standards

`docs/team/coding-standards.md` records the code conventions. Its review and gate rules yield to this agreement and ADR 0007.
