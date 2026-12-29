# Search

Full-text and semantic search over what a caller may read. The contract
defines what a search takes and returns and what it may never reveal; how
each engine computes it (Postgres `tsvector` and pgvector, Oracle Text and
`VECTOR`) is the builder's.

## What is searchable

**search-01** The searchable items are: `chat` messages (on `chat` and `inbox` channels), the current revision of every memory, and the current revision of every task, comments included. `notice` and `acl_change` messages, and older revisions of tasks and memories, are not searchable.

**search-02** An item's searchable text is: for a chat message, its subject and content; for a memory, its subject and content; for a task, its subject and description. Tags are matched by the tag filter (search-12), not as text.

## The operation

**search-10** `search` takes: `query` (a line, at most 1024 bytes and at most 32 words; one of many long words outside ASCII can be refused with `validation` below both limits, because its form for Oracle is limited to 4000 bytes), `mode` (`text`, `semantic` or `hybrid`; default `text`), and filters: `kinds` (any of `chat`, `memory`, `task`), `channels` (a list of at most 100 channel ids), `tags` (patterns, all of which must match), `sender` (an identity id), `since` and `until` (times), `include_comments` and `include_deferred` (tasks; default false, task-42 and task-52), `order` (search-17), and a page size (1 to 50, default 20) with an opaque cursor.

**search-11** A search needs a non-empty `query` or at least one tag. A search with tags and no query returns matches newest first, whatever the mode. A search with neither is refused with `validation`. An unknown kind or mode is refused with `validation` naming it.

**search-12** A `tags` filter matches only items whose tags include a match for every pattern (a tag, or a prefix ending in `*`). Any-of is done with separate searches.

**search-13** Each hit carries the item's kind, channel, `seq`, task or memory id where it applies, sender and time, a `score`, a `snippet` (at most 300 bytes of the item's text, around the match in `text` mode, from the start otherwise), and `incorrect: true` for a flagged memory. For a human a memory's hit also carries `pruned` (memory-41). Scores are comparable only within one response, and a hit's score depends on that hit alone, never on other items.

**search-14** Text queries: the words of `query` must all appear; a phrase in double quotes must appear as a phrase; a word ending in `*` matches as a prefix (at least 3 characters before the `*`). No other operator exists; other punctuation is treated as a word separator. Words are prepared as search-16 says, and stemming applies to bare words only. A prefix is never refused for the number of words it matches, and its matches are never silently cut.

**search-15** `semantic` mode ranks items by the cosine similarity of their embedding to the query's embedding; the ranking may be approximate. `hybrid` combines the `text` and `semantic` rankings by reciprocal rank fusion (k = 60). Within each mode, flagged memories come after unflagged ones before the page is cut (memory-33).

**search-16** The server defines word analysis once and applies it the same way to stored text and to queries, on both engines: text is normalized to NFC; letters are lowercased by Unicode simple case mapping; a *word* is a maximal run of Unicode letters, digits and combining marks, and any other character separates words; there are no stop words; a word longer than 64 bytes is not indexed and matches nothing; a fixed English stemmer is applied to bare words only, never to prefixes or to the words of a phrase. Accents and other diacritics are significant (`resume` does not match `résumé`). The engines match only these prepared tokens. Tag patterns are lowercase by definition (glossary "Tag"), and a tag filter given in uppercase is lowercased before matching; the `channels` and `sender` filters are ids, not names, so no case rule applies to them. Semantic mode sends the query to the provider as written.

**search-17** Results come in one total order, chosen by `order`:
- `relevance` (the default when there is a query): by `score`, highest first;
- `newest` (the default, and the only order, when there is no query): by time, newest first.

Within either, flagged memories come after unflagged ones (search-15), and ties are broken by time, newest first, then by `seq`, highest first, so no two hits are ever tied. `order` without a query other than `newest` is refused with `validation`.

**search-18** A cursor continues the order of the page that returned it. In `newest` order a later page never repeats a hit and never returns one that ranks above the previous page's last hit, with one exception: a memory flagged between two pages moves behind the unflagged hits (memory-33) and may appear again. In `relevance` order, in every mode, a search returns one page of at most 50 hits and no cursor, and a request that carries one is refused with `validation`. Items written or changed after the first page may or may not appear on later pages; items deleted or made unreadable since never do (search-20).

## What search may never reveal

