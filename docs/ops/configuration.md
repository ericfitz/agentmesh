# Configuration reference

`agentmesh server` and `agentmesh server admin` read one set of settings. The tables below are checked against `config.Settings()` and `config.Default()` by `go test ./internal/server/config/` (`docs_test.go`): a missing, duplicated or unknown row, a wrong environment name, type or default fails the test.

## Precedence

Later wins:

1. the built-in defaults;
2. the JSON file named by `-config`;
3. environment variables: the prefix AGENTMESH_SERVER_ plus the upper-cased setting name (`token_lifetime_seconds` is `AGENTMESH_SERVER_TOKEN_LIFETIME_SECONDS`);
4. flags.

Flags:

- `-config FILE`: the JSON file. It is an error if it does not exist.
- `-listen ADDR`: `host:port` or `unix:<path>` (server only; `server admin` rejects it).
- `-registration MODE`: `open` or `enrollment` (server only).
- `-sqlite PATH` and `-postgres DSN`: exactly one is required.
- `-set name=value`: any setting, repeatable. It wins over the dedicated flag for the same name.

A configuration problem exits 2 with a message that names the offender; a store that will not open exits 1. An environment variable whose name is not a setting, a file member that is not a setting, a repeated member and a member whose case differs from the setting name (`Listen`) are all rejected, as is `null`.

`server admin` uses the same sources and needs only the store (`sqlite` or `postgres`); it ignores `listen` and `registration`. The `ca` and `signing-key` commands also need the trust settings below.

### The JSON file

One JSON object whose members are setting names, matched exact-case. `deploy/config.example.json` is a working file:

```json
{
  "listen": "0.0.0.0:8420",
  "sqlite": "/data/agentmesh.db",
  "registration": "enrollment",
  "root_certificate_file": "/ca/root.pem",
  "intermediate_key_file": "/ca/intermediate.key",
  "installation_name": "agentmesh-example"
}
```

The three trust members name files that must exist (`signing-keys.md`, "A first start"); the file is JSON, so the comment is here: `/ca` is where `deploy/docker-compose.yml` mounts the CA files.

### Lists in the environment and in `-set`

`issuers` and `default_acl` are JSON text (a JSON array) in the environment and in `-set`:

```sh
AGENTMESH_SERVER_DEFAULT_ACL='[{"identity":"everyone","permissions":["read"]},{"identity":"<creator>","permissions":["read","write","admin"]},{"identity":"admins","permissions":["admin"]}]'
```

```sh
AGENTMESH_SERVER_ISSUERS='[{"name":"corp","issuer":"https://idp.example.com","jwks_uri":"https://idp.example.com/keys","audience":"agentmesh","algorithms":["ES256"],"claims":{"email":"email","email_verified":"email_verified","groups":"groups","subject":"sub"},"human_token_lifetime_seconds":900}]'
```

## Settings

Columns: setting, environment variable, type, default, bounds (inclusive; from `config.Validate` and `core.Validate`), meaning. A default of `(unset)` is the empty string; the defaults of `issuers` and `default_acl` are described below the table.

