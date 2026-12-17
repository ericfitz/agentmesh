# Registration access token overlap after a client update: design

Status: frozen by Eric's decisions of 2026-12-16 (ADR 0005 Decisions
41 to 47). Design for issue #123. Not yet planned or built. Text marked
"Eric" is a human decision. The contract text under "Contract edits" is
proposed wording for the contract task and changes nothing Eric decided.
Everything else follows from the decisions and the code.

Revised 2026-12-16 after the security review and the `oracle-db-admin`
review of this document. One human decision changed: Eric lowered the
setting's ceiling from 60 minutes to 15 once the security review had
named the fuller risk. The accepted risks are restated, and the two
reviews' notes are folded in: an index, the writers' lock rule, the
source of the audit attribute, the audit marker and the log line of an
unknown commit, replicas with different settings, and tests that run the
races on Oracle.

Source references are to commit `61a243c` (Task A.8, branch
`agentmesh-agy/a8-rotate`, on `part-2` at `16049f9`), which this work
builds on once it has merged.

## The problem

`updateClient` (RFC 7592, identity-25) is how an agent rotates its
credential. One transaction revokes the old secret or keys, revokes the
old registration access token, deletes every server token of the agent,
and stores a new credential and a new registration access token
(`RotateCredential`, `internal/store/identities/rotate.go`). The new
secret and the new token exist in clear only in the 200 response; the
database holds their hashes.

When that response does not reach the client, the client holds nothing
that works:

| | `client_secret_basic` | `private_key_jwt` |
|---|---|---|
| Old secret or keys | revoked | revoked |
| New secret or keys | lost (only in the response) | held (the client made the key pair) |
| Old registration access token | revoked | revoked |
| New registration access token | lost | lost |
| Result | locked out | works, but can never rotate again |

Either way the only recovery is an administrator's `reset_credential`
(identity-52).

The response is lost in two ways, and the design covers both:

- The commit's outcome is unknown. `store.DB.InTx` never retries a
  failed commit: it returns `store.ErrCommitUnknown`
  (`internal/store/store.go:153`, `:385`), the handler answers an error,
  and the commit may have landed.
- The commit succeeds and the client never reads the answer (a reset
  connection, a proxy timeout, a client that stops).

## The ruling, and how it was narrowed

Eric ruled on 2026-12-16 that rotation becomes two-phase: the old
credential stays valid until the new one is confirmed or a grace period
ends. The design brief then found that the one thing a client needs
after a lost response is the old **registration access token**: with it
the client repeats the update and receives a fresh secret and a fresh
token. Keeping the old secret or keys valid as well would only buy
token-endpoint availability between the failure and the repeat, at the
price of a stolen secret that outlives the rotation meant to kill it.

The six decisions (Eric, 2026-12-16):

1. **Only the registration access token overlaps.** The old secret or
   keys and every server token are revoked at the update's commit, as
   today. This narrows the earlier ruling.
2. **The old token stops working** at its deadline, or sooner: when the
   new token authorizes an update, at an administrator's reset, at
   retirement, and at the first server-token request made with the new
   secret, which proves the response arrived. A key client has no such
   proof, so the deadline and the other events apply to it.
3. **The window is a setting:** default 10 minutes, 0 to 15, 0 turns the
   overlap off. The ceiling was 60 when first decided. Eric lowered it
   to 15 the same day, after the security review of this document named
   the fuller risk: the window only has to cover a client repeating a
   lost update, and a captured update request is a takeover credential
   for the length of the window.
4. **A repeat restarts the window:** the token that authorized the
   latest update that landed gets the full window from that update.
5. **Timing:** part 2 of the first slice, as a new task after Task A.8
   merges as it is.
6. **The other once-only secrets** (first registration, `createIdentity`,
   `resetCredential`, `createEnrollmentToken`) get no mechanism, and one
   contract sentence.

Decision 2 departs from the brief's recommendation: it adds a write to
the token request, which the brief's candidate avoided. Decision 5
departs too: the brief folded the change into Task A.8.

## Approaches considered

The brief compared three mechanisms and one alternative:

- **Full overlap for a grace period** (secret or keys, and the token).
  The token endpoint would have to check two credentials on every
  request and still do equal work on every failure; a stolen secret
  would live on after its rotation. Not chosen (decision 1).
- **Full overlap until the new credential is first used.** Unsound for
  `private_key_jwt` on its own, and the largest schema change. Not
  chosen; its one sound part, "first use of the new secret ends the
  overlap", is decision 2.
- **Overlap of the registration access token only.** Chosen.
- **A replayable response** (an `Idempotency-Key` on `updateClient`).
  Rejected: api-50 refuses the header wherever a response carries a
  secret, because a replay would keep the secret in the receipt, and
  identity-20 stores a secret only as a hash.

## The mechanism

One nullable time on a registration access token row says until when a
superseded token is still accepted for client update. Call that span
the token's **window**. Nothing else changes shape: an agent still has
at most one valid credential, and the token endpoint still checks one.

At most two registration access tokens of an agent are valid at once:
the **current** one (the latest issued), and the one that authorized the
agent's latest update, while its window is open.

### Schema

A new file pair, `0003_reg_token_grace.sql`, two statements per engine:
the column and one index. The applier refuses an edited applied file, so
the change cannot go into `0002`
(`internal/store/applier/applier.go:95-96`; the part 2 plan's Global
Constraints say a schema change after Foundation 1 is a new `0003` pair
requested from `agentmesh`). If another `0003` pair merges first, this
one takes the next free number.

Postgres (`internal/store/schema/postgres/0003_reg_token_grace.sql`):

```sql
-- +stmt column reg_tokens.grace_until time
ALTER TABLE reg_tokens ADD COLUMN grace_until timestamptz(3)

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)
```

Oracle (`internal/store/schema/oracle/0003_reg_token_grace.sql`):

```sql
-- +stmt column reg_tokens.grace_until time
ALTER TABLE reg_tokens ADD (grace_until TIMESTAMP(3))

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)
```

The column's header kind and its two forms are those of
`counters.last_created_at` in `0002_part2.sql`. The types are those of
the table's other times (`created_at`, `revoked_at`). The index
statement is the same text on both engines, and its header is the plain
column list the applier's index kind takes
(`internal/store/schema/schema.go:276`; the catalog check compares name,
uniqueness and columns, `internal/store/dialect/catalog.go:155-160`).

**Why the index** (`oracle-db-admin` review, note 1). The statement that
ends windows selects an agent's rows where `grace_until IS NOT NULL`,
and it runs in every token request of a secret client. Through
`regt_identity_id_ix` alone it would visit every row the agent ever had,
one per rotation and per registration with a reset token, and those rows
are never purged, so the cost of a token request would grow with the
agent's history. With `(identity_id, grace_until)` the condition is
answered from the index: when no window is open, which is nearly always,
no table row is visited. Both engines keep an index entry for a row
whose `grace_until` is NULL, because `identity_id` is never NULL. The
cost is one index entry changed each time a window opens or ends.

**What happens to `regt_identity_id_ix`.** It stays. `regt_grace_ix`
makes it redundant (the same leading column, for the foreign key too),
but the applier has no header kind that drops an index (the eleven kinds
of `catalog.go:15-27`) and `0002` cannot be edited, so removing it is
not part of this slice and nothing here depends on it.

Why nothing else changes:

