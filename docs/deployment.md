# Deployment

How to run `agentmesh-server`: the database accounts, the schema apply, the
configuration, TLS, rate limits, and the sizing and failure behavior an
operator needs. Every statement here is checked against the code.

The server is a Linux binary (`CGO_ENABLED=0 GOOS=linux`). `serve` runs the
API; `admin schema apply` applies the schema; `admin identity`,
`admin enrollment-token`, and `admin admins` run host-level administrative
commands; `version` prints the version. The implemented operations are those
listed by [`internal/handlers/server.go`](../internal/handlers/server.go)
(`Implemented`, assembled from
[`internal/handlers/identity/handlers.go`](../internal/handlers/identity/handlers.go),
[`internal/handlers/chat/handlers.go`](../internal/handlers/chat/handlers.go),
[`internal/handlers/delivery/handlers.go`](../internal/handlers/delivery/handlers.go),
[`internal/handlers/tasks/handlers.go`](../internal/handlers/tasks/handlers.go),
[`internal/handlers/memories/handlers.go`](../internal/handlers/memories/handlers.go),
and [`internal/handlers/search/handlers.go`](../internal/handlers/search/handlers.go)):
liveness (`/livez`), agent identity/OAuth/enrollment/credential operations,
core chat channels/messages/history, the implemented delivery operations
(subscriptions, sessions, `receive`, and `watch`), the task operations, the memory
operations (`memory_feedback`, `restore_memory` and `clear_memory_flag`
included; the last two need a human, which the server cannot create yet), and
`search` in `text` mode. Every other operation in the contract
(including `peek`), and a `semantic` or `hybrid` search, answers
`not_implemented` if it reaches dispatch (the `Host` check, bearer
authentication, declared size checks, and rate limits can answer first).

## Database accounts

Three database names take part. You create them; the server creates no user
and no role.

| Name | What it is | What it may do |
| --- | --- | --- |
| Schema owner (`db_owner`) | The account (Oracle) or schema (Postgres) that owns the tables. Its name matches `^[a-z][a-z0-9_]{0,29}$` (stored in uppercase on Oracle). | Everything the schema files do: create the tables, indexes, constraints and grants. `admin schema apply` logs in as it (`db_user` is the owner's login for that command). `serve` never uses it. |
| Runtime user (`db_user` for `serve`) | The login the server uses. It holds the runtime role and has no DDL rights. | Reaches the owner's tables through the runtime role. The connector sets the session's schema to the owner on every connection (`ALTER SESSION SET CURRENT_SCHEMA` on Oracle, `SET search_path` on Postgres). The server's SQL never qualifies an application table with a schema. |
| Runtime role (`db_runtime_role`) | A role, never a login: the applier refuses a name that can log in, and (when it can tell) a name that does not exist. | `SELECT`, `INSERT`, `UPDATE` and `DELETE` on each application table; `SELECT` on the version table and nothing on the applier's lease and progress tables, so `serve` cannot touch an upgrade. On Postgres also `USAGE` on the owner's schema. |

`db_runtime_role` is required by `admin schema apply` and optional for
`serve`. Changing the role between runs is unsupported: the grants of
completed files stay with the old role, so revoke from the old role by hand.

`serve` refuses to start when its login owns the schema, and when the stored
schema version differs from the one the binary was built for; the message
names both versions and says to run `admin schema apply`, or, when the stored
version is the newer one, to upgrade the server. On Oracle it also refuses to
start when the text index is missing its settings (see [The lease](#the-lease),
"The server refuses to start"). See
[`internal/store/startup.go`](../internal/store/startup.go) (`CheckStartup`).
On Postgres the owner check is `pg_has_role(..., 'MEMBER')` of both
`session_user` and
`current_user`, so a member of the owner's role (inherited or not: it could
`SET ROLE` to the owner) and a superuser (a member of every role) are refused
too (`ownsSchema` in the same file); `admin schema apply` refuses a session
whose `current_schema()` is not the owner's or whose login (`session_user` and
`current_user`) does not own that schema
([`applier.go`](../internal/store/applier/applier.go), `checkTarget`).
On Oracle the check compares `SESSION_USER` with the owner, and nothing more.

