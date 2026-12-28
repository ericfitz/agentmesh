# Memory Slice, Step 2 (Text Search) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An agent finds chat messages, memories and tasks it may read by their words, and memories by their tags.

**Architecture:** A pure package, `internal/words`, turns text and queries into ASCII words once for both engines. Each searchable item owns one row of `search_items`, written in the item's own transaction before the counter. Search is one SQL statement that starts from live items and filters by what the caller may read; every channel on the page is then decided again in Go.

**Tech Stack:** Go; Postgres `tsvector` with GIN; Oracle Text `CONTEXT`; `github.com/blevesearch/snowballstem` v0.9.0 (new; `kljensen/snowball` links the testing package into the server); `golang.org/x/text` (becomes direct).

**Spec:** `docs/superpowers/specs/2026-12-26-memory-slice-design.md`, sections "Schema" (`search_items`), "Preparing words", "Search", "Security notes", "Deployment". Contract: `docs/contract/search.md`, `tasks.md` (task-42, task-52), `access.md` (access-01, access-11), `channels-messages.md` (channel-06, channel-07, channel-12), `api-conventions.md` (api-30). The contract and `api/openapi.yaml` already hold every change.

## Global Constraints

- **Scope.** `search` in `text` mode. `semantic` and `hybrid` with a query answer 501. No serve counts, `pruned` or flag: `incorrect` is always false. No embeddings.
- **Privacy.** A query, a prepared word and an engine error text that could repeat one are never logged or returned. Nothing an unreadable item holds may change a hit, a score or an order. One rejection path for a bad query.
- **Both engines.** Engine text lives only behind `dialect.Dialect`. Values are bound in text order. Never bind `''`: bind NULL. Store tests use `storetest.EachEngine` and `//go:build store`; API tests `//go:build apitest`.
- **Lock order:** idempotency receipt, the caller's identity row, the channel row, then `commit_order`. Search rows are written before the counter. Search itself locks nothing.
- **Bounds:** query 1024 bytes and 32 words; an indexed word 64 bytes; a prefix at least 3 characters; a snippet 300 bytes; a page 1 to 50, default 20; 100 channels; 10 tag patterns. Add no other limit (moratorium).
- **Tests.** One `TestRule_<area>_<NN>` per rule. On Oracle a test that searches polls until the item is found, for at most 30 seconds. No tests for test helpers. Test code stays within 1.5 times the product code of a package, or the commit message says why.
- **Done gate.** `make lint`, the store tests of the touched packages on both engines, and `make check` with `CHANGED` set to the task's files. One `make` at a time per worktree. `make release-check` runs everything after the last task. Never read, print or copy a key file or `.local/test-*.json`.
- **Commits.** One per task, only its files. Do not push. The repository is public.
- **Style.** American English. Mark a deliberate limit `shortcut: <limit>, <when to upgrade>`.
- **Shell.** zsh: quote lists and words starting with `=`. Search with `rg PATTERN PATH`. No GNU `timeout`.

## Defaults chosen in this plan

1. **The Oracle wordlist preference is made by the applier, not by a schema file.** Schema files allow no `;`, so no PL/SQL block, and a preference has no Postgres counterpart. Under its lease, before the first file, the applier creates the preference if it is missing and sets its limit; a second run changes nothing. No startup check reads the limit back (the server's startup check reads only the schema version, so the spec's sentence was wrong): the applier test asserts it.
2. **The three foreign keys to `search_items` are `DEFERRABLE INITIALLY DEFERRED`.** A delete can then remove search rows by a subselect on the heads, before the heads go.
3. **Punctuation in a query.** `*` counts only directly after a word and before a separator or the end; elsewhere it separates words. A quote without a partner separates words. An empty phrase is ignored.
4. **A query with a word over 64 bytes matches nothing** (search-16), so the answer is an empty page, without a statement. `ErrQuery` wins when both apply.
5. **A query whose Oracle form passes 4000 bytes is `validation` on both engines**, so they agree.
6. **A search without a query ignores `mode`** (search-11), and scores 0. The handler decides this, because `opmeta.Input` would refuse the mode whatever the query.
7. **The check on `messages.search_id` only forbids it** on a message that is not `chat` or is redacted. A chat row without one is not found; `Append` always writes one.
8. `shortcut:` the page's channels are loaded one by one for the second decision, as task references are; load them together when a page of 50 channels is too slow.

## Review Focus