- **No CHECK changes.** A token in its window keeps the shape of a
  revoked row: `live_identity_id` NULL and `revoked_at` set. So
  `regt_live_ck` holds as written, and "current" stays exactly what it
  means today. A CHECK tying `grace_until` to the revoked shape would
  guard nothing: a current row is accepted with or without the column
  set.
- **No key changes.** `regt_live_identity_id_uq` still allows one
  current token per agent. `regt_token_hash_uq` still serves the lookup.
- **No schema guard on the number of windows.** "At most one row of an
  agent has `grace_until` set" is enforced by code and by tests only.
  The code: `RevokeCredentials` ends every window of the agent before
  step 5 of an update opens one, under the identity row lock. The tests:
  `TestRule_identity_72_RepeatRestarts`,
  `TestGraceStore_TwoUpdatesOneToken` and `TestGrace_TwoUpdatesOneToken`
  count the rows. The applier cannot express the guard on this column:
  it would be a unique index with a predicate or over an expression (one
  row per agent where `grace_until` is not NULL), and the applier's
  index header takes a plain column list, so it can neither write nor
  verify one. The only form it could express needs a second nullable
  column under a unique key, as `live_identity_id` is for the current
  token. That was not taken: two columns to keep in step, for a bound
  that one function already holds. The current token, by contrast,
  stays fenced by its key.
- **No default, no NOT NULL.** Existing rows have no window.
- **Nothing on `credentials` or `server_tokens`.** Decision 1.

A variant with no DDL (a `revoked_at` in the future as the deadline)
was considered and dropped: it would make `revoked_at` mean two things
and break `regt_live_ck`'s reading of a revoked row. The
`oracle-db-admin` review of the schema task may still rule on it.

`internal/store/schema/schema_test.go` names the embedded files and
asserts `Version()`; both move to three files and version 3. A server
refuses to start on a schema of another version
(`internal/store/startup.go:50`), so every development and test schema
is applied again when the pair merges; the schema task's PR says so.

**Rollout order** (`oracle-db-admin` review, note 9): apply `0003`, then
replace every replica. Once `0003` is applied, a replica of the earlier
build that restarts refuses to start (`startup.go:50`), and one still
running keeps serving but neither honors a window nor ends one at a
reset. So the earlier build runs beside the new one no longer than the
replacement takes. The schema task's PR states the order. Adding a
nullable column with no default is a catalog change on both engines, and
the index is built over a table of one row per rotation.

### Looking a registration access token up

`LookupRegToken` (`internal/store/identities/credentials.go:259-280`)
stays one statement by the token's hash. Its condition at `:270` gains
the window, compared with the database clock (`Dialect.Now()`), strictly,
as `tokens.Lookup` compares `expires_at`
(`internal/store/tokens/store.go:106`):

```sql
SELECT r.identity_id,
       CASE WHEN r.live_identity_id IS NOT NULL THEN 1 ELSE 0 END
  FROM reg_tokens r JOIN identities i ON i.id = r.identity_id
 WHERE r.token_hash = :1
   AND ((r.live_identity_id IS NOT NULL AND r.revoked_at IS NULL)
        OR r.grace_until > <Dialect.Now()>)
   AND i.kind = 'agent' AND i.retired_at IS NULL
```

A current token and one in its window are equally valid: the view
answers `Valid()` for both, and the access decision
(`access.ClientUpdateFacts`) does not change. The second column says
which of the two the row is. It is there for the audit attribute
("Client update" below), which uses only the value read under the
identity row lock; nothing decides access by it, and the exact
expression is the builder's. A token past its deadline, one whose window was ended,
an unknown one and a retired agent's all return the zero view, in one
statement of the same shape, so a refused update still tells the caller
nothing about which it was.

The lookup does not read the setting. A replica configured with 0
honors a window that a replica configured with 10 wrote. So "off" is a
property of the deployment and not of one replica; "The setting" below
says what that means for an operator.

### Client update

The handler is unchanged in shape (`internal/handlers/identity/client.go`):
the lookup outside the transaction (`:46`), the decision (`:63`), then
one transaction (`:139-150`) that locks the identity row
(`idrow.LockLive`) and calls `RotateCredential`.

`RotateCredential` gains the window as an argument and does, in order,
under the identity row lock:

1. Looks the presented token up again (`rotate.go:37`). Current or in
   its window passes; anything else is `ErrTokenInvalid`, answered 401
   `invalid_client`. This lookup also reports which of the two it was,
   for the audit attribute below.
2. Reads the one valid credential and refuses a changed method, as
   today.
3. `RevokeCredentials`, which revokes the valid credential and the
   current registration access token, deletes every server token of the
   agent, and now also ends every window of the agent (below).
4. Stores the new credential and issues the new current token, as
   today.
5. When the window argument is above zero, opens the presented token's
   window:

   ```sql
   UPDATE reg_tokens SET grace_until = <Dialect.NowPlusMillis(:1)>
    WHERE token_hash = :2 AND identity_id = :3
   ```

   Exactly one row must change; anything else is an internal error and
   the transaction rolls back.

Read against the three cases:

- **An update with the current token.** The old credential and token are
  revoked, the server tokens deleted, new ones issued. The presented
  token is now a revoked row with a window. Any earlier token's window
  ended in step 3 (decision 2: "when the new token authorizes an
  update").
- **A repeat with the token in its window.** Step 3 revokes the
  credential and the token that the lost response carried, which nobody
  received, and ends the presented token's window; step 4 issues new
  ones; step 5 opens the window again, in full, from this update
  (decision 4). The answer is an ordinary 200.
- **The first commit never landed.** The repeat is an ordinary update
  with the current token.

The client does not need to know which case it is in.

The deadline is an absolute time written from the database clock, as
`tokens.Insert` writes `expires_at`. Every replica reads the same row
and the same clock, so replicas with different settings agree on each
token, and changing the setting later does not move a window already
written.

**Decided by Eric, 2026-12-16 (ADR 0005 Decision 47).** The
`update_client` audit line (log-05) gains one attribute saying whether
the update was authorized by the current token or by one in its window,
so an operator reading the audit stream can tell a repeat from a
rotation, and sees a superseded token in use.

Where the value comes from is fixed (security review, note 2;
`oracle-db-admin` review, note 8): the lookup under the identity row
lock, step 1 above (`rotate.go:37`), and never the handler's lookup
before the lock (`client.go:46`). Of two updates racing with one token,
the second saw "current" before the lock and is "in its window" under
it. The value from before the lock would label as "current" exactly the
case the attribute exists to show. The lookup's statement gains one
column for it (whether the row is the current one) and stays one
statement of one shape for every outcome, so identity-21 still holds.
`RotateCredential` returns the fact with its result.

Which lines carry it: every line written after `RotateCredential`
returned without an error, which is outcome `ok` and the line of a
commit whose outcome is unknown ("An unknown commit outcome answers 503"
below). On every other line it is absent: the update was refused or
failed before `RotateCredential` finished, and the value from before the
lock is never written. The attribute's name and values are the
builder's.

### The token request that ends the window (decision 2)

**The statement.** One store function, here called `EndRegTokenGrace`,
holds it:

```sql
UPDATE reg_tokens SET grace_until = NULL
 WHERE identity_id = :1 AND grace_until IS NOT NULL
```

**Where.** In `IssueToken`'s existing transaction
(`internal/handlers/identity/token.go:112-129`), after the identity row
lock (`:113`) and after the credential check under that lock (`:120-123`,
which refuses with `invalid_client` unless the agent's one valid
credential is the one the request authenticated with), before
`Tokens.Insert` (`:127`). It runs when that credential's kind is
`client_secret_basic`, and never for `private_key_jwt`. It runs
whatever this replica's setting is, 0 included. No new transaction, no
read before it.

**Why it is proof.** A window is opened only by an update, and every
later replacement of the agent's credential (another update, a reset,
registration with a reset token) goes through `RevokeCredentials`, which
ends it. So while a window is open, the agent's valid secret is the one
the latest landed update generated, and it left the server only in that
update's 200 response. A request that authenticates with it therefore
comes from a holder of that response, which also carried the new
registration access token. A key client holds its new private key whether or not the
response arrived, so its assertion proves nothing about the token, and
for it the window ends only by the deadline and the other events.

