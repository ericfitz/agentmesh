# ADR 0029: Load-testing harness and integrity verification

Status: Accepted 2026-12-03 (issue #31; see the decisions at the end). Nothing is built.

## Context

Issue #31 specifies a load generator, a seeding tool and a verifier ("no data lost unless the client got an error, no data corrupted"), on both engines and across Postgres replicas. It depends on #37: the server metrics a run needs are decided in ADR 0024 and built there. #37 is itself blocked on one question, so this issue cannot start.

## Open questions for Eric

1. Seeding path: through the API (slower, exercises the real write path, option A, recommended for fidelity) or straight into the Store (fast, bypasses core rules, so seeded data could violate invariants the API would refuse)? The trade-off must be written in the docs either way.
2. Where does the harness live: a command under `cmd/` (a third binary, outside the two release binaries and their import rules) or a test-tagged package run by `go test`? A `cmd/` binary needs its own place in the m4 and m6 import rules.
3. CI: a short smoke profile in the dispatch-only `ci.yml`, or manual only (the issue leaves this to this decision)?
4. Fault runs (kill a replica, restart SQLite mid-write): permitted only against a throwaway server the harness starts itself (recommended), never an existing deployment?

## Recommendation

Wait for ADR 0024. Then build in the issue's order: ledger and verifier with mutation tests first (Definition of Done C), then the generator, then seeding, then fault runs.

## Eric's decisions of 2026-12-03

1. Seeding goes through the API (the trade-off against seeding the Store directly is written in the docs).
2. The harness is a test-tagged package run by `go test`, not a third binary.
3. Manual only; no CI job.
4. Fault runs only against a throwaway server the harness starts itself.

Unblocked by ADR 0024 (accepted).