1. **A phrase or prefix with non-English text** (accents, decomposed input, Chinese, Hindi): the same matches on both engines. Task 3, `TestRule_search_16_Engines`.
2. **An item edited so that its words change, or only its status:** found by the new words, not the old; a claim leaves the row alone. Task 3, `TestRule_search_01_Rows`.
3. **An administrator without `read`,** and another identity's inbox: no hit. Task 4, `TestRule_search_20_Condition`.
4. **Reserved words and operators as query text** (`and`, `near`, `syn`, `{}`, `&`, `!`, `:*`, `%`): ordinary words or separators, never an error. Tasks 1 and 3.
5. **An item deleted between the search and the reading of its text:** left out, never 500. One edited meanwhile comes back as the revision that was current when the statement ran. Task 4, `TestSearch_RacesDelete`.

Tasks run in order: each needs the one before.

---

### Task 1: Words

**Files:**
- Create: `internal/words/words.go` (analysis, encoding, the two stored forms), `internal/words/query.go` (parsing, the two query forms), `internal/words/snippet.go`
- Modify: `go.mod`, `go.sum`; the license or dependency list, if the repository keeps one
- Test: `internal/words/words_test.go`, `internal/words/fuzz_test.go`, `internal/words/testdata/matches.json` (texts, queries and which match: read here and by Task 3)

**Interfaces, produced:**

```go
// Text is an item's prepared words. Its zero value holds none.
type Text struct{ /* unexported */ }
func Prepare(subject, content string) Text
func (t Text) Postgres() string // a tsvector literal with positions
func (t Text) Oracle() string   // x words in order, then s words; never ""

// Query is a parsed query.
type Query struct{ /* unexported */ }
var ErrQuery error // no word, over 32 words, a prefix under 3 characters, or too long for Oracle
func Parse(query string) (Query, error)
func (q Query) MatchesNothing() bool // it holds a word over 64 bytes
func (q Query) Postgres() string     // a tsquery literal
func (q Query) Oracle() string       // the CONTAINS query template
func (q Query) Snippet(subject, content string) string
```

- Analysis: NFC, then `unicode.ToLower` per rune; a word is a maximal run of letters, digits and marks (`unicode.L`, `N`d, `M`). Lengths are measured after both.
- Encoding: `a` to `y` and `0` to `9` stay; `z` is `zz`; any other rune is `z` and six lowercase hexadecimal digits.
- Marks: `x` + encoded word as written; `s` + encoded `english.Stem(word, true)`. A word over 64 bytes takes a position and is left out; on Oracle, and between subject and content, the lone token `g` takes that place.
- `Postgres()`: `'xword':1,5 'sword':1,5`, sorted, each position once; the subject and the content are one position further apart than neighbors.
- Query forms, terms joined by AND: Postgres `'sword'`, `('xa' <-> 'xb')`, `'xpre':*`; Oracle `{sword}`, `{xa xb}`, `xpre%`, in `<query><textquery>...</textquery><score datatype="INTEGER" algorithm="COUNT"/></query>`.
- `Snippet`: at most 300 bytes of whole runes of the original text, around the first match in the content; else around the first in the subject; else, and for the zero `Query`, from the start of the content, or of the subject when the content is empty.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_search_16`: a table of text and stored `x` words: `Résumé` and its decomposed form give one word; `don't` gives two; `v1.2_b` gives `v1`, `2`, `b`; a Hindi word with vowel signs is one word; `İ` lowercases to `i`; `zoo` is `zzoo`; 64 bytes kept, 65 left out with its place taken.
  - `TestPrepare_Gap`: the last subject word and the first content word are not neighbors in either form.
  - `TestRule_search_14`: a table of query, Postgres form and Oracle form: bare words are stemmed (`running` is `srun`), phrase and prefix words are not; `"deploy guide" run e159*`; `foo*bar`, `* foo`, `"open`; the operator texts of Review Focus 4; `ErrQuery` for `""`, `!!!`, `ab*`, 33 words, and a query of separated words, none over 64 bytes after NFC, whose Oracle form passes 4000 bytes. A bare word, a phrase and a prefix with a word over 64 bytes are each `MatchesNothing`.
  - `TestSnippet`: match in the middle of 64 KB, at either end, in the subject only, multi-byte text cut at whole runes, empty content.
  - `FuzzWords`: for any two strings, `Prepare` and `Parse` do not panic; the stored and query forms are ASCII; no encoded word is over 225 bytes; a prefix of a word's runes encodes to a prefix of its encoding; `Snippet` is valid UTF-8 of at most 300 bytes.