**Lock order, and the rule for every writer.** The rule: a transaction
that inserts, updates or deletes a `reg_tokens` row first takes the
`identities` row lock of the agent the row belongs to, and touches
`reg_tokens` only after it. It binds the writers that exist and every
later one: Joint 2's `Retire`, and any purge of the table.

The reason is Oracle. The identity row lock is the one bounded wait
here: `idrow.LockLive` waits at most `store.LockWait`
(`internal/store/idrow/idrow.go:57-60`, `:112`), and its timeout is
classified `LockTimeout` (`internal/store/ora/classify.go:45`), which
answers 503. An `UPDATE` or `DELETE` that meets a row another
transaction has changed waits on Oracle with no limit. Behind the
identity lock the new statement never meets one. A writer that skipped
the lock could hang every token request of that agent. A purge that
cannot take the identity lock skips locked rows instead; it never waits
on one.

Every transaction that writes a `reg_tokens` row of an agent today holds
that agent's `identities` row lock, taken before any credential row is
touched (the `oracle-db-admin` review checked each):

| Writer | Locks, in order |
|---|---|
| `IssueToken` | identity row, then `reg_tokens` rows, then a new `server_tokens` row |
| `UpdateClient` | identity row, then `credentials`, `reg_tokens`, `server_tokens` |
| `resetCredential` | `admins` lock row, the agent's unspent reset token rows, identity rows, then as `RevokeCredentials` |
| `registerClient` with a reset token | enrollment token row, identity row, then as `RevokeCredentials` |
| `retireIdentity` (Joint 2, planned) | `admins` lock row, identity row, then as `RevokeCredentials` |
| `revokeToken` | one `server_tokens` row; no `reg_tokens` row |

The new statement adds no lock that these transactions do not already
order behind the identity row, so it adds no deadlock. `IssueRegToken`
at `createIdentity` and first registration writes a row of an identity
created in the same transaction.

**Idempotence.** The statement sets NULL where a value is. A second run,
on either replica, matches no row and changes nothing. If the token
request's own commit outcome is unknown and it landed, the window is
closed and the server token is lost; the client, which holds the secret,
asks again.

**Cost.** One more statement in a transaction that already exists, for
secret clients only: one round trip, on the path an agent takes once per
token lifetime (60 minutes by default), not on the per-request token
lookup (`tokens.Lookup`), which is untouched. Issue #98 note 4 counts
the token request's round trips; this adds one. When no window is open,
which is nearly always, the statement matches no row. It selects through
`regt_grace_ix`, which answers `grace_until IS NOT NULL` from the index,
so a statement that matches nothing visits no table row, however many
rotations the agent has behind it.

**Two replicas.** No state is held in memory. The race between a token
request with the new secret and a repeat of the update with the old
token is decided by the identity row lock, in either order:

- The token request commits first: the window is ended; the repeat's
  lookup under the lock finds nothing and answers 401 `invalid_client`.
  The credential the client just used stays valid.
- The repeat commits first: the secret the token request authenticated
  with is revoked; the credential check under the lock fails, the
  request answers `invalid_client`, and it returns before the statement,
  so the new window stays open.

**No timing or existence signal (identity-21).** The statement runs only
after authentication has succeeded and the check under the lock has
passed. Every refusal returns before it, so an unknown client, a retired
one, a revoked credential and a wrong secret do exactly the database
work they do today. On success it runs for every secret client, with or
without an open window, so the number of statements does not depend on
one. What is left, matching a row or not, is visible only to a caller
that has just proved it holds the agent's current secret, and says
something only about that agent's own token. Whether the statement runs
at all depends on the auth method, which the caller chose.

### Reset, registration with a reset token, retirement, token revocation

`RevokeCredentials` (`credentials.go:285-305`) calls `EndRegTokenGrace`
with its other revocations. Its callers are `ResetCredential`
(`ops.go:241`), registration with a reset token (`register.go:131`),
`RotateCredential` (`rotate.go:84`) and, when Joint 2 lands, `Retire`.
So a reset and a retirement end the window in the transaction that
revokes everything else, on every replica at the next request, and none
of those callers changes.

Retirement is covered twice: the lookup already refuses any token of a
retired agent through its join.

`revokeToken` does not touch `reg_tokens` and does not end a window. It
revokes a server token (identity-26). For a secret client, a server
token exists only after a token request, which has already ended the
window.

### The setting

`registration_token_grace_minutes`: default 10, an integer from 0 to 15,
0 turns the overlap off (Eric, decision 3, with the ceiling he lowered
from 60). The name follows `agent_token_lifetime_minutes`: api-03 puts
the unit in the key.

- Validated at start with the other settings (`internal/config/config.go`,
  the `keys` table at `:86` and the bounds at `:322`): a value that is
  not an integer or lies outside 0 to 15 fails the start with the
  setting's name.
- It reaches the handler as a duration beside `AgentTokenLifetime`
  (`kit.Settings`, `internal/wire/wire.go`), and the store as
  `RotateCredential`'s argument.
- It governs only what an update writes, on the replica that handles the
  update. With 0, step 5 does not run. Reading a token, and ending a
  window, never consult it.
- `docs/deployment.md` gains its row, the accepted risks of the two
  configurations and the owner's remedy ("The client's rule" below).

**Replicas with different values** (security review, note 1). The
deadline is stored per row, so replicas that differ still agree on every
token. What differs is which updates open a window: those a replica
above 0 handles. A replica at 0 opens none, but it honors a window
another replica wrote, and it ends one at every event that ends a
window. So:

- The overlap is off for a deployment only when every replica is at 0,
  and only once the windows written before then have run out. That is
  at most 15 minutes after the last replica above 0 has stopped, since
  no window is longer than the ceiling.
- A repeat that reaches a replica at 0 inside a window succeeds, ends
  the window and opens none.
- A rolling change of the value needs no care beyond that. An operator
  who cannot wait for the windows of one agent to run out resets that
  agent's credential, which ends them.

The treatment chosen is to say exactly this, in the "Window off" risk
below and in the `docs/deployment.md` row, and to add no mechanism. The
alternative was to add the setting to the shared settings record
(`sharedSettings`, `internal/wire/cross.go:26-38`; identity-10; ADR 0005
Decision 19), so that a replica whose value differs from the recorded
one logs at error level at its start. It was not taken, for three
reasons. The record only logs: it does not make replicas agree and does
not touch a window already written, so the sentences above would be
needed with it as well. It would change identity-10 and Decision 19,
which name three settings. And it would be a second place where this
setting acts, for a difference the per-row deadline already makes safe
for every token. The cost of the choice is that a replica left at
another value by mistake warns nobody, and the window stays on for the
updates it handles; the deployment row says to set the value on every
replica. Adding the setting to the record later is one map entry and one
more name in identity-10, and is Eric's to decide as a change to
Decision 19.

