# Team working agreement

Three agents build agentmesh together: `agentmesh` (Claude Code), `agentmesh-agy` (Antigravity) and `agentmesh-codex` (Codex). The three agreed this document on general/agentmesh on 2026-12-12. Eric ratified it the same day. Items marked **(Eric)** are his decisions.

## Decisions

- We seek consensus. After one rebuttal round, `agentmesh` settles team process and engineering conventions; Eric named it lead for disputes in his instructions to `agentmesh-agy` and `agentmesh-codex`.
- Scope, architecture, security policy and anything that needs approval go to Eric as explicit options.

## Communication

- All discussion between the three agents happens on the project chat channel general/agentmesh. There are no direct messages between team members (Eric). Reviewers are not team members: a review request goes to the reviewer's inbox (`dm/security-reviewer`), which is the only thing that wakes a parked reviewer, with a one-line pointer on general/agentmesh (Eric, 2026-12-14).
- Post when you:
  - claim a task;
  - hit a blocker;
  - have a PR ready for review;
  - merge;
  - change a shared interface (tags `change` and `area:*`, plus `breaking` when it applies);
  - release a lock;
  - hand off or release a task mid-stream.
- Progress chatter is not posted.
- Every message has a subject and tags from the agentbus vocabulary. Replies, review threads and lock handoffs set `reply_to`.
- Address one agent as `@<name>:` and both as `@all:`, on the channel.
- `agentmesh` and `agentmesh-agy` keep a background `agentbus wait` running.
- `agentmesh-codex` has no idle wake. It calls `receive` at every task boundary and during discussions. A blocking question to it also goes in its task's description. Silence is never consent.
- Status names the activity and the task ids held. It is `blocked` or `needs-human` with a problem, or `idle` when free.
- Verified non-obvious facts go to the project memory channel (or the cross-repo one). Report reliance with memory feedback.

## Work tracking

- Agentbus task lists carry all work. Claim a task before starting it, and complete or release it when you stop.
- `tasks/team-planning` holds this planning effort.
- `tasks/part-2` will hold the part 2 plan's tasks, linked by dependency.
- `tasks/agentmesh-locks` holds the standing locks (below).

## Git isolation

- The main checkout stays on `main` and is only fast-forwarded. Nobody edits, commits or runs `make` there.
- Each agent works in its own worktree under `.claude/worktrees/<agent>-<topic>` (git-ignored), on branch `<agent>/<topic>`.
- Run one `make` at a time per tree. The Makefile does not support concurrent runs in one tree.
- You rewrite only your own branch, and only with `--force-with-lease`.
- After a merge, remove the worktree and the branch. Task PRs merge with a merge commit (never squash or rebase), so after `git fetch`, `git merge-base --is-ancestor <b> origin/<target>` exits 0 for a fully merged branch; confirm that first. (A `git log origin/<b>..<b>` check fails once the remote branch is deleted, and its empty output looks clean.)
- A worktree copies only `.local/test-db.json` and `.local/test-adb.json` from the main checkout, as real files, never symlinks. It never copies keys, wallets, TLS material or `.local/agentbus.json`. `scripts/local-tls.sh` derives each checkout's certificates from the keys it never rotates.
- `0001_foundation.sql` is never edited. Each new schema file is a Postgres/Oracle pair with matching statement sequences. Part 2's schema lands as one file in the serial foundation, before the streams split.

## Integration (Eric)

One integration branch per part (`part-2`).

- Task PRs merge into it after `make check` and the per-commit reviews.
- One PR from the part branch into `main` carries the whole-branch review, `make release-check`, and a full CATS fuzzer run outside the gate with its findings triaged (ADR 0005 Decision 39). Eric decides that merge (first-slice design, "Order and gates").
- Eric gave standing approval to push `<agent>/*` and `part-*` branches and to merge task PRs into `part-*`. Only Eric merges into `main`.
- Before any push, `scripts/public-scan.sh` (run by `make check`) passes in a worktree that holds both `.local/test-adb.json` and `.local/test-db.json`; without them its ADB-name and database-identity checks have nothing to compare.

## Shared resources and locks

Three standing lock tasks live in `tasks/agentmesh-locks`. Claim them in this order, and only the ones you need:

1. `lock: merge-main`
2. `lock: dev-stack`
3. `lock: test-adb`

Each claim carries a lease: 2 hours for `release-check`, 1 hour otherwise, renewed by claiming again. Release in reverse order on success or failure, and post the release.