**search-20** Every hit, and every snippet, score and count a search returns, comes from an item the caller may `read` at the moment of the search: channel visibility and scope (access-01), inbox ownership (channel-07), the `inboxes` switch (channel-06), and, for an agent, never a pruned memory (memory-41) nor a deferred task unless asked (task-52).

**search-21** A deleted, redacted or retention-removed item never appears in any mode, even when its index entry or embedding has not been removed yet: results are checked against the live items when the search runs. This includes items of a channel that was deleted and not yet purged (channel-12).

**search-22** A search counts as a serve of each memory in its hits when the caller is an agent (memory-30).

## Embeddings

**search-30** Embeddings are produced only when an embedding provider is configured: an endpoint (an OpenAI-compatible embeddings API, directly or through a proxy), a model name, an API key given as the path of a file that holds it, and parameters (for example `dimensions`). Without one, `semantic` and `hybrid` searches are refused with `unavailable` (not retryable), and `text` works.

**search-31** Every searchable item (search-01) is embedded from its searchable text (search-02), on every channel kind and in every scope. The provider therefore receives that text; operators choose a provider accordingly.

**search-32** Embedding happens after the write commits, outside the write's transaction: a slow or failing provider never delays or fails a write. A new revision of a task or memory is embedded afresh; until it is, the item has no semantic match.

**search-33** A `semantic` or `hybrid` response reports `semantic_pending`: how many searchable items exist that have no embedding yet, so a caller knows the semantic half may be incomplete. It is the global count, the figure health gives any identity (health-02), and is never filtered by what the caller may read.

**search-34** When the provider rejects one item (HTTP 400, 413 or 422 for that item alone), the server records it as rejected and stops retrying it until it changes or the model changes; the other items are embedded. Any other failure (authentication, rate limit, server error, network) is retried on the next pass and marks nothing. The latest pass's outcome and the rejected count are reported by health (`operations.md`).

**search-35** The model and its dimensions are fixed per deployment. Changing either discards every stored embedding and re-embeds everything; until done, `semantic_pending` reports the remainder.

**search-36** Embeddings and the full-text index are derived data (glossary "Derived data"): rebuildable from the items, never returned as such, and deleted with their item.

**search-37** A committed item, new or edited, is found by `text` search from the moment the write returns to its caller, and an edited item no longer by its old words. Embedding stays asynchronous (search-32).

## Decisions

### Search modes, kinds and tags from agentbus
- Sources: agentbus ADR 0030 (Eric, 2026-11-27: every kind by default; `kinds` narrows), ADR 0031 (tag filters match all; tags-only search newest first), ADR 0032 (embed every kind, current task revision as subject plus description), the 2026-11-27 search spec (`both` mode with reciprocal rank fusion).
- Choice: adopted, search-10 to search-15 and search-31; `both` is named `hybrid`.
- Call: Eric (agentbus decisions, carried over); proposal (the name `hybrid`)

### A query language both engines support
- Sources: agentbus uses SQLite FTS5 syntax; archive Postgres uses `tsvector` with phrase support (`internal/store/postgres/text.go`); Oracle Text has its own `CONTAINS` grammar.
- Options: pass each engine's syntax through; define a small common language.
- Choice: search-14: all words, quoted phrases, `*` prefixes, nothing else; the query is at most 1024 bytes and 32 words. (The 5000-word limit on a prefix was dropped on 2026-12-26, below.)
- Reason: the same query must return comparable results on Postgres and ADB; the server translates the common language into each engine's.
- Call: proposal

### Live check over derived data
- Sources: plan Review Focus 5 (no leak through derived data); agentbus anti-goal (a DM the caller is not part of must never appear).
- Choice: search-20 and search-21: access and existence are checked against live items at search time, not trusted to the index.
- Reason: index removal can lag; the check cannot.
- Call: proposal

### Embedding failures are visible and isolated
- Sources: agentbus ADR 0018 (each pass records its outcome; a rejected item is retried alone and recorded; other failures retry).
- Choice: adopted, search-34.
- Call: Eric (agentbus decision, carried over)

### Hosted provider, configured per deployment
- Sources: design (Eric, 2026-12-05: a hosted embeddings API behind a small LLM client interface; endpoint, model, API key, parameters; OpenAI, possibly through a proxy).
- Choice: search-30 to search-35; the key is a file path, as with every secret in this contract (identity-64).
- Call: Eric (provider); proposal (key by path, `unavailable` without a provider)

