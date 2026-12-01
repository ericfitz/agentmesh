# Client Diagnostic Log, Server Logging and Leftovers Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the bespoke client log files and `internal/logfile` with one per-process slog JSON diagnostic file rotated by lumberjack, make the server log JSON to stdout with an optional `-log-file`, and close #72, #73 and #74.

**Architecture:** The client stays a thin API wrapper: each `agentmesh mcp` and `agentmesh tui` process owns one diagnostic file (no shared file, no cross-process lock); library events (trust notices, provenance drops) become records on the process's `*slog.Logger`. The server logs JSON to stdout by default and, with `-log-file`, through the same lumberjack rotator. Discovery of the client files is a path convention plus `-log-file`/`AGENTMESH_LOG_FILE`, the `log_file` member of the session state file, and `agentmesh logs`.

**Tech Stack:** Go `log/slog`, `gopkg.in/natefinch/lumberjack.v2` (new module; Eric approved it 2026-12-01), bash scripts.

**Spec:** `docs/adr/0022-diagnostic-logging.md` (written in Task 3; its decisions are Eric's, 2026-12-01, as recorded in this session). Issues: #72, #73, #74.

## Global Constraints

- Until the first release: no migration, shim or compatibility layer; delete the old files and settings outright (CLAUDE.md "Design").
- `make verify` is the done gate; every task ends with its package tests, and the last task runs `make verify`.
- `agentmesh-mcponly` links `internal/mcpserver`; `scripts/m10-exit-checks.sh` allowlists exactly 13 modules: add `gopkg.in/natefinch/lumberjack.v2` as the 14th (Eric approved) and update the count, the script's list and its docs/selftest.
- `internal/tui` imports only `internal/bus` and `internal/version` (m8): the TUI's logger is built in `internal/cli/tui.go` and never imported by `internal/tui`.
- Hooks (`stop-hook`, `subagent-hook`, `session-start-hook`) always exit 0 within 500 ms and write nothing on success.
- American English; no `PROGRESS.md`; follow-ups are GitHub issues.
- Shell: anything beyond a one-liner is a script run with `bash`, `set -euo pipefail`, absolute paths.
- File layout: client files live in `<data dir>/logs/`, named `mcp-<pid>.log`, `tui-<pid>.log`, `hook-<pid>.log` (hooks create it lazily, only on a failure); lumberjack backups sit beside them.

## Review Focus

- Two `agentmesh mcp` processes for one data dir run at once: each writes only its own file (test with two loggers on one dir).
- `-log-file` or `AGENTMESH_LOG_FILE` names an unwritable path: `mcp` and `tui` start anyway with a discard logger; `mcp` writes nothing to stdout or stderr (the state file then has no `log_file`), `tui` prints one line to stderr before the screen comes up; never a failed start.
- A crashed process leaves `mcp-<pid>.log`: the next start's sweep removes files whose pid is dead or older than 7 days, never a live process's file or a path outside the logs directory.
- `agentmesh logs` with an empty or missing directory prints `{"files": []}` and exit 0; with a corrupt line it skips the line and keeps going.
- The server with `-log-file` in an unwritable location exits 2 with an actionable message naming the path.
- A TERM-ignoring child under `verify-linux.sh` and `windows-test.sh` is killed after the grace period (the runners never wait unbounded).

---

### Task 1: Bound the TERM wait in verify-linux.sh and windows-test.sh (#74 item 1)

**Files:**
- Modify: `scripts/lib/devstate.sh` (add the shared helper), `scripts/verify-linux.sh` (cleanup, around line 74), `scripts/windows-test.sh` (cleanup, around line 83)
- Test: `scripts/verify-linux-selftest.sh`, `scripts/windows-test-selftest.sh`

**Interfaces:**
- Produces: `devstate_stop_child PID [GRACE_SECONDS]` in `scripts/lib/devstate.sh`: sends TERM, polls for the process to end up to GRACE (default 30, override `AGENTMESH_STOP_GRACE`), then KILL and `wait`; returns 0 always. Same pattern as the supervisor of `scripts/check-gates-selftest.sh`.

- [ ] **Step 1:** In each selftest, add a case where the fake child (docker or vmrun) traps TERM and sleeps; run the runner, send it TERM, set `AGENTMESH_STOP_GRACE=2`, assert the runner exits within 10 s and no child remains. Name the cases `term-ignoring-child-is-killed`.
- [ ] **Step 2:** Run `make verify-linux-selftest windows-test-selftest`; expect both new cases FAIL (runner hangs until the test's own timeout).
- [ ] **Step 3:** Implement `devstate_stop_child` and call it in both `cleanup` functions in place of `kill ...; wait ...`.
- [ ] **Step 4:** Re-run the selftests; expect PASS. Run `shellcheck` on the three scripts (SC1091 is expected for sourced files).
- [ ] **Step 5:** Commit `fix(scripts): bound the TERM wait in verify-linux and windows-test (#74)`.

### Task 2: Leftover code items of #72 (#54 items 2 and 5, #60 item 1)

**Files:**
- Modify: `internal/core/signingkeys` (the `Trust.check` double call at start: `reload`/`reloadAtStart` then `mintLeaf`), `internal/cli` (`login -human` stdout write, `check` ok/FAIL lines), `internal/atomicfile/atomicfile_windows_test.go` (reader hold time)
- Test: the same packages' `_test.go` files

**Interfaces:**
- Consumes: existing `Trust.check`, `Manager.mintLeaf`, `internal/oidctest` fixture.

- [ ] **Step 1:** Write `TestStartChecksTrustOnce` in `internal/core/signingkeys`: count `Trust.check` calls through the existing test hook (add a counter field if none) across a start; assert 1. Run: FAIL (2).
- [ ] **Step 2:** Make start verify once and pass the verified result to `mintLeaf` (renewal and rotation still verify themselves). Run: PASS.
- [ ] **Step 3:** Write `TestLoginHumanStdoutFailure` (use `oidctest`, a writer that returns an error on Write) and `TestCheckWriteErrors` (mcponly `check`): assert exit 1 with `agentmesh: ` message on stderr for the first, and a non-zero exit for the second. Run: FAIL.
- [ ] **Step 4:** Return the write error from `login -human` and from each `check` line. Run: PASS.
- [ ] **Step 5:** `atomicfile_windows_test.go`: raise the reader's hold time only if it is within 40% of the retry budget in ADR 0021 (150 ms); otherwise leave and record the measured windows-test timing in the issue comment (no code change). Run `make windows-test-selftest`.
- [ ] **Step 6:** Commit `fix: verify trust once at start, report stdout write failures (#72)`. After the push, comment on #72 that #49 item 3 (PowerShell rewrite) stays deferred and #60 items 8, 9 and #54 items 7, 9 were ruled earlier, then close #72.

### Task 3: ADR 0022

**Files:**
- Create: `docs/adr/0022-diagnostic-logging.md`; modify `docs/adr/README.md` (index row)

(Controller ruling: the dependency allowlist change moved to Task 4.)

- [ ] **Step 1:** Write the ADR with labeled decisions (all "Eric 2026-12-01"): client has no audit log, only a diagnostic log; one file per `mcp` and per `tui` process; slog JSON; lumberjack rotation (5 MB, 2 backups, 7 days retention, no compression, constants not settings); discovery (`-log-file`, `AGENTMESH_LOG_FILE`, state file `log_file`, `agentmesh logs`); hooks log only on failure to `hook-<pid>.log`; trust and provenance events are records in that log (retiring `trust.log`, `provenance.log`, `hook.log`, `internal/logfile`, `AGENTMESH_LOG_MAX_BYTES`, `AGENTMESH_LOG_FILES`); server: JSON slog to stdout, optional `-log-file`; platform handles persistence; OTel and a TUI log view and an MCP tool are follow-up issues. State that ADR 0019 and 0021 log passages and the #71 addendum are superseded.
- [ ] **Step 2:** Commit `docs: ADR 0022 diagnostic logging`.

### Task 4: `internal/diaglog` package

**Files:**
- Create: `internal/diaglog/diaglog.go`, `internal/diaglog/sweep.go`
- Modify: `go.mod`, `go.sum` (`go get gopkg.in/natefinch/lumberjack.v2@latest`, `go mod tidy`), `scripts/m10-exit-checks.sh` (13 to 14 allowlisted modules, add lumberjack), `CLAUDE.md` (m10 bullet: "exactly the 14 allowlisted modules"), `scripts/check-gates-selftest.sh` (the block that mutates the m10 list, if it counts 13)
- Test: `internal/diaglog/diaglog_test.go`, `internal/diaglog/sweep_test.go`

**Interfaces:**
- Produces:
  - `type Options struct { DataDir, Kind string; Pid int; Path string; Environ []string }`
  - `func Open(o Options) (*slog.Logger, string, func(), error)`: resolves the path (`Path`, else `AGENTMESH_LOG_FILE` from `Environ`, else `<DataDir>/logs/<Kind>-<Pid>.log`), creates the directory 0700, builds a JSON handler (Info level, `utcMillis` time format moved from `internal/mcpserver/run.go`) over a lumberjack writer (file mode 0600), returns the logger with `pid` and `kind` attributes, the resolved path and a close func that closes the writer and does not delete the file.
  - `func Sweep(dir string, alive func(pid int) bool, now time.Time) (removed int, err error)`: removes `*-<pid>.log` and lumberjack backups whose pid is not alive or whose mtime is older than 7 days; never follows a symlink, never leaves `dir`.
  - `func List(dir string) ([]string, error)`: every `*.log` and backup under `dir`, sorted by name.
  - `const MaxSizeMiB = 5, MaxBackups = 2, MaxAgeDays = 7`.

- [ ] **Step 1:** Tests: `TestOpenWritesJSONLine` (one record parses, has `time` in UTC millis, `pid`, `kind`); `TestOpenPathPrecedence` (Path over env over default); `TestTwoProcessesTwoFiles`; `TestRotationBounded` (write over `MaxSizeMiB` with a small test-only override of the size, assert at most `MaxBackups`+1 files); `TestSweepRemovesDeadAndOld`, `TestSweepKeepsLive`, `TestSweepIgnoresSymlinkAndOutsiders`; `TestOpenUnwritablePath` (error names the path).
- [ ] **Step 2:** Run `go test ./internal/diaglog/...`; expect FAIL (package missing).
- [ ] **Step 3:** Implement. Tests use a package-level `maxSizeMiB` variable defaulting to the constant so rotation is testable.
- [ ] **Step 4:** Run `go test -race ./internal/diaglog/...`; expect PASS. `GOOS=windows go vet ./internal/diaglog/`.
- [ ] **Step 5:** `bash scripts/m10-exit-checks.sh --deps-only` and `make tidy-check`; expect PASS with 14 modules (lumberjack is imported by `internal/diaglog`, which `agentmesh-mcponly` reaches only from Task 5 on: if the m10 transitive rule or tidy prunes it before then, move the allowlist edit to Task 5 and say so in the report).
- [ ] **Step 6:** Commit `feat(diaglog): per-process rotating slog JSON diagnostic log`.

### Task 5: `agentmesh mcp` (and mcponly `serve`) use diaglog; state file records the path

**Files:**
- Modify: `internal/mcpserver/run.go` (replace `OpenLog` and `utcMillis` with `diaglog.Open`; run `diaglog.Sweep` next to `sessionstate.Sweep`), `internal/mcpserver/server.go` (Options: `LogFile string`), `internal/sessionstate` (add `LogFile string \`json:"log_file,omitempty"\`` to the file), `internal/cli` mcp command and `internal/mcpcli` serve command (flag `-log-file PATH`), `internal/mcpserver/storelog_test.go`
- Test: `internal/mcpserver/run_test.go`, `internal/sessionstate/*_test.go`, `internal/cli` and `internal/mcpcli` flag tests

**Interfaces:**
- Consumes: `diaglog.Open`, `diaglog.Sweep`, `procs.Table` (liveness).
- Produces: state files carry `log_file`; `-log-file` on `mcp` and `serve`; `mcpserver.Options.LogFile`.

- [ ] **Step 1:** Tests: `TestRunWritesDiagnosticLog` (a Run with a temp data dir leaves `logs/mcp-<pid>.log` with JSON lines and, on a clean exit, still leaves it); `TestStateFileRecordsLogFile`; `TestLogFileFlag` (the flag path is used and recorded); `TestUnwritableLogFileStartsAnyway` (start succeeds, logger is discard, nothing on stdout or stderr); `TestSweepRunsAtStart`. Run: FAIL.
- [ ] **Step 2:** Implement; the old clean-exit delete of the file is removed (the sweep handles dead pids and age).
- [ ] **Step 3:** Run `go test ./internal/mcpserver/... ./internal/sessionstate/... ./internal/mcpcli/... ./internal/cli/...`; expect PASS. Update `TestHelpExamples` text and `internal/mcpcli/help.go` for `-log-file`.
- [ ] **Step 4:** Commit `feat(mcp): per-process diaglog file, -log-file, state file log_file (#73)`.

### Task 6: `agentmesh tui` writes a diagnostic file

**Files:**
- Modify: `internal/cli/tui.go` (open `diaglog.Open{Kind: "tui"}`, pass the logger into `client.Options.Log`; `-log-file` flag), `docs/tui.md`
- Test: `internal/cli/tui_test.go`

**Interfaces:**
- Consumes: `diaglog.Open`; `client.Options.Log *slog.Logger` (added in Task 7, so this task adds the field if absent: nil means discard).

- [ ] **Step 1:** Test `TestTUIOpensDiagnosticLog` (testOpenBrowser style fixtures: after `RunTUI` returns, `logs/tui-<pid>.log` exists) and `TestTUILogFileFlag`; run: FAIL.
- [ ] **Step 2:** Implement; the tui also runs `diaglog.Sweep` at start (add `TestTUISweepsStaleLogs`); trust notices that today go to stderr stay on stderr before the screen comes up and go only to the log after (`screenUp()` boundary keeps its meaning).
- [ ] **Step 3:** Run `go test ./internal/cli/... ./internal/tui/...` and `bash scripts/m8-exit-checks.sh --deps-only`; expect PASS.
- [ ] **Step 4:** Commit `feat(tui): per-process diagnostic log`.

### Task 7: Client library events and hooks use the logger; delete logfile

**Files:**
- Modify: `internal/client/options.go` (`Log *slog.Logger`, nil is discard), `internal/client/trust.go` (replace `appendLog`/`appendTrustLog` with logger records: Info for pin and bundle events, Warn for root changes and failures), `internal/client/provlog.go` (`logDrop` becomes `Log.Warn("message dropped", profile, channel, seq, reason, leaf)`; keep `firstDrop`), `internal/client/session.go`, `internal/cli/stophook.go` (`hookLog` writes through `diaglog.Open{Kind:"hook"}` only when called, so success leaves no file), `internal/cli/park.go`, `internal/cli/uninstall.go` (the comment and `dataDirNames` keep `logs`)
- Delete: `internal/logfile/` (all files)
- Modify: `scripts/m7-exit-checks.sh` (remove rule `logfile-leaf`, add `diaglog-leaf`: `internal/diaglog` imports the standard library, lumberjack and `internal/procs` only if liveness is passed in by the caller then the standard library and lumberjack only), `scripts/check-gates-selftest.sh` (replace the `logfile-leaf` mutation with a `diaglog-leaf` one), `scripts/pre-push.sh` and `scripts/testdata/pre-push/rows.txt` (path rule for `internal/logfile` becomes `internal/diaglog`)
- Test: `internal/client/trust_test.go`, `verify_test.go`, `session_test.go`, `applog_test.go`, `internal/cli/hooklog_test.go`, `stophook_test.go`, `sessionstarthook_test.go` (rewrite expectations from log lines to slog records)

**Interfaces:**
- Consumes: `diaglog.Open`.
- Produces: every former `trust.log`, `provenance.log` and `hook.log` event is one slog record with the same facts; none contains message content.

- [ ] **Step 1:** Rewrite the tests listed to read JSON records from an injected logger (a `slog.NewJSONHandler` over a buffer); add `TestHookSuccessLeavesNoFile`, `TestHookFailureWritesHookLog`, `TestNoUnboundedLogsRemain` (a grep-style test that `internal/` has no import of the deleted package and no `hook.log`/`trust.log`/`provenance.log` literal). Run: FAIL.
- [ ] **Step 2:** Implement and delete `internal/logfile`.
- [ ] **Step 3:** Run `go test ./internal/client/... ./internal/cli/... ./internal/mcpserver/...`, `bash scripts/m7-exit-checks.sh --deps-only`, `make pre-push-selftest`; expect PASS.
- [ ] **Step 4:** Commit `refactor: client events go through the diagnostic logger; remove internal/logfile (#71 superseded)`.

### Task 8: `agentmesh logs`

**Files:**
- Create: `internal/cli/logs.go`
- Modify: `internal/cli/cli.go` command table, `internal/cli/help` text, `docs/install.md`
- Test: `internal/cli/logs_test.go`

**Interfaces:**
- Consumes: `diaglog.List`.
- Produces: `agentmesh logs [-follow] [-kind mcp|tui|hook] [-pid N] [-n COUNT]` (takes neither `-profile` nor `-identity`): without `-follow` prints one JSON document `{"dir": ..., "files": [{"path","kind","pid","size","modified"}], "records": [...last N records merged by time]}`; with `-follow` prints one record per line as they arrive until SIGINT (exit 3 on signal per the existing convention for watch). Lines that are not JSON are skipped.

- [ ] **Step 1:** Tests: `TestLogsListsAndMerges` (two files, interleaved timestamps, merged order), `TestLogsEmptyDir` (`{"files": []}` shape, exit 0), `TestLogsSkipsCorruptLines`, `TestLogsKindFilter`, `TestLogsFollowSeesAppend`, `TestLogsRejectsProfileFlag` (exit 2). Run: FAIL.
- [ ] **Step 2:** Implement (follow polls the file sizes every 250 ms; no new dependency).
- [ ] **Step 3:** Run `go test ./internal/cli/...`; expect PASS. Add `logs` to the e2e exit-code table if the m6 counts require it (`scripts/m6-exit-checks.sh` counts: update with the test).
- [ ] **Step 4:** Commit `feat(cli): agentmesh logs lists and tails the diagnostic files`.

### Task 9: Server logging: JSON to stdout, optional `-log-file`

**Files:**
- Modify: `internal/server/cmd/config.go` (`newLogger` builds `slog.NewJSONHandler`; stdout by default; when `cfg.LogFile` is set, `lumberjack.Logger{Filename: cfg.LogFile, MaxSize: 100, MaxBackups: 5, MaxAge: 30}` for the server), `internal/server/config` (new setting `log_file`, env `AGENTMESH_SERVER_LOG_FILE`, flag `-log-file`, listed by `config.Settings()`), `internal/server/cmd/cmd.go` (writer plumbing: `run` receives stdout), `docs/ops/` (configuration and a logging section: Docker `local` driver with `max-size`/`max-file`, a collector, journald), the local Docker compose file under `.local/docker` is machine-local: update it and note it in the handoff
- Test: `internal/server/config/*_test.go`, `internal/server/cmd/cmd_test.go`, `serve_test.go`, e2e server fixture

**Interfaces:**
- Produces: `config.Config.LogFile string`; the server's records are JSON lines (`time`, `level`, `msg`, attributes); `-log-file` unwritable: exit 2 `agentmesh: server: log_file "<path>" is not writable: <err>`.

- [ ] **Step 1:** Tests: `TestServerLogsJSONToStdout` (a record decodes as JSON on the stdout writer, nothing on stderr), `TestServerLogFile` (records land in the file, stdout empty), `TestServerLogFileUnwritableExits2`, `TestLogFileSettingPrecedence` (file, env, flag, `-set`), `TestSettingsListsLogFile`. Update the tests that expected text on stderr (`cmd_test.go:304` comment). Run: FAIL.
- [ ] **Step 2:** Implement; the closing of the lumberjack writer happens on server shutdown.
- [ ] **Step 3:** Run `go test ./internal/server/... ./internal/e2e/...`; expect PASS.
- [ ] **Step 4:** Commit `feat(server): JSON slog on stdout, optional -log-file`.

### Task 10: Documentation sweep, gates and the done gate

**Files:**
- Modify: `CLAUDE.md` (remove the `internal/logfile` bullet, `AGENTMESH_LOG_*` and the hook/state sentences naming `hook.log`, `trust.log`, `provenance.log`; add one bullet for `internal/diaglog`, `agentmesh logs` and the server setting; keep the file in brief project-guidance style), `docs/install.md` ("Client log files" rewritten), `docs/ops/*`, `docs/adr/0019-...`, `0021-...`, `0003-...` (a one-line "superseded by ADR 0022" note at each log passage, not a rewrite), `docs/tui.md`
- Test: `scripts/check-gates-selftest.sh` mutation for the `diaglog-leaf` rule (done in Task 7), `TestNoUnboundedLogsRemain`

- [ ] **Step 1:** `rg -n 'hook\.log|trust\.log|provenance\.log|AGENTMESH_LOG_|internal/logfile|logfile' .` (explicit path, exclude `docs/superpowers/` history); fix every live hit.
- [ ] **Step 2:** Run `make verify`; expect exit 0 with the Postgres suites run. Run `make pre-push-checks` for the tip; expect every selected check recorded.
- [ ] **Step 3:** Commit `docs: ADR 0022 follow-through`; push (after `make pre-push-checks`); close #73 and #74 once their code is on origin's main; run `graphify update .` if `graphify-out/` exists.
- [ ] **Step 4:** File follow-up issues: (a) MCP tool to read the diagnostic log (27th tool; touches `TestToolCoverage`, m6 gates), (b) TUI log view, (c) server OpenTelemetry bridge (`otelslog`) and event-stream design, (d) mcponly `logs` discovery if wanted. Delete merged branches (none expected: work lands on main).
- [ ] **Step 5:** Run `/session:handoff`.
