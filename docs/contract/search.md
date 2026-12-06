# Search

Full-text and semantic search over what a caller may read. The contract
defines what a search takes and returns and what it may never reveal; how
each engine computes it (Postgres `tsvector` and pgvector, Oracle Text and
`VECTOR`) is the builder's.

## What is searchable

**search-01** The searchable items are: `chat` messages (on `chat` and `inbox` channels), the current revision of every memory, and the current revision of every task, comments included. `notice` and `acl_change` messages, and older revisions of tasks and memories, are not searchable.

**search-02** An item's searchable text is: for a chat message, its subject and content; for a memory, its subject and content; for a task, its subject and description. Tags are matched by the tag filter (search-12), not as text.

## The operation

**search-10** `search` takes: `query` (a line, at most 1024 characters), `mode` (`text`, `semantic` or `hybrid`; default `text`), and filters: `kinds` (any of `chat`, `memory`, `task`), `channels` (a list), `tags` (patterns, all of which must match), `sender`, `since` and `until` (times), `include_comments` and `include_deferred` (tasks; default false, task-42 and task-52), `order` (search-17), and a page size (1 to 50, default 20) with an opaque cursor.

**search-11** A search needs a non-empty `query` or at least one tag. A search with tags and no query returns matches newest first, whatever the mode. A search with neither is refused with `validation`. An unknown kind or mode is refused with `validation` naming it.

**search-12** A `tags` filter matches only items whose tags include a match for every pattern (a tag, or a prefix ending in `*`). Any-of is done with separate searches.

**search-13** Each hit carries the item's kind, channel, `seq`, task or memory id where it applies, sender and time, a `score`, a `snippet` (at most 300 bytes of the item's text, around the match in `text` mode, from the start otherwise), and `incorrect: true` for a flagged memory. Scores are comparable only within one response.

**search-14** Text queries: the words of `query` must all appear (stemmed by the engine's language rules for English); a phrase in double quotes must appear as a phrase; a word ending in `*` matches as a prefix (at least 3 characters before the `*`). No other operator exists; other punctuation is treated as a word separator.

**search-15** `semantic` mode ranks items by the similarity of their embedding to the query's embedding. `hybrid` combines the `text` and `semantic` rankings by reciprocal rank fusion (k = 60). Within each mode, flagged memories come after unflagged ones before the page is cut (memory-33).

**search-16** Text matching ignores case: words, phrases and prefixes match regardless of upper or lower case (Unicode case folding), on both engines. Accents and other diacritics are significant (`resume` does not match `résumé`). Tag patterns, channel names and sender names are lowercase by definition (glossary "Tag", glossary-03), and a filter given in uppercase is lowercased before matching. Semantic mode sends the query to the provider as written.

**search-17** Results come in one total order, chosen by `order`:
- `relevance` (the default when there is a query): by `score`, highest first;
- `newest` (the default, and the only order, when there is no query): by time, newest first.

Within either, flagged memories come after unflagged ones (search-15), and ties are broken by time, newest first, then by `seq`, highest first, so no two hits are ever tied. `order` without a query other than `newest` is refused with `validation`.

**search-18** A cursor continues the order of the page that returned it: a later page never repeats a hit and never returns one that ranks above the previous page's last hit. Items written or changed after the first page may or may not appear on later pages; items deleted or made unreadable since never do (search-20).

## What search may never reveal

**search-20** Every hit, and every snippet, score and count a search returns, comes from an item the caller may `read` at the moment of the search: channel visibility and scope (access-01), inbox ownership (channel-05), the `inboxes` switch (channel-06), and, for an agent, never a pruned memory (memory-41) nor a deferred task unless asked (task-52).

**search-21** A deleted, redacted or retention-removed item never appears in any mode, even when its index entry or embedding has not been removed yet: results are checked against the live items when the search runs.

**search-22** A search counts as a serve of each memory in its hits when the caller is an agent (memory-30).

## Embeddings

**search-30** Embeddings are produced only when an embedding provider is configured: an endpoint (an OpenAI-compatible embeddings API, directly or through a proxy), a model name, an API key given as the path of a file that holds it, and parameters (for example `dimensions`). Without one, `semantic` and `hybrid` searches are refused with `unavailable` (not retryable), and `text` works.

**search-31** Every searchable item (search-01) is embedded from its searchable text (search-02), on every channel kind and in every scope. The provider therefore receives that text; operators choose a provider accordingly.

**search-32** Embedding happens after the write commits, outside the write's transaction: a slow or failing provider never delays or fails a write. A new revision of a task or memory is embedded afresh; until it is, the item has no semantic match.

**search-33** A `semantic` or `hybrid` response reports `semantic_pending`: how many searchable items exist that have no embedding yet, so a caller knows the semantic half may be incomplete.

**search-34** When the provider rejects one item (HTTP 400, 413 or 422 for that item alone), the server records it as rejected and stops retrying it until it changes or the model changes; the other items are embedded. Any other failure (authentication, rate limit, server error, network) is retried on the next pass and marks nothing. The latest pass's outcome and the rejected count are reported by health (`operations.md`).

**search-35** The model and its dimensions are fixed per deployment. Changing either discards every stored embedding and re-embeds everything; until done, `semantic_pending` reports the remainder.

**search-36** Embeddings and the full-text index are derived data (glossary "Derived data"): rebuildable from the items, never returned as such, and deleted with their item.

## Decisions

### Search modes, kinds and tags from agentbus
- Sources: agentbus ADR 0030 (Eric, 2026-11-27: every kind by default; `kinds` narrows), ADR 0031 (tag filters match all; tags-only search newest first), ADR 0032 (embed every kind, current task revision as subject plus description), the 2026-11-27 search spec (`both` mode with reciprocal rank fusion).
- Choice: adopted, search-10 to search-15 and search-31; `both` is named `hybrid`.
- Call: Eric (agentbus decisions, carried over); proposal (the name `hybrid`)

### A query language both engines support
- Sources: agentbus uses SQLite FTS5 syntax; archive Postgres uses `tsvector` with phrase support (`internal/store/postgres/text.go`); Oracle Text has its own `CONTAINS` grammar.
- Options: pass each engine's syntax through; define a small common language.
- Choice: search-14: all words, quoted phrases, `*` prefixes, nothing else.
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

### Case and diacritics
- Sources: Eric (2026-12-06) asked how case is handled; Postgres `english` text search and Oracle Text both fold case by default and both keep diacritics unless configured otherwise.
- Choice: search-16: case-insensitive, diacritic-sensitive, identically on both engines.
- Call: proposal

### Result ordering and stable pages
- Sources: Eric (2026-12-06) asked about result ordering; agentbus ADR 0031 (tags-only search newest first).
- Choice: search-17 and search-18: relevance by default with a query, `newest` on request or with tags only, a total order through time and `seq` tie-breaks, and cursors that never repeat or go backward.
- Reason: agents page through results; a tie without a tie-break can repeat or skip hits between pages, and "the newest messages about X" is a common agent question.
- Call: proposal
