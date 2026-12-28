# Memory Slice, Step 3 (Serving, Feedback and Pruning) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Memories that agents find useful stay, and noise and wrong ones drop out of what agents see, until a human restores them.

**Architecture:** The counters live on the memory head. Reads by agents count as serves in one short UPDATE after the answer is built. Feedback, restore and clearing the flag change the head only: no revision, no message. The maintenance loop sets `pruned`; every memory read and write by an agent then treats the memory as deleted.

**Tech Stack:** Go; Postgres and Oracle. Nothing new.

**Spec:** `docs/superpowers/specs/2026-12-26-memory-slice-design.md`, sections "Schema" (`memories`), "Serving, feedback and pruning (step 3)", "Security notes", "Tests". Contract: `docs/contract/memories.md` (memory-04, -30 to -33, -40 to -42, -44), `search.md` (search-22), `access.md` (access-01 step 4, access-24 and the three memory rows). The contract and `api/openapi.yaml` already hold every operation.

## Global Constraints

- **Scope.** `memory_feedback`, `restore_memory`, `clear_memory_flag`, serves, the flag, pruning. No expiry (memory-43).
- **Privacy.** An agent never learns that a memory is pruned: every operation answers exactly as for a deleted one, and `pruned`, `served_count` and `used_count` are never in an answer to an agent. Feedback answers one `not_found` for every id that is not a live memory the caller may read. Logs hold ids and verdicts, never content.
- **Both engines.** Values are bound in text order. Store tests use `storetest.EachEngine` and `//go:build store`; API tests `//go:build apitest`.
- **Locks.** Serves, feedback and pruning lock memory heads only and take no counter; they run through `store.DB.InTx`, which retries a deadlock. Restore and clear run as the other memory writes do (identity, channel, head) and take no counter.
- **Settings:** `memory_noise_serves` 20, `memory_noise_grace_days` 30, `memory_incorrect_grace_days` 14, `memory_incorrect_serves` 5; either setting of a rule at 0 disables that rule. No other limit (moratorium).
- **Tests.** One `TestRule_<area>_<NN>` per rule. Time is moved by setting the stored times as the owner, never by sleeping. No tests for test helpers. Test code stays within 1.5 times the product code of a package, or the commit message says why.
- **Done gate.** `make lint`, `make generate-check`, `make unit`, the store tests of the touched packages on both engines, and `make store-test`, `make api-test` and `make cats` on Postgres. `make release-check` runs everything after the last task.
- **Commits.** One per task, only its files. Do not push. The repository is public. American English.

## Defaults chosen in this plan

1. A second `incorrect` on a flagged memory keeps the first flag's time and count: the clock of memory-40 runs from the first.
2. `used` never clears a flag; it stops the *incorrect* rule as long as it is newer than the flag.
3. An edit by a human of a pruned memory leaves it pruned; only `restore_memory` brings it back.
4. The settings' ranges: serves 0 to 1000000, days 0 to 3650.
5. The search cursor's id is one int64 position, made and read only in the search store: the seq, plus `1<<53` for a flagged hit (ids and seqs stay below 2^53). `kit.Page`, `Params.Before` and `next` keep their types. A memory flagged between two pages may be repeated or missed.
6. A memory counts once per verdict per call, however often it is named; `applied` is the number of pairs in the request.

## Review Focus

1. **An edit, a `used` or a restore that lands while a pruning pass runs:** the memory is not pruned on the old values. Task 1, `TestPrune_RacesUsed`.
2. **A retry of an agent's edit after the memory was pruned:** the replay is a receipt, not the content. Task 2, `TestRule_memory_41_Replay`.
3. **A page of history made only of pruned memories' messages:** not an empty page that ends the listing early. Task 2, `TestRule_memory_41_History`.
4. **A serve that fails or waits on a locked head:** the answer still arrives, soon. Task 2, `TestRule_memory_30_LockedHead`.
5. **Feedback naming a task id, another team's memory, a pruned one and an unknown id:** four times the same answer. Task 2, `TestRule_memory_31`.

---

### Task 1: Counters, feedback and pruning in the store

**Files:**
- Modify: both `0001_foundation.sql` (`memories`), `internal/store/memories/{store,write}.go`, `internal/config/config.go`, `internal/wire/{wire,memories,tasks}.go` (`maintain`), `docs/deployment.md` (settings)
- Create: `internal/store/memories/hygiene.go`
- Test: `internal/store/memories/hygiene_store_test.go`, rows in `TestConfig_Part2Settings` and `part2Keys`