- [ ] **Step 2: Run them.** `go test ./internal/words`. Expected: compile failure.
- [ ] **Step 3: Implement.** Add the stemmer with `go get github.com/blevesearch/snowballstem@v0.9.0` (not `kljensen/snowball`, which links the testing package into the server).
- [ ] **Step 4: Run** the tests, and `go test -fuzz FuzzWords -fuzztime 60s ./internal/words`. Expected: PASS.
- [ ] **Step 5: Done gate (`make lint`, `make unit`, `make vuln`), then commit** `feat: prepare words for text search (#260)`.

---

### Task 2: A text index on both engines

**Files:**
- Modify: `internal/store/schema/schema.go` (an index header may end in `text`), `internal/store/dialect/catalog.go`, `internal/store/ora/catalog.go`, `internal/store/pg/catalog.go`, `internal/store/applier/applier.go`, `internal/store/applier/codes.go` if an index already present answers another code
- Modify: both `0001_foundation.sql` (table `search_items`, its index and grant), `internal/store/storetest/oraadmin.go` (owners get `CTXAPP`), `internal/store/storetest/catalogfile.go` and the tests that count tables
- Modify: `docs/deployment.md`, `docs/test-databases.md`
- Test: the catalog, schema and applier tests beside those files

**Interfaces, produced:**
- `search_items(id identity PK, words NOT NULL)`: `tsvector` on Postgres, `CLOB` on Oracle. Header `-- +stmt index sitem_words_ix search_items(words) text`; `USING gin (words)`, and `INDEXTYPE IS CTXSYS.CONTEXT PARAMETERS ('WORDLIST agentmesh_words STOPLIST CTXSYS.EMPTY_STOPLIST MAINTENANCE AUTO')`.
- `dialect.Object.Text`, `dialect.IndexInfo.Text bool`: a GIN index on a `tsvector` column; on Oracle a `CTXSYS.CONTEXT` index with `DOMIDX_OPSTATUS = 'VALID'` (a failed build leaves the index behind, and a resume must not count it as done).
- Logical type `words`: `tsvector` on Postgres; on Oracle the CLOB that a `Text` index covers. Both snapshots are then equal.
- The Oracle reader leaves out objects the catalog marks secondary (`SECONDARY = 'Y'`): the index's own `DR$` tables and indexes.
- Applier, Oracle only. In `prepare`, before `createOwn`: `CTXAPP` missing from `SESSION_ROLES` stops it with a message that names the role and the grant. In `apply`, beside `grants` and under the lease, before the first file: it creates `agentmesh_words` (`BASIC_WORDLIST`) if `CTX_USER_PREFERENCES` lacks it and sets `WILDCARD_MAXTERMS` to 0.

- [ ] **Step 1: Write the failing tests.**
  - Schema parser: `text` accepted on an index header only, not with `unique`.
  - `TestCatalog_TextIndex`: `Has` is false for a text header when the index is a plain one (Postgres) and when its build failed (Oracle). The product index and equal snapshots are covered by `TestCatalog_Descriptors` and `CompareCatalogs`.
  - Applier, Oracle: an owner without `CTXAPP` is refused by name before any table exists; a run on a leftover preference with the default limit sets it to 0, and the built index holds 0 (`CTX_USER_INDEX_VALUES`); a second run changes nothing; a run stopped after the text index and before its record resumes.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS="./internal/store ./internal/store/schema ./internal/store/applier ./internal/store/ora ./internal/store/pg"`. Expected: FAIL.
- [ ] **Step 3: Implement.** The deployment guide gives the grant as one statement, run once by the database administrator before `admin schema apply`.
- [ ] **Step 4: Run** the tests of step 2 on both engines. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: a text index in the schema (#260)`.

---

### Task 3: Every item's words

**Files:**
- Create: `internal/store/messages/search.go`
- Modify: both `0001_foundation.sql`: `search_id` on `messages`, `tasks`, `memories`
- Modify: `internal/store/dialect/dialect.go`, `internal/store/{ora,pg}/dialect.go`; `internal/store/messages/store.go` (`Append`); `internal/store/tasks/{write,delete}.go`; `internal/store/memories/write.go`; `internal/store/fixture/fixture.go`; tests that insert or delete these rows directly
- Test: `internal/store/messages/search_store_test.go`, and the store tests of tasks and memories