| Setting | Environment variable | Type | Default | Bounds and meaning |
| --- | --- | --- | --- | --- |
| `listen` | `AGENTMESH_SERVER_LISTEN` | string | `(unset)` | Required to serve (no default port). `host:port`, or `unix:<path>` (mode 0600). A loopback, unix or all-loopback-hostname address is local; anything else (including `0.0.0.0` and an empty host) is not, which decides the default `registration` and whether `issuer` must be set. |
| `registration` | `AGENTMESH_SERVER_REGISTRATION` | string | `(unset)` | `open` or `enrollment`. Unset means `open` on a local listener and `enrollment` otherwise. |
| `sqlite` | `AGENTMESH_SERVER_SQLITE` | string | `(unset)` | Database file. Exactly one of `sqlite` and `postgres`. A new file is created with mode 0600. |
| `postgres` | `AGENTMESH_SERVER_POSTGRES` | string | `(unset)` | Postgres DSN. The database needs a UTF-8 ctype. |
| `issuer` | `AGENTMESH_SERVER_ISSUER` | string | `(unset)` | Absolute `http` or `https` URL with no path, query, fragment or trailing slash. Unset means `http://<bound address>`, which is wrong behind a proxy or in a container: set it on every non-local server. Required for a unix socket. Replicas must share it. |
| `token_lifetime_seconds` | `AGENTMESH_SERVER_TOKEN_LIFETIME_SECONDS` | int | `3600` | 1 to 86400, and at most half of `leaf_validity_hours` in seconds (`leaf_validity_hours * 1800`; 302400 at the default): the server refuses to start above it (exit 2). A bearer also never outlives the leaf that signed it. Lifetime of a bearer token the server issues. |
| `jwks_refresh_seconds` | `AGENTMESH_SERVER_JWKS_REFRESH_SECONDS` | int | `300` | 10 to 86400. How long an external issuer's key set is cached. |
| `root_certificate_file` | `AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE` | string | `(unset)` | Required at start (server mode). Path of the root certificate the server pins (PEM, one CA certificate). An expired root stops the start (exit 2). Every replica needs the same content, not the same path. See `signing-keys.md`. |
| `intermediate_key_file` | `AGENTMESH_SERVER_INTERMEDIATE_KEY_FILE` | string | `(unset)` | Path of the intermediate key (PKCS#8 PEM, mode 0600 or owner-only; `server admin ca csr` creates it when it is missing). Exactly one of this and `intermediate_key_uri` is required at start. Deliver the same file to every replica, for example as a mounted secret. |
| `intermediate_key_uri` | `AGENTMESH_SERVER_INTERMEDIATE_KEY_URI` | string | `(unset)` | Key URI of an external intermediate signing key; the scheme is one of `awskms`, `gcpkms`, `azurekms` or `hashivault`. Error messages name the key, never the URI. Exclusive with `intermediate_key_file`. The backends are build-tagged (`signing-keys.md`). |
| `leaf_validity_hours` | `AGENTMESH_SERVER_LEAF_VALIDITY_HOURS` | int | `168` | 2 to 720. W, the validity of a server leaf certificate: each process makes a leaf at start and a new one at W/2. `token_lifetime_seconds` and every issuer's human token lifetime (900 when unset) must not exceed half of it in seconds (`leaf_validity_hours * 1800`); the server refuses to start otherwise (exit 2). |
| `installation_name` | `AGENTMESH_SERVER_INSTALLATION_NAME` | string | `(unset)` | Required at start (server mode). Name of this installation in its certificates: 1 to 64 characters of `a` to `z`, `0` to `9`, `.` and `-`, starting with a letter or digit. It is the subject common name of the intermediate certificate, and each installation under one root needs a name of its own (`signing-keys.md`). Every replica needs the same name. |
| `issuers` | `AGENTMESH_SERVER_ISSUERS` | JSON list | `(see below)` | Corporate token issuers, whose tokens are exchanged for agentmesh bearers (Decision 57, federated identity spec 5.1). Per entry: `name` (required, unique; the handle `users add -issuer` uses), `issuer` and `jwks_uri` (absolute URLs), `audience` (required), `algorithms` (any of `EdDSA`, `ES256`, `RS256`; empty means all three), `claims` (optional object `email`, `email_verified`, `groups`, `subject` naming the token claims to read; defaults `email`, `email_verified`, `groups`, `sub`), `human_token_lifetime_seconds` (0 or unset means 900; 1 to 86400, and at most `leaf_validity_hours * 1800`), `trust_unverified_email` (boolean, default `false`: when `true` the verified-email check below is skipped for this entry, and the server logs a warning at start naming the entry). |
| `default_acl` | `AGENTMESH_SERVER_DEFAULT_ACL` | JSON list | `(see below)` | ACL of a new channel when its creator gives none (Decision 88). |
| `channel_creation` | `AGENTMESH_SERVER_CHANNEL_CREATION` | string | `"open"` | `open` (any registered identity) or `admins` (Decision 93). |
| `receipt_retention_minutes` | `AGENTMESH_SERVER_RECEIPT_RETENTION_MINUTES` | int | `60` | 1 to 1440. How long the idempotency receipt of a mutation is kept. |
| `session_retention_hours` | `AGENTMESH_SERVER_SESSION_RETENTION_HOURS` | int | `72` | 1 to 8760. How long a lapsed session is kept so it can be resumed. |
| `send_messages_per_second` | `AGENTMESH_SERVER_SEND_MESSAGES_PER_SECOND` | int | `100` | 1 to 10000. Per-identity send rate (Decision 86); per process, see `deploy.md`. |
| `send_kib_per_second` | `AGENTMESH_SERVER_SEND_KIB_PER_SECOND` | int | `1024` | 64 to 65536. Per-identity send bandwidth; per process. |
| `message_retention_hours` | `AGENTMESH_SERVER_MESSAGE_RETENTION_HOURS` | int | `168` | 1 to 8760. Age at which ordinary messages are deleted. |
| `tombstone_min_hours` | `AGENTMESH_SERVER_TOMBSTONE_MIN_HOURS` | int | `72` | 72 to 720. Minimum age before a tombstone is purged. |
| `task_expiry_hours` | `AGENTMESH_SERVER_TASK_EXPIRY_HOURS` | int | `720` | 0 to 87600. 0 disables the rule. |
| `memory_expiry_hours` | `AGENTMESH_SERVER_MEMORY_EXPIRY_HOURS` | int | `8760` | 0 to 87600. Memories not accessed for this long are tombstoned; 0 disables the rule. |
| `empty_channel_reap_hours` | `AGENTMESH_SERVER_EMPTY_CHANNEL_REAP_HOURS` | int | `24` | 1 to 8760. Age after which an ordinary channel with no messages and no subscriber that has a live or resumable session is deleted (the Slack bridge's subscription never counts). |
| `scope_idle_hours` | `AGENTMESH_SERVER_SCOPE_IDLE_HOURS` | int | `336` | 1 to 8760. A scope with no message on any of its channels, in either direction, for this long is retired with everything in it (a bridged Slack channel is archived first). |
| `status_history_count` | `AGENTMESH_SERVER_STATUS_HISTORY_COUNT` | int | `20` | 1 to 1000. How many statuses each agent keeps, its current one included; older ones are deleted at its next status. |
| `status_offline_hours` | `AGENTMESH_SERVER_STATUS_OFFLINE_HOURS` | int | `24` | 0 to 720. How long an offline agent stays on the agent status list after its last status; 0 lists only agents with a live session. A live agent is always listed. |
| `session_lease_seconds` | `AGENTMESH_SERVER_SESSION_LEASE_SECONDS` | int | `90` | 1 to 86400. A session's lease; open, receive and watch extend it. |
| `lease_skew_seconds` | `AGENTMESH_SERVER_LEASE_SKEW_SECONDS` | int | `5` | 0 to 300. Grace added to a lease before the session counts as lapsed. |
| `watch_max_seconds` | `AGENTMESH_SERVER_WATCH_MAX_SECONDS` | int | `50` | 1 to 240. Cap on a watch (long-poll) timeout; a proxy must allow at least this long. The spec's `maximum` for the watch `timeout` is 240 (`core.WatchSecondsCeiling`, equal to `bus.MaxWatchTimeout`): a request above 240 is refused with `validation`; above the configured value and within 240 the server clamps. |
| `watch_merge_seconds` | `AGENTMESH_SERVER_WATCH_MERGE_SECONDS` | int | `2` | 0 to 60. Window in which a wake merges further messages. |
| `maintenance_interval_seconds` | `AGENTMESH_SERVER_MAINTENANCE_INTERVAL_SECONDS` | int | `60` | 1 to 3600. Maintenance tick period. |
| `max_message_kib` | `AGENTMESH_SERVER_MAX_MESSAGE_KIB` | int | `64` | 1 to 1024. Largest message. The ceiling 1024 (`core.MessageKiBCeiling`) is the spec's `maxLength` of the content fields (1048576 bytes): content above it is refused with `validation`, content above the configured value and within the ceiling is refused by the core. |
| `receive_default_count` | `AGENTMESH_SERVER_RECEIVE_DEFAULT_COUNT` | int | `100` | 1 to 1000, and at most `receive_max_count`. |
| `receive_max_count` | `AGENTMESH_SERVER_RECEIVE_MAX_COUNT` | int | `1000` | 1 to 10000. The ceiling 10000 (`core.ReceiveCountCeiling`) is the spec's `maximum` of the `receive` and `history` `count`: a request above 10000 is refused with `validation`; above the configured value and within 10000 the server returns at most the configured value. |
| `result_default_kib` | `AGENTMESH_SERVER_RESULT_DEFAULT_KIB` | int | `64` | 1 to 4096. Default size cap of a history or task result. |
| `sqlite_budget_mib` | `AGENTMESH_SERVER_SQLITE_BUDGET_MIB` | int | `2048` | 64 to 1048576. Used file bytes of the SQLite database above which the budget backstop deletes (see "Retention and the budget backstop" below). Enforced on SQLite; `postgres_budget_mib` is its counterpart on Postgres, and the setting of the other engine is accepted and has no effect. |
| `postgres_budget_mib` | `AGENTMESH_SERVER_POSTGRES_BUDGET_MIB` | int | `2048` | 64 to 1048576. Logical size (the bytes of every row eviction can delete, with a fixed per-row overhead) above which the budget backstop deletes, on Postgres. Disk use is a multiple of it; `GET /v1/health` reports the ratio. |
| `idle_window_hours` | `AGENTMESH_SERVER_IDLE_WINDOW_HOURS` | int | `168` | 72 to 8760 (not below the 72-hour tombstone floor). Under space pressure, a task list or memory with no new message, task change or read for this long may be deleted. |
| `cleanup_free_percent` | `AGENTMESH_SERVER_CLEANUP_FREE_PERCENT` | int | `25` | 5 to 90. How far below the engine's budget (`sqlite_budget_mib` or `postgres_budget_mib`) an eviction sweep goes. |
| `embedding_endpoint` | `AGENTMESH_SERVER_EMBEDDING_ENDPOINT` | string | `(unset)` | Absolute URL of an embeddings API. When set, `embedding_model` is required. |
| `embedding_model` | `AGENTMESH_SERVER_EMBEDDING_MODEL` | string | `(unset)` | Model name sent to the endpoint. |
| `embedding_api_key_file` | `AGENTMESH_SERVER_EMBEDDING_API_KEY_FILE` | string | `(unset)` | File holding the API key. At most one of this and `embedding_api_key_env`. A blank key is refused at start. |
| `embedding_api_key_env` | `AGENTMESH_SERVER_EMBEDDING_API_KEY_ENV` | string | `(unset)` | Name of the environment variable that holds the API key (it must be set when named). A blank key is refused at start. |
| `embedding_query_timeout_seconds` | `AGENTMESH_SERVER_EMBEDDING_QUERY_TIMEOUT_SECONDS` | float | `10` | 0.1 to 120. Time allowed to embed a search query. |
| `inspection_endpoint` | `AGENTMESH_SERVER_INSPECTION_ENDPOINT` | string | `(unset)` | URL of the write inspector (a webhook). `https`, or `http` only on a loopback host (`localhost`, `127.0.0.0/8`, `::1`); no credentials in the URL. Unset means no inspection. See `inspection.md`. |
| `inspection_api_key_file` | `AGENTMESH_SERVER_INSPECTION_API_KEY_FILE` | string | `(unset)` | File holding the bearer token sent to the inspector. At most one of this and `inspection_api_key_env`; either needs `inspection_endpoint`. A blank key is refused at start. |
| `inspection_api_key_env` | `AGENTMESH_SERVER_INSPECTION_API_KEY_ENV` | string | `(unset)` | Name of the environment variable that holds that token (it must be set when named). A blank key is refused at start. |
| `inspection_timeout_seconds` | `AGENTMESH_SERVER_INSPECTION_TIMEOUT_SECONDS` | float | `5` | 0.1 to 60. Time allowed for one inspection, the whole call. |
| `inspection_on_failure` | `AGENTMESH_SERVER_INSPECTION_ON_FAILURE` | string | `"closed"` | `closed` refuses a write the inspector could not judge (retryable `unavailable`); `open` writes it uninspected. |
| `inspection_notice_ttl_seconds` | `AGENTMESH_SERVER_INSPECTION_NOTICE_TTL_SECONDS` | int | `300` | 120 to 86400. An `inspection` notice that no failing replica has rewritten for this long no longer counts toward `degraded`. |
| `slack_app_token_file` | `AGENTMESH_SERVER_SLACK_APP_TOKEN_FILE` | string | `(unset)` | File holding the Slack app-level token (`xapp-`, scope `connections:write`) for Socket Mode. Set together with `slack_bot_token_file` or not at all; neither set means the Slack bridge is off. See `slack-bridge.md`. |
| `slack_bot_token_file` | `AGENTMESH_SERVER_SLACK_BOT_TOKEN_FILE` | string | `(unset)` | File holding the Slack bot token (`xoxb-`) for the Web API. Every replica needs both files to serve bridge calls. |
| `slack_archive_after_done_hours` | `AGENTMESH_SERVER_SLACK_ARCHIVE_AFTER_DONE_HOURS` | int | `168` | 1 to 8760. How long after its scope is marked done a bridged Slack channel is archived (earlier when no human remains in it). |
| `slack_max_message_chars` | `AGENTMESH_SERVER_SLACK_MAX_MESSAGE_CHARS` | int | `3000` | 200 to 3000 (3000 is Slack's limit for a section's text). A longer bus message is cut and ends with a note pointing to agentmesh. |
| `slack_canvas_enabled` | `AGENTMESH_SERVER_SLACK_CANVAS_ENABLED` | bool | `true` | `true` or `false`. Whether every live bridge's Slack channel carries the read-only scope canvas (tasks and memories). Ignored without the token files. See `slack-bridge.md`. |
| `slack_canvas_coalesce_seconds` | `AGENTMESH_SERVER_SLACK_CANVAS_COALESCE_SECONDS` | int | `30` | 5 to 600. How long after the first change the canvas of a scope is rebuilt; changes in the window join one rebuild. |
| `shutdown_delay_seconds` | `AGENTMESH_SERVER_SHUTDOWN_DELAY_SECONDS` | int | `5` | 0 to 60; 0 turns the delay off. On SIGTERM or SIGINT the server answers `GET /v1/health` with 503 `shutting down` (retryable) for this long while every other operation, `GET /v1/discover` included, keeps serving, so a Kubernetes Service stops routing to the replica before the listener closes. Then the listener closes and the drain starts. See "Shutdown" below. |
| `shutdown_timeout_seconds` | `AGENTMESH_SERVER_SHUTDOWN_TIMEOUT_SECONDS` | int | `20` | 1 to 300. How long the drain waits for in-flight requests after the listener closes, before it closes the remaining connections. Open watches end at once when the drain starts, so there is no cross-check against `watch_max_seconds`. See "Shutdown" below. |
| `log_level` | `AGENTMESH_SERVER_LOG_LEVEL` | string | `"info"` | `debug`, `info`, `warn` or `error`. Log records are JSON lines on standard output unless `log_file` is set; see "Logging" below. |
| `log_file` | `AGENTMESH_SERVER_LOG_FILE` | string | `(unset)` | Flag `-log-file`. A file the server writes its log records to instead of standard output (a relative path is made absolute at start). Rotated at 100 MiB, 5 backups, 30 days, not compressed. One process per file. An unwritable path exits 2. |

### Shutdown

On the first SIGTERM or SIGINT the server (1) answers `GET /v1/health` with 503, code `unavailable`, `detail` `shutting down`, `retryable` true, and keeps serving everything else for `shutdown_delay_seconds` (with 0 the step is skipped); (2) ends every open watch with 204 (the answer of a watch that timed out, so clients re-arm against the Service, which routes to another replica) and closes the listener; (3) waits up to `shutdown_timeout_seconds` for in-flight requests, then closes the remaining connections; (4) stops maintenance and the Slack bridge, which release their locks, so another replica takes them without waiting for the lease. A clean shutdown exits 0; a drain that hits the timeout exits 1.

A second SIGTERM or SIGINT at any point skips the rest: the server stops maintenance and the bridge, releases their locks within 5 seconds, and exits 1 at once.

A Kubernetes pod needs `terminationGracePeriodSeconds` of at least `shutdown_delay_seconds` + `shutdown_timeout_seconds` + 5 (30 at the defaults, which is also the Kubernetes default). `deploy.md` has a complete Deployment.

### Logging

The server writes its log records as JSON lines (`time` as UTC RFC 3339 with milliseconds, `level`, `msg` and the attributes) to standard output at `log_level`. The two start-up lines are log records too (issue #76): `agentmesh server listening on ...` (level `info`, attributes `address`, `engine`, `registration`, `issuer`, `leaf`, `leaf_not_after`) and, on a non-local listener with no `issuer`, the `issuer is unset` notice (level `warn`, attribute `issuer`). They are written at any `log_level`, and with `log_file` set they go to the file, not to standard output. Every line of standard output is therefore JSON. Usage text and start-up errors go to standard error, and the exit codes are unchanged (2 for a configuration error, 1 for a runtime error). The host commands (`server admin ...`) keep their store warnings, as text, on standard error, because standard output carries their result.

The client's diagnostic log (`agentmesh mcp`, `agentmesh tui`, `agentmesh-mcponly serve`; ADR 0022) is separate from the server's. Its `AGENTMESH_LOG_FILE` (or `-log-file`) is inherited by every session's `mcp` process, so an explicit file is shared by every process started with that variable. On Windows, once the file reaches 5 MiB, the rotation fails while another process holds it and the writes then fail; on Unix the records interleave but the rotation can still lose records. Per-process paths are recommended (the default `<data dir>/logs/<kind>-<pid>.log`, or a path that carries the process id); the client does not refuse a shared target. An existing explicit file keeps its mode, as the server's `log_file` does.

Keeping, rotating and shipping standard output is the platform's job, not the server's:

- **Docker.** Use the `local` or `json-file` logging driver with `max-size` and `max-file`, so the host's disk does not fill:

  ```yaml
  services:
    agentmesh:
      image: agentmesh:local
      logging:
        driver: local          # or json-file
        options:
          max-size: "50m"
          max-file: "5"
  ```

- **A collector.** Fluent Bit, Vector or the OpenTelemetry Collector can read the container's output (or the service's) and send it to files, object storage, Kafka or a log service, parsing each line as JSON.
- **systemd.** A unit's standard output goes to journald (`journalctl -u agentmesh -o cat` prints the JSON lines); journald's own size and age limits apply.
- **A bare process with `log_file`.** Set `log_file` (flag `-log-file`) and the server writes the records only to that file, nothing from the logger reaches standard output. The server creates the directory (mode 0700) and the file (mode 0600) at start, makes a relative path absolute (an existing file keeps its mode and a restart appends to it), and exits 2 with `log_file "<path>" is not writable: <error>` when it cannot. The file rotates at 100 MiB and keeps 5 backups for at most 30 days, uncompressed; a backup is named `<name>-<timestamp>.<ext>` beside the file. Rotation renames the file, so give every process its own `log_file`: replicas must not share one.

### Telemetry (OpenTelemetry)

The server can export request traces, request metrics and its log records over OTLP/HTTP (ADR 0023, issue #82). It is **off by default**: nothing is exported, no extra goroutine runs and the log path is unchanged until an endpoint is set. It is configured with the standard OpenTelemetry environment variables, not with `AGENTMESH_SERVER_*` settings, and it is read from the process environment only (the file and the flags have no telemetry entries). The client binaries have no telemetry.

- `OTEL_EXPORTER_OTLP_ENDPOINT`: base URL of an OTLP/HTTP collector, for example `http://collector:4318`. Setting it turns on all three signals.
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`: the full URL for one signal; setting only these turns on only those signals.
- `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER`: `otlp` (the default) or `none`, to switch one signal off while the endpoint is set.
- `OTEL_SDK_DISABLED`: `true` turns everything off whatever else is set; `false` or unset changes nothing.
- `OTEL_SERVICE_NAME`: the `service.name` resource attribute; default `agentmesh-server`.
- The other `OTEL_EXPORTER_OTLP_*` variables (headers, timeout, certificate, compression) are read by the exporters as the OpenTelemetry specification defines them.

- **Refused values.** The server exits 2 naming the variable for `OTEL_SDK_DISABLED` other than `true` or `false`, an exporter other than `otlp` or `none`, and any protocol variable (`OTEL_EXPORTER_OTLP_PROTOCOL` or the per-signal ones) other than `http/protobuf`: gRPC and JSON are not in this build.
- **Traces and metrics** come from the `otelhttp` handler wrapper: one server span per request (its name is the HTTP method; the request URL is an attribute and can carry a channel name or an identifier) and the standard HTTP server metrics (request duration, request and response body sizes, active requests), with the W3C `traceparent` header continued. Headers and message content are never attributes. `GET /v1/health` and `GET /v1/discover` are left out, so probes do not drown real requests.
- **Logs.** The `slog` records also go to the `otelslog` bridge, as a second handler: JSON on standard output (or `log_file`) is unchanged and written whatever the collector does, and `log_level` governs both.
- **Failure.** Exporter start does not dial. An unreachable or failing collector drops telemetry and never fails a start, a request or a log write. On shutdown the server flushes for up to 5 seconds after the drain.
- **Docker and the release archives** ship with telemetry configurable and off.
- **Import rule.** Only `internal/server/telemetry` imports OpenTelemetry (`scripts/m7-exit-checks.sh`, rule `otel-confined`), so the client binaries, the core and the Store cannot depend on it.

### Write inspection

When `inspection_endpoint` is set, every inspected content write (`send`, `edit_memory`, `task_create`, and a `task_update` that changes the subject, description or metadata) is sent to that webhook before it commits, and the inspector can refuse it. Every inspected record leaves the server process, so use `https` and an inspector you trust. The request, the verdict, the failure modes and the replica behavior are in [inspection.md](inspection.md).

### Retention and the budget backstop

Age comes first: the age settings above (`message_retention_hours`, `tombstone_min_hours`, `task_expiry_hours`, `memory_expiry_hours`, `empty_channel_reap_hours` and the rest) delete rows on a schedule, on both engines. The budget is the backstop for what they leave. The maintenance jobs "budget eviction" and "capacity notices" run on both engines, with the budget of the engine in use (`sqlite_budget_mib` or `postgres_budget_mib`).

- **When.** A sweep starts only when the measure is above the budget and deletes down to the target, the budget less `cleanup_free_percent`. A run at or below the budget deletes nothing. The measure is the used bytes of the file on SQLite and, on Postgres, the logical sum of the rows eviction can delete (each row's counted bytes plus a fixed overhead), so dead tuples and free space do not count and do not trigger a sweep. The Postgres measure does not include `agent_statuses` (bounded by identities times `status_history_count`).
- **How much.** One tick deletes about the allowance (it may overshoot by at most one chunk: up to 1000 rows, or one task list or one memory with its revisions for step 3, since each is deleted whole), the measure at the start of the tick less the target, counted in the bytes of the rows it deletes (with their tags, embeddings and cascaded rows), and stops earlier when the tick's time is spent. A measure that does not fall at once therefore cannot empty the bus.
- **Order.** (1) bridge map rows whose message is gone; (2) tombstones past their floor, then expired enrollment tokens; (3) task lists, then memories, with no activity for `idle_window_hours` (a new message, a task change, or a read; a memory is deleted with all its revisions); (4) ordinary messages, oldest first. A step is used up before the next starts.
- **Floors.** Even under pressure an ordinary message younger than 1 hour and a tombstone younger than 72 hours are never deleted, and a task list or memory with activity inside `idle_window_hours` is never deleted. A bus filled by these stays over budget: the notice then says capacity is exhausted. Setting `task_expiry_hours` or `memory_expiry_hours` to 0 turns off that age rule only; the backstop still deletes an idle list or memory.
- **Never deleted.** Active task lists, sessions, agent status history (removed only with its identity), receipts, assertion rows, identities and keys, ACLs and subscriptions (except an idle list's own), scopes, bridges, retired identities and notices.
- **Writes are never refused.** Over the budget, sends continue; health reports `degraded` and the capacity notice reaches agents through `status` and `receive`. The notice is set only when a sweep ends over the budget, in one of two texts: "storage is over budget" while something is still eligible, "capacity exhausted" when nothing is.
- **Replicas.** The budget, `idle_window_hours` and `cleanup_free_percent` must be equal on every replica; the replica holding the maintenance lock decides.

### Defaults of the two lists

`issuers` defaults to the empty list. Rules: an entry whose `issuer` equals the server's own `issuer`, or repeats another entry's `issuer`, is rejected. A `jwks_uri` that is plain `http` on a host other than `localhost` or a loopback address starts the server with a warning (anyone on the path can substitute the key set); use `https`. Each `name` must be a valid identity name (1 to 128 bytes, no `/`, no control characters), not `everyone` or `admins`, and unique across entries. The old `subjects` member is gone and an entry that has it fails to load. A token from an issuer is never accepted directly as a bearer; the token endpoint exchanges it for an agentmesh bearer, and a human's identity is created at the first sign-in in every registration mode.

An `issuers` entry serves the token exchange only (RFC 8693, `POST /v1/auth/token` with `grant_type=urn:ietf:params:oauth:grant-type:token-exchange`). The caller sends the provider's access token as `subject_token` with `subject_token_type=urn:ietf:params:oauth:token-type:access_token`; the server finds the entry whose `issuer` equals the token's `iss`, verifies the signature against the entry's `jwks_uri`, then `iss`, `aud` (must equal the entry's `audience`) and `exp`, requires the email-verified claim (`claims.email_verified`, default `email_verified`) to be the JSON boolean `true` or the exact string `"true"` (a missing claim, `false`, `"false"`, `"TRUE"`, a number or `null` is refused), reads the email, groups and subject claims, runs the `users` gate and answers an agentmesh human bearer that lives `human_token_lifetime_seconds`. Refusals are RFC 6749 bodies: `invalid_request` for a bad or unknown token, an unknown issuer, an ID token (`urn:ietf:params:oauth:token-type:id_token` is refused; present the access token), an `actor_token`, a token without a verified email (`subject_token email is not verified`; set `trust_unverified_email` on the entry only for a provider that never sends the claim, such as Entra ID v2 tokens without optional claims, and know that anyone who can register an address at that provider can then claim its `users` entry), or a person the `users` list does not admit (Decision 13); `invalid_target` when `audience` or `resource` is set and is not this server's `issuer`; `temporarily_unavailable` (503) when the provider's key set cannot be fetched or when the server has no leaf certificate to sign with ("the signing key is unavailable": its renewals failed until the leaf expired, or its intermediate or the root expired, or its key is revoked; retry; `signing-keys.md`). Every refusal is logged at warn with the reason, and with the entry name (the claimed issuer URL when no entry matches, empty when the request fails before its issuer is read) and the identity when known, each cut to 200 bytes; a token is never logged.

Example for a provider whose access token carries the person's identity in `user_id` instead of `sub` (an OCI-shaped entry; the claim names are the provider's, shown for illustration):

```json
[{
  "name": "corp",
  "issuer": "https://idp.example.com/oauth2",
  "jwks_uri": "https://idp.example.com/oauth2/keys",
  "audience": "agentmesh",
  "algorithms": ["RS256"],
  "claims": {"email": "email", "email_verified": "email_verified", "groups": "groups", "subject": "user_id"},
  "human_token_lifetime_seconds": 900
}]
```

The first successful exchange binds the person's identity to the token's subject claim and to the `issuer` URL of the entry. Changing an entry's `issuer` URL therefore makes every bound human's next sign-in fail with "identity bound to a different subject" until an operator runs `reset-credential NAME` for each of them (it clears the recorded subject, so the next sign-in binds afresh). Renaming the entry (`name`) does not matter to the bindings, but `users` and `admins` entries refer to the name.

`default_acl` defaults to three entries, in this order: `everyone` with `read` and `write`; `<creator>` with `read`, `write` and `admin`; `admins` with `admin`. Only the groups `everyone`, `admins` and `humans` and the placeholder `<creator>` are accepted as identities, each with a non-empty list of distinct `read`, `write` or `admin`. `<creator>` stands for the identity that creates the channel and is dropped when there is none (the `general` channel at start, and after a reset). Setting a list equal to the default changes nothing.

## The trust settings

`root_certificate_file`, `installation_name` and exactly one of `intermediate_key_file` and `intermediate_key_uri` are required to start a server, and `leaf_validity_hours` is optional; `server admin ca ...` and `server admin signing-key ...` need the first three too. The setting for the signing key's own provider, the rotation interval and the rotation cooldown that earlier builds had are gone: a file member or an environment variable with one of those names is rejected like any other unknown name. `signing-keys.md` is the guide to the hierarchy, and `deploy.md` shows the first start.

## What replicas must share

Replicas over one Postgres database must use the same `issuer`. Replicas also share the trust material, because it is rows in the database (see `deploy.md`); every replica must use the same root certificate (the same content, not the same path), `installation_name` and intermediate key.
