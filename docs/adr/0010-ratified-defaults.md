# ADR 0010: Defaults ratified on 2026-12-30, and two input rules

- Status: accepted
- Date: 2026-12-30; Decisions 4 and 5 added 2026-12-31
- Decided by: Eric (human decisions, 2026-12-30 and 2026-12-31)

## Context

ADR 0007 Decision 10 lets an agent choose a conservative default during execution instead of asking. Forty such defaults, chosen from 2026-12-23 to 2026-12-30, had not been ruled on. The full fuzzer run (#117) also left two questions about the contract open in #263.

## Decision

1. **One spelling of an integer parameter.** An id, `limit` or other integer in a path or query is plain decimal digits; `+1` and `0003` are refused with `validation` (api-02).
2. **A task subject can be seen.** A task or comment subject without a visible character is refused with `validation` (task-19).
3. **The forty defaults are ratified as chosen.** The date is the day each was chosen.

   - Management: the release gate was accepted in parts on `d4515c0`, `2bed9eb` and `34f6048`; `TestRule_access_34_Overlap` failed in the full Oracle run and, once it repeated a retryable 503, passed 5 of 5 alone (2026-12-30)
   - Management: a channel admin may rename or delete a channel the bootstrap file declares, although a rename (or a delete and reuse of the name) stops the next start until the file is edited; the alternative is administrators only (2026-12-29)
   - Management: `get_acl` and `acl_change` show every entry by identity id, also one a scoped reader may not otherwise see, never by name (2026-12-29)
   - Management: `relay` in `change_acl` answers 501; an unchanged ACL writes no message; the stored size of an `acl_change` is charged to the write limit; a retired identity's entry can only be removed (2026-12-29)
   - Management: a repeated delete is `not_found`; repeated done and retire succeed; done on a retired scope is `conflict`; retiring a scope is one transaction of at most 60 s (2026-12-29)
   - The release check on `4d23b6f` was accepted as 12 steps in one run plus dev-up-test rerun alone, because the local development stack of the agent that ran it held port 8421 (2026-12-29)
   - Memory slice: `semantic` and `hybrid` search with a query answer 501 until they are built, as the approved spec says, not search-30's 503 (2026-12-27)
   - Memory slice: the stemmer is `github.com/blevesearch/snowballstem` v0.9.0, not `kljensen/snowball`, which links `testing` into the server (2026-12-27)
   - Memory slice: clearing a memory's incorrect flag does not restart its grace period (memory-42) (2026-12-28)
   - Memory slice: an item without a word stores an empty text vector, never NULL (2026-12-27)
   - Test harness only: an Oracle pool is opened up to three times when a login drops, and each retry is printed (2026-12-28)
   - #256: the release check was accepted in parts (delivery package on Oracle, unit-linux, image and dev-up-test rerun separately) instead of one clean run (2026-12-26)
   - #258: `pg_port_free` connects instead of binding; only a refused connection counts as free (2026-12-26)
   - Step 3: `TestOnRetire_BlockedSession` allows a lock wait to end up to 1 s early, as Oracle does (2026-12-26)
   - Step 3: only a caller who may read a list can write back references that fail their check; a write-only caller could otherwise probe what a task references (2026-12-25)
   - Step 3: a task conflict's word is also in `errors` as `{member: "task", reason: <word>}`, so a replay carries it (2026-12-25)
   - Steps 2 and 3: the 14 defaults of each plan, section "Defaults chosen in this plan" of `docs/superpowers/plans/2026-12-25-tasks-step-{2,3}.md`; Eric ruled on step 2's 1 (kept) and 12 (overruled) and step 3's 14 (kept) (2026-12-25)
   - Step 1: `getTaskHistory` works for a comment id; its cursor is a plain revision number, a named cursor is refused, limit and cursor are checked before the reclaim (2026-12-25)
   - Step 1's plan defaults: section "Defaults chosen in this plan" of its plan (2026-12-25)
   - Task revisions: only caller text is validated in Go, status, rank and ids are left to the schema checks (2026-12-25)
   - Fixed the Postgres side of #243 in the same PR: same bug, sibling classifier (2026-12-23)
   - Postgres session timeouts (57P05, 25P03, 25P04) count as lost connections, so they are retried and answer 503; the server sets none of them (2026-12-23)
   - "Only the initial migration" read as folding schema files 0002-0005 into 0001; existing databases are dropped and recreated (2026-12-23)
   - go-ora v3 is its own commit; Close still commits in v3, so the socket-first Close stays (2026-12-23)
   - `--lease` accepts 1m to 24h, default 10m; the jti purge keeps rows 5 s past expiry (2026-12-23)
   - Registration judges the enrollment token before the metadata: 401 and charged, where it was 400 (2026-12-23)
   - Race steps in release-check run one after the other, about 11 minutes (2026-12-23)
   - An expiring Oracle password (ORA-28002) counts as refused because go-ora fails on it (2026-12-24)
   - After a refused login every connect fails at once for 5 minutes, on both engines, then at most 2 logins run at once per pool; replaces the poller's own wait (2026-12-24)
   - A started login runs to the database's answer, up to 10 s, even when its caller has left (2026-12-24)
   - #3: `null` also admitted in the schema on `before`, `after` and `if_revision`, for the consistency Eric asked for; `metadata` and `context` get only the api-04 sentence (2026-12-24)
   - When the client disconnects before the answer and its request then fails as unavailable, no response is sent and the log records 499 instead of 503; when a commit's outcome is unknown, the log keeps 503 (2026-12-24)
   - Port 8421 stays shared by all worktrees, with a clear refusal; only the image is per worktree (2026-12-24)
   - The TLS private key file must be a regular file of at most 64 KiB (2026-12-24)
   - Store suite's per-package limit raised from 30 to 60 minutes; it only catches hangs (2026-12-24)
   - The two watch tests hold their watch longer, and the API check of the jti purge time is gone (the store tests check that limit) (2026-12-24)
   - #250: the `null` note on `metadata` and `context` closed without a change, because api-04 already records it (2026-12-24)
   - #250: `maxLogins` stays 2; `docs/deployment.md` states how fast one to four replicas lock an Oracle account (2026-12-24)
   - #69: only create_scope was built; list, done and retire scope still answered 501 then; the management slice has since built them (2026-12-24)
   - #69: a taken scope name that already has channels answers with the "first component of an existing channel" text; the code is `conflict` either way (2026-12-24)

4. **Ten later defaults, ruled on 2026-12-31.** All were chosen on 2026-12-30. Eight are ratified as chosen:

   - `590f51b` was merged on the full Postgres gate and the Oracle store suite run in parts, without the Oracle API suites and `make release-check`; the release check runs on `main` next
   - A task list still answers a retryable 503 when a list it references stays due, because task-16 requires it
   - `memory_revisions.size_bytes` is dropped, because nothing reads it
   - A maintenance pass ends after three intervals, when its lease can run out
   - The purge leaves a channel whose cursor arrived mid-pass for the next pass, without a log line
   - `receive` accepts any cursor that vanished while its batch was written, not only one of a deleted channel
   - A memory serve blocked for over a second is logged and not counted
   - The header sweep test compares the other tables once per operation, to shorten it on Oracle

   Two are overruled:

   - The Oracle text index was checked for its lexer and prefix limit only when an apply resumed at that statement. Instead, the server checks the index at start and refuses to start when its settings are wrong.
     Eric also confirmed how the check is built:
     - It requires the lexer, the wordlist with the prefix limit, the empty stoplist, `TRANSACTIONAL` and a valid status.
     - It reads the names of the index's preferences, not their values, which the runtime user cannot see.
     - After any `ALTER INDEX ... REBUILD PARAMETERS` the server may refuse to start until the index is recreated, also after a harmless one.
     - The host commands that open the store as the runtime user refuse too.
   - The CATS gate sent up to 6000 requests a minute. Instead, it has no effective limit (`maxRequestsPerMinute: 1000000`). One full run of 12829 requests took 156 s at 6000, 112 s at the CATS default of 10000 and 66 s at 1000000, each with 0 failed and 70 warnings.

5. **Four defaults of the fast gates, ruled on 2026-12-31.** All were chosen on 2026-12-30 and are ratified as chosen:

   - A change in one API area that breaks another through an interface is caught at `make release-check`, not `make check` (ADR 0007, amendment of 2026-12-30)
   - Test shards are about 15 s each and run on all but two processors; the local Postgres allows 500 connections for them
   - A script the selector does not name runs the store, API and CATS suites; any other unnamed path runs everything
   - A narrowed CATS run skips the not-implemented (501) phase; the full run stays in `make release-check`

## Consequences

- Changing one of these is a new decision, not a correction.
- Defaults chosen later and not yet ruled on go to `docs/DECISIONS-UNRATIFIED.md`, which is absent while there are none.