**Interfaces:**
- Schema, on `memories`: `pruned` (boolean) and `served_count`, `used_count`, `grace_served` NOT NULL; `grace_start` NOT NULL; `used_at`, `flagged_at`, `flagged_served` nullable, the last two both set or both NULL (`mem_flag_ck`).
- Produces:

```go
// Item gains the head's Incorrect, Pruned bool and Served, Used int64.

type Verdict struct{ Memory int64; Incorrect bool }
func (s *Store) Feedback(ctx context.Context, tx *sql.Tx, vs []Verdict) error // ports.ErrNotFound when one is gone
func (s *Store) Serve(ctx context.Context, ids []int64) error // detached from ctx's cancellation, at most one second
// Restore clears the flag and, with pruned, the pruned mark; ErrNothingToClear when that mark (or flag) is not set.
func (s *Store) Restore(ctx context.Context, tx *sql.Tx, channel, memory int64, pruned bool) (Item, error)

type Limits struct{ NoiseServes, NoiseDays, IncorrectServes, IncorrectDays int }
func (s *Store) Prune(ctx context.Context, l Limits) error // both rules, in batches of s.batch (100; unexported, as in tasks)
```

  - Create sets `grace_start` to now. An edit that writes a revision clears the flag, sets `grace_start` to now and `grace_served` to `served_count`. Clearing the flag clears `flagged_at` and `flagged_served` alone, without a revision (memory-42). Restoring a pruned memory clears the flag, sets `grace_start` and `grace_served` as an edit does, clears `pruned` and sets `accessed_at`.
  - `Feedback` is one UPDATE for the ids marked `used` and one for those marked `incorrect`, each checked by its row count. `NewStore(db)` does not change; `wire.maintain` builds the limits from the configuration.
  - *noise*: `served_count - grace_served >= n`, `grace_start` at least the days ago, and `used_at` NULL or before `grace_start`. *incorrect*: `flagged_at` at least the days ago, `served_count - flagged_served > n`, and `used_at` NULL or before `flagged_at`.
  - A pruning statement is `UPDATE ... WHERE id IN (SELECT ... limit batch) AND` the rule again, so that a row changed while it waited is judged on its new values. A pass repeats it until it changes fewer than a batch.
  - The maintenance pass is the task pass, then `Prune`, both run whatever the other returns, their errors joined.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_memory_40`: for each rule a table on both sides of each limit, with and without a `used` before and after the start, a setting of 0, and 3 due memories with a batch of 2; a second pass changes nothing.
  - `TestRule_memory_04_Flag`, `TestRule_memory_42`: what an edit, an edit that changes nothing, a restore and a cleared flag do to each column.
  - `TestRule_memory_31_Store`: counts, `accessed_at`, Default 1, Default 6, and nothing applied when one id is gone.
  - `TestPrune_RacesUsed`: a `used` held before its commit while the pass waits on the head: not pruned.
  - Configuration: the four settings' defaults and both ends of each range, as rows of the existing tables.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS="./internal/store ./internal/store/memories"`, `make unit`. Expected: compile failure.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the tests of step 2 on both engines. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: memory counters, feedback and pruning in the store (#260)`.

---

### Task 2: The operations, serves and what agents no longer see

**Trust boundary:** the commit gets a `security-reviewer` review.

**Files:**
- Create: `internal/handlers/memories/feedback.go`
- Modify: `internal/handlers/memories/{handlers,read,write,project}.go`, `internal/store/memories/{store,write,hygiene}.go`, `internal/access/{table,decide,facts}.go`, `internal/opmeta/opmeta.go` (`LocksIdentity` names the three operations), `internal/store/messages/history.go` with its caller in `internal/handlers/chat`, the lists of built operations and the CATS files as in step 2's search
- Test: `internal/apitest/memories/hygiene_api_test.go`, `internal/access` tests, `internal/store/messages` history test

**Interfaces:**
- `Get`, `Revision` and `History` of the memory store, and `messages.HistoryQuery` (as `HidePruned`), gain `hidePruned bool`, set for an agent: a pruned memory is then `ports.ErrNotFound`, and channel history's phase 1 and lowest retained seq leave its messages out. The history condition is added only when set, so other history statements keep their plans. `Edit` and `Delete` derive it from `Actor.Sender`.
- `func (s *Store) Places(ctx context.Context, q dialect.Queryer, ids []int64, hidePruned bool) (map[int64]int64, error)`: memory id to channel id.
- Access rows: `memory_feedback` is `reqAuthenticated`, filtered by memory-31, as `search` is by search-20. `restore_memory` and `clear_memory_flag` get a new requirement, a human with `write`, which `DecideChannel` in `facts.go` must accept: a caller that cannot see the channel gets `not_found`; an agent that sees it gets `forbidden` with "Only a human may do this."; a human without `write` gets the usual permission text.

**Behavior:**
- `memory_feedback`: `access.Decide` at the top of the method, before any function literal (the guard requires it), and again on the locked caller inside its own `Idem.Run`, which resolves `Agentmesh-Session` with `kit.Session`. Then `Places` of all ids, one `Channels.Load` for each distinct channel, and `access.MayRead`; false is `not_found`. Bad pairs are named `feedback[i].memory`. Request validation refuses an unknown verdict before the handler, which needs no branch for it. The answer is `{applied: n}`. One log line: caller, and each memory id with its verdict.
- `restore_memory`, `clear_memory_flag`: through the memory handlers' `run`, charging nothing; `ErrNothingToClear` is `validation` on `memory_id`, with each operation's own reason. One log line each.
- A serve follows an agent's `get_memory` before the handler returns, by `Memories.Serve`. A failure is logged with its class in one line in the handler, and the answer is returned.
- Humans receive `pruned`, `served_count` and `used_count`; agents never do. `incorrect` is the head's, in history too.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_memory_30`, `_32`: an agent's read counts once and moves `accessed_at`; a human's read, a history read and a refused read do not.
  - `TestRule_memory_30_LockedHead`: with the head locked elsewhere, `get_memory` answers 200 within two seconds.
  - `TestRule_memory_31`: Review Focus 5 for an agent and a human (who may name a pruned one); a mixed request applies nothing; the same `Idempotency-Key` counts once.
  - `TestRule_memory_41`: every operation of memory-41 on a pruned memory by an agent equals the answer for a deleted one, body and headers; a human sees it.
  - `TestRule_memory_41_History`, `TestRule_memory_41_Replay`: Review Focus 3 and 2.
  - `TestRule_memory_42`: a human with `write`, one without, an agent with `write`, and both refusals.
  - `TestUseCase_WrongMemory`: an agent flags a memory; another agent sees `incorrect`; its author edits it and the flag is gone.
- [ ] **Step 2: Run them.** `make api-test API_PKGS=./internal/apitest/memories`. Expected: FAIL with 501.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the tests of step 2 on both engines, the history store tests on both, `make unit` and the `cross` API tests. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: memory feedback, restore and hidden pruned memories (#260)`.

---

### Task 3: Search counts, orders and hides

**Trust boundary:** the commit gets a `security-reviewer` review.

**Files:**
- Modify: `internal/store/search/{search,query}.go`, `internal/handlers/search/handlers.go`, `internal/wire/search.go` (the memory store, for `Serve`), their tests; the reason of `search`'s delivery-08 exclusion in `internal/apitest/cross/sessionheader_api_test.go` (a serve count is not a mutation by the caller: the operation declares no session header)

**Behavior:**
- Order: unflagged before flagged, then as today, within `relevance` and `newest`, in the statement and so before the page's limit (memory-33). `Params.Before` and `next` are positions of Default 5. The flag is selected in all three UNION branches, a constant for chat and tasks; `Hit` gains `Incorrect bool`.
- An agent (`Params.Caller`) never finds a pruned memory; a human's hit on one is returned.
- `incorrect: true` on a flagged hit. An agent's search serves the memories in its hits, once each, after the page is built.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_memory_33`: a flagged memory with the best score comes after the others in both orders and is the one cut by the limit; `newest` pages across the boundary without a repeat.
  - `TestRule_search_22`: the hits returned count once each, those cut or on the next page do not; a human's search counts nothing.
  - `TestRule_memory_41_Search`: a pruned memory is no hit for an agent, by word and by tag, and is one for a human.
  - `TestUseCase_NoiseLeaves`: a memory served 20 times with no `used`, its grace start moved back 30 days as the owner, is gone from an agent's search after `Prune` (the test calls it: the API harness runs no maintenance loop and leaves the settings at 0), and back after a human's restore.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS=./internal/store/search`, `make api-test API_PKGS=./internal/apitest/search`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the tests of step 2 on both engines. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: search serves, orders and hides memories (#260)`.

---

## After the last task

One `branch-reviewer`, one `graybeard`, one `security-reviewer` and one `oracle-db-admin` review of the step's final diff, then `make release-check`, the merge into `main`, and issue #260 is closed.