### Deleted items stay out of results
- Sources: Review Focus 5; agentbus embeddings cascade with their message.
- Choice: search-21 and search-36.
- Call: proposal

### Word analysis, case and diacritics
- Sources: Eric (2026-12-06) asked how case is handled; Oracle review (the engines disagree on tokenizing, stop words, stemming scope, case mapping and normalization, so one conformance suite could not pass on both).
- Choice: search-16 defines analysis once (NFC, simple lowercase, words as runs of letters, digits and combining marks, no stop words, a fixed English stemmer on bare words only, accents significant), applied by the server to text and queries; the engines match prepared tokens only.
- Call: proposal

### Bounded relevance result sets and text freshness
- Sources: Oracle review (a keyset cursor over relevance scores cannot be stable when index statistics change between pages; Oracle Text indexes are not transactional).
- Choice: search-18 promises no repeats over a result set of at most 1000 hits fixed at the first page for `relevance`, and the no-higher-rank rule for `newest` only; search-37 bounds when a committed item becomes text-searchable at 2 seconds; search-15 names cosine similarity.
- Call: proposal

### Result ordering and stable pages
- Sources: Eric (2026-12-06) asked about result ordering; agentbus ADR 0031 (tags-only search newest first).
- Choice: search-17 and search-18: relevance by default with a query, `newest` on request or with tags only, a total order through time and `seq` tie-breaks, and cursors that never repeat or go backward.
- Reason: agents page through results; a tie without a tie-break can repeat or skip hits between pages, and "the newest messages about X" is a common agent question.
- Call: proposal

### Search counts and prefixes are global
- Sources: security review of the contract (2026-12-06): `semantic_pending` and `prefix_too_broad` are computed over items the caller may not read.
- Options: filter both by the caller's access; compute both globally and say so.
- Choice: search-33: `semantic_pending` is the global number of items not yet embedded, the same figure health-02 gives every identity, with no per-caller filtering. Search filters are channel and sender ids, not names (search-10, search-16). (`prefix_too_broad` was dropped on 2026-12-26, below.)
- Reason: filtering would need the caller's reads at index level, and the figures reveal a count or a prefix property, not an item.
- Call: proposal

### Text search on native indexes
- Sources: measurements on the test ADB and the reviews of the memory slice design (2026-12-26, `docs/superpowers/specs/2026-12-26-memory-slice-design.md`).
- Choice: search-37: 5 seconds instead of 2, because Oracle updates its index in the background; doing it during the commit would delay every other write. search-18: `relevance` returns one page of at most 50 hits, because scores move as the index changes and a fixed result set would have to be stored for each search. search-14: no refusal of broad prefixes, and search-13: a score never depends on items other than the hit, because either would tell one team which words another team's items hold.
- Accepted risk: how long a search takes still depends on unreadable matches.
- Call: Eric (2026-12-26)

### A flagged memory can repeat between two pages
- Sources: the reviews of the memory slice (#260): search-18 promised no repeats in `newest` order, but memory-33 ranks a flagged memory last, so a flag set between two pages moves a hit already returned.
- Choice: search-18 names the exception.
- Call: Eric, 2026-12-28

### Oracle finds an item at the commit
- Sources: on 2026-12-28 Oracle's automatic index maintenance took up nothing for about 20 minutes on the test ADB, in two schemas, and a forced sync did not return within a minute. [Oracle's documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/refrn/background-processes.html) says that maintenance runs in processes shared by every text index of the instance.
- Options: keep `MAINTENANCE AUTO`; a transactional index, whose queries also read the rows not yet taken up, synced once a minute.
- Choice: the transactional index, so search-37 holds from the moment the write returns, on both engines. A late sync slows searches and hides nothing. It replaces the 5 seconds of 2026-12-26.
- Accepted cost: a search reads the waiting text (measured: 0.1 s with none, 0.4 s with 200 items of 1 KB, 2.2 s with 70 items of 60 KB more).
- Rule for the query: every term is scored by `DEFINESCORE(..., OCCURRENCE)`. Measured: in a query with a prefix, Oracle otherwise scores a waiting row by the share of all rows that hold its words, which would tell an agent whether another team uses a word it guessed (search-20).
- Call: Eric, 2026-12-29
- Also accepted (Eric, 2026-12-29): the waiting text is every team's, so one team's writes slow the others' searches for up to a minute, or for as long as the sync job is stopped, and a search's time hints at how much the server wrote lately.
