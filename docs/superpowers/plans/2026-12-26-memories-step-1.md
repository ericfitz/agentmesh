# Memory Slice, Step 1 (Memories) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A team can create a memory channel, create, edit and delete memories in it, and read a memory and its history.

**Architecture:** As tasks: a `memories` head row, immutable `memory_revisions` rows, and one `messages` row of type `memory` per revision, all written under the channel's row lock with the `messages` insert last, under `commit_order`. The message layer's task code is generalized where memories need the same thing; nothing is copied.

**Tech Stack:** Go, `database/sql` over Postgres and Oracle ADB through `internal/store/dialect`, OpenAPI first (`make generate`; never edit `*.gen.go` by hand).

**Spec:** `docs/superpowers/specs/2026-12-26-memory-slice-design.md`, sections "Schema" and "Memory operations". Contract: `docs/contract/memories.md`, `access.md` (access-24), `channels-messages.md` (channel-04, message-13, message-21, message-22), `api-conventions.md` (api-04, api-30, api-51, api-52), `delivery.md` (delivery-12). The contract and `api/openapi.yaml` already hold every change this step needs.

## Global Constraints

- **Scope.** Step 1 only. `search`, `memoryFeedback`, `restoreMemory` and `clearMemoryFlag` stay 501. Add no `search_id`, `pruned`, counter or flag column. `incorrect` is always false; `pruned`, `served_count` and `used_count` are absent. The bootstrap file keeps refusing kind `memory`.
- **Both engines.** All SQL goes through the dialect seam (`dialect.Binder`, `d.Now()`, `d.Text`, `d.Bool`, `d.Limit`, `d.InsertReturningID`, `insertRows`). Values are bound in text order. Never bind `''`: bind NULL. Store tests use `storetest.EachEngine` and `//go:build store`; API tests `//go:build apitest`.
- **Lock order:** idempotency receipt, the caller's identity row, the channel row, then `commit_order`. Nothing follows the `messages` insert but the receipt's completion.
- **Bounds:** subject 200 bytes; content 1 to 65536 bytes; 10 tags of 32 bytes; metadata and context 32 entries, keys 64, values 1024 bytes; a history page has `limit` 1 to 200 (default 50) and `messages.MaxPageBytes`. Add no other limit (moratorium).
- **Tests.** One `TestRule_<area>_<NN>` per rule. Races are held with `hook.Pause`, never timed. No tests for test helpers. Test code stays within 1.5 times the product code of a package, or the commit message says why.
- **Done gate.** Each task ends with `make lint` and `make check` passing, with both summaries in the report. One `make` at a time per worktree. The targets load credentials themselves: never read, print or copy a key file or `.local/test-*.json`.
- **Commits.** One per task, only its files, on `agentmesh/memory-slice`. Do not push. The repository is public: no host names, account names or machine paths.
- **Style.** American English. One rejection path per layer. Mark a deliberate limit `shortcut: <limit>, <when to upgrade>`.
- **Shell.** zsh: quote lists and words starting with `=`. Search with `rg PATTERN PATH`. No GNU `timeout`. Run long commands in the background and wait for their exit.

## Defaults chosen in this plan

1. `created_by` and `created_at` are read from revision 1's message, not stored on the head: the time is known only under the counter, when no other row may be written.
2. Tags are stored lowercase without duplicates and returned in ascending order.
3. A failed `if_revision` is a `conflict` whose `detail` is the word `if_revision`; it is checked before "nothing changed", and stored for a replay as every rule refusal is (api-52).
4. A delete charges 1 stored byte, as a task delete does.
5. A field the request schema should have caught (`messages.ErrBadMessage`) is `validation` on `content`, reason `invalid content, subject, tags, metadata or context`. An edit whose merged metadata passes 32 entries is `validation` on `metadata`, with the reason tasks use (`metadataReason` in `internal/store/tasks/rules.go`).

## Review Focus

1. **An edit that only repeats what is stored**, tags in another order or case included, writes no revision. Task 2, `TestRule_memory_02_NoChange`.
2. **Removing optional fields** with `null` or `""`, and a metadata key with `""`: nothing empty is bound (Oracle) or returned. Task 2, `TestRule_memory_02_Remove`.
3. **Multi-byte content at the bound:** 65536 bytes of 2-byte characters round-trips on both engines. Task 1, `TestMemoryRevision_RoundTrip`.
4. **A read racing a delete** answers `not_found`, never 500. Task 2, `TestMemory_GetRacesDelete`.
5. **A replayed create after the memory was edited or deleted** returns revision 1 while it exists, else the receipt. Task 3, `TestRule_api_51_Memory`.