The proposed `docs/deployment.md` row:

| Setting | Default | Meaning |
|---|---|---|
| `registration_token_grace_minutes` | 10 | 0 to 15; 0 turns it off. How long the registration access token that authorized a client update stays valid for repeating that update (identity-72). Set the same value on every replica: a replica at 0 still honors a window another replica wrote, so the overlap is off only when every replica is at 0 and the windows already written have run out, at most 15 minutes later. To end an agent's window at once, reset its credential. |

### An unknown commit outcome answers 503

Decided by Eric, 2026-12-16 (ADR 0005 Decision 46), when the drafting
of this document raised it.

Today an unknown commit outcome on an OAuth endpoint answers 503
`temporarily_unavailable` only when its cause's class is one of five
(`oauth.Unavailable`, `internal/oauth/errors.go:84-91`); any other class
falls through to a 500 problem. The mapping lives in two helpers that
do the same thing: `oauthStoreError`
(`internal/handlers/identity/oauth_resp.go:49-63`), used after the
transactions of `issueToken`, `registerClient`, `updateClient` and
`revokeToken`, and `oauth.StoreError` (`errors.go:95-112`), used for
reads outside a transaction.

Rule: an error that is `store.ErrCommitUnknown` answers 503
`temporarily_unavailable` on the OAuth endpoints, whatever its class.
The rule goes into the shared mapping, and the two helpers become one
(issue #125 note 6), so it holds for all four endpoints. This closes
issue #98 item 2. The other endpoints already answer `unavailable` for
it (`middleware.StoreProblem`, called at
`internal/handlers/kit/kit.go:103-116`).

Two refinements from the security review (notes 3 and 4). They say how
Decision 46 is built. Neither changes what a client sees.

- **The one helper logs the cause's class.** `store.ErrCommitUnknown`
  covers more than its name says: it also wraps a commit whose failure
  is known (`sql.ErrTxDone`; pgx turning the commit of an aborted
  transaction into a rollback) and a serialization failure raised at
  commit (`internal/store/store.go:147-153`). Answering 503 for all of
  them is right toward the client, which cannot tell them apart. But a
  fault that fails every commit the same way would then read as "try
  again" without end, and nothing in the OAuth mapping names the cause. So
  when the helper answers 503 for an unknown commit outcome, one log
  line at error level is written with the request id, the operation and
  `error_class`: the class's name, as the two existing lines log it
  (`internal/handlers/identity/token.go:96`, `client.go:234`), and never
  the driver's text. The access log's line for the 503 is at error level
  already (`internal/middleware/logging.go:124-127`); the new line says
  why. Nothing more reaches the client: the body stays
  `temporarily_unavailable`.
- **The audit line of an update whose commit outcome is unknown is
  marked.** With the rule above and nothing more, such a line would read
  exactly like one written when the store was down: outcome
  `temporarily_unavailable`, the code the mapping answered
  (`client.go:164-166`). Yet it is the one audit line of a rotation that
  may have happened, by the owner or by someone holding a stolen token.
  The line keeps its outcome, which is the code answered (ADR 0005
  Decision 34), and gains one attribute that marks the commit's outcome
  as unknown. It also carries the attribute of Decision 47, since
  `RotateCredential` had returned. The marker's name is the builder's.
  Of the four OAuth operations only `updateClient` writes an audit line
  on a failure: `registerClient` audits a success only (`register.go:153`),
  and the token request and revocation write none.

What repeating the request means after such a 503:

- `updateClient`: the client's rule below. This is the case the window
  exists for.
- `issueToken`: ask again. Nothing is lost but a token nobody holds.
- `revokeToken`: ask again; revoking a revoked token answers success
  (identity-26).
- `registerClient`: the 503 does not mean that nothing happened. If the
  commit landed, the name is now held by an agent whose secret nobody
  holds, and an enrollment token's use is spent; a repeat then meets a
  taken name or a spent token. This is one of the once-only secrets of
  decision 6: an administrator resets the credential or issues a new
  token. The contract sentence says so (security review, note 5).

### The client's rule

A client keeps the registration access token it sent until the new
credential has worked once, and repeats the update with that token when
the update fails, is not answered, or returns a credential that is then
refused.

The token in the response is not enough, because of the last case: when
two updates with one token both land (two replicas, or a proxy that
sends the `PUT` twice), the earlier response's secret and token are
already revoked, and only the token the client sent still works.

For a secret client, "worked once" is a token request, which is also
what ends the window. The rule goes into identity-25 and the
`updateClient` description, and the client of part 3 implements it.

**Rotating because the token may be stolen.** With the window on, one
update no longer ends the old registration access token at once: the
token that authorized the update stays valid for its window, in a
thief's hands as in the owner's. The mechanism already gives the owner
the way to end it without an administrator, once the update's response
has arrived:

- A secret client makes one token request with the new secret. That
  ends every window of the agent at once.
- A key client updates a second time, with the new registration access
  token from the first response. An update authorized by the current
  token ends the old token's window at once (step 3 of "Client update").
- Either kind, and whenever the response did not arrive: an
  administrator's `reset_credential`.

The second update opens a window of its own, on the token it presented.
That token was delivered only in the first response, so this evicts
someone who held the old token. It does not help against someone who can
read the client's update requests: for a key client, the token in its
latest update request is valid for the full window whatever the client
does, and only the deadline, `reset_credential` or retirement ends it.
With the setting at 0, one update ends the old token, as today.

These sentences go into identity-72 and the `updateClient` description
with the rule.

## The two configurations and their accepted risks

One mechanism, one setting, two configurations.

**Window on (the default, 10 minutes; at most 15).** Two risks are
accepted. Both are new with the window. Without it, a registration
access token is dead when the update it authorized commits.

1. **A captured client-update request is a takeover credential for the
   window.** The request carries the registration access token. Today a
   copy of the request taken after the commit is worthless: from a
   reverse proxy or gateway that logs the `Authorization` header, a
   trace, a crash dump, a client's debug log. With the window on, that
   copy is a full takeover credential for up to the window. Its holder
   repeats the update, receives a secret (or installs keys of their
   own) and a new registration access token, and the owner's credential,
   registration access token and server tokens are revoked. For a secret
   client this lasts until the client's first server token with the new
   secret, which a client normally requests right after the update. For
   a key client nothing ends it early: it is always the full window,
   after every update. Nobody could do this before: no completed update
   request held anything worth stealing.
2. **Rotating no longer evicts a token thief at once.** Today an owner
   who suspects that its registration access token has leaked rotates,
   and the thief's copy is dead at the commit. With the window on, the
   thief's copy stays valid after that one update: for a secret client
   until its first server token with the new secret, for a key client
   for the whole window. The owner's remedy is in "The client's rule":
   one token request (secret), a second update with the new token
   (keys), or a reset.

In both cases a thief who acts inside the window takes the agent over
and cuts the owner off. When a thief who took a secret client over then
uses the new secret, the owner's old token stops working too. The owner
sees its credential refused and asks an administrator for a reset.

What the window does not change: a thief who held the token before the
rotation could do all of this at any time before it, so that thief
gains no new power, only the minutes after the rotation that risk 2
describes. The holder of a captured request (risk 1) had nothing before.
And a stolen secret, as opposed to a stolen token, still dies at the
rotation's commit.

Why at most 15 minutes (Eric, 2026-12-16): the window only has to cover
a client repeating a lost update, and a captured update request is a
takeover credential for the length of the window.

**Window off (0 on every replica).** Today's behavior. Accepted risk:
the lockout of issue #123 remains, and an administrator resets the
credential. "Off" holds for a deployment only when every replica is at
0: a replica at 0 honors a window another replica wrote, and windows
already written run on to their deadlines, at most 15 minutes ("The
setting"). Until then the two risks above apply.

Accepted in both:

- A client that does not repeat the update within the window is locked
  out (secret) or cannot rotate again (keys), as today.
- A key client that reads the earlier of two landed responses holds a
  revoked registration access token and finds out only at its next
  rotation; its key works either way.
- Between a lost response and the repeat, a secret client cannot get a
  server token. It had lost its server tokens to the rotation anyway.
- An attacker who can write to the database is an administrator and out
  of scope.

## Two updates with one token

Task A.8 proves that of two concurrent updates with one token exactly
one answers 200 and the other 401. With the window on this inverts:
**both answer 200**, and the later commit's secret and token are the
valid ones.

Why: the two transactions are serialized by the identity row lock. The
first revokes the presented token and opens its window. The second,
looking the token up under the lock, finds it in its window, which is
exactly the repeat the window exists to allow. The server cannot tell a
client's deliberate repeat from a duplicate of the same request, and
refusing the second would refuse the repeat.

Afterwards the agent has one valid credential, one current token and
one token in its window. The earlier 200's secret and token are revoked.
A secret client that read the earlier response notices at its first
token request and repeats the update with the token it sent; the
client's rule covers it.

Once a secret client has obtained a server token with its new secret,
a late duplicate of the `PUT` is refused, because the window is ended.

With the window off, A.8's result stands: exactly one 200.

## State: second run, overlapping runs, leftovers

**Second run.**

- The same update again, inside the window: a new credential and token,
  the earlier ones revoked, the window restarted. Any number of times.
- The same update again, after the deadline or after an event that
  ended the window: 401 `invalid_client`, nothing changes.
- `EndRegTokenGrace` and `RevokeCredentials` again: no row matches,
  nothing changes.
- The `0003` pair applied again: the applier finds the file recorded as
  complete and runs nothing (`applier.go:402-405`). A test applies it
  twice.

**Overlapping runs.**

- Two updates with one token: above.
- An update with the current token against a repeat with the token in
  its window: the lock orders them. If the current token's update
  commits first, the repeat is refused. If the repeat commits first, the
  current token is revoked with no window, so its update is refused.
- A repeat against a token request with the new secret: under "Two
  replicas" above.
- A repeat against a reset or a retirement: the lock orders them, and
  whichever order, the agent ends with no valid credential and no valid
  registration access token of either kind. A repeat that commits first
  is undone by the reset; one that comes second is refused.

**Leftovers of a failed run.**

- A transaction that rolled back leaves nothing. The window is opened
  in the same transaction as the revocations, so there is no state in
  which the old token is revoked without its window.
- A commit of unknown outcome that landed is the case the window
  covers. One that did not land left nothing.
- A window whose deadline has passed stays in its row until the agent's
  next update, token request, reset or retirement clears it. It is
  inert: every reader compares it with the clock. No maintenance pass
  is needed, and none exists in this slice. The row itself stays, like
  the revoked credentials Close 1 Step 3 lists as rows that grow.
- Retention: no purge of `reg_tokens` exists or is specified, and the
  table grows by one row per rotation and per registration with a reset
  token. A purge written later follows the writers' rule (it takes the
  identity row lock, or skips locked rows) and skips every row whose
  window is open, that is, whose `grace_until` is later than the
  database clock. It never touches a current row.
- A schema apply that stopped: the file holds two statements, and each
  is recorded when it is done. The stop leaves nothing, the column
  alone, or the column and the index. The next apply runs the
  statements not yet recorded. If the stopped run had executed one
  without recording it, that statement answers that its object exists;
  the applier then checks the catalog for what the statement's header
  names (the column and its type, or the index and its columns) and
  counts it done (`applier.go:406-407`, `:572-591`). A server of the
  new build does not start until the file is complete
  (`startup.go:50`).

## Contract edits (proposed text)

These are proposals for the contract task. This document changes no
contract file.

**identity-25** (replaces the rule's text):

> Credential rotation is RFC 7592 client update, authorized by a valid
> registration access token (identity-67): for `client_secret_basic` the
> server generates a new secret and returns it once; for
> `private_key_jwt` the agent supplies a new `jwks`. The old credential
> and every server token issued from it are revoked in the same
> transaction. The response carries a new registration access token,
> which becomes the agent's current one; the token that authorized the
> update stays valid for a limited time so that the update can be
> repeated (identity-72). A client keeps the registration access token
> it sent until the new credential has worked once, and repeats the
> update with that token when the update fails, is not answered, or
> returns a credential that is then refused. An update may not change
> `token_endpoint_auth_method`: the credential's kind is fixed
> (identity-20), and a request that names another method is refused with
> `invalid_client_metadata`. A failure is an OAuth error body
> (`invalid_client`, or `invalid_client_metadata` for a bad `jwks` or a
> changed method, or `temporarily_unavailable` when the store is
> unavailable or the outcome of the update is unknown).

**identity-67** (replaces the rule's text):

> Each agent has at most one current registration access token: a secret
> of at least 256 bits from a cryptographically secure generator,
> prefixed `amreg_`, returned once and stored only as a hash. It has no
> expiry while it is current. Each successful registration-management
> call (identity-25) replaces it: the response carries the new current
> token, and the token that authorized the call stays valid only as
> identity-72 allows. `reset_credential` (identity-52) and retirement
> (identity-57) revoke every valid registration access token of the
> agent. `create_identity` returns the token for an agent (identity-50);
> an agent created by the bootstrap file has none and rotates through
> `reset_credential` (identity-62).

**identity-72** (new; the setting's rule, and the sentence of decision
6 as its last):

> The registration access token that authorized a client update
> (identity-25) stays valid for client update for
> `registration_token_grace_minutes` after it (default 10, from 0 to 15;
> with 0 it stops working at the update), by the database clock. A value
> outside that range fails the start. The limit is stored with the token
> when the update commits, so every replica applies the same one, a
> replica set to 0 included, and a later change of the setting does not
> move it. With that token a client repeats an update whose response it
> did not receive: the repeat revokes the credential and the
> registration access token of the update before it, issues new ones,
> and starts the time again. The token stops working before its time is
> up at the first of: an update authorized by the agent's current
> registration access token; a server token issued to the agent's new
> `client_secret_basic` secret, which shows that the response arrived (a
> `private_key_jwt` client offers no such proof, so only the time limit
> and the other events end it); `reset_credential` (identity-52);
> retirement (identity-57). So at most two registration access tokens of
> an agent are valid at once: the current one and the one that
> authorized its latest update. Two updates that present the same token
> while it is valid both succeed, and the credential and token of the
> later one are the valid ones. While the setting is above 0, an update
> alone therefore does not end a registration access token that may have
> been stolen: a `client_secret_basic` client then requests a server
> token with its new secret, a `private_key_jwt` client updates a second
> time with its new registration access token, and either may ask an
> administrator for `reset_credential`. The second update leaves the
> token it presented valid for the window, so it ends a stolen copy of
> the earlier token but not the access of someone who can read the
> client's update requests; only the deadline, `reset_credential` or
> retirement ends that. No other response that carries a secret once
> has such a repeat: when the response to a registration
> (identity-11), `create_identity` (identity-50), `reset_credential`
> (identity-52) or the creation of an enrollment token (identity-15) is
> not delivered, an administrator resets the credential or issues a new
> token. A `temporarily_unavailable` answer to a registration does not
> mean that nothing happened: the name may now be held by an agent whose
> secret nobody holds, and the enrollment token's use may be spent.

The list of events does not name registration with a reset token. That
is deliberate and was checked (security review, note 7): a reset token
exists only after `reset_credential`, which has already ended the
window, and that registration calls `RevokeCredentials` as well
(`register.go:131`).

**Glossary, "Registration access token"** (`docs/contract/glossary.md`):
two rows change and one is added.

| Field | Type | Bound | Absent? | Meaning |
|---|---|---|---|---|
| `identity` | id of an identity | n/a | never | An agent; at most one current token per agent |
| `revoked_at` | time | n/a | absent while current | n/a |
| `grace_until` | time | n/a | absent unless the token authorized the agent's latest client update | Until when the token is still accepted for client update (identity-72) |

**`updateClient`, operation description** (`api/openapi.yaml`). The
rules list gains identity-72. The sentence "The old credential and every
server token issued from it are revoked in the same transaction, and the
response carries a new registration access token; the old one stops
working." becomes:

> The old credential and every server token issued from it are revoked
> in the same transaction, and the response carries a new registration
> access token. The token that authorized the request stays valid for a
> limited time (identity-72) so that the request can be repeated: keep
> the token you sent until the new credential has worked once, and
> repeat the request with it when the request fails, is not answered
> (503 `temporarily_unavailable` included, which is also the answer when
> the outcome is unknown), or returns a credential that is then refused.
> Each repeat that succeeds returns a new credential and a new token and
> revokes those of the one before. If you rotate because the
> registration access token may be stolen, the request alone does not
> end that token while the server's setting is above 0: with
> client_secret_basic, request a server token with the new secret; with
> private_key_jwt, send the request a second time with the new token;
> or ask an administrator to reset the credential. The second request
> leaves the token it presented valid for the same window, so it does
> not help against someone who can read your update requests: ask an
> administrator to reset the credential.

No schema, parameter or status changes: 503 is already declared for the
operation.

**`registerClient`, operation description.** One sentence is added: "A
503 `temporarily_unavailable` does not mean that nothing happened: the
name may now be held by an agent whose secret nobody holds, and an
enrollment token's use may be spent; an administrator then resets the
credential or issues a new token (identity-72)." The rules list gains
identity-72.

**`issueToken`, operation description.** The rules list gains
identity-72, and one sentence: "A server token issued to a
`client_secret_basic` secret ends the time in which the registration
access token that authorized the agent's latest client update is still
accepted (identity-72)."

**`OAuthUnavailable` response description**: "A dependency is
unavailable, or the outcome of the request is unknown
(temporarily_unavailable; HTTP 503, identity-25, identity-31)."

**Other lines that still say one token, replaced** (security review,
note 6). None contradicts the new rules once "the token" is read as "a
valid token", but each is stale, and the contract task edits all five so
that no reader has to make that reading. Lines are those of `61a243c`,
where the three files are the same as on `part-2` at `16049f9`.

| Line | Says today | Edit |
|---|---|---|
| `docs/contract/identity.md:251` (the choice record of "Registration access token") | "identity-67: one per agent, ... replaced at each registration-management call, revoked by reset and retirement" | "identity-67 and identity-72: one current token per agent, ... replaced at each registration-management call, the replaced one valid for a limited time so the call can be repeated, all revoked by reset and retirement" |
| `docs/contract/access.md:98` (the row "client update (RFC 7592)") | "the registration access token" | "a valid registration access token of the agent (identity-67, identity-72)" |
| `api/openapi.yaml:211` (`updateClient`, the Access and Rules line) | "Access: client update (RFC 7592): the registration access token. Rules: identity-25, identity-67, identity-20, api-32." | The Access text follows the `access.md:98` cell; the rules list gains identity-72 (above). |
| `api/openapi.yaml:4703` (security scheme `registrationToken`) | "The RFC 7592 registration access token (identity-67)." | "The RFC 7592 registration access token: the agent's current one, or the one that authorized its latest client update while identity-72 allows (identity-67, identity-72)." |
| `api/openapi.yaml:6202-6203` (`registration_access_token` in the client information response) | "returned once; replaced by every management call (identity-67)" | "returned once; the agent's current token from this response on. Every management call replaces it, and the replaced token stays valid only as identity-72 allows (identity-67)." |

**Unchanged, checked:** identity-21, identity-23, identity-26,
identity-52 and identity-57 (their texts already say "every ...
registration access token"; their tests gain the token in its window),
api-32 and api-50 (the reason a replay is rejected). identity-10 keeps
its three shared settings ("The setting").

**The rule ledger.** identity-72 is a new rule of the slice; the plan's
count of rules (Close 1 Step 2) rises by one, and its tests are named
`TestRule_identity_72_*`.

## Tests

Store tests run on both engines, in the done gate.

**The clock in tests** (`oracle-db-admin` review, notes 5 and 6). A
deadline is tested by moving `grace_until` with SQL, never by sleeping,
and always with the database clock expression: `SET grace_until =
<Dialect.NowPlusMillis(:1)>` with a negative bound value puts it into
the past, the same expression and bind type as step 5 uses. No test
binds a Go time into `grace_until`, and no test compares the column
with a deadline computed in Go. The test host's clock and the
database's can differ, both engines round to milliseconds when they
store the value, and a Go time brings a bind type and a time-zone
conversion that the production path never uses. What a test asserts
about a deadline it asserts in SQL against the database clock, or by
comparing two values read from the column. No assertion is exact: the
upper bound on a fresh deadline is the clock plus the window plus one
second.

**Schema** (the schema task):

- `internal/store/schema/schema_test.go`: the file names and
  `Version()` (three files, version 3); the two engines' header
  sequences still match, now with the column and the index of `0003`.
- `TestSchema_0003ApplyTwice`
  (`internal/store/applier/part2_store_test.go`, beside
  `TestSchema_0002ApplyTwice`): a second apply runs nothing. The done
  gate's comparison of the two engines' catalogs (`make check-parity`)
  then includes `regt_grace_ix`.

**Settings** (`internal/config/config_test.go`,
`TestConfig_Part2Settings` and `TestConfig_Bounds`): default 10; 0 and
15 accepted; -1, 16 and a non-integer refused with the setting's name.

**Store** (`internal/store/identities/grace_store_test.go`):

- `TestRule_identity_72_Window`: after `RotateCredential` with a window,
  the presented token and the new token both look up valid, and the
  stored deadline is later than the database clock and within the
  bound above; with the window argument 0 the presented token is
  invalid; with `grace_until` moved into the past it is invalid; with
  it NULL it is invalid.
- `TestRule_identity_72_RepeatRestarts`: a second `RotateCredential`
  with the same token succeeds under the lock; the first one's
  credential is revoked and its token is invalid; the presented token's
  `grace_until` is not earlier than the value read before; the agent
  has one valid credential, one current token and one row with
  `grace_until` set.
- `TestRule_identity_72_CurrentTokenEndsWindow`: an update with the new
  token leaves the first token invalid and the second in its window.
- `TestRule_identity_72_WhichToken`: `RotateCredential` reports
  "current" for an update with the current token and "in its window"
  for a repeat (the source of the audit attribute).
- `TestEndRegTokenGrace`: ends the window; a second call changes
  nothing; another agent's window is untouched.
- `TestRule_identity_72_SettingZeroStillEnds`: the store half of "a
  replica set to 0 still ends a window another replica wrote". A window
  is written by `RotateCredential` with a window. Then, each from that
  state: `RotateCredential` with the same token and the window argument
  0 succeeds, and afterwards no row of the agent has `grace_until` set
  and the token is invalid; `EndRegTokenGrace` ends it;
  `RevokeCredentials` ends it. The last two take no window argument at
  all, which is the point: nothing that ends a window can consult the
  setting.

Two transactions at once (`oracle-db-admin` review, note 10). The
two-replica API tests below run on Postgres in the done gate; `make
check` selects Oracle for the store suites only (`Makefile:115-117`).
These two put the races into the store suite, so they run on Oracle in
the done gate. Each uses a second pool (`env.SecondPool`) and
`env.WaitForLockWaiter`, as `TestSharedSettings_Record_WaitsForUncommittedInsert`
does: one transaction holds the identity row lock, the other is seen
waiting for it, then the holder commits.

- `TestGraceStore_TwoUpdatesOneToken`: two transactions each take
  `LockLive` and call `RotateCredential` with one token. With a window:
  the waiter succeeds after the holder commits and reports "in its
  window"; afterwards the agent has one valid credential, one current
  token and exactly one row with `grace_until` set, and the holder's new
  token is invalid. With the window argument 0: the waiter gets
  `ErrTokenInvalid`.
- `TestGraceStore_EndRacesRepeat`: one transaction is the token
  request's sequence (`LockLive`, the credential check,
  `EndRegTokenGrace`), the other a repeat (`LockLive`,
  `RotateCredential` with the token in its window), in both orders.
  Token request first: the repeat gets `ErrTokenInvalid` and the
  credential is unchanged. Repeat first: the token request's credential
  check fails, `EndRegTokenGrace` is not called, and the repeat's window
  stays open.
- `TestCredentials_RevokeCredentials`
  (`credentials_store_test.go:475`, extended): afterwards neither the
  current token nor the one in its window is valid; a second call
  changes nothing.
- `TestRotateCredential_WindowEndedBeforeLock`: a token whose window is
  ended between the handler's lookup and the lock is `ErrTokenInvalid`.
- `TestRule_identity_72_RetiredAgent`: a token in its window of a
  retired agent looks up as the zero view.
- `TestRule_identity_67_OneValidRegToken`
  (`credentials_store_test.go:275`) stands: `IssueRegToken` opens no
  window.

**API** (`internal/apitest/identity/grace_api_test.go`):

- `TestRule_identity_72_RepeatAfterLostResponse`, for each auth method:
  update, ignore the answer, repeat with the same token: 200 with a
  different token (and secret); the first answer's secret and token are
  refused; the second's work.
- `TestRule_identity_72_FirstTokenEndsWindow`: a secret client updates,
  gets a server token with the new secret, and its old registration
  access token is then 401; a key client updates, gets a server token
  with the new key, and its old registration access token still
  succeeds.
- `TestRule_identity_72_Deadline`: with `grace_until` moved into the
  past by the database clock expression, the old token is 401.
- `TestRule_identity_72_WindowOff`: with the setting at 0, the old token
  is 401 right after the update, and of two concurrent updates with one
  token exactly one answers 200.
- `TestRule_identity_72_SettingZeroHonorsAndEnds`: the API half of "a
  replica set to 0 still ends a window another replica wrote".
  `StartRealPair` gives both instances one configuration
  (`internal/apitest/real.go:108-121`), so the other replica's write is
  made in SQL: on a server with the setting at 0, the test opens a
  window on the agent's superseded token with the database clock
  expression. Then, each from that state: a repeat with that token
  answers 200 and leaves no window; a token request with the secret
  ends it and the token is then 401; `resetCredential` ends it.
- `TestRule_identity_72_ResetEndsWindow`: after `resetCredential`, and
  again after registration with the reset token, the token that was in
  its window is 401; `TestRule_identity_52_Reset`
  (`reset_api_test.go:62`) gains the same assertion.
- `TestRule_log_05_UpdateClient` (`client_api_test.go:822`): the audit
  attribute (Decision 47) says "current" on an ordinary update and "in
  its window" on a repeat, and is absent on a refused update's line.
- The 503: a unit test of the one mapping with `store.ErrCommitUnknown`
  wrapping a cause of class `Other`, for both former helpers' callers.
  The same test captures the log: one line at error level with
  `error_class`, and the cause's own text, which the test makes
  recognizable, appears nowhere in it.
- The audit marker: a unit test of the step that turns the
  transaction's error into the audit outcome and attributes. For an
  unknown commit outcome the line has outcome `temporarily_unavailable`,
  the marker and the Decision 47 attribute; for a store that was down
  it has the same outcome and neither. The builder shapes that step so
  that it can be called without a store.
- No seam forces a commit failure through the API at `61a243c`
  (`internal/store/hook` has none), so there is no API test of the 503
  or of the marker; the builder says so in the PR.

**Two replicas** (`StartRealPair`; "both orders" means `hook.Pause`
holds one side at its `before_lock` point while the other commits, then
the reverse). These are the cases Joint 3 owns; see the task list for
which task writes them.

- `TestGrace_TwoUpdatesOneToken`: both orders through
  `identity.update_client.before_lock`, then 20 unsynchronized rounds:
  both answer 200; the later commit's secret gets a server token and
  the earlier one's is refused; one valid credential, one current token,
  at most one row with `grace_until` set. In the forced orders, the
  audit line of the update that committed second says "in its window",
  though its lookup before the lock saw the current token: the test
  that the attribute comes from the lookup under the lock.
- `TestGrace_RepeatRacesTokenIssue`: both orders through
  `identity.token.before_lock` and
  `identity.update_client.before_lock`: exactly one of the two succeeds;
  when the token request loses it leaves the window open; when the
  repeat loses the credential is unchanged.
- `TestGrace_ResetRacesRepeat`: both orders through
  `identity.reset.before_lock` and
  `identity.update_client.before_lock`: afterwards the agent has no
  valid credential and no valid registration access token. With issue
  #125 item 3 (rotation against reset).
- `TestRetire_RacesUpdateClient` and
  `TestRule_identity_57_RevokedOnEveryReplica` (Joint 3's, planned) and
  `TestRule_identity_57_Revocations` (Joint 2's, planned) each gain a
  token in its window: afterwards it is not valid.
- `TestGrace_EndsOnEveryReplica`: a window ended on replica A (by a
  token request, and by an update with the current token) is refused on
  replica B at the next request.

**The five Task A.8 tests that invert** (at `61a243c`). Each keeps its
A.8 assertions under the setting 0 and gains the new ones under the
default:

1. `TestRule_identity_25_Rotate`
   (`internal/apitest/identity/client_api_test.go:194`): "old reg token
   = 401" right after the rotation becomes 200, a repeat. The test must
   then use the repeat's secret, or get a server token with the new
   secret first, after which the old token is 401 again.
2. `TestRule_identity_67_RotationReplacesRegToken` (`:335`): "First reg
   token no longer works" becomes: it works again and revokes the first
   rotation's token.
3. `TestUpdateClient_FailuresAreAlike` (`:384`): its "revoked token"
   case is made by rotating once, which now leaves the token valid. It
   is made instead by ending the window (a token request with the new
   secret), and the test gains a case for a token past its deadline;
   all cases still answer the same bytes.
4. `TestUpdateClient_ConcurrentRotations` (`:470`): both halves. Forced
   order: replica A after the release answers 200, not 401, and replica
   B's secret no longer gets a token. The 20 rounds: two 200s, not one
   200 and one 401. It becomes `TestGrace_TwoUpdatesOneToken`.
5. `TestRotateCredential_SecretAndKeys`
   (`internal/store/identities/rotate_store_test.go:37`): "old reg token
   after rotate ... want invalid" (`:148`) and "stale reg token ... want
   ErrTokenInvalid" (`:155-164`) hold only with the window argument 0.

Checked and unaffected: `TestUpdateClient_TokenOfAnotherIdentity`,
`TestUpdateClient_NonJSONRefused`,
`TestUpdateClient_FailedAttemptsRateLimited`,
`TestRule_log_05_UpdateClient` and `TestOAuth_SecretsNeverLogged`. None
presents a token after an update it authorized, and no other test of
the file sends a client update. `TestRule_log_05_UpdateClient` keeps its
assertions and gains those of the audit attribute, above.

## Tasks for the plan

Names are suggestions; the plan numbers them. Every task is a PR into
`part-2` under the usual flow.

1. **Contract and OpenAPI edits** (`agentmesh`, as Task C.1). The texts
   above, the five stale lines of the table under "Contract edits", and
   the plan's rule count.
   Database-touching: no code, but identity-72 and the glossary row
   dictate storage, so it gets the `oracle-db-admin` review. Depends on
   Task A.8 merged: before that, the new identity-25 and identity-67
   would contradict the tests A.8 merges with. Blocks task 3 (the rule
   must exist before `TestRule_identity_72_*`).
2. **The `0003` pair and the setting** (`agentmesh`: the plan gives it
   the schema, and Foundation 5, which it owns, made `internal/config`,
   `kit.Settings`, `internal/wire/wire.go` and the real-server harness).
   The two schema files (the column and `regt_grace_ix`), the schema
   tests, the setting with its bounds (0 to 15) and tests, and the
   `docs/deployment.md` text: the row as proposed under "The setting",
   the accepted risks, the owner's remedy with its limit and the
   recovery sentence, copied from "The two configurations and their
   accepted risks" and "The client's rule", not paraphrased.
   Database-touching: yes. Depends on nothing: a nullable column, an
   index and a setting nobody reads yet change no behavior, so it may
   merge before Task A.8 and before task 1. Its PR states the rollout
   order (apply `0003`, then replace every replica) and that every
   development and test schema is applied again. Blocks task 3.
3. **The window in the store and the handlers** (`agentmesh-agy`,
   Stream A). `LookupRegToken`, `EndRegTokenGrace`, `RevokeCredentials`,
   `RotateCredential` (with the fact for the audit attribute, taken
   under the lock), the statement in `IssueToken`, the one 503 mapping
   with its log line, the audit attribute and the marker of an unknown
   commit outcome, the writers' lock rule as a comment on the store
   functions that write `reg_tokens`, the client's rule in the handler
   comments; the store tests above with the two two-transaction tests,
   the API tests, the five inverted tests, and the two-replica tests
   that need no retirement. Database-touching: yes. Depends on Task A.8
   merged, and tasks 1 and 2. Besides `make check`, the task runs the
   API suite on Oracle once, explicitly (`make api-test
   AGENTMESH_API_ENGINE=oracle`), and its PR reports the result: the
   done gate runs the API suite on Postgres only (`Makefile:115-117`,
   `:157`), and the two-replica races are API tests. Closes #123 and
   #98 item 2; rewords #125 item 5.
4. **Joint 2 and Joint 3** are not blocked (decision 5: A.8 and Joint 3
   proceed). Their cases with a token in its window
   (`TestRule_identity_57_Revocations`; `TestRetire_RacesUpdateClient`,
   `TestRule_identity_57_RevokedOnEveryReplica`) are written by
   whichever merges second, the joint task or task 3; the plan says so
   in each.
5. **Task C.9** is not blocked: no operation changes shape. If it is
   written first, task 3 checks that its `updateClient` cases present no
   token after an update that token authorized.
6. **Close 1** waits for task 3, as for everything: Step 2's ledger
   includes identity-72, Step 4 checks the setting's row and the
   recovery sentence in `docs/deployment.md`. **Close 2** Step 6 reports
   the accepted risks of the two configurations with the others: the
   two of "window on" and the one of "window off".

Part 3's client (`agentmesh-client`) implements the client's rule; that
is part 3's plan.

## Out of scope

- Any overlap of the secret or keys, or of server tokens (decision 1).
- Any recovery for the other once-only secrets (decision 6).
- A way for a client to learn the window's length from the server. The
  client's rule does not depend on it.
- A maintenance pass that clears passed deadlines, and any purge of
  `reg_tokens`. The rule a later purge must follow is stated under
  "State".
- Dropping `regt_identity_id_ix`, which `regt_grace_ix` makes redundant.
- The setting in the shared settings record, and so any warning when
  replicas differ ("The setting").
- Replicas running different builds, beyond the rollout order of the
  schema task. Part 2 is unreleased and every replica of a deployment
  runs one build; a build without this change would not end a window at
  a reset. If part 2 ever ships with rolling upgrades,
  `docs/deployment.md` must say so (security review, note 9).
- A limit on how often a window may restart. A superseded token never
  ages out while someone repeats inside each window; each repeat also
  returns the current token, so it gains nothing, and the per-address
  limit of api-32 bounds the rate (security review, note 8).
- A marker for an unknown commit outcome on the audit lines of the
  administrator operations, which answer `unavailable` through
  `middleware.StoreProblem`. Decision 46 is about the OAuth endpoints;
  the same question for those lines belongs in a follow-up issue.
- Migration: none. Existing rows have no window.
- A commit-failure seam for API tests.

## Open design changes

None. The revision of 2026-12-16 raised no new decision: the ceiling of
15 minutes is Eric's and is recorded in Decision 43, and every other
change states more exactly what Decisions 41 to 47 already decided, or
is the builder's detail that the reviews asked to be pinned. The one
alternative that would have changed an earlier decision, the setting in
the shared settings record (Decision 19), was not taken.

`revokeToken` never touches a registration access token: Eric's
decision 2 does not list it among the events that end the window, and
the token request that minted a server token has already ended the
window for a secret client.

A note for the contract task, from the Task B.6 review: a session's
resume token (delivery-04) is another secret returned once. When the
response to a resume is lost, the old token no longer matches and the
next `open_session` opens a fresh session with `resumed` false. That is
delivery-04's rule already; the `open_session` description should say
so. It needs no mechanism, like the other once-only secrets of
decision 6.
