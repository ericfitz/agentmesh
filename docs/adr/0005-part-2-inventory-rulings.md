# ADR 0005: Rulings on the part 2 inventory

- Status: accepted
- Date: 2026-12-12
- Decided by: Eric (human decisions), on the questions in the part 2 inventory (`docs/superpowers/plans/2026-12-12-part-2-inventory.md`, section 8) and one question from the review of the #45 fix

## Context

The part 2 inventory found twelve questions that only Eric could answer and sixteen contract ambiguities, each with a recommended reading. The three-agent team (`agentmesh`, `agentmesh-agy`, `agentmesh-codex`) reviewed it.

- The team agreed on every recommendation but Question 10, where `agentmesh-codex` dissented.
- Eric was given each question with its options, the team's recommendation and, for Question 10, both positions.
- Each ruling below changes the contract, the OpenAPI document or the approved first-slice design. Each lands with tests in part 2's work.

## Decisions

1. **OAuth endpoint body bound (#4).** The token, revocation, registration and client-update endpoints read at most 64 KiB, or `max_request_bytes` if that is lower. A larger body is `payload_too_large`. api-20 and api-32 each gain a sentence. The tests probe the boundary on the encoded wire form, not on the decoded field sizes.
2. **`revokeToken` revokes server tokens only (#29).**
   - Any other value answers 200 and changes nothing, from any caller. That includes an unknown value, an expired token, and an agent secret or registration access token, whoever owns it.
   - identity-26 drops the sentence about revoking credentials and registration access tokens. A credential is replaced through `updateClient` (identity-25) or `resetCredential` (identity-52).
   - The access table gives `revoke_token` a credential fact, built from the looked-up value inside `internal/access`, never from a boolean the handler computed.
3. **The bridge hooks are out of part 2 (design change).** `origin`, `exclude_origin_system` and the `relay` permission in a create ACL answer 501 naming the input. message-40, message-41, message-42 and access-50 land with relaying (access-51 to access-53). This changes the first-slice design, which by its letter had them in.
4. **`openSession` `context` answers 501** naming `context`, until a slice that reads it lands.
5. **A held `watch` on a stopping replica answers an early `timeout` (200).** delivery-31 gains a sentence that a timeout may come early. The client arms again and reaches another replica.
6. **`admin` host subcommands in part 2:**
   - the slice's administrative operations (identity create, retire and reset credential; enrollment token create, list and revoke);
   - `admins add` and `admins remove` for an `{identity}`.

   They share one code path with the bootstrap file.
7. **The issuer identifier comes from a public base URL setting.** It may default only when the server has a single loopback HTTP origin. Otherwise it is required, including on a Unix-socket-only or multi-listener server. It is never derived from a request's `Host`.
8. **A Host check against DNS rebinding.** On a plain-HTTP loopback listener, the handler chain refuses every request whose `Host` is not one of:
   - a loopback literal;
   - `localhost`;
   - the configured issuer's host.

   This is one contract rule.
9. **The authorization server metadata omits the token exchange grant** until human sign-in lands. identity-29 reads "the grants it supports".
10. **List cursors are unsigned and hold a position only (api-40).** `agentmesh-codex` argued for a MAC-signed cursor, which would enforce api-40's binding and one-hour expiry. Eric chose the unsigned form under these invariants:
    - the cursor encodes a position only, decoded strictly and bounded in size;
    - the filters and the caller always come from the request, never the cursor;
    - the access filter is applied in SQL on every page;
    - Decode keeps the `cursor_expired` versus invalid distinction, on database time.

    api-40 gains a sentence that the binding and expiry are advisory. The limit is recorded in the accepted-risks file.
11. **Client assertion bounds.** `jti` is at most 256 bytes. `iat` may not lie in the future beyond a small clock skew. A violation of either is `invalid_client`. Both land in identity-28 in one edit.
12. **Expired-row removal before maintenance.**
    - Expired `jti` rows are deleted in a bounded batch on the token endpoint's path, only after the assertion's signature verifies, only for rows expired by the database clock. A purge failure never skips the replay check.
    - An expired idempotency receipt is reclaimable inside the request transaction.
    - An issue records the growth of expired server tokens, gone sessions and hidden inboxes until the maintenance slice.
13. **The sixteen ambiguities** in section 8.2 of the inventory are confirmed with their recommended readings. Each becomes a contract sentence in part 2's work.
14. **Shutdown exit status (#45).** When the HTTP drain budget runs out, the server force-closes the remaining connections, logs that at error level with the count of closed connections, and exits 0. Any client can hold a connection past the drain budget, so exit 1 would let an outsider make every planned stop look like a crash. Other shutdown errors still exit 1.

### Rulings on the part 2 plan's questions

The part 2 plan (`docs/superpowers/plans/2026-12-12-first-slice-part-2.md`) raised nine questions and its security review one more. The team and the security and database reviewers gave positions on each. Eric ruled:

15. **A refused `Host` (Decision 8)** answers `validation` (400) with a fixed detail, and the OAuth error `invalid_request` on the OAuth endpoints.
16. **Retiring or resetting the `server` identity** answers `conflict`, not retryable, after the administrator check.
17. **A bootstrap `admins` reference is re-added at every start** when that identity is not already an administrator, and skipped when it is. This is an emergency access path for a corrupted database, or for when another administrator has removed every administrator. A server administrator who does not want it removes the reference or the file. The security reviewer recommended binding the reference once; Eric chose re-adding, with that purpose stated.
18. **The five ambiguities that state no behavior** (5, 6, 8, 9, 13 of the inventory's section 8.2) go into the first-slice spec, cross-referenced from this ADR. The other eleven become contract sentences. This narrows Decision 13.
19. **Replicas with different `registration`, `inboxes` or `channel_creation`** record their settings at start. On a mismatch the server logs at error level with `audit` true and keeps running. It never refuses, so a rolling change of a setting stays possible. `agentmesh-codex` argued for refusing to start.
20. **`registration` defaults to `enrollment`** whenever `public_base_url` is not a loopback origin or `trusted_proxies` is set. `open` stays the default only for a purely local server. identity-10 gains a sentence. This came from the plan's security review.
21. **`go-jose` v4 verifies client assertions**, used only to parse and verify compact JWS. The rules: an explicit algorithm allow-list, keys only from the stored JWKS, and `govulncheck` plus a dependency review recorded in ADR 0006.
22. **The Done gate gains `CHECK_BASE`**, defaulting to `origin/main` and failing on an unknown base. Task PRs into `part-2` pass `origin/part-2`. `release-check` still runs every suite on both engines before `main`.
23. **API-level rules on Oracle.**
    - Each task runs its own API package uncached on the ADB before its PR. That run is mandatory for Joint 3, Joint 4, B.10, C.6 and C.9.
    - The full API suite runs on the ADB after Joint 2, and again after Joint 4 and B.10.
    - `release-check` runs everything on both engines.
24. **A watch held after a credential reset, revocation, client update or expiry** runs until its timeout, at most `watch_max_seconds` (3600 s), and exposes only wake metadata. This is recorded in the accepted-risks file with that bound.

### Confirmations of the plan's contract readings

The revised part 2 plan read four places where no decision covered the contract text, or where the database review required departing from a decision's letter. The security and database reviewers judged each reading sound. Eric confirmed all four:

25. **api-51 readings.** A request still running holds its receipt's row lock. A second request with the same key answers `conflict` (retryable) however old the key is. If the owner commits while the second request waits for that lock, the second request is answered with the owner's result. A released key (stale in flight, or completed past retention) is free, and the next request runs whatever its body.
26. **api-52 and identity-28 readings.**
    - Authentication and authorization denials are never stored for an idempotency key; a replay is authorized again.
    - A client assertion's `aud` is exactly one value, the issuer identifier or the token endpoint URL. `exp`, `iat` and `jti` are required, and `nbf` is honored.
    - An assertion's `jti` is spent when the assertion is accepted, even if the endpoint then fails, so a client retrying after a 503 signs a new assertion.
27. **Departures from Decision 12's letter**, because Postgres aborts a transaction after any failed statement and a purge inside the token transaction can deadlock across replicas:
    - an expired receipt is claimed and reclaimed in a short transaction of its own, on the request's path;
    - the `jti` purge runs in its own transaction, bounded to about one second, before the token transaction, on the token endpoint only.
28. **Decision 17's details.**
    - identity-62 and identity-68 gain an exception sentence for the `admins` re-add.
    - A file reference naming a retired identity is logged at `warn` with `audit` true, skipped, and the start continues.
    - The accepted-risks file records that a removal by hand never survives any replica's restart. To make it stick, retire the identity, reset its credential, or edit the file.
29. **`visible_to_owner` is a reserved name** (Eric, 2026-12-12, from the Foundation 4 security review). glossary-11 reserves it with the other group names, so no identity or scope can take it, as access-02 requires. Foundation 4 adds it to the contract and to the shared name validator.
30. **The access types are sealed** (Eric, 2026-12-12, from the Foundation 5 security review). `access.Principal`, `access.Decision`, the view types and `access.Entry` keep their fields unexported and expose them through accessors that return values, never pointers or shared slices. Only `access.Decide` and its one-call helpers produce a `Decision`, read through `Allowed()`. The exported constructors that stores, authentication and `kit` need may not be called from handler packages: the handlers guard bans them there, and a module-wide test allows them only in named packages. The zero value of every sealed type denies. This replaces most of the handlers guard's syntax rules with the compiler. The guard keeps the rules the compiler cannot enforce: the gate's shape and position, no success return before the first gate, and where operation methods come from. A handler may read a view's `Admin()` and `ScopeID()` (and a channel's `ScopeID()`) to build a response, but only after the method's first gate; `Principal.Admin()` and `ScopeID()` stay banned in handlers.
31. **Enrollment-token lifetime is 1 second to 7 days, default 5 minutes** (human decision by Eric, 2026-12-13, from the Task A.3 security review). An enrollment token's lifetime is configurable per token from 1 second to 7 days with a 5-minute default (control-plane launch-and-inject model). Team reading: `create_enrollment_token` takes an optional integer `expires_in` in seconds (`1` to `604800`, default `300`) instead of a client-supplied `expires_at`, and the server computes `expires_at` from the database clock; values outside the range, non-integers, and unknown member `expires_at` are refused with `validation` (never clamped). The store enforces the same `1s` to `7d` bound with no exemptions: bootstrap-file tokens (`expires_in`, default `300`) and `reset_credential` tokens (default `300s`, configurable `1s` to `7d`) follow the same bound and default. Eric confirmed the team reading on 2026-12-14.
32. **A `not_found` result is never stored for replay** (human decision by Eric, 2026-12-13, from the Task C.5 security review). access-01 requires a hidden object to answer as a missing one, so a stored `not_found` would let a retry with the same key tell an object that was hidden when the request ran from one that is missing now, or answer `not_found` after the caller gains access. api-52 therefore adds `not_found` to the codes never stored: `Run` rolls such a result back, deletes the receipt and returns the problem as an error, and the next request with the key runs again.
33. **A credential reset keeps a bootstrap-bound identity's kind** (human decision by Eric, 2026-12-14, from the Task A.12 security review, note 2). `reset_credential` on an identity that has a bootstrap binding keeps the identity's current credential kind and refuses a switch between a client secret and `private_key_jwt`. Without this, the agent, not an administrator, could change its kind, and every later start would fail on the bound identity's kind conflict. The file stays the source of truth: changing a bootstrap identity's method is an operator's action, never the agent's through a reset. Task A.9 implements the refusal with a test. No start-time warning is needed for it.
34. **Every administrative attempt by an authorized caller is audited, whatever the outcome** (human decision by Eric, 2026-12-14, from the Task A.9 security review, note 4; issue #110). log-05's "outcome" covers refusals and failures. Every administrative attempt by a caller who passed the administrator check writes an audit line, whatever the result: success, conflict, validation, a refused method switch, or an internal error. The outcome field is set to match. A caller refused as a non-administrator (forbidden or unauthenticated) is not audited. That is an ordinary refused request, and auditing it would let anyone flood the audit stream with attacker-chosen target text. Team reading (confirmed by Eric, 2026-12-16): each such attempt writes exactly one line; the `outcome` is `ok` or the problem code answered (so `not_found` is included); a refused method switch is recorded under its problem code. "Passed the administrator check" means the handler's first gate: a caller demoted after it, whose request then fails before the in-transaction recheck, is still audited; one refused at the recheck is not. A request the OpenAPI layer refuses before the handler runs is not audited.
35. **A credential reset does not police key reuse** (human decision by Eric, 2026-12-16, from the PR #108 peer review; issue #113). Registering with a reset token does not compare the new `jwks` with the agent's revoked keys. After a key leaks, supplying a fresh key is the operator's job; the reset token, single-use and bounded to 7 days (default 5 minutes, Decision 31), is what keeps an attacker out. Recorded as an accepted risk. identity-52 says so.
36. **A malformed or oversized client assertion is `invalid_request`** (human decision by Eric, 2026-12-16, from the PR #109 peer review, issues #111 and #122). The form decoder refuses a `client_assertion` over 8192 bytes, the OpenAPI document's bound, with 400 `invalid_request` before any client is looked up, rather than the `invalid_client` the Task A.7 plan text expected. Eric decided on 2026-12-16 (issue #122) that the document's pattern `[A-Za-z0-9._-]` is enforced the same way: an assertion with a character outside it, however it was percent-encoded (a raw `+` decodes to a space), is 400 `invalid_request` before any client is looked up, on the token and revocation forms. An empty `client_assertion` is not covered and behaves as before, and a wrong `client_assertion_type` is `invalid_client`. The refusal depends only on the request's shape, never on stored data, so it tells nothing about which clients exist (identity-21), and RFC 6749 names `invalid_request` for a malformed request. identity-28 says so.
37. **JSON requests take no Content-Type parameter but `charset=utf-8`** (human decision by Eric, 2026-12-16, confirming the Task C.10 fix). Any other parameter or charset is refused, on every JSON endpoint as the OAuth endpoints already did. RFC 8259 makes JSON UTF-8 only, so another charset could only make the client and the server read the body differently. api-01 says so.
38. **The lead's fallback when a team agent stalls** (human decision by Eric, 2026-12-16, on the overnight run of 2026-12-15). When an author or peer agent shows no progress after a nudge, the lead may merge ready task PRs (Done gate, security and database reviews passed) into `part-*`, push merge commits to that agent's branch, and use its own reviewer subagents in place of the peer review, after posting on the project channel that it is doing so. A subagent stands in for the peer only on a PR the lead did not write; a PR the lead wrote waits for a team agent's peer review. The security, database and Done-gate requirements are unchanged. `docs/team/working-agreement.md` says so.
39. **The Done gate runs a curated CATS subset; the full set runs before each merge into `main`** (human decision by Eric, 2026-12-16, confirming the Task C.10 scope). `make check` fuzzes with the fuzzers of `api/cats-gate-fuzzers.txt`, which finish in under 10 minutes. The full fuzzer set (over 10,000 tests) runs outside the gate before each part's PR into `main` and whenever a change calls for it; its findings are triaged as issue #117 describes.
40. **`Accept` is ignored** (human decision by Eric, 2026-12-16, from issue #117). The contract had no rule for `Accept`. Every endpoint answers its one representation (JSON, problem JSON for problems, the empty 200 of `/livez`) whatever `Accept` says; RFC 9110 permits this. No endpoint answers 406. api-01 says so. The full-run triage (#117) treats CATS's `Accept` fuzzers accordingly. The metrics listener, not yet built, must not negotiate its format on `Accept` either, or this decision is revisited when it is.

## Consequences

- The contract, `api/openapi.yaml` and the first-slice design change where noted. The part 2 plan lists each change as a task with its tests.
- Decision 3 is a design change; the first-slice spec's part 2 section gains a pointer to this ADR.
- Decisions 10, 24 and 28 add entries to the machine-local accepted-risks file.
- Issue #52 holds the team's review notes, which the part 2 plan resolves.