**Interfaces:**
- Schema: `tasks.search_id` and `memories.search_id` NOT NULL; `messages.search_id` is NULL unless the message is `chat` and not redacted (`msg_search_ck`). Each has a unique constraint and a deferred foreign key to `search_items`. Oracle reports a violated deferred key at commit as ORA-02091: `ora/classify.go` classes it as `Constraint`, not as a commit of unknown outcome.
- Produces:

```go
// Dialect
WordsParam(t words.Text, b *Binder) string              // the value of a words column
WordsMatch(b *Binder, column string, q words.Query) string // a condition
WordsScore(b *Binder, column string, q words.Query) string // an expression, valid beside WordsMatch

// messages.Store
func (s *Store) InsertWords(ctx context.Context, tx *sql.Tx, subject, content string) (int64, error)
func (s *Store) UpdateWords(ctx context.Context, tx *sql.Tx, id int64, subject, content string) error
```

  - Postgres: `$n::text::tsvector`, `column @@ $n::text::tsquery`, `ts_rank(column, $n::text::tsquery)`. Oracle: the CLOB, `CONTAINS(column, :n, 1) > 0`, `SCORE(1)`.
  - The row is inserted before the counter in `Append`, a task or comment create, and a memory create. It is updated only when the subject, description or content changes. Deletes remove it in the item's transaction, before the heads go.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_search_01_Rows`: a chat message, task, comment and memory each have a row whose words match (`WordsMatch`, polled on Oracle). After an edit of the text the new word matches and the old does not. After a claim, a release, a reclaim, a deferral, a reference change, a metadata edit and a tags edit, the row's `words` were not written again (an owner's direct change to the row is still there).
  - `TestRule_search_36`: after each kind of delete, a task with comments included, no row of `search_items` is left; a refused or rolled-back write leaves none.
  - `TestRule_search_16_Engines`: `internal/words/testdata/matches.json` run through the engine: it matches exactly the texts the file says. One bound text of 64 KB of three-byte characters is stored and found.
  - `TestRule_search_13_Score`: a hit's score is the same before and after 50 other rows with the same word.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS="./internal/store ./internal/store/messages ./internal/store/tasks ./internal/store/memories"`. Expected: FAIL.
- [ ] **Step 3: Implement.** `Dialect.Text` documents a bound of 65536 bytes, and prepared words are longer: the bind carries them, so correct the comment.
- [ ] **Step 4: Run** the tests of step 2 and `./internal/store/delivery ./internal/store/channels` on both engines. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: every searchable item stores its words (#260)`.

---

### Task 4: The search store

**Trust boundary:** the commit gets a `security-reviewer` review.

**Files:**
- Create: `internal/store/search/search.go`, `internal/store/search/query.go`
- Modify: `internal/store/channels/list.go` (the visibility condition becomes a function), `Makefile` (`STORE_DIRS_chat`)
- Test: `internal/store/search/search_store_test.go`

**Interfaces, produced:**

```go
// channels
// LiveView is the inline view of live channels, to be named v.
func LiveView(b *dialect.Binder) string
// Condition selects from v the channels p sees or, with read, those on which p
// itself holds read (no administrator shortcut).
func Condition(b *dialect.Binder, p access.Principal, s access.Settings, read bool) string

// search
type Params struct {
	Caller          access.Principal
	Settings        access.Settings
	Query           *words.Query // nil: tags only
	Kinds           []string     // empty: all
	Channels        []int64
	Tags            []string // patterns, lowercase
	Sender          *int64
	Since, Until    *time.Time
	Comments        bool
	Deferred        bool
	Newest          bool
	Before          int64 // newest only: the last seq of the page before; 0: the first
	Limit           int
}
type Hit struct {
	Message messages.Message // the current revision's
	Score   float64
}
func NewStore(db *store.DB, ch *channels.Store, m *messages.Store) *Store
func (s *Store) Search(ctx context.Context, q dialect.Queryer, p Params) (hits []Hit, next int64, err error)
// next is the last seq of the statement's page when more remain, else 0: it holds
// even when every hit of the page was dropped.
```

  - `Condition` without `read` gives `List` the statement it has today. With `read`: the scope gate; the `read` bit of an entry for the caller, `everyone`, `humans` for a human, `admins` for an administrator (`MOD(permissions, 2 * bit) >= bit`, on both engines); an inbox only for its owner, and only when inboxes are enabled.
  - The statement: one SELECT per kind, joined with UNION ALL, giving the seq, the channel and the score of live items; outside it the live channel view, `Condition`, the filters, the order and `Limit + 1`. A kind that a filter rules out (tags: only memories) has no branch; with no branch left the answer is empty.
  - Deferral: a task or comment is left out when it or one of the 8 tasks above it is deferred now, by left joins on the parent's primary key.
  - `Search` then loads each channel on the page (`Channels.Load`), keeps those `access.MayRead` allows, and reads the messages with `BySeqs`, which drops what is gone. The order of the statement is kept. Hook: `search.before_read`.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_search_20_Condition`: for every combination in a fixture of callers (unscoped and scoped agent, human, administrator, each with and without entries), channel kinds, scopes, ACL entries (none, `read`, `write` only, `admins`, `humans`, `everyone`) and `inboxes` on and off: `Condition` with `read` equals `access.MayRead`, and without it, equals what `List` returned before.
  - `TestRule_search_20`, `_21`: no hit after a revoked entry, from a deleted channel, or for a deleted item, whose `search_items` row the owner puts back.
  - `TestRule_search_20_OtherTeam`: the same words written in a second team's channel change no hit, score or order.
  - `TestRule_search_12`, `_17`, `_18`: tags, exact and prefix, all required; relevance and newest order with ties by seq; `Before` pages newest without a repeat while items are added.
  - `TestRule_search_10_Filters`: kinds, channels (an unreadable one adds nothing), sender, since, until, each alone.
  - `TestRule_task_42_Search`, `TestRule_task_52_Search`: comments and deferred tasks, a comment on a task 8 deep whose top task is deferred, and a deferral that has passed.
  - `TestSearch_RacesDelete`: held at `search.before_read` while a hit's item is deleted: it is left out.
- [ ] **Step 2: Run them.** `make store-test STORE_PKGS="./internal/store/search ./internal/store/channels"`. Expected: compile failure.
- [ ] **Step 3: Implement.** Move the condition first and run the channel tests before writing the search.
- [ ] **Step 4: Run** the tests of step 2 on both engines. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: search store (#260)`.

---

### Task 5: The search operation

**Trust boundary:** the commit gets a `security-reviewer` review.

**Files:**
- Create: `internal/handlers/search/handlers.go`, `internal/wire/search.go`
- Modify: `internal/handlers/server.go`, `internal/wire/wire.go`, `internal/opmeta/opmeta.go` (`InFlightLimited`), the guard and count tests that list built operations, `internal/apitest/cross` (one unbuilt operation fewer), `api/cats-operations.txt`, `api/cats-refdata.yml`, `scripts/cats-gate.sh`
- Test: `internal/apitest/search/main_test.go`, `search_api_test.go`

**Behavior:** `text` mode only: `semantic` or `hybrid` with a query is 501. `validation` on the member at fault: neither query nor tag, and `words.ErrQuery`, on `query` with one fixed reason; `order` `relevance` without a query on `order`; a cursor with `relevance` on `cursor`; a time that does not parse as today. Tag patterns are lowercased. The newest cursor is the existing form with the last seq as its id. `incorrect` is false on a memory hit and absent on others; `task` or `memory` only on their kind; `semantic_pending` absent.

- [ ] **Step 1: Write the failing tests.**
  - `TestRule_search_10`, `_11`, `_13`, `_14`, `_17`, `_18`: one request each for the defaults, every refusal above with its member, the fields of a hit of each kind, a phrase, a prefix, both orders, and a second page of `newest`.
  - `TestRule_search_20_API`: two teams write the same words; each agent finds its own only; a `channels` filter with the other team's id gives an empty page, as an unknown id does.
  - `TestRule_api_30_Search`: a third concurrent search of one identity is refused as other limited reads are.
  - `TestSearch_QueryNotLogged`: after a refused, an empty and a failing search, the log holds none of the query's words.
  - `TestUseCase_FindMemory`: an agent writes a memory; another agent of the team finds it by a word in another form (`deploying` for `deploy`) and by tag, and reads it.
- [ ] **Step 2: Run them.** `make api-test API_PKGS=./internal/apitest/search`. Expected: FAIL with 501.
- [ ] **Step 3: Implement** the handler, the wiring, then the listed tests and CATS files.
- [ ] **Step 4: Run** the tests of step 2 on both engines (`make api-test-oracle API_PKGS=...`), `make unit`, and the `cross` API tests. Expected: PASS.
- [ ] **Step 5: Done gate, then commit** `feat: text search over chat, memories and tasks (#260)`.

---

## After the last task

One `branch-reviewer`, one `graybeard`, one `security-reviewer` and one `oracle-db-admin` review of the step's final diff, then `make release-check`. The step merges into `main` before step 3 (serving, feedback and pruning) is planned.
