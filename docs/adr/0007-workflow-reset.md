# ADR 0007: Workflow reset

- Status: accepted
- Date: 2026-12-19
- Decided by: Eric (human decisions, 2026-12-19)

## Context

The rewrite was expected to take days and took weeks. A retrospective of the sessions since the reset (2026-12-05 to 2026-12-19) found that the agents wrote code quickly, but most of the effort went into proving, re-proving and coordinating:

- Scale hardening with no use case to stop it: caps, bounds, latency budgets, query-plan capture and row-source statistics.
- Layered reviews (security, Oracle, peer, lead, graybeard) on every commit, with "carry" re-reviews after every rebase: 545 reviewer subagent dispatches against 116 implementer dispatches.
- One shared database per engine behind lease locks, with a 70-minute Oracle gate: a third of about 4,300 agentbus messages concerned locks.
- Three agents coordinating by chat around one integration branch.

At about a third of the API, the rewrite had regrown most of the size the reset was meant to shed. The use cases (Eric, 2026-12-18, in `CLAUDE.md`) are now the yardstick.

## Decisions

1. **Scale-work moratorium.** No new caps, bounds, latency budgets, query-plan capture, row-source statistics or performance measurement until the first release, unless a listed use case is actually broken. Limits already in the code stay, and are shortcuts in the sense of `CLAUDE.md`.
2. **Latency targets are parked.** Every timing promise in the contract (delivery-32, delivery-35, search-37) and ADR 0005 Decision 53's timed tests stay as text but are not gated: no test fails on elapsed time against a target, and, under the moratorium, none fails on query-plan shape, row-source or buffer-get counts, or network round trips. Tests of that kind are removed, together with the test tooling only they use. A test may still bound a wait so a hang fails rather than blocking forever, with a generous bound. B.9's closing-read latency is not a blocker.
3. **One-time triage of the open issues.** Issues that are not a correctness, security or data-loss bug for a listed use case, or a feature the first release needs, are closed and listed in one "after first release" issue.
4. **Worktree and branch cleanup** uses a repo- and agent-agnostic skill (requested from the skills repository), run once on this repository.
5. **Gate tiering.**
   - `make check` is the per-PR gate and the Done gate. It runs lint, generate-check, unit, vuln and the change-selected suites on Postgres. A change under the dialect, per-engine (`ora`, `pg`) or schema directories also runs the store suite on Oracle; dialect-specific SQL elsewhere in the store waits for `release-check`.
   - `make release-check` runs everything on both engines (the store suite compares the two applied catalogs) and the curated CATS gate. It runs before a part or release merges to `main`. A full CATS run (`scripts/cats.sh` against a running server) is triaged once before the first release (#117).
6. **Reviews.**
   - Per PR: one peer code review by a fresh reviewer subagent that did not write the code, and one security review.
   - Per commit: the author reviews its own diff and runs graybeard on it itself, never through another agent over agentbus. A commit also gets its own security review when it touches trust-boundary code: authentication, tokens and credentials, access decisions, input parsing at the API edge, TLS and secrets handling, and the access guard tests (`internal/handlers/guard_test.go`), whose fixtures no longer prove each rule fires.
   - Per design (spec or plan): one security review and one graybeard review.
   - An `oracle-db-admin` review is once per PR, and only when the PR changes schema files, dialect-specific SQL or the per-engine modules.
   - Every reviewer blocks only on a finding tied to a listed use case or a trust boundary; anything else is a note. During the moratorium, scale and performance findings are notes, at the API edge too; input-size limits that validate a request are not scale work. At most two rounds per reviewer, then Eric rules on what is left in one batched question. A rebase that leaves `git patch-id --stable` unchanged keeps the earlier verdict.
7. **No tests for tests.** Test tooling, gate scripts and test helpers carry no tests of their own; the existing ones are removed.

The approved recommendations of the retrospective that these rulings do not override:

8. **Team shape.** Part 2 is finished by one lead session with implementer and reviewer subagents. `agentmesh-codex` and `agentmesh-agy` are paused. Later work is cut into vertical slices: one PR per operation group, with contract rules, store, handler and tests together. There are no joint tasks and no overlays.
9. **Trunk-based.** After `part-2` merges to `main` (after one `make release-check` and one whole-branch review), PRs merge to `main` directly once their gate and reviews pass; an agent may merge them. This replaces "only Eric merges into `main`" from the working agreement.
10. **Decisions up front.** Open questions for a part are settled while its spec is written. During execution, agents choose the conservative default, list it under "Defaults I chose" in their report, and ask only when a listed use case would come out differently.
11. **Follow-ups.** One follow-up issue per branch, with a checklist; separate issues only for bugs a use case hits. When more than 15 follow-up issues are open, feature work stops for a triage pass.
12. **Size budget.** Test code may not exceed 1.5 times the product code of a package without a written reason in the PR.
13. **Measure.** Each part merge records:
    - operations shipped per working day;
    - reviewer dispatches per implementer dispatch;
    - review rounds per PR;
    - agentbus messages per merged PR;
    - PR gate time;
    - questions to Eric during execution;
    - open follow-up issues.

## Consequences

- The working agreement (`docs/team/working-agreement.md`) is rewritten to match; the lock tasks and the split gate's facts lines retire.
- A per-engine bug can reach `main` and be found only at `release-check`; changes to the dialect, engine and schema directories still run on Oracle per PR.
- Superseded: ADR 0004 and ADR 0005 decisions that require a review on every commit, a full two-engine gate per PR, or timed judgments (ADR 0005 Decision 53). The rest of those ADRs stand.

## Amendment (Eric, 2026-12-30): fast gates, and only the tests a change affects

Decided by Eric, 2026-12-30, in his words: "make all tests and all gates take less than 2 minutes each. The only exceptions are (1) the oracle DB test, which is gated by the speed of the oracle adb in OCI, which is slow, and (2) cats fuzzing, which takes how long it takes (but is only run against deployment backed by local postgresql, never vs. a remote-oracle-backed instance)", and "consider changing the tests so that tests irrelevant to the change, never get run".

This replaces the selection of Decision 5 (and ADR 0004 Decision 5's table):

- `make check` runs lint, then only what the change can affect: `tools/affected` names the steps, the test packages (by the import graph; the API tests by area) and the CATS operations. A documentation change runs lint alone. Its rules are in that package's comment.
- The steps of one check run at the same time, and the test suites run as shards on Postgres (`tools/shardtest`): many test processes at once, each with its own database run.
- Oracle runs stay one package at a time under ADR 0009's session budget, and CATS runs only against a server on the local Postgres. Neither has a time target.
- `make release-check` still runs everything whatever changed. It is the net under the selection.

Accepted risk (the lead's reading of Eric's instruction, ratified by Eric on 2026-12-31, ADR 0010 Decision 5): the area rule cannot see one area reaching another through an interface, so a change in one area that breaks another is found at `release-check`, not at `check`. This is not scale or performance work under Decision 1: it changes no cap, bound or latency target of the product.

## Amendment (Eric, 2026-12-20)

Decision 8 is amended for the rest of part 2: `agentmesh-codex2` (the delivery chain: B.12, B.8, B.9, B.10, Joint 4) and `agentmesh-agy` (A.13, Joint 3) resume, each on its own vertical slice with its own PRs, as the working agreement allows. `agentmesh-codex` stays paused. The lead merges PRs into `part-2` once their gate and reviews pass, and merges `part-2` into `main` itself once `make release-check` and the whole-branch review pass.

Lead's reading (2026-12-20): the moratorium of Decision 1 does not reach security controls Eric chose over accepting a risk: B.12, the live-session cap of ADR 0005 Decision 49, lands before B.8 serves `receive`. Agents sharing the test databases, isolated by per-run schemas until #207, is the lead's choice, not Eric's.