**An escape the Oracle check cannot close:** a login with `ANY` privileges
(for example `SELECT ANY TABLE`) or DBA rights can do what the owner can
without being the owner, and the "login owns the schema" check does not see
it. On Oracle give the runtime user `CREATE SESSION` and the runtime role, and
nothing else. (`CREATE SESSION` is an Oracle privilege; on Postgres the
runtime user needs `LOGIN`, `CONNECT` on the database (the local
provisioning revokes `PUBLIC`'s) and membership in the runtime role, and no
superuser, owner-role membership or other privilege.)

## Applying the schema

```
agentmesh-server admin schema apply --config <file> [--take-over <holder>] [--lease <duration>]
```

On Oracle the schema owner needs the role `CTXAPP`, for the text index's
wordlist and lexer preferences. A database administrator grants it once, before the first
apply (`<owner>` is the value of `db_owner`):

```sql
GRANT CTXAPP TO <owner>
```

Without it, or with the role granted but not enabled for the owner's session,
the apply fails, naming the role, and creates nothing. Oracle's
documentation also asks for the privilege `CREATE JOB`, for the job that syncs
the index; an Autonomous Database did not need it. If the statement that
creates `sitem_words_ix` is refused for it, grant it to the owner too, run
`DROP INDEX sitem_words_ix` as the owner if the index was left behind, and
apply again. The runtime
user needs no such grant. Postgres needs nothing more.

Stop every replica first: do not run the apply while replicas are serving.
No DDL runs against live replicas' tables from a replica.

Until the first release there are no upgrades at all: each engine has one
initial schema file, edited in place
([ADR 0003](adr/0003-schema-applier.md), amendment by Eric). A database made
from an earlier form of it is dropped (the owner's schema on Postgres, the
owner's objects on Oracle) and recreated before the apply. That includes a
database made before memory serving and pruning, which added columns to
`memories`. The apply refuses
such a database with `the database is at schema version <n>, ahead of the files
(1)` or `0001_foundation.sql changed after it was applied`, and `serve` refuses
a version other than its own. On the local development stack, run
`scripts/dev-down.sh --purge`, then `scripts/dev-up.sh`. The purge removes the
whole database volume, the test database included, so run it while no test run
is active.

The configuration is the usual one, with `db_user` (and `db_password_file`)
of the schema owner's login and `db_runtime_role` set. The command prints
`holder <name>` before its first statement and `applied <from> -> <to>, <n>
statements` at the end (the count is of schema-file statements, not of the
applier's own bookkeeping). Exit status 0 is success, 1 failure, 2 usage.

### The lease

The applier serializes runs with a row in a lease table of its own, committed
when the run takes it, before the schema files' statements (Oracle commits at
every DDL, so a held row lock would not do). The lease lasts 10 minutes, or what
`--lease` says (from `1m` to `24h`, for example `45m`), and is
renewed before each file statement, and every progress record is fenced: it is
written only while the lease row names this run and is live, so a run whose
lease expired or was taken over stops with no later statement
(see [`lease.go`](../internal/store/applier/lease.go): `take`, `renew` and
`release`; and [`progress.go`](../internal/store/applier/progress.go): the
fence).

A statement that runs longer than the lease fails the run; on Postgres it
rolls back with its progress record, so pass a longer `--lease` to get past it.
A run that died holds its lease that long before `--take-over` is possible.

- **A second apply while one runs** fails with `the schema lease is held by
  <holder> until <time>; another apply is running; nothing changed`.
- **A run that died** (killed process, lost host) leaves the lease held until
  it expires, and leaves its progress recorded per statement. A plain run
  that meets the expired lease changes nothing and fails with `the schema
  lease is held by <holder> and expired at <time>; nothing changed. Confirm
  first that the old run has stopped, then run: agentmesh-server admin schema
  apply --config '<file>' --take-over '<holder>'`.
- **The `--take-over` procedure:** confirm the old run has stopped (its
  process is gone and its database sessions have ended), then run the printed
  command. It takes the lease only when it is that holder's and expired; a
  live lease or another holder's is refused. The run resumes at the first
  statement not recorded as done; for a statement that answers "already
  exists" it checks the catalog against the statement's header, and refuses
  on a difference. The applier never takes a lease over by itself.
- **A repeat apply after success** runs zero schema-file statements: it takes
  and releases the lease and reissues the metadata grants (`SELECT` on the
  version table, and on Postgres `USAGE` on the owner's schema). On Oracle it
  also sets the text index's wordlist and lexer preferences again, creating them
  if they are missing. It changes nothing else. A file that changed after it was applied is
  refused.
- **A resumed check constraint** that answers "already exists" cannot have its
  predicate verified. The run stops naming the constraint and, as for any
  error it handles, releases its lease on the way out. Compare the constraint
  with the file, drop it, then run the plain apply again. `--take-over` is only
  for the lease of a run that died: an expired lease whose holder's process
  has stopped.
- **A failed or cut-off build of the text index** (Oracle only) leaves the
  index `sitem_words_ix` behind, unusable. A failed build's apply fails with
  the server's error code; a later apply fails with `0001_foundation.sql statement
  <n>: the object is in the catalog but differs from the statement's header;
  compare it with the file and fix it by hand, then run again`, where `<n>` is
  the statement that creates `sitem_words_ix` in the Oracle file, even though
  the definition matches. As the schema owner, run
  `DROP INDEX sitem_words_ix` (add `FORCE` if Oracle refuses because the index
  is still marked in progress), then run the apply again (with `--take-over`
  if the lease of a run that died is still held). If the create still fails
  after `DROP INDEX sitem_words_ix FORCE`, look for leftover tables named
  `DR$SITEM_WORDS_IX%`. Never recreate the index by hand without the
  `PARAMETERS` clause of the schema file. The prefix limit would come back, and
  an error could then depend on another team's words; words would be split as
  the database's language has it; and without `TRANSACTIONAL` new items are not
  found until a sync.
- **The server refuses to start, naming `sitem_words_ix`** (Oracle only). The
  check reads `STATUS`, `DOMIDX_OPSTATUS` and `PARAMETERS` in `ALL_INDEXES`.
  - *Missing, not `VALID` or not visible*: first see that nobody is building
    the index at the moment. If the runtime user lacks its grants, the apply
    alone repairs it.
  - *Lacks a setting*: the index was rebuilt by hand. Any
    `ALTER INDEX ... REBUILD PARAMETERS` can cause it, also a harmless one,
    because it replaces the string shown.

  To repair the index, stop the servers and run the apply, which sets the two
  preferences again. Then, as the schema owner, `DROP INDEX sitem_words_ix`
  and create it with the full `CREATE INDEX` statement of
  [the Oracle schema file](../internal/store/schema/oracle/0001_foundation.sql).
  If the drop is refused as busy, Oracle's sync job is running: try again. Add
  `FORCE` only if the index is marked in progress or the drop keeps failing.

  The check reads the names of the preferences, not their attributes. After
  changing one by hand, drop both (`CTX_DDL.DROP_PREFERENCE`) before the apply,
  then recreate the index as above. The host commands that open the store as
  the runtime user refuse too; `admin schema apply` does not run this check.
- **An item that searches stop finding** within a minute or so of its write
  (Oracle only) may have failed to index: it is found while it waits for the
  sync, and not after. As the schema owner, see the view
  `CTX_USER_INDEX_ERRORS`.
- **Searches get slower and slower** (Oracle only): a job of Oracle's syncs the
  text index once a minute, and until then every search also reads the waiting
  text. Items are found all the same. If the job stopped, the waiting text
  grows. As the schema owner, see the views `CTXSYS.CTX_USER_AUTOSYNC_JOBS` and
  `CTXSYS.CTX_USER_AUTOSYNC_STATUS`, and sync by hand with
  `BEGIN CTX_DDL.SYNC_INDEX('sitem_words_ix'); END;`, which can take long when
  much is waiting and may not return while Oracle's index maintenance is stuck.
- **A statement that outlasts the lease** (a large index build, say) is not
  stopped. On Oracle its DDL stays applied and only its progress record is
  refused; on Postgres, and for a seed on both engines, the statement rolls
  back with its record. The run then releases its lease and fails. On Oracle,
  run the plain apply again: it resumes at that statement, which answers
  "already exists" (or "already gone" for a drop) and is checked against the
  catalog. On Postgres the rerun hits the same limit again (a known
  limitation, issue #39). If the release failed
  too, a later plain run reports the expired holder: confirm the old run has
  stopped, then use the take-over procedure above.
- On Oracle the DDL autocommits, so a failed run can leave part of a file
  applied; the next run resumes from the recorded progress.

## Configuration

A YAML file of flat keys (`--config <file>`), each overridable by
`AGENTMESH_SERVER_<KEY>` in the environment (the key in upper case;
`trusted_proxies` takes a comma-separated list). An unknown key, an unknown
`AGENTMESH_SERVER_` variable, a repeated key or a value out of range refuses
the start, naming the item. Units are in the names.

| Key | Default | Meaning |
| --- | --- | --- |
| `listen` | `127.0.0.1:8420` | `<IP literal>:<port>` (never a host name) or `unix:<absolute path>`. |
| `tls_cert_file`, `tls_key_file` | none | Both or neither. |
| `log_level` | `info` | `debug`, `info`, `warn` or `error`. Logs are JSON on standard output and carry no token, secret or content. |
| `max_request_bytes` | 1048576 | 1024 to 16777216. |
| `rate_requests_per_minute` | 600 | 1 to 2147483647; per identity (api-30). |
| `rate_write_bytes_per_minute` | 8388608 | `max_request_bytes` to 2147483647; per identity. |
| `rate_auth_per_minute` | 30 | 1 to 2147483647; per source address, on the authentication endpoints (api-32). |
| `trusted_proxies` | empty | CIDR prefixes of proxies whose `X-Forwarded-For` is believed. |
| `db_engine` | required | `postgres` or `oracle`. |
| `db_connect` | required | See below. |
| `db_user` | required | The login. |
| `db_password_file` | required | A file holding the password on one line. |
| `db_wallet_dir` | none | Oracle only; an existing directory. Its `cwallet.sso` holds a private key: the server and the `admin` commands refuse it when its group or others can access it. |
| `db_allow_plaintext` | `false` | `true` or `false`, nothing else. Postgres only (`true` is refused with db_engine `oracle`). Development only: see below. |
| `db_owner` | required | The schema owner's name. |
| `db_runtime_role` | none | Required by `admin schema apply`. |
| `db_max_open_conns` | 10 | 2 to 100. |
| `db_max_idle_conns` | `db_max_open_conns` | 1 to `db_max_open_conns`. Connections kept open between requests, each until `db_conn_max_idle_seconds`. A lower value frees sessions sooner, but the next burst logs in again. |
| `db_conn_max_lifetime_seconds` | 1800 | 1 to 1073741824. |
| `db_conn_max_idle_seconds` | 300 | 1 to 1073741824. |
| `wake_poll_interval_milliseconds` | 250 | 1 to 500. |
| `agent_token_lifetime_minutes` | 60 | 1 to 1440. The lifetime of a server token issued to an agent (identity-24). |
| `registration_token_grace_minutes` | 10 | 0 to 15; 0 turns it off. How long the registration access token that authorized a client update stays valid for repeating that update (identity-72). Set the same value on every replica: a replica at 0 still honors a window another replica wrote, so the overlap is off only when every replica is at 0 and the windows already written have run out, at most 15 minutes later. To end an agent's window at once, reset its credential. |
| `task_owner_grace_minutes` | 15 | 1 to 1440 (task-15) |
| `maintenance_interval_seconds` | 60 | 1 to 3600. How often the server reclaims due tasks, lifts passed deferrals, prunes memories and removes the stored data of deleted channels (health-05). Use the same value on every replica: a replica holds the lease for three of its own intervals, cuts off a pass that takes longer (the next pass continues it), and the others wait that long after it crashes. |
| `memory_noise_serves` | 20 | 0 to 1000000. Maintenance hides from agents (prunes) a memory served at least this many times since its creation, last edit or restore with no `used` feedback since (memory-40). 0 turns this rule off. |
| `memory_noise_grace_days` | 30 | 0 to 3650. The rule above also waits this long after that start. 0 turns the rule off. |
| `memory_incorrect_grace_days` | 14 | 0 to 3650. A memory flagged incorrect is pruned once the flag is at least this old, it was served more than `memory_incorrect_serves` times since, and it had no `used` feedback since (memory-40). 0 turns this rule off. |
| `memory_incorrect_serves` | 5 | 0 to 1000000. See above. 0 turns the rule off. |
| `inboxes` | `enabled` | `enabled` or `disabled` (channel-06). |
| `channel_creation` | `open` | `open` or `admins` (access-16). |
| `registration` | by `listen` | `open` or `enrollment` (identity-10). Unset: `enrollment` whenever `trusted_proxies` is set or `public_base_url` names a host other than `localhost` or a loopback address, even on a loopback listener (ADR 0005 Decision 20; a loopback origin does not force it); otherwise `open` for a loopback address or a Unix socket, `enrollment` for any other. |
| `session_lease_seconds` | 60 | 5 to 3600 (delivery-03). |
| `session_retention_hours` | 24 | 1 to 720 (delivery-03). |
| `max_sessions_per_identity` | 10 | 1 to 100 live sessions per identity (delivery-47). Each replica enforces its own value. Lowering it leaves current sessions open. More active sessions can increase contention for the identity lock. Inbox sends, credential resets and retirement may need a retry when queued work exceeds the five-second lock wait. Decision 55 separately bounds concurrent requests on each replica. |
| `watch_max_seconds` | 50 | 1 to 3600 (delivery-31). Arming extends the session lease through the requested timeout plus the session lease period. After an early answer, the session can stay live up to this many extra seconds (delivery-36). |
| `catchup_max_age_hours` | 24 | 1 to 8760 (delivery-38). |
| `catchup_max_messages` | 100 | 1 to 10000 (delivery-41). |
| `max_subscriptions_per_identity` | 10 | 1 to 100 subscriptions to live channels per identity, excluding its own inbox and the tag feed (delivery-45). Each replica enforces its own value. A client can add subscriptions up to the highest limit among the replicas it can reach. To lower the limit, change it on every replica. Existing subscriptions remain. Raising the limit can make each receive hold the identity lock longer. When the number of queued sessions times the worst-case hold exceeds `LockWait`, inbox sends, credential resets and retirement can time out and need a retry. |
| `idempotency_retention_hours` | 24 | 1 to 720 (api-51). |
| `bootstrap_file` | none | The path of the bootstrap file (identity-61). |
| `public_base_url` | none | The server's public origin and its issuer identifier (identity-29): an `https` URL, or an `http` URL with a loopback host, with a host and no credentials, query or fragment, and an empty path or `/` (stored without the trailing slash). Unset, the issuer is the listener's origin only when `listen` is one loopback TCP address and TLS is off; otherwise the server does not start. It is never taken from a request. |

`set_channel_retention` stores and returns a channel's retention periods, but the
server does not delete anything by age yet: a database keeps growing until
channels are deleted.

To end a project, an administrator calls `mark_scope_done`, then `retire_scope`,
which cannot be undone: it retires the scope's agents and deletes its channels
in one step of at most 60 seconds. A request that runs out of time answers
`unavailable` and changes nothing; retire some of the scope's agents with
`retire_identity` first, then try again. A reverse proxy needs a response
timeout above 60 seconds for this call. While it runs, arming a watch, opening
or closing a session, and creating channels or scopes may answer `unavailable`;
clients try again.

Before retiring a scope, remove its entries from the bootstrap file. The server
refuses to start when the file still names a channel of a retired scope.

An ACL change counts against `rate_write_bytes_per_minute` with the size of the
ACL before and after it. To cut off an agent at once, whatever the limit, retire
it with `retire_identity`.

The server cannot create human identities yet, and only a human can call
`restore_memory` or `clear_memory_flag`. Until it can, a pruned memory stays
hidden from agents. Pruning deletes nothing. To turn a pruning rule off, set
either of its two `memory_*` values to 0.

A replica holds up to 16 watches per identity and 4096 in total. At either
limit it refuses another affected watch with a retryable 503 `unavailable`
(`server busy`). A half-open connection keeps its slot until the watch
ends or the server detects the disconnect. During arming, the usual
per-identity request limits also apply (one or two concurrent requests,
with 429 on refusal). A watch releases its request slot once arming
commits.

**shortcut:** The 3-second wake bound (delivery-35) requires unsaturated
fan-out slots. Each replica runs at most one group per slot, with
`max(1, db_max_open_conns / 4)` slots. At the maximum poll interval the
500 ms interval, 250 ms poll read and 2-second merge window leave 250 ms
for queueing, any overrun in detection, final reads and the response.
Revisit scheduling if a deployment measures more than 250 ms waiting
for a slot (calibration #226).

**shortcut:** Arming a watch and successfully resuming a session both
update one shared watch counter across all replicas. A burst of clients
rearming after a broadcast can exceed the five-second lock wait. The
4096 limit bounds outstanding watches, with no guarantee that all of
them can rearm at once. Revisit the counter if bursts cause lock timeouts
for arms, resumes, closes or retirements (measurement #226).

The replicas of one deployment are expected to share `inboxes`,
`channel_creation` and `registration` (identity-10). Each replica records its
values in the database at start. A replica whose value differs from the
recorded one logs one line per setting at error level with `audit` true,
naming the setting, the recorded value (`recorded`) and its own (`mine`); it
keeps running, and its value becomes the recorded one, so a rolling change
logs once. Alert on that line (error level, `audit` true, a `setting` and
`recorded` and `mine` attributes): a replica whose `registration` differs
serves its own mode until its configuration is fixed, so the replicas of one
deployment accept registrations under different rules meanwhile.

A configured `registration: open` is honored on any server, but a server that
is not purely local (a `listen` address that is not loopback or a Unix socket,
a `public_base_url` that is not a loopback origin, or `trusted_proxies` set)
logs one `warn` line at start naming `registration` and the respects
(`not_local`) that are not local. The default cannot see one case: a proxy on
the same host that rewrites `Host` to a loopback name, with neither
`public_base_url` nor `trusted_proxies` set, looks purely local, so the default
stays `open`. Such a deployment sets `registration: enrollment`, or one of
those two settings, itself.

An agent that registers without a token, or with an enrollment token that names
no scope, is unscoped: it can list every identity and reach every channel whose
ACL admits it, whichever team the channel belongs to. On a server that several
teams share, set `registration: enrollment` and create each team's enrollment
tokens with `--scope`.

The default `listen` address, 127.0.0.1:8420, is the product's default. On a
machine where another local service already holds that port, set `listen` to
another.

`db_connect` carries no credential. Any text containing "password" is refused
on both engines; on Postgres a `postgres://` URL also refuses any `@`
(see [`internal/config/config.go`](../internal/config/config.go),
`checkConnect`; the `user@` rule is Postgres-only, and Oracle checks "password"
and the descriptor form). An unknown key or
variable is named in the error only when its name is plain; otherwise the
error omits it (`decode` and `Load` in the same file). On Postgres `db_connect`
is a
`postgres://` URL or `key=value` pairs.
**On Oracle it is the service's full connect descriptor**,
beginning with `(`, as the wallet's `tnsnames.ora` gives it for the service:
the server resolves no alias. Every `(ADDRESS=...)` must name `PROTOCOL=TCPS`,
and the session is checked to be TLS after the login. The password comes from
`db_password_file` (one line; one trailing newline is trimmed). Keep the
password file and the TLS key at mode 0600 or 0400, owned by the user the
server runs as: the server refuses to start when their group or others can
access either. For a Docker Compose `file:` secret, set the owner and mode of
the host file; for an `environment:` secret, or in Swarm, set the secret's
`uid` and `mode: 0400` (the default mode is refused). A Kubernetes secret
volume gives a non-root server its files through a group (`fsGroup`), which is
refused too: copy them to a memory-backed `emptyDir` with an init container
that sets the owner and mode 0400. Do not run the server as root to get around
this.

The same mode rule covers the wallet's `cwallet.sso`, the one file of
`db_wallet_dir` the server reads that holds a private key (run `chmod 600` on
it after unzipping the wallet, and mount it as a secret the same way). The
server does not check the file's owner or the directory, so a root-owned
mounted secret that the server can read still works.

**Postgres TLS is required.** `db_connect` must set `sslmode=verify-full`, and
every host in it must be reached over TCP: the server checks the string and
refuses the start otherwise, naming the key (see
[`internal/store/pg/check.go`](../internal/store/pg/check.go), `CheckConnect`,
which `config.Load` calls). A Unix-socket host does not meet the rule, even on
the database's own host; use TCP. `sslrootcert` is optional: a file, or
`system`. With `sslrootcert=system` still write `sslmode=verify-full`. When
`sslrootcert` is absent the driver's default applies: `PGSSLROOTCERT`, then
`~/.postgresql/root.crt`, then the system roots. The CA file is read at start
(each time a connector is built: when the configuration loads, for the store
pool and for the wake poller's pool), so rotating it needs a restart. The server image must ship CA roots for
`sslrootcert=system` or an absent `sslrootcert` (the shipped distroless image
does; a custom image must too).

The keys `db_connect` may hold on Postgres are `host`, `port`, `dbname`,
`sslmode`, `sslrootcert` and `application_name`, each at most once and spelled
exactly. Any other key is refused, in the URL form as well as key=value form:
`passfile`, `service` and `servicefile` (the password comes only from
`db_password_file`), the `ssl` alias, and every other key, including `sslcert`
and `sslkey` (no client certificates), `options` (set per-role settings with
`ALTER ROLE ... SET`), `target_session_attrs`, `hostaddr`, `connect_timeout`
and `default_query_exec_mode`. Connect directly or through a session-mode
pooler, never a transaction-mode one. Write an IPv6 host bare in key=value and
URL query form (`host=::1`), not bracketed (brackets belong only in the URL
authority, `postgres://[::1]`). Name a writer endpoint, not a host list: without
`target_session_attrs` the driver takes the first host that accepts a login,
which can be a standby. A plaintext sidecar (the Cloud SQL Auth Proxy, a local
PgBouncer) does not meet the rule; `db_allow_plaintext` is not the way to make
one work.

**`db_allow_plaintext` is for development.** Set to `true` it lifts only the
`sslmode=verify-full` and TCP rules above (a different `sslmode`, none at all,
or a Unix socket then load); the key allow-list and the credential rules still
apply. It is refused with `db_engine: oracle`, where TCPS is always required.
`AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=true` in the environment can turn it on
like any other key, so it relaxes the TLS rule from the environment too. `serve` and
the `admin` commands each write one warn record before their first database
connection, whatever `log_level` is: `serve` to standard output, `admin`
commands to standard error. The local compose stack sets it because its Postgres
image has no TLS; a deployment never does.

**libpq environment variables** (`PGSSLMODE`, `PGHOST`, `PGPORT`,
`PGSSLROOTCERT` and the rest) are read by the Postgres driver for anything
`db_connect` leaves unset. The driver also reads service files (`PGSERVICEFILE`,
`PGSERVICE`) and the default certificate and password files in the service
user's home directory. The allow-list constrains the connection string only,
not these (issue #30). The service environment must set none of the variables,
and the service user's home must hold no such files.

## The registration access token's window

The setting `registration_token_grace_minutes` (see Configuration) governs the window in which the registration access token that authorized a client update stays valid for repeating it (identity-72). The text below is the design's own, with the owner's remedy, the accepted risks of the two configurations and the recovery sentence ("The owner sees its credential refused and asks an administrator for a reset.").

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
  token ends the old token's window at once (identity-72).
- Either kind, and whenever the response did not arrive: an
  administrator's `reset_credential`.

The second update opens a window of its own, on the token it presented.
That token was delivered only in the first response, so this evicts
someone who held the old token. It does not help against someone who can
read the client's update requests: for a key client, the token in its
latest update request is valid for the full window whatever the client
does, and only the deadline, `reset_credential` or retirement ends it.
With the setting at 0, one update ends the old token, as today.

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
   Clarification (the lead's ruling when the plan was written, not part of
   the design's text): for a `private_key_jwt` client, "always the full window"
   means the token presented in the agent's latest update, and it holds
   absent a reset, a retirement or a later update authorized by the current
   token.
2. **Rotating no longer evicts a token thief at once.** Today an owner
   who suspects that its registration access token has leaked rotates,
   and the thief's copy is dead at the commit. With the window on, the
   thief's copy stays valid after that one update: for a secret client
   until its first server token with the new secret, for a key client
   for the whole window. The owner's remedy is "Rotating because the token may be
   stolen" above:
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
already written run on to their deadlines, at most 15 minutes (the
Configuration row). Until then the two risks above apply.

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

## Bootstrap file

When `bootstrap_file` is set, the server reads the YAML file and applies it in
one database transaction under a database-wide lock before opening the
listener. Multiple replicas starting together serialize on the lock and apply
the file once; any invalid entry or conflict rolls back the entire transaction
and stops the start, naming the failing entry. While a replica is running
bootstrap apply, its transaction holds locks on `lock_rows` (`bootstrap`, and
`admins` when `admins` or `enrollment_tokens` is present) as well as referenced
`scopes` and `identities` rows; peer replicas' `LockCaller` (for identities
named in `admins` or channel ACLs), enrollment-token, administrator, and
scope/channel-prefix paths wait up to 5 seconds on those locks and may answer
with retryable `503` (`unavailable`) during startup.

- **Idempotency and ownership:** Entries created by the bootstrap file are
  recorded in `bootstrap_bindings` and left untouched on later starts, even if
  their values in the file change. The file never adopts an existing scope,
  identity (live or retired), or channel that it did not create: any such name
  collision fails the start. A later start also stops if a bound channel was
  renamed without updating the file, if a bound identity's scope or credential
  kind no longer matches the file, or if an enrollment token's `label` was
  renamed while keeping the same `token_file` (bindings are keyed by label, so
  re-issuing the same token value under a new label fails startup with
  `token value is already in use`).
- **Administrator references:** `admins` entries may name only unscoped
  identities declared in the file. Every start adds any missing `admins`
  reference for a previously bound identity — both when an administrator
  reference was removed and when a file edit adds an `admins` entry for a bound
  identity that never had one — writing an audit warning; removing a bootstrap
  administrator therefore does not survive the next start of any replica. To
  make an administrator removal stick, either remove the entry from `admins` in
  every replica's bootstrap file (or unset `bootstrap_file`), or retire the
  identity (a later start writes an audit warning, skips the reference, and
  continues). To revoke active access immediately without retiring the identity
  or editing files first, run `reset_credential` (which revokes active
  credentials and server tokens while leaving the administrator flag intact and
  issuing a single-use 5-minute reset enrollment token that must be discarded
  or revoked if access should stay revoked). When no live administrator exists
  after start steps complete, the server logs `no administrator exists` at
  `warn` on every start until one exists.
- **Secret and token files:** `secret_file` (`amsec_`) and `token_file`
  (`amenr_`) must point to regular files (or symlinks to regular files)
  containing a single line (one trailing newline trimmed); keep them at mode
  0600 or 0400 (the server refuses one that its group or others can access).
  Agents created by the bootstrap file have no registration access token
  and rotate credentials through `reset_credential`. An agent declared with
  neither `secret_file` nor `jwks` receives a server-generated secret that is
  never returned or logged, so it cannot authenticate until an administrator
  runs `reset_credential`.

## Host administration

The `admin` subcommands run administrative operations directly from a host that
holds the server's runtime configuration file, without needing a server token
(`identity-60`):

```
agentmesh-server admin identity create --config <file> --name <name> [--scope <scope>] [--jwks-file <file>]
agentmesh-server admin identity retire --config <file> --name <name>
agentmesh-server admin identity reset-credential --config <file> --name <name>
agentmesh-server admin enrollment-token create --config <file> --uses <n> [--expires-in <seconds>] [--label <label>] [--identity-name <name>] [--scope <scope>]
agentmesh-server admin enrollment-token list --config <file>
agentmesh-server admin enrollment-token revoke --config <file> --id <id>
agentmesh-server admin admins add --config <file> --name <name>
agentmesh-server admin admins remove --config <file> --name <name>
```

- **Database account, startup check, and pool size:** Unlike `admin schema apply`,
  these commands connect as the runtime user (`db_user` for `serve`) and run
  the same startup checks as `serve` before doing any work. They refuse to run
  if the login owns the schema or if the stored schema version does not match
  the binary, and they never run DDL, bootstrap apply, or backfill. Each
  invocation caps its pool to at most 2 open connections (1 idle) and bounds
  mutating transactions to 15 seconds (also canceled promptly on
  `SIGINT`/`SIGTERM`).
- **Running alongside live replicas:** Replicas do not cache server tokens,
  credentials, or administrator flags: each request reads the current state
  from the database. Changes committed by host commands take effect on the next
  request handled by every running replica without a restart.
- **Output, secrets, and exit status:** Commands that return a record write one
  JSON document in the API's response form to standard output (`admins add` and
  `admins remove` write nothing to standard output). Exit status is `0` when
  done, `1` when refused or failed (with the API problem code on standard
  error), and `2` on usage error. One-time secrets (`client_secret`,
  `registration_access_token`, enrollment token values) are printed only to
  standard output after commit and never to standard error or audit lines. If
  the commit outcome is unknown (for example after a lost connection during
  commit), no secret is printed; standard error reports that the commit outcome
  is unknown along with the allocated numeric ID when available so you can
  inspect state before retrying. If writing standard output fails after commit,
  standard error reports that the change committed and the secret cannot be
  recovered (run `admin identity reset-credential`, or revoke the token ID from
  the audit log and create a new token).
- **Audit durability on standard error:** Every changing host command that
  passes argument parsing writes one JSON audit line (`level: "info"`,
  `audit: true`, `actor: "host"`, `os_uid`, `operation`, `target`, `outcome`,
  and, for a command that names an identity, `target_name`, the name
  as typed; its `target` is the identity id, as in the API's audit lines, and
  empty when the name did not resolve or nothing was created) to standard error on
  both success and failure/refusal, regardless of `log_level`
  (`enrollment-token list` is read-only and writes no audit line; failures
  during configuration load, store open, or `CheckStartup` exit before the
  command runs and write no audit line). Standard error also carries non-audit
  diagnostics such as plaintext warnings and problem summaries, so audit
  consumers must filter on `"audit": true`. Because the server has no durable
  audit table (`log-05`), capture and ship standard error (for example via a
  wrapper or system journal) when running host commands so host actions remain
  in your audit trail.
- **Last-administrator exemption and zero-admin recovery:** `admin identity
  retire` and `admin admins remove` are exempt from the last-administrator
  guard (`identity-43`) and may retire or demote the last live administrator.
  If no live administrator exists (for example after removing or retiring the
  last one), restore administrator access from the host without any API token
  using `agentmesh-server admin admins add --config <file> --name <name>`.
- **Paged enrollment-token listing:** `admin enrollment-token list` walks all
  pages across separate `READ COMMITTED` queries rather than a single snapshot
  transaction. A token committed concurrently with an ID lower than the current
  page cursor may not appear in that run, and mutable fields (`uses_left`,
  `revoked_at`) may reflect slightly different points in time across pages.
- **JWKS files:** `--jwks-file` is capped at 64 KiB before JSON parsing and is
  validated with the same strict JWKS rules as the API (`1` to `10` Ed25519 or
  P-256 public keys, no private fields or unknown members).

## Retiring an administrator

Retiring an identity (`POST /v1/identities/{id}/retire` or `agentmesh-server
admin identity retire --config <file> --name <name>`) revokes its
credentials, registration access tokens, server tokens, and any pending
enrollment tokens bound to that identity (`identity-57`). It does **not**
automatically revoke unbound enrollment tokens, or tokens bound to other
identities, that a retired administrator previously created (ADR 0005 Decision
61). After retiring a
compromised or departing administrator, query the audit log for
`operation="create_enrollment_token"` lines with that administrator as `actor`
to list the token IDs it created (each line records the numeric token ID in the
`target` field), inspect remaining active tokens with
`GET /v1/enrollment-tokens` (or `agentmesh-server admin enrollment-token list`),
and revoke any unwanted tokens by hand (`POST /v1/enrollment-tokens/{id}/revoke`
or `agentmesh-server admin enrollment-token revoke --id <id>`).

## TLS and the listener rule

The server terminates TLS (1.2 or newer) from `tls_cert_file` and
`tls_key_file`. Plain HTTP is allowed only on a listener bound to a loopback
IP (`127.0.0.0/8`, `::1`, judged on the parsed address) or on a Unix socket;
any other plain listener fails the start. The rule has no exception.

The Host check (api-35, ADR 0005 Decision 8) covers plain-HTTP loopback
listeners only. A listener with TLS, including one on a wildcard address such
as `0.0.0.0` (a plain listener there does not start), does not check `Host`, so
a connection that reaches `127.0.0.1` through it is not covered.

A Unix socket is created with mode 0600 and guarded by a lock file next to it
(`<path>.lock`), so two servers cannot take the same path. A socket nothing
listens on is replaced. The check and the replacement are not atomic, so the
socket's parent directory must be writable only by the service user.

The Unix socket serves local clients only (ADR 0004). Every Unix-socket peer
shares one api-32 bucket (the key `unix`), chosen before `trusted_proxies` or
`X-Forwarded-For` is read. A reverse proxy must connect over TCP and be listed
in `trusted_proxies`; a proxy on the socket is not supported, and its clients
would all share that one bucket. A proxy on the same host is listed as
`127.0.0.1/32` (or `::1/128`); then any local process that can reach the TCP
listener can choose its own api-32 source address through `X-Forwarded-For`.

## Rate limits

Limits are counted by each replica in memory (api-33): with N replicas the
effective limit is up to N times the setting, and a restart clears the counts.

- The authentication endpoints (token, revocation, registration, and client
  update) limit every
  attempt per source address (`rate_auth_per_minute`). The source address is
  the TCP peer unless the peer is in `trusted_proxies`, in which case it is the
  rightmost `X-Forwarded-For` entry that is not itself a trusted proxy
  (IPv6 addresses count per /64). List only the proxies' own addresses, never
  a wider prefix, and make the proxy append the peer address it sees rather
  than pass a client's header through unchanged. A proxy absent from
  `trusted_proxies` puts every client behind it in one bucket, as Docker's
  gateway does for the local stack, which therefore never trusts the gateway.
  Each `X-Forwarded-For` entry must be a bare IP address: a proxy that writes
  `address:port` or a bracketed IPv6 address makes the entry unreadable, and
  all its clients then share the proxy's own bucket.
  Bearer authentication has no api-32 bucket: nobody is locked out of a server
  token by earlier failures.
- For operations that take a body: no body is read before authentication on an
  operation that takes a bearer. The OAuth endpoints (`issueToken`,
  `revokeToken`, `registerClient`, and `updateClient`) read at most
  `min(65536, max_request_bytes)` bytes (`OAuthBodyBytes`, api-20), under
  api-32's limit per address and a 30-second body read deadline
  ([`internal/middleware/bounds.go`](../internal/middleware/bounds.go),
  `BodyLimit` and `DefaultBodyReadTimeout`); other body-taking operations read
  up to `max_request_bytes`.
- `max_request_bytes` bounds the payload admitted for a request, not the
  memory it takes: the reader can hold one byte more, and a growing buffer has
  spare capacity. Size the process with headroom.

## Database sessions and server-token lookups

One replica uses `db_max_open_conns` sessions for requests plus one for the
wake poller (a pool of its own), that is `db_max_open_conns + 1`
(see [`internal/store/wake/wake.go`](../internal/store/wake/wake.go): `Start`).
`admin schema apply` opens a pool of its own; it normally pins one session and
may take one more for a release after a
failure; replicas are stopped meanwhile (see "Applying the schema"). Over the
replicas that are running, the sum must stay under the database's session
limit. The Always
Free ADB allows 30 simultaneous sessions (Oracle's documentation); a paid ADB's
limit scales with its ECPUs, and Postgres' is `max_connections` less the slots
reserved for superusers (`superuser_reserved_connections`) and, from Postgres
16,
those reserved for roles with `pg_use_reserved_connections`
(`reserved_connections`). `docs/test-databases.md` has the sessions the test
suites use.

Leave room in Postgres `max_connections` for sessions still shutting down.
The pool can reuse a discarded connection's slot before its backend exits.

Server-token lookups (api-34) are bounded to half the pool, rounded down
(`db_max_open_conns / 2`). A request that cannot get a lookup slot within 500
ms is answered 503 `server busy` (retryable), and nobody is locked out. With
`db_max_open_conns` at its minimum of 2, the semaphore caps lookups at one;
no connection is reserved, so other work can hold both connections and a
lookup then waits for one.

When the database refuses the server's own login (a wrong, expired or expiring
password, or a locked account), requests that need a new connection answer 503
and the log has an `error` line with the class `LoginRefused` and the
database's code. The server then tries no login for 5 minutes, and after that
at most 2 per connection pool before the next wait, so traffic does not use up
at once the 10 failures after which Oracle's default profile locks the account
for a day. The request pool and the wake poller (one login at a time) count
apart, and so does each replica: a wrong password left in place still locks
the account, in about 15 minutes with one replica, about 5 with two or three,
and at once with four.
Logins resume up to 5 minutes after a fix made in the database; restarting the
server resumes them at once. To change the database password, stop every
replica, change it, update `db_password_file`, and start them again. After
ORA-28000, unlock the account once no replica has the old password.

A wrong password under a restart loop can lock the runtime user (ORA-28000 on
Oracle). The local compose stack never restarts the server by itself
(`restart: "no"`). Under any supervisor, set a restart backoff.

A credential reset or retirement that fails with "delivery: session cleanup exceeds limit" means the unclosed-session cap was broken. Escalate it.

## When the database stops answering

On Oracle the server bounds every database call by its context. go-ora
answers an ended context with a break and then reads the reply with no
deadline, so on a database that has gone silent a call would outlive its
deadline by minutes. The server therefore ends a call that is still running
`store.AbortGrace` (1.5 s) after its context ended: it closes that session's
sockets, the call fails as a lost connection, and the pool discards the
session. Each abort logs one `warn` line, `store: aborted a call past its
grace`, with the engine and the kind of call (never SQL or error text); the
poller's outage line repeats every minute while the outage lasts, with the
number of failed polls and the outage's age. The cost: a database that is
only slow turns each canceled call that outlasts the grace into a discarded
session and a fresh login. A burst of these lines means the database is
answering too slowly, not that the server is misbehaving. On Postgres, pgx
sets a socket deadline when a context ends. After a failed rollback or an
unknown commit outcome, the store waits up to 1.5 seconds per attempt for
pgx cleanup after discarding the connection.

Closing the client's sockets does not end the Oracle server session by
itself. Measured on the Oracle test database (one sample per case): once the
client had closed its sockets, another session could lock a row the orphaned
session held within about 0.1 to 0.6 seconds, whether the client had first
been frozen and then aborted or had closed its sockets cleanly; in a timed
20-cancellation repeat, 19 probes succeeded immediately and the slowest release
confirmed in 364 ms (well below the 5-second `store.LockWait` bound). A
client-side `EXPIRE_TIME` in the connect descriptor made no difference (133 ms
against 135 ms).

Not measured: a peer that sends nothing at all, with no FIN or reset reaching
the server. There the orphaned server session keeps its locks, and counts
against the database's session limit, until the server's own dead-connection
detection finds it. If a proxy or firewall can silently drop a connection,
enable Oracle server-side dead connection detection with a short probe
interval. On a self-managed Oracle Database the
server's `sqlnet.ora` parameter `SQLNET.EXPIRE_TIME` (minutes; 0, off, is the
default; Oracle's documentation recommends 10 and describes it as intended
primarily for the database server) sets how often the server probes its
connections. A client-side setting does not shorten the server's wait. What
Autonomous Database does with this setting was not checked; see its
documentation.

## Kubernetes

When service links are enabled (the Kubernetes default), a Service that exists
when the pod starts adds variables named after it (upper case, dashes as
underscores, then `_SERVICE_HOST`, `_SERVICE_PORT` and the like) to the pods
of its namespace. A Service named exactly `agentmesh-server`, or one whose
name begins `agentmesh-server-`, gives variables that begin with the server's
own prefix `AGENTMESH_SERVER_` (for example `AGENTMESH_SERVER_SERVICE_HOST`),
so the start fails with an unknown variable (fail-closed). Anyone who can
create such a Service in the namespace can stop the next start the same way.
Set `enableServiceLinks: false` in the pod spec, which closes both.

## The image version

`agentmesh-server version` prints the version the image was built with:
`docker build -f deploy/Dockerfile --build-arg VERSION=<v> .` (letters,
digits and `. _ + -` only; anything else fails the build). Without the
argument it prints `dev`, the value `cmd/agentmesh-server/main.go` declares.

## The local compose stack

`scripts/dev-up.sh` builds the image and starts Postgres, a one-shot schema
apply and the server with TLS at `https://localhost:8421`; `make dev-up-test`
is its smoke test; it leaves the stack up, and `make dev-down` stops it.
With the Compose and Docker versions tested (Compose 5.8.1, Docker Engine
29.10.1), Compose copies a secret taken from `environment:` into the
container's writable layer (not a tmpfs; `docker diff` lists the file), so the
owner's password stays on the
Docker VM's disk in the exited schema-apply container until
`scripts/dev-down.sh`
removes it. The server container cannot reach that file.

## The release check

`make release-check` runs every suite once: lint, generate-check, unit, vuln,
the store suite on both engines (which also compares the two applied catalogs),
the API suite on Postgres, the store and API suites on Postgres once more under
the race detector (not on the ADB: go-ora has a known race), the CATS gate and
the API suite again on the ADB, the unit tests in a Linux container of the
pinned Go image, the image build and the compose smoke test (`make dev-up-test`, which leaves the
stack up).

The Linux pass runs over a snapshot built from git objects: the real index
plus the working changes (`git add -A` in a temporary index over a disposable
object database, so the repository's object store is not written). It holds
tracked files with their uncommitted changes and untracked files that are not
ignored, never the ignored ones. A submodule or nested repository with a
commit is an empty directory in it; an untracked nested repository with no
commit makes the snapshot fail (closed). So does an index the copy cannot
mirror: an entry marked assume-unchanged or skip-worktree, a split index
(as git reports it, or `core.splitIndex` set true or to a non-boolean) or an
unmerged entry; the message
names the paths and the way to clear it. The extracted files are compared with
the tree's list, and any difference (an `export-ignore` attribute, say) fails
the run.

Each step starts from a cleared environment: only `PATH`, `HOME`, `USER`,
`LOGNAME`, `TMPDIR`, `LANG`, `LC_ALL`, `TERM`, `SHELL`, `DOCKER_HOST`,
`DOCKER_CONTEXT`, `DOCKER_CONFIG`, `XDG_CONFIG_HOME` and the Go settings
`GOPATH`, `GOROOT`, `GOCACHE`, `GOMODCACHE`, `GOTOOLCHAIN`, `GOPROXY`,
`GOSUMDB`, `GONOSUMDB`, `GONOPROXY`, `GOPRIVATE`, `GOENV` and `GOTMPDIR` pass
through (so a `GOPROXY` stays in force), `GOFLAGS` is `-count=1` (`-race`, on the
make command line, for the two race steps), and the
engine selection is on the make command line. Everything else is cleared,
among it `MAKEFLAGS`, `STORE_PKGS`, every `AGENTMESH_*` variable,
`HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `NO_PROXY` and `SSL_CERT_FILE` and
`SSL_CERT_DIR`. Clearing the proxy variables does not force traffic through a
proxy: a site that requires all traffic through one enforces that in its
network configuration. The runner fixes the step list, the engine assignments
and the test flags: nothing exported or passed to the outer `make` changes
those. It does not neutralize `PATH`, `GOENV`, `GOPROXY` and the other
allow-listed settings, which pass through and can change what a step does. The
run's logs go to a fresh
directory under `.local/test-out/release-check/` (mode 700; every directory of
the path, `.local`, `.local/test-out` and `release-check`, must be a real
directory owned by you, not writable by group or others, and never a symlink),
and only a summary prints: on a failure the
step, its exit status, its duration and its log path, never the log's text.
One lock per user, `~/.keys/.agentmesh-release.lock`, is held for the whole run
and never taken over; a second run, in any checkout, is refused naming it. A
lock left by a killed run is removed by hand once no run is active.