Tasks run in order: each needs the one before.

---

### Task 1: Schema and memory revisions as messages

**Files:**
- Modify: `internal/store/schema/postgres/0001_foundation.sql`, `internal/store/schema/oracle/0001_foundation.sql` (in place, matching statement sequences)
- Create: `internal/store/messages/memory.go`
- Modify: `internal/store/messages/task.go`, `internal/store/messages/history.go`, `internal/store/tasks/read.go`, `internal/handlers/chat/messages.go`, `internal/handlers/delivery/receive.go`, and the other users of `messages.TaskKey` (`rg -n 'TaskKey' internal`)
- Modify: `internal/store/fixture/fixture.go`; `internal/store/schema_part2_store_test.go` and `internal/store/schema/schema_test.go` (30 tables and grants become 34); `internal/store/schema_store_test.go` (`memories` joins the list of tables with an identity column)
- Test: `internal/store/schema_part2_store_test.go`, `internal/store/messages/memory_store_test.go`

**Interfaces:**
- Consumes: `storedMap`, `insertRows`, `CheckSender`, `counters.NextSeq`, `padded` in `internal/store/messages`.
- Produces, schema (constraint names follow the file's style; every table gets its grant):
  - `memories(id identity PK, channel_id FK channels NOT NULL, revision NOT NULL, accessed_at NOT NULL)`, index on `channel_id`.
  - `memory_revisions(memory_id FK memories, revision, subject NULL, content NOT NULL, size_bytes NOT NULL)`, PK (`memory_id`, `revision`).
  - `memory_revision_maps`: exactly `task_revision_maps` with `memory_id`, FK to `memory_revisions`.
  - `memory_revision_tags(memory_id, revision, tag)`, all three the PK, FK to `memory_revisions`.
  - `messages.memory_id`, `messages.memory_revision` (no FK); check `msg_memory_ck` as `msg_task_ck` for `'memory'`; unique index `msg_memory_rev_uq`.
- Produces, Go:

```go
// RevisionKey names one stored revision of a task or memory. It replaces TaskKey.
type RevisionKey struct{ ID, Revision int64 }

type MemoryRevision struct {
	MemoryID, ChannelID, Revision int64
	Subject, Content              string // Subject "" when none
	Tags                          []string // lowercase, ascending, unique; nil when none
	Metadata, Context             map[string]string
	CreatedBy                     int64     // revision 1's sender and time
	CreatedAt                     time.Time
	Seq, UpdatedBy                int64
	UpdatedAt                     time.Time
	SessionID                     *int64
	DisplayName                   string
}

func MemorySizes(r MemoryRevision) (revision, message int64) // subject+content+tags+metadata; that plus context
func StoredMemoryRevision(r MemoryRevision) (MemoryRevision, error) // checks and normalizes; ErrBadMessage
func (s *Store) WriteMemoryRevision(ctx context.Context, tx *sql.Tx, r MemoryRevision) error
func (s *Store) AppendMemory(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, r MemoryRevision) (MemoryRevision, error)
func (s *Store) AppendMemoryDeletion(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, channel int64, key RevisionKey) error // size_bytes 1
func (s *Store) MemoryRevisions(ctx context.Context, q dialect.Queryer, keys []RevisionKey) (map[RevisionKey]MemoryRevision, error)
```

  - `Message.Memory *MemoryRevision`; `Message.Deleted *RevisionKey` is set for both types: its two users outside the package, `internal/handlers/chat/messages.go` and `internal/handlers/delivery/receive.go`, must now choose the member by `m.Type`, or a deleted memory would show as a task.
  - `fixture.NewMemoryChannel(t, env, creator, acl ...access.Entry) int64`, which removes its memory rows and messages when the test ends, as `NewCleanedTaskList` does.

- [ ] **Step 1: Write the failing tests.**
  - `TestSchema_MemoryChecks`: inserts refused: a `memory` message without `memory_id`; a `chat` message with one; two messages for one (`memory_id`, `memory_revision`); a revision whose memory does not exist.
  - `TestMemoryRevision_RoundTrip`: write and append a revision with 65536 bytes of `é`, tags `B:x`, `a`, `b:x`, a metadata entry with value `""`, and context; `MemoryRevisions` returns the content unchanged, tags `["a","b:x"]`, no empty entry, and `CreatedBy`, `CreatedAt` equal to `UpdatedBy`, `UpdatedAt`. After a second revision by another sender, `CreatedBy` and `CreatedAt` are still the first's.
  - `TestRule_message_13_Memory`: `History` and `BySeqs` on the channel return type `memory` with `Memory` set and no content.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS="./internal/store ./internal/store/messages"`. Expected: compile failure on the new names.
- [ ] **Step 3: Rename `TaskKey` to `RevisionKey`** (field `TaskID` becomes `ID`), with no other change. `go build ./... && go vet -tags store,apitest ./...` passes.
- [ ] **Step 4: Edit both schema files** as above.
- [ ] **Step 5: Share the common code in `task.go`,** used by both kinds, with no copy left: one function that takes the seqs and inserts the message rows (`AppendTasks`, `AppendMemory`, `AppendMemoryDeletion`), one that inserts a revision's map rows, and one that reads the maps of a set of keys. Table and column names are constant text.
  Also move `sized` and `cut` from `internal/store/tasks/read.go` to this package as `messages.Sized` (fields `Key RevisionKey`, `Size int64`) and `messages.Cut(rest []Sized, limit int) (keys []RevisionKey, more bool)`, and use them from the task store.
- [ ] **Step 6: Implement `memory.go`** and extend `selectMessages`, `scanMessage` and the attaching of members in `history.go`. `MemoryRevisions` joins `messages` twice: the revision's own row, and the row of revision 1.
- [ ] **Step 7: Run the tests of step 2, and `./internal/store/tasks`.** Expected: PASS on both engines.
- [ ] **Step 8: Done gate, then commit** `feat: memory revisions as messages (#260)`.

---

### Task 2: The memory store

**Files:**
- Create: `internal/store/memories/store.go` (type, reads), `internal/store/memories/write.go`
- Modify: `Makefile` (`STORE_DIRS_chat` gains `internal/store/memories`)
- Test: `internal/store/memories/memories_store_test.go`

**Interfaces:**
- Consumes: Task 1's functions; `channels.Store.LockLive`; `ports.ErrNotFound`; `messages.Cut`.
- Produces:

```go
func NewStore(db *store.DB) *Store

type Item struct {
	messages.MemoryRevision
	AccessedAt time.Time // the head's
}

type Actor struct {
	Sender  access.IdentityView
	Session *access.SessionView
	Context map[string]string
	Charge  func(stored int64) error // called once, before the first row is written
}

type New struct {
	Subject, Content string
	Tags             []string
	Metadata         map[string]string
}

type Patch struct {
	Content, Subject *string
	Tags             []string           // nil: not named
	Metadata         map[string]*string // nil or "" removes the key
	Remove           []string           // members sent as null: subject, tags, metadata
	IfRevision       *int64
}

var (
	ErrRevision error // if_revision is not the current revision
	ErrMetadata error // the merged metadata has more than 32 entries
)

func (s *Store) Create(ctx context.Context, tx *sql.Tx, channel int64, a Actor, n New) (Item, error)
func (s *Store) Edit(ctx context.Context, tx *sql.Tx, channel, memory int64, a Actor, p Patch) (Item, error)
func (s *Store) Delete(ctx context.Context, tx *sql.Tx, channel, memory int64, a Actor) (messages.RevisionKey, error) // the final message's key
func (s *Store) Get(ctx context.Context, q dialect.Queryer, channel, memory int64) (Item, error)
func (s *Store) Revision(ctx context.Context, q dialect.Queryer, channel, memory, revision int64) (Item, bool, error) // for a replay
func (s *Store) History(ctx context.Context, q dialect.Queryer, channel, memory, before int64, limit int) (items []Item, next int64, err error)
```

  - Every write locks the channel with `LockLive` and answers `ports.ErrNotFound` for one that is not of kind `memory`. An unknown memory, a deleted one and one of another channel are the same `ports.ErrNotFound`.
  - `Create` and `Edit` set `accessed_at` to `d.Now()`. An edit that changes nothing writes nothing and leaves it.
  - `History`: `before` 0 starts at the newest revision; `next` is the last returned revision when older ones remain, else 0. It chooses the page from `messages.size_bytes` before it reads any content, with `messages.Cut`.
  - Hook points: `memories.write.locked`, after the channel lock; `memories.get.after_head`, between `Get`'s two reads.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_memory_01`: revision 1 with every field, `AccessedAt` set.
  - `TestRule_memory_02`: named fields replace, omitted ones keep, metadata merges by key; revision 2; revision 1 is unchanged in `History`.
  - `TestRule_memory_02_Remove`: `Remove` of `subject`, `tags`, `metadata`, and a metadata key set to `""`, leave none of them; a merge to 33 entries is `ErrMetadata`.
  - `TestRule_memory_02_NoChange`: the same content, and tags `["B","a"]` over stored `["a","b"]`, with a new context: revision stays 1, no message is added, `Charge` is not called.
  - `TestRule_memory_03`: two edits with `IfRevision` 1, the first held at `memories.write.locked`: one is revision 2, the other `ErrRevision`. Without `IfRevision` two such edits give revisions 2 and 3. A stale `IfRevision` on an edit that changes nothing is `ErrRevision`.
  - `TestRule_memory_05`: after `Delete` no row of the four memory tables and no earlier message names the memory; one message remains with revision + 1; `Get`, `Edit` and a second `Delete` are `ErrNotFound`.
  - `TestRule_memory_07`: 5 revisions, limit 2: 5 4, 3 2, 1 and no `next`; with revisions of 60000 bytes and limit 200, a page stops at 1 MiB and the pages together return each revision once.
  - `TestMemory_GetRacesDelete`: `Get` held at `memories.get.after_head` while a delete commits: `ErrNotFound`.
  - `TestMemory_WrongChannel`: every operation on a memory through another memory channel, and `Create` in a task list, is `ErrNotFound`.
  - `TestMemory_ChargeRefused`: `Charge` returns an error: no row is written.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS=./internal/store/memories`. Expected: compile failure.
- [ ] **Step 3: Implement the store.** `Edit` merges in Go under the lock, normalizes with `StoredMemoryRevision`, and compares the stored fields without `Context`. The metadata merge is the one in `tasks/rules.go` `update`: move it to `messages.MergeMetadata(cur map[string]string, patch map[string]*string) map[string]string` (nil when nothing is left; a caller that removes the whole map passes a nil `cur`) and use it from both. The bound of 32 entries stays with each caller.
- [ ] **Step 4: Run the tests of step 2, and `./internal/store/tasks`.** Expected: PASS on both engines.
- [ ] **Step 5: Done gate, then commit** `feat: memory store (#260)`.

---

### Task 3: Memory channels and the five operations

**Trust boundary:** the commit gets a `security-reviewer` review.

**Files:**
- Create: `internal/handlers/memories/handlers.go`, `write.go`, `read.go`, `project.go` in the same directory; `internal/wire/memories.go`
- Modify: `internal/store/channels/create.go`, `internal/handlers/chat/channels.go` (accept kind `memory`), `internal/handlers/chat/handlers.go` (drop the two `kind` rows of `Unsupported`)
- Modify: `internal/handlers/kit/kit.go`, `internal/handlers/chat/messages.go`, `internal/handlers/delivery/receive.go` (the `memory` member)
- Modify: `internal/access/table.go`, `internal/opmeta/opmeta.go`, `internal/handlers/server.go`, `internal/wire/wire.go`, `internal/apitest/real.go`, and the other callers of `handlers.New`
- Modify (shared from the task handlers): `paging`, `page`, `next` and `invalidCursor` in `internal/handlers/tasks/read.go` and `denied` in `internal/handlers/tasks/handlers.go` move to `internal/handlers/kit` and both packages use them. The decision and lock blocks inside each operation method stay written out: the guard tests require them there.
- Modify (CATS): `api/cats-operations.txt` (the five operations), `api/cats-refdata.yml`, `scripts/cats-gate.sh` (a memory channel, a memory to edit and read and one to delete; `if_revision` left out of the edit), as the task operations are set up
- Modify (tests whose lists or counts grow): `internal/handlers/inflight_test.go`, `internal/access/decide_test.go` (39 rows become 44), `internal/wire/wire_test.go`, and in `internal/apitest/cross` `helpers_api_test.go`, `shape_api_test.go`, `access_api_test.go` and `unsupported_api_test.go` (18 ledger rows become 16, 15 distinct become 13; unbuilt operations 32 become 27). The tests in `internal/httpserver` that use `createMemory` keep it: they run on a fixed list of built operations
- Test: `internal/apitest/memories/main_test.go`, `writes_api_test.go`, `reads_api_test.go` in the same directory

**Interfaces:**
- Consumes: Task 2's store; `kit.Authorizer`, `kit.LockCaller`, `kit.Session`, `kit.SessionBeforeError`, `middleware.PatchNulls`, `middleware.ChargeStored`.
- Produces:
  - Access rows: `create_memory`, `edit_memory`, `delete_memory` need `write`; `get_memory`, `get_memory_history` need `read`.
  - `opmeta.LocksIdentity` gains the three writes; `InFlightLimited` the two reads.
  - `kit.MemoryMember(messages.MemoryRevision) api.MemoryRevision` and `kit.SetMemory`, as `TaskMember` and `SetTask`.
  - `memories.Implemented`: `createMemory`, `editMemory`, `deleteMemory`, `getMemory`, `getMemoryHistory`.

Behavior the tests fix, beyond the contract rules: each operation decides access first, then refuses another kind of channel with `validation` on `channel_id`, reason `not a memory channel` (memory-08). The writes run in `Idem.Run` as the task writes do, with the decision and the locks written in each operation method (the guard tests in `internal/handlers` require it). Statuses: 201 create, 200 edit, 204 delete. Item fields come from `kit.MemoryMember`, plus `incorrect: false` and `accessed_at`.

- [ ] **Step 1: Write the failing API tests.**
  - `TestRule_channel_04`: `create_channel` and `list_channels` with kind `memory` work; `send_message` to the channel is `validation`; an agent's `subscribe` is `validation`.
  - `TestRule_memory_01`, `_02`, `_03`, `_05`, `_07`, `_10`: the operations end to end, one happy path each. Also: `content: ""` and `content: null` on edit are `validation`; a stale `if_revision` is 409 with `detail` `if_revision`; a merge to 33 metadata entries is `validation` on `metadata`; an uppercase tag comes back in lowercase.
  - `TestRule_memory_08`: each of the five operations on a chat channel is `validation` on `channel_id`; for a caller who cannot see that channel, `not_found`; an unknown memory, a deleted one and one of another channel give the same body but for the request id.
  - `TestRule_access_24_Memory`: a caller with `write` and no `read` gets exactly `{id, revision}` from create, edit and an edit that changes nothing, and `forbidden` from both reads. A caller with `read` only is `forbidden` on the three writes. An agent of another scope gets `not_found` from all five.
  - `TestRule_api_51_Memory`: a repeated `Idempotency-Key` on create returns revision 1 after an edit; the receipt after a delete; the receipt once the caller has lost `read`; a repeated delete answers 204.
  - `TestRule_api_30_Memory`: with a write limit just above one stored memory, a small `metadata` edit of a 60000-byte memory is `rate_limited` and writes nothing.
  - `TestRule_message_13_Memory`: `history`, and `receive` for a subscribed human, show the `memory` member with stored fields only, and `{id, revision, deleted: true}` after a delete.
- [ ] **Step 2: Run them.** `make api-test API_PKGS=./internal/apitest/memories`. Expected: FAIL with 501.
- [ ] **Step 3: Implement**, in this order: channel kind; `kit` member and its two users; handlers; wiring, access rows and `opmeta`; the listed test and CATS updates.
- [ ] **Step 4: Run** the tests of step 2, `make unit`, and `make api-test API_PKGS="./internal/apitest/cross ./internal/apitest/chat ./internal/apitest/tasks ./internal/apitest/delivery"`. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: memory channels and the memory operations (#260)`.

---

## After the last task

One `branch-reviewer`, one `graybeard`, one `security-reviewer` and one `oracle-db-admin` review of the step's final diff, then `make release-check`. The step merges into `main` before step 2 (text search) is planned.
