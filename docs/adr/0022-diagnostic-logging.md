# ADR 0022: Diagnostic logging

Status: Accepted (Eric, 2026-12-01, issues #71, #72, #73 and #74; the rotation constants and the other plan rulings are the controller's and not his).

Plan: `docs/superpowers/plans/2026-12-01-client-diagnostic-log-and-server-logging.md` (Tasks 4 to 10).

## Context

The client wrote three log files of its own, `hook.log`, `trust.log` and `provenance.log`, plus `mcp-<pid>.log` for the MCP server, in `<data dir>/logs`. The first three were shared by every process of the data directory and were bounded by a rotator of our own, `internal/logfile` (ADR 0021 addendum, issue #71; settings `AGENTMESH_LOG_MAX_BYTES` and `AGENTMESH_LOG_FILES`). `mcp-<pid>.log` is already a `log/slog` JSON file (`internal/mcpserver/run.go`, `OpenLog`) but is deleted on a clean exit, left behind after a crash and never rotated; its path is not discoverable. The TUI wrote no file. The server logs through a text handler on standard error (`internal/server/cmd/config.go`, `newLogger`) and has no file or rotation setting.

The client stays a thin API-client wrapper and all business logic is in the server, so a client log only helps diagnose errors and is not a record of what happened. Rotation by rename is not safe when several processes append to one file: a writer that still holds the renamed file keeps writing to it, and on Windows the rename fails while another process holds the file open. A rotator of our own had to work around both (a lock, a retry bound, a `.rotating` file).

## Decisions (Eric, 2026-12-01, human-made)

1. The client has no audit log, only a local diagnostic log for diagnosing errors.
2. Each `agentmesh mcp` process (and `agentmesh-mcponly serve`) and each `agentmesh tui` process has its own log file; there is no shared file.
3. `log/slog` with the JSON handler is the format everywhere, client and server.
4. Rotation is done by the widely used library `gopkg.in/natefinch/lumberjack.v2`, not by bespoke code. The 14th allowlisted module of `agentmesh-mcponly` (`scripts/m10-exit-checks.sh`) is approved.
5. Discovery of the client files: a `-log-file` flag and the variable `AGENTMESH_LOG_FILE`; the session state file records the path as `log_file`; `agentmesh logs [-follow]` lists and tails the files. An MCP tool and a TUI log view are follow-up issues, not part of this work.
6. Trust and provenance events become ordinary records in the diagnostic log. This retires `trust.log`, `provenance.log`, `hook.log`, `internal/logfile`, `AGENTMESH_LOG_MAX_BYTES` and `AGENTMESH_LOG_FILES`.
7. Server: JSON `slog` on standard output by default. Persistence is the platform's job; the Docker log driver with `max-size` and `max-file`, a collector (for example Fluent Bit, Vector or the OpenTelemetry Collector) and journald are examples, not decisions. The server also has an optional `-log-file` setting that writes through lumberjack.
8. OpenTelemetry was considered. `slog` stays the in-code API; an `otelslog` bridge and a server event-stream design are a later issue, and the client does not take OpenTelemetry.

## Plan rulings (the controller's, not Eric's; Eric may overrule)

1. Client rotation constants, not settings: 5 MiB per file, 2 backups, 7 days of retention, no compression (`diaglog.MaxSizeMiB`, `MaxBackups`, `MaxAgeDays`). The server file uses 100 MiB, 5 backups and 30 days.
2. The path convention: files live in `<data dir>/logs/` and are named `mcp-<pid>.log`, `tui-<pid>.log` and `hook-<pid>.log`; lumberjack backups sit beside them. Files are mode 0600 in a 0700 directory.
3. A clean exit no longer deletes `mcp-<pid>.log`. A sweep at `mcp` and `tui` start removes the files and backups of dead pids only once they are older than 7 days (by modification time), so a crash or a failing hook leaves its evidence for a week, and the backups of a live pid older than 7 days; it never removes a live process's current file, follows a symlink or leaves the logs directory.
4. The hooks (`stop-hook`, `subagent-hook`, `session-start-hook`) write nothing on success. On a failure they create `hook-<pid>.log` lazily and write one record, but only when no `hook-*.log` in the logs directory (a backup counts) changed in the last 10 minutes, so a long outage leaves about six files an hour (issue #80; Eric 2026-12-02, option B). They still always exit 0 within 500 ms.
5. `-log-file` or `AGENTMESH_LOG_FILE` naming an unwritable path never fails a client start: the process runs with a discard logger. `mcp` writes nothing to standard output or standard error (the state file then has no `log_file`); `tui` prints one line to standard error before the screen comes up. The server instead exits 2 with a message naming the path.
6. `internal/diaglog` is the one package that builds the client logger (`Open`, `Sweep`, `List`); the TUI's logger is built in `internal/cli/tui.go` and passed down, so `internal/tui` stays within its import allowlist (m8). Library events reach it through a `Logger *slog.Logger` option of `internal/client` (nil is discard).
7. `agentmesh logs [-follow] [-kind K] [-pid N] [-n COUNT]` takes neither `-profile` nor `-identity`, prints one JSON document with `dir`, `files` and `records` (the last records merged by time), skips lines that are not JSON, and prints the same document with empty `files` and `records` for an empty or missing directory.
8. Records carry the facts the old lines carried and never message content.
9. The allowlist of `agentmesh-mcponly` grows to 14 modules with lumberjack. The change to `go.mod`, `go.sum`, `scripts/m10-exit-checks.sh` and `CLAUDE.md` lands with the first code that imports it (Task 4 of the plan), because `go mod tidy` removes an unused module.
10. The server setting is `log_file` (environment `AGENTMESH_SERVER_LOG_FILE`, flag `-log-file`, listed by `config.Settings()`). Operator guidance goes in `docs/ops/`.

## Consequences

- One mechanism per side: a per-process file for the client, a stream for the server. No cross-process lock, no rotation code of our own.
- A crashed client leaves its file until the next sweep removes it (the sweep runs at `mcp` and `tui` start; the plan adds it to Task 6).
- Operators who read the old `hook.log`, `trust.log` or `provenance.log` read `agentmesh logs` instead.
- `internal/mcpserver`'s `utcMillis` time format moves into `internal/diaglog`.
- The server's text lines on standard error become JSON lines on standard output; tests that read them change with it.

## Supersedes

- The log passages of ADR 0019: ruling 19 of the spec 1 plan (trust notices to `trust.log`) and plan ruling 22 of the spec 2 plan (the drop log `provenance.log`).
- The log passages of ADR 0021: the "Addendum: bounded client log files (issue #71, 2026-11-30)", including `internal/logfile`, `AGENTMESH_LOG_MAX_BYTES`, `AGENTMESH_LOG_FILES` and its plan rulings.
- ADR 0003's mention of `hook.log` for the hooks' failures (the failure file is `hook-<pid>.log`).

Plan Task 10 adds a one-line "superseded by ADR 0022" pointer at each of these passages.

## Addendum: follow-up rulings (issue #76, Eric 2026-12-02)

- An explicit target (`-log-file`, `AGENTMESH_LOG_FILE`) is never chmodded by the client: an existing file keeps its mode, as the server's `log_file` does, a new file is created 0600, and a symlink or device such as `/dev/null` is left untouched. The default path's directory (0700) and file (0600) are still enforced.
- `AGENTMESH_LOG_FILE` is inherited by every session's `mcp`, so the explicit file is shared by construction. On Windows a rotation at 5 MiB can fail while another process holds the file. This is documented, not refused; per-process paths are recommended (`docs/install.md`, `docs/ops/configuration.md`, the `diaglog.Options` comment).
- The server's two start-up lines (the listening line and the `issuer is unset` notice) are JSON log records written at any `log_level`, and with `log_file` set they go to the file.
