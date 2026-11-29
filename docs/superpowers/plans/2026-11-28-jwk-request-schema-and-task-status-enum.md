# Register JWK request schema and task status enum (issues #46, #47)

Spec: ADR 0019 Decisions 52 and 53 (`docs/adr/0019-certificate-hierarchy-and-signed-messages.md`, Eric 2026-11-19). The decisions are recorded; this plan only implements them. Work lands on `main`, one commit per task (spec, regenerated `internal/gen` and tests together).

## Global Constraints

- `api/openapi.yaml` is the wire protocol; after editing it run `make generate` and commit `internal/gen` with it (never edit `internal/gen` by hand). The protocol version stays `1.0.0` (pre-release rule).
- The tracked pre-commit hook fuzzes the changed paths of a non-documentation `api/openapi.yaml` commit with CATS and blocks on a finding no rule explains. Never `git commit --no-verify`. A finding is either a real bug (fix it; a 500 is always a must-fix bug) or a documented answer that needs a rule with a reason in `api/cats-false-positives.yaml`.
- Every description, example and bound rule of issues #32-#35 applies to new schemas (`TestSpecDescriptions`, `TestSpecExamples`, `TestSpecBounds`, `TestRequestExamples`, `make spec-lint`).
- Unrecognized values stay refused by the core as well as by the request validator (keep the core checks).
- Done gate is `make verify` on the final commit (needs Docker); commit spec + `internal/gen` before running it (generate-check reads `git status`).

## Task 1: Register request JWK schema without certificate members (issue #46)

- Add a request schema (name it `RegisterJWK`) beside `JWK`: same members, bounds, `x-go-type: map[string]interface{}`, `additionalProperties: true` and `maxProperties` as `JWK`, but without `x5c` and `x5t#S256`. Its description states that register refuses a key carrying `x5c` or `x5t#S256` (400 validation) and the existing rules on public keys and the kid thumbprint. Give it an example (the current `JWK` example without certificate members).
- Point `RegisterRequest.public_key_jwk` at `RegisterJWK`. Keep `JWK` for the JWKS response (with `x5c`, `x5t#S256`); remove the register-only sentences from `JWK`'s descriptions so it describes the published key.
- Keep `keys.CheckJWKCertificateMembers` and its test (the validator still admits unknown members, so the handler enforces the refusal). Do not widen the refused set beyond `x5c` and `x5t#S256`.
- Update `TestSpecBounds` (the `schemas/JWK*` rows and any `x5c`/`x5t#S256` request rows move to `RegisterJWK` or go, since they are no longer request fields), `internal/conformance/bus/testdata/core_bound_rows.txt` if it names them, the `TestSpecBounds` "enums" list (`schemas/JWK.crv`/`.kty` become `schemas/RegisterJWK.crv`/`.kty` if the walker keys them by request schema), `TestWireRoundTrip` exceptions if needed, and the Ruling 5 comment in `spec_bounds_test.go`.
- Remove CATS rule `REGISTER_REFUSES_CERTIFICATE_MEMBERS_400` from `api/cats-false-positives.yaml`; update the `why` of rules that cite the "JWK description" to name `RegisterJWK`. Decide `REGISTER_MAX_BOUNDARY_NOT_A_KEY_400` by the hook's fuzz run, not by reasoning: keep it only if the run still needs it.
- Search `scripts/check-gates-selftest.sh` (blocks 36-40) for patterns anchored on the `JWK` schema or the removed rule, and update them so each mutation still applies and still fails its gate.

## Task 2: Task status as an enum on the wire (issue #47)

- Add one shared schema `TaskStatus` (`type: string`, `enum: [pending, in_progress, completed]`, description, example) and reference it from `TaskPatch.status`, `Task.status`, `TaskSummary.status`, the `listTasks` `status` query parameter and anywhere else a task status crosses the wire. Remove the `maxLength: 256` bounds those sites had. Follow the `SetAgentStatusRequest.tag` precedent for the generated Go type and update `internal/bus/remote` and `internal/server` converters for it.
- Make the core's accepted set the source of truth: export it from `internal/bus` (for example `bus.TaskStatuses()`) and have `internal/core/tasks` validate against it; add to the `TestSpecBounds` "enums" subtest a check that the spec enum, the generated constants and `bus.TaskStatuses()` agree, member for member (like the status tag check). Update the Ruling 5 comment and the "enums" want list, and drop the `labelBound` rows for task status.
- The request validator now refuses an unknown status before the core: check tests that assert the core's detail text over HTTP (server tests, the inproc Bus suite, e2e, `TestRequestExamples`) and adjust them to the validator's answer where the transport is HTTP; the `local` transport still sees the core's message. Make sure the remote client sends no `status` query parameter when the filter is empty.
- Add the enum to the hand-written MCP tool schemas that take a task status (`internal/mcpserver`), and keep `TestToolCoverage` passing.
- Remove CATS rule `TASK_STATUS_MAX_BOUNDARY_NOT_A_STATUS_400`; triage whatever the hook's fuzz run of the tasks paths shows (no rules written in advance).
- Add a line to ADR 0001's request bounds addendum Ruling 5 noting "Changed by Decision 53 (ADR 0019) for task status", the way ADR 0019 Ruling 31 notes Decision 52.
- Search `scripts/check-gates-selftest.sh` for patterns anchored on task status bounds or the removed rule and update them.
