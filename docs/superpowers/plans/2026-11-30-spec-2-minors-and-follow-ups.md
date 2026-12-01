# Spec 2 deferred minors and follow-ups (#69, #65, #66, #67, #68)

Spec: `docs/superpowers/specs/2026-11-11-signed-messages-design.md` (ADR 0019 spec 2). Issues are the requirements: `gh issue view N` for 69, 65, 66, 67 and 68. This plan groups them into tasks; the item text below is copied from the issues.

Controller rulings (made by the controller; ratified by Eric 2026-11-30, as was the #65 ruling that the MCP enums refuse ""):

- #68 is a bug, not an open decision: spec 2 line 433 says a rewind is "the identity unsubscribes and subscribes again from `oldest`", with no receive between. The fix makes `Unsubscribe` do eagerly what `delivery.load`'s sync repair does lazily: delete the cursors of that identity's sessions for that channel, in the same transaction. Cost if wrong: one small revert.
- #66: replace wall-clock budgets that include unrelated setup with assertions on the contract (the hook returns while the stubbed read is still blocked; receive returns well before its wait would end). Keep a generous upper bound only to catch hangs.
- `provenance.log` growth (#69 Task 16): follow whatever `hook.log` and `trust.log` already do. If neither is bounded, change nothing and leave the item open in #69.

## Global Constraints

- Work lands on `main`, one commit or a few per task; commit subjects `fix(<area>): ... (#69)` (or the issue in question), ending with the attribution lines the controller gives.
- Done gate: `make verify` must pass on the task's final commit; show its tail in the report. A run that skips the Postgres suites is not a pass. Never `git commit --no-verify` or `git push`.
- Every bug fix needs a regression test that fails without the fix and passes with it; report both runs (RED and GREEN). After a fix, search for other instances of the same pattern and fix or list them.
- Gate anchors: `scripts/check-gates-selftest.sh` mutates literal source lines (for example block 14 anchors on `if err := tok.Claims(key.Public, &c, &pc); err != nil {` in `internal/auth/token/issuer.go`; block 42 on signing and verification rules). Before changing or moving a line in a non-test file, `rg -nF '<the line>' scripts/check-gates-selftest.sh`; if it is an anchor, keep the line byte-identical or update the block in the same commit and say so in the report.
- Exit counts: do not add subtests to `TestBothModes`, `TestNoInboxView`, `TestRunTUI*`, `TestReplicas*`, `TestAuthEndToEnd`, `TestMCPOnly`, `TestHelpExamples` or the e2e sequence (counts checked by `scripts/m4`..`m10-exit-checks.sh`); add new top-level tests instead.
- Literal tables: `TestAccessRuleSites` (exact count per site), `TestToolCoverage`, `TestWireRoundTrip`, `TestSpecBounds`, `TestSpecDescriptions`, `TestSpecExamples`. A change that moves a counted site updates the table in the same commit.
- `api/openapi.yaml` edits: run `make generate`; the pre-commit CATS hook may fuzz the changed paths; a documentation-only diff passes at once.
- golangci-lint holds one lock per machine; run one `make lint`/`make verify` at a time.
- No compatibility shims or migrations (pre-release). American English.

## Task 1: Timing flakes (#66) and the park exit-2 sentence (#67)

#66: Timing assertions that flake under load:
- `internal/cli/stophook_test.go` TestStopHookNudge subtest "status read blocks past the budget": asserts `time.Since(start) <= hookBudget` (300 ms) over the whole hook call including setup; seen 320 ms under load.
- `internal/server/sessions_test.go` TestReceiveIsNonBlocking (around line 365-370): asserts receive returns within 100 ms.

Per the ruling: assert the contract instead of a tight wall-clock. For the stop hook, the stub never returns until cleanup, so returning at all proves the hook did not wait on it; keep an upper bound well above the budget (for example `hookBudget + 2*time.Second`) to catch a hang, and keep the reason and log assertions. For receive, assert it returns well before whatever wait it would otherwise block for (read the test to find it; make the bound a fraction of that wait, not 100 ms). Prove each test still catches the bug: temporarily make the code wait (stop hook: wait on the status read; receive: block) and show the test fails, then revert; report both runs. Look for other tight wall-clock assertions of the same shape in `internal/cli` and `internal/server` tests (`rg -n 'time.Since' internal/cli internal/server --glob '*_test.go'`) and list them in the report (fix only those that include unrelated setup in the measured span).

#67: `internal/cli/skills/using-agentmesh/SKILL.md` (around line 440) says to run `agentmesh park` last. Add one sentence: exit 2 from `agentmesh park` means there is no session or state file for this harness (not registered here); a handoff treats it as harmless and says nothing about it. Check the claim against `internal/cli` park code first. If a test pins the skill text, update it.

## Task 2: #69 real fixes and the pin-order check

Each item below is a bug fix with a RED/GREEN regression test.

1. Bearer signer leeway: `internal/core/signingkeys/manager.go` (around 242-254) can sign a bearer up to 60 s past the leaf's not-after. Commit 38193b1 fixed the same leeway pattern for message signing (`Sign` gets no leeway past the leaf's not-after); mirror it for the bearer path. Search the package for any other use of the leeway against not-after and fix or list it.
2. `internal/client/session.go` (around 139): an `opened_at` of 0 is accepted. Refuse it the way the surrounding code refuses other bad state (read it to find the established error path).
3. Task 16 minor: Receive does not reset `r.Dropped` on empty `Messages` (client verify layer, `internal/client/verify.go` or `session.go`). A receive that returns no messages must not carry over the previous batch's dropped entries. Search for the same pattern on history and search.
4. Investigation (not necessarily an edit): the order of intermediates in the bundle for a client that pins after a renewal (the Store lists by id, old first). The verifier fix makes order irrelevant for verification; check the client's pin path (`internal/client/trust.go`, `internal/trust/pin.go`): does pinning or installation depend on the first intermediate being the current one? If yes, fix it with a RED/GREEN test; if no, add a test that pins after a renewal with the old intermediate listed first and passes, and say so in the report.

## Task 3: #69 minors, server side part 1 (spec 2 Tasks 1-8)

Comment, naming and assertion tightening unless noted; each item is small.

- Task 1: `internal/provenance` sign_test.go late-Slack case asserts only `err != nil`; assert `errors.Is(err, ErrOriginTime)`.
- Task 1: `Sign` does not check `key.Public()` equals `leaf.PublicKey`; add the check and a test (a mismatched key is refused).
- Task 2: comment that the encoding/json case-insensitive/duplicate member match is signer-only (where the provenance payload is decoded/encoded).
- Task 3: the `AppendMessage` interface comment (`internal/store/messages.go`) omits the seal step; add it.
- Task 3: `NewMessage.Seal` comment "nothing is stored" -> "the caller must abort the transaction".
- Task 3: add a test that an append after a failed seal gets the same seq (Store conformance suite, both engines, new top-level test or a case in the existing seal test if it is not counted).
- Task 4: `internal/server/auth_exchange.go` (around 138) discards the `NormalizeEmail` error (cannot occur today); check it and answer the established error for that path. Also from the backlog: the log reason on that path, if it is wrong or missing, fix it in the same edit.
- Task 5: `internal/server/server.go` (around 141) over-long comment line; wrap.
- Task 5: `TestInProcessHasNoCaller`: add a case with `core.WithCaller(human)` already on the incoming context; expect a zero caller.
- Task 7: signer.go (around 465, `internal/core/signingkeys` or wherever it lives) comment that `provenance.Sign` is authoritative; check whether the Task 9 adapter maps a malformed `slack_ts` to `internal` (a 500); if so it must map to the proper non-500 status (No-500 rule), with a test.
- Task 7: `TestAppendNoSigner` comment claims TrustNumber is not read but the test asserts only `Signer()==nil`; make the comment match the assertion (or assert it).
- Task 8: `renew.go` `Step` doc omits the Behind-triggered reload; add it. `sign_test.go` `asBus` type assertion -> `errors.As`.

## Task 4: #69 minors, server side part 2 (spec 2 Tasks 9-14 and 22)

- Task 9: tasks create/update call `SenderKind` three times each; compute once in the plan struct. `SenderKind` is an allowlisted site of `TestAccessRuleSites` with exact counts: update the table.
- Task 9: `signed_test.go` (around 544) comment claims `TestSignedCoverage` covers a reclaim: fix the comment or the coverage; `strp` duplicates `taskPtr`: use one.
- Task 10: `TestSlackLeafExpired` name vs the synthetic gateSigner refusal: rename or comment so the name says what it tests; add the exactly-60 s boundary case.
- Task 11: `rotate_test.go` `_, _ = m2, m3` (remove the dead variables properly); `revoke.go` (around 408-412) orphan comment line.
- Task 12: `zz_examples_test.go` (around 256) comment cites human_test.go but the issuer is in helper_test.go; `human_test.go` (around 30) rotation-criterion guard is a comment only: make it a check if cheap, else say why in the comment; `mainTB.Fatalf` panics in TestMain: comment it.
- Task 13: `signingkeys.go` (CLI, around 43-47) doc comment wrap; the `-h` usage text does not mention human sign-in for `rotate`: add it (check any test that pins the usage text).
- Task 14: `api/openapi.yaml` (around 2519-2520) description fragment after "Administrator only." (fix the prose; `make generate`); `TestRotateNeedsHumanClaim` asserts the code only: also assert the detail text the CATS rule matches (`api/cats-false-positives.yaml`).
- Task 22: `layered` silently returns the inner value without a trust source: read it, decide whether that is correct (local mode has no trust source) and document it in a comment, or fix it with a test; `replicas_test.go` (around 1098) root + human claim comment.

## Task 5: #69 minors, client side (spec 2 Tasks 15-21)

- Task 15: `KeepLeaf` may keep an old-root leaf if the pin changes between verify and keep (harmless): add a comment saying so; the corrupt `leaves.pem` error should say "delete it to rebuild the cache".
- Task 16: `provenance.log` unbounded across processes: follow the ruling (match `hook.log`/`trust.log`; if neither is bounded change nothing and report it).
- Task 18: `session.go` (around 62-70) dead `drops = nil`: remove.
- Task 19: `searchOut` duplicates `SplitDropped`: add `bus.SplitDroppedHits` and use it; `messagesOut` mutates the caller's slice: copy; `provenance_test.go` (around 326) in_context-absent check is vacuous: make it real; `senderkind_test.go` (around 494) brittle negative check: make it robust; receive text "cannot be read or is corrupt" -> "cannot be read, written or is corrupt" (find every copy of the text, including docs and `TestToolCoverage` if relevant).
- Task 20: add a CLI test of a verified human message with `origin` on `history` and `search`; the certificate leak check runs only on the dropped case: also run it on the delivered case.
- Task 21: the TUI search row shows the old channel name for a Renamed hit: show the current name (as the message view does) with a test; loose asserts in `TestBothModes`/`TestDroppedPlaceholder`: tighten without adding subtests to `TestBothModes` (m8 counts).

## Task 6: #65 follow-ups from the #46/#47 review

- `api/openapi.yaml` (around 5339-5345): the `JWK` example and `JWK.kid` example are still the register key, but `JWK` is now the published key; make the example a published signing key (an Ed25519 public JWK with `x5c`/`x5t#S256` if the schema has them) and add a test that reads it (`internal/server/spec_jwk_example_test.go`).
- `RegisterJWK.y`: "must still be valid base64url" is true (go-jose) but untested: add a test.
- `RegisterJWK.y` example duplicates `x`: give `y` its own valid value (a real P-256 point's coordinates if the example is EC; check what the example key is).
- Add a direct spec test that `RegisterJWK` declares neither `x5c` nor `x5t#S256`.
- Other MCP inputs that mirror wire enums have no schema enum (`internal/mcpserver/inputs.go` around 214, 41, 76, 122): add the enums the same way the task status fix did (plan `docs/superpowers/plans/2026-11-28-jwk-request-schema-and-task-status-enum.md`; find its commit with `git log --oneline -S` on the task status enum) including a test that an unknown value is refused.

Run `make generate` after the spec edits. Close nothing; the controller handles the issues.

## Task 7: #68 unsubscribe drops the sessions' cursors

Unsubscribe followed by subscribe from `oldest`, with no `receive` between, does not rewind an existing session's cursor. Cursors are per session and repaired lazily: `delivery.load` (`internal/core/delivery/receive.go` 42-75) deletes a cursor with no subscription only on a syncing `receive`; `Unsubscribe` (`internal/core/channels/subscriptions.go` 52) deletes only the identity's subscription row; `Subscribe` is `ON CONFLICT DO NOTHING`.

Fix per the ruling: in the same transaction as the subscription delete, delete the cursors of every session of that identity for that channel (use existing Store methods: `Tx.DeleteCursor` per session, or add a Store method only if none fits, with a conformance test on both engines). Do not touch the tags cursor. Regression test in the Bus conformance suite (both engines, both transports): an identity with a live session receives on a channel, acks, unsubscribes, subscribes from `oldest` with no receive between, and the next receive returns the channel's messages again; also a second live session of the same identity is rewound. RED before the fix, GREEN after. Then remove the workaround receive in `internal/e2e/e2e_test.go` step 15 (it is commented) without changing the step counts. Update spec/docs text only if it says a receive is needed.