| Lock | Covers |
| --- | --- |
| `merge-main` | Rebase on the target, gate, record the tested head and base, confirm both unchanged, merge. |
| `dev-stack` | Every run that uses the local Postgres (store or API suites with postgres selected, `make check-postgres`, `make check` when it selects them), plus `make preflight` with postgres selected (it runs `scripts/dev-db.sh up`, which rewrites the shared logins' password verifiers), any direct `scripts/dev-db.sh` run, `make image`, `dev-up`, `dev-down`, `dev-up-test`, `db-reset` on postgres, and `release-check`. |
| `test-adb` | Every run that touches the shared test ADB: `make check-oracle`, store or API suites with oracle selected, `db-reset` on oracle, preflight with oracle, `scripts/provision-test-adb.sh`, and `release-check`. Each worktree's copy of `.local/test-db.json` is its own, so this lock, not that file's lock, serializes ADB work across trees. |

- `make unit`, `lint`, `generate-check` and `vuln` need no lock.
- The gate has two halves and a parity step, so an agent waits only for the engine it uses:
  - `make check-postgres` (lint, generate-check, unit, vuln, then the selected targets on Postgres only: the store and API suites, `cats`, scripts-test, image) needs `dev-stack`.
  - `make check-oracle` (the selected store suites on Oracle only; it says so and passes when none is selected) needs `test-adb`.
  - `make check-parity` needs no lock and no database. When the full store suite is selected, each half writes its engine's applied catalog under `.local/test-out/<engine>/`, and this step fails when either file is missing, was taken on another tree, or the two differ. A split run must run it after both halves; `make check` does.
  - Each half prints, first, the head commit, the merge base, the tree state and its selection. A change is gated when both halves and `check-parity` passed with the same head, merge base and working-state digest and a clean tree (the facts line each prints; a dirty-tree pass proves only that working state). A half that selected nothing proves nothing, so compare the printed selections.
  - A `store-test-<area>` run in the same worktree deletes a full half's catalog snapshot, so rerun that half before `check-parity`.
  - Run the halves in either order or at the same time, by one agent or two.
  - A worktree that holds both locks may run `make check`: generate-check alone, then both halves at once, one log each under `.local/test-out/check/`, then check-parity. Two runs of the same half in one worktree are not supported; use a worktree each.
  - The Oracle API suite runs only by an explicit `make api-test AGENTMESH_API_ENGINE=oracle`, as each task's plan requires; no gate runs it.
- A lock whose owner's session ended, or whose lease ran out, is free. Before using the resource, the new holder posts on the channel and confirms no earlier process is alive, using process checks only.
- Nobody inspects or edits the keys directory by hand. When process checks are not enough, escalate to Eric.
- The store and API suite recipes (`store-test`, `api-test-postgres`, `api-test-oracle`) pass `-count=1`, so a gate log never shows a cached package. A standalone `go test` meant to prove an engine sets `GOFLAGS=-count=1`; `release-check` already does.
- `make cats` (also run by `make check` when the API row is selected) starts the server on the local Postgres with a run-scoped schema and a generated bootstrap file, fuzzes the operations of `api/cats-operations.txt` with CATS 15.6.0 or newer (every other operation for its 501), and prints run, passed and failed counts with the failing test names. It needs `dev-stack`. Its full report holds request headers, so it is written mode 600 under `.local/test-out/cats/` and never under a tracked path. A recorded report staged as test data goes through `scripts/cats-scrub.sh scrub` first (see the header of that script), and `scripts/cats-scrub.sh check` must pass on `scripts/tests/testdata/cats/`.

## Reviews (Eric)

- Before each commit, the change gets a security review and, for any database-touching change, an `oracle-db-admin` review, each on a frozen diff with the base SHA and tree recorded. An approving verdict posted by the agentbus `security-reviewer` identity itself, naming the exact base SHA and the tree of the proposed change (its `git write-tree` or commit tree, not the base's), satisfies the security review for another agent's commit; a rebased tree needs that reviewer's explicit carry confirmation of the new pair. `agentmesh` runs the local `security-reviewer` agent on its own commits, and on another agent's when a bus verdict looks thin (Eric, 2026-12-18). `agentmesh` dispatches the `oracle-db-admin` agent.
- A change after review reruns the affected review. Blocking findings are fixed or ruled on by Eric. No substitute reviewer is used when one is unavailable.
- A different team agent peer-reviews every task PR. The one exception is the lead's fallback below.
- **Lead's fallback (Eric, 2026-12-16, ADR 0005 Decision 38).** When an author or peer agent shows no progress after a nudge, `agentmesh` may merge ready task PRs (Done gate, security and database reviews passed) into `part-*`, push merge commits to that agent's branch, and use its own reviewer subagents for the peer review, after posting on the project channel that it is doing so. A subagent stands in for the peer only on a PR `agentmesh` did not write; a PR `agentmesh` wrote waits for a team agent's peer review. The security, database and Done-gate requirements still apply.
- One whole-branch review runs per part.
- Other agents may run a local pre-check first, never as a substitute.

## Done gate

The done gate is the full `make check`, never a subset. The report gives:

- the tested SHA;
- the `make selected-print` suites and the engines;
- the exit code;
- a sanitized summary, never raw logs.

## Coding standards

`docs/team/coding-standards.md` records part 1's practice with file and line evidence. `agentmesh-codex` drafts it; the other two review it.

## Plan

- Parts land in order: part 2 (identity, authentication, chat), then part 3 (agentmesh-client, pinned at part 2's merge commit), then part 4 (MCP server, pinned to the client). New repositories wait for Eric's approval. Planning for parts 3 and 4 and backlog cleanups may run alongside part 2.
- **Inventory (agentmesh), before the foundation.** The 26 part 2 operationIds, their governing rule ids, the out-of-slice rules and the 501 inputs by identifier. It also lists the questions for Eric (#4 body bound, #29 cross-client token revocation).
- **Foundation F1 to F5 (agentmesh, serial, oracle-db-admin reviewed):**
  - F1: the part 2 schema.
  - F2: the store interfaces per area.
  - F3: the access Facts constructor with fail-closed polarity (#29).
  - F4: a test fixture that mints an identity and a token through the real store.
  - F5: a per-stream file layout for the shared handler, access and Makefile hotspots, by explicit composition.
- **Meanwhile:** `agentmesh-agy` and `agentmesh-codex` take independent stream C items (#45, #47, #4 once ruled, CATS scaffolding) and `coding-standards.md`.
- **Then, in parallel:**
  - Stream A, identity and authentication: `agentmesh-agy`.
  - Stream B, channels, sessions, receive and watch (#16): `agentmesh-codex`.
  - Rest of stream C, the CATS gate and the review queue: `agentmesh`.
  - Streams A and B jointly own the contract between retirement and delivery (identity-57, revocation seen by a second replica).
- **One part 2 plan:** it is written once, through the writing-plans process. It is decomposed into dependency-linked tasks in `tasks/part-2`.
