# ADR 0030 Plan 1: Server Split Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move `server` and `server admin` out of the `agentmesh` client into a new `agentmesh-server` binary that the container image builds, gate the split with import rules, and first move the name rules out of `internal/store` so that no client package imports it.

**Architecture:** The name and text rules move from `internal/store` to a new leaf, `internal/names` (standard library only), and every caller is repointed. `cmd/agentmesh-server/main.go` is a thin main over the unchanged `internal/server/cmd` (`cmd.Run`); the root `main.go` becomes a client-only main over `internal/cli`. Every script and test that ran the built `agentmesh server` (the e2e fixture, the CATS harness, the image and its smoke test) runs the new binary; tests that call `cmd.Run` in process are untouched. A new script, `scripts/m11-exit-checks.sh`, holds the Proposal 5 rule, and `scripts/m4-exit-checks.sh` gains the third binary and the `internal/bus/local` clause.

**Tech Stack:** Go (`CGO_ENABLED=0`), bash gate scripts, Docker (image and smoke), GitHub Actions workflows.

**Spec:** `docs/adr/0030-network-only-server-and-separate-engines.md` (Decision 6, Proposals 2 and 5); issue #84; Eric's decision of 2026-12-03 on the name rules (Global Constraints). This is plan 1 of 4: plan 2 is `agentmesh-deploy`, plan 3 removes local mode and SQLite, plan 4 is windows-test, release, installers and docs.

## Global Constraints

- Decision 6, verbatim: "A new `agentmesh-server` binary (`cmd/agentmesh-server`) holds `server` and `server admin`, and is built only into the container image. The client binary `agentmesh` loses `server` and `server admin`."
- Eric's decision of 2026-12-03 (given through the coordinator after the first draft of this plan): the name and text rules (`FileNameRule`, `NameRule`, `TextRule`, `MaxNameBytes`) move out of `internal/store` into a new leaf package `internal/names` that imports only the standard library, with no copy or forwarder left behind; the full client clause of Proposal 5 bans all of `internal/store/...`, the contract package included, with no exception, and applies to `agentmesh-mcponly` from this plan.
- Out of scope, do not touch: SQLite, local mode (`internal/client/localmode`), `agentmesh ca` (it stays in the client until plan 2), `api/openapi.yaml`, `internal/gen`, `go.mod`, `go.sum` (no dependency changes; `make tidy-check` must stay clean), the m10 allowlist (14 modules), `release/build-archive.sh`, `release.sh` `BIN_NAMES`, the installers, `scripts/pre-push.sh` path rules, everything under `docs/` except this plan and the one addendum to ADR 0030 that Task 9 writes.
- Pre-release rule (CLAUDE.md "Design"): no shim, alias or deprecation path. `agentmesh server` becomes an unknown command.
- `internal/server/cmd`'s behavior does not change: exit codes, settings, the drain, and the log line `agentmesh server listening on ADDR (...)` keep their text (six tests, the CATS harness and `docs/ops` parse that line).
- Subtest names in `internal/e2e` do not change: `scripts/m6-exit-checks.sh` wants `sequence=16`, `exitcodes=11`; `scripts/m10-exit-checks.sh` wants `mcponly=9`, `help=6`.
- Every commit keeps `make verify` green; tasks are ordered for that (move the name rules, add the binary, move its users, then remove it from the client, then the rules). `make docker-smoke` is not part of `verify` and is red between Task 3 (which renames the error prefix its step 4c reads) and Task 6 (which fixes the smoke test); do not run it in between. Work lands on `main`, no PRs.
- Done gate: `make verify` on the final commit, then `make pre-push-checks` (this plan's diff selects all three checks: `gates-selftest` through `scripts/m*-exit-checks.sh`, `scripts/check-gates-selftest.sh` and the Makefile `verify` block, `verify-linux` through `Dockerfile`, and `windows-test` through Task 1's edits in `internal/profile`, `internal/repoconfig` and `internal/credential`).
- `scripts/check-gates-selftest.sh` tests a commit, not the working tree: run it only after committing.
- Shell: zsh runs the Bash tool; scripts are bash with `set -euo pipefail`; search with `rg PATTERN PATH`. shellcheck SC1091 is accepted. `docker build` must run before tests after a Dockerfile edit.
- American English.

## Review Focus

- A container command that still starts with the word `server` (an old compose `command:` or `docker exec ... server admin ...`): exit 2 naming `unexpected argument "server"`, never a silent start. Task 2 (`TestRunRefusesTheServerWord`), Task 6 (smoke step 2c).
- `agentmesh server` typed on the client: exit 2, `unknown command "server"`, and a usage line without `server`. Task 7 (`TestServerCommandIsGone`, `TestClientHasNoServerCommand`).
- A container configured by environment alone, no arguments (Kubernetes): the binary reads `AGENTMESH_SERVER_*` and serves; it never prints usage for want of a command. Task 2 (`TestRunReadsTheEnvironmentWithoutArguments`).
- A name a client checks before it becomes a file or directory name (`CON`, `..`, `a:b`, 129 bytes, a NUL) or a host name hint with a `/` or a control character: refused exactly as before the move, by the one rule in `internal/names`, with no private copy left to drift. Task 1 (the moved `TestFileNameRule`, `TestNameRule` and `TestTextRule`; `TestHostHint` with its new `nul` row; the `rg` checks of Step 6).
- A CATS campaign that fails or is killed: `down` and the next `up` must still find and stop the server under its new process name, or a leaked server holds the port. Task 5 (`case_server_argv`, and the existing `case_second_up_refused` and leftover cases of `scripts/cats-harness-selftest.sh`).

---

## Plan rulings (the planner's, not Eric's; he may overrule)

1. **Argument shape.** `agentmesh-server [flags]` serves, `agentmesh-server admin ...` is the host commands, `agentmesh-server version|-v|--version` prints the version, `agentmesh-server help` is `-h`. The words `server` and `server admin` are not repeated after the binary's name. The image's `ENTRYPOINT` is `["/agentmesh-server"]`, so `command: ["-registration", "enrollment"]` in a compose file keeps working.
2. **Program name in texts.** Usage lines and error prefixes say `agentmesh-server` and `agentmesh-server admin`; the listening log line keeps `agentmesh server listening on` (Global Constraints).
3. **Client import rule now, in two clauses.** The full Proposal 5 clause applies to `./cmd/agentmesh-mcponly` in plan 1. The client (`.`) still links local mode (`internal/client/localmode/localmode.go:17-26`: core, server, `store/sqlite`, `store/sqlstore`, and through `internal/store/sqlstore/tx.go:11` pgx's `pgconn`), so it gets an interim clause: it links nothing the split removed (the list in Task 8). Plan 2 adds `./cmd/agentmesh-deploy` to the full clause; plan 3 moves `.` to the full clause and deletes the interim one.
4. **Script name `scripts/m11-exit-checks.sh`**, so the pinned pre-push path rule `scripts/m*-exit-checks.sh` selects `gates-selftest` for it without a change to Eric's table. `scripts/m10-exit-checks.sh` (a) keeps its stricter MCP-only list; m11 owns Proposal 5.
5. **The `internal/bus/local` clause goes in m4** (Proposal 2 says so), over all three mains, together with the test-only bans for the new binary.
6. **Image tag `agentmesh-server:local`** (Proposal 6 names it); the smoke test uses `agentmesh-server:smoke`. The published repository is the `IMAGE_REPOSITORY` variable, outside the tree: plan 4.
7. **The image has no root CA tool between plan 1 and plan 2.** `scripts/docker-smoke.sh` builds the client on the host for `ca init` and `ca sign`; the `ci.yml` `docker-smoke` job gains `actions/setup-go`.
8. **`make build-server`** builds a native `agentmesh-server` for `verify`, the e2e fixture and CATS. "Built only into the image" is read as: no archive, no installer.
9. **Docs.** Plan 1 corrects `CLAUDE.md` (Eric's name-rules decision is already ADR 0030 Decision 12), the README's one `docker run` line, `deploy/docker-compose.yml`'s comments and `api/arazzo.yaml`'s two descriptions. `docs/` (26 files name `agentmesh server`) waits for plan 4.

### Task 1: `internal/names`, the name rules as a leaf

**Files:**
- Create: `internal/names/names.go`, `internal/names/names_test.go`
- Delete: `internal/store/names.go`, `internal/store/names_test.go`
- Modify (the rules' old home): `internal/store/channels.go` (gains `ValidKind`), new `internal/store/channels_test.go` (gains `TestValidKind`), `internal/store/acl.go:42`, `internal/store/acl_test.go` (gains the permissions half of `TestMaxNameBytesAndAllPermissions` as `TestAllPermissions`), the doc comments of `internal/store/*.go` that name a rule
- Modify (callers, executable sites): `internal/store/sqlstore` (20: `channels.go`, `replay.go`, `scopes.go`, `identities.go`, `text.go`, `meta.go`, `receipts.go`, `enrollment.go`), `internal/core/lookup.go`, `internal/core/{channels,delivery,scopes,search,statuses,tasks}` (1 each), `internal/core/identities` (6), `internal/core/sessions` (3), `internal/server/oauth.go`, `internal/server/config/config.go`, `internal/slackbridge/service.go`, `internal/credential/store.go`, `internal/profile/config.go`, `internal/profile/select.go`, `internal/repoconfig/repoconfig.go`, `internal/cli/hosthint.go`
- Modify (tests): `internal/server/auth_test.go`, `internal/server/oauth_bounds_test.go`, `internal/server/spec_bounds_test.go` (3 sites and the `Source` strings that say `store.NameRule`), `internal/conformance/store/text_test.go`, `internal/cli/hosthint_test.go`
- Modify (the rule): `scripts/m7-exit-checks.sh` (the rule list in the header near line 37, `import_check` after the `diaglog-leaf` line at 363), `scripts/check-gates-selftest.sh` (block 22, `block_m7_deps_rule_fires`, after line 483)

**Interfaces:**
- Produces: package `names`, standard library only. Bodies, error texts and doc comments move verbatim from `internal/store/names.go:11-80` (the error strings reach users and tests quote them):

```go
func TextRule(s string) error
const MaxNameBytes = 128
func NameRule(name string) error
func FileNameRule(name string) error
```

- After this task `internal/store` declares none of the four and has no forwarder; it imports `internal/names` for its own check in `acl.go`. `internal/profile`, `internal/repoconfig` and `internal/credential` no longer import `internal/store`.

- [ ] **Step 1: Write the failing tests** in `internal/names/names_test.go`

Move `TestNameRule`, `TestTextRule` and `TestFileNameRule` from `internal/store/names_test.go` unchanged (package `names`), and add:

```go
func TestMaxNameBytes(t *testing.T)
// MaxNameBytes == 128; NameRule(strings.Repeat("a", 128)) == nil; NameRule(strings.Repeat("a", 129)) != nil
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/names/`
Expected: FAIL (`undefined: NameRule` and the rest).

- [ ] **Step 3: Move the rules**

Create `internal/names/names.go` with the four declarations and a package comment (`// Package names holds the name and text rules the Store, the core, the server and the clients share. It imports the standard library only (rule names-leaf).`). Delete `internal/store/names.go`; `ValidKind` goes to `internal/store/channels.go` beside `Kind`, `TestValidKind` to a new `internal/store/channels_test.go`, the permissions assertions to `acl_test.go` as `TestAllPermissions`; delete `internal/store/names_test.go`.

- [ ] **Step 4: Repoint every caller**

- `store.FileNameRule`, `store.NameRule`, `store.TextRule` and `store.MaxNameBytes` become `names.X` in every file under Files; inside `internal/store`, `NameRule(` in `acl.go:42` becomes `names.NameRule(`. Fix each file's imports (`goimports` order: `internal/names` among the module's packages); a file that used `internal/store` only for a rule loses that import.
- Comments follow: `store.X` becomes `names.X`, and an unqualified `NameRule`, `TextRule`, `FileNameRule` or `MaxNameBytes` in a doc comment of `internal/store/*.go` or `internal/store/sqlstore/*.go` becomes `names.X`.
- `internal/cli/hosthint.go`: delete the mirror `validHint` (it existed because `internal/cli` may not import `internal/store`; it may import `internal/names`); the check at `hosthint.go:26` becomes `names.NameRule(h) != nil`. Delete `TestValidHintMatchesNameRule` from `hosthint_test.go` (there is no mirror left to compare) and that file's `internal/store` import; `TestHostHint` gains one row, `{"nul", "a\x00b", nil, ""}`.
- `internal/server/spec_bounds_test.go`: the `Source` strings say `names.NameRule`.

- [ ] **Step 5: The leaf rule and its mutation**

- `scripts/m7-exit-checks.sh`: `check_allowlist names-leaf ./internal/names "$MOD/internal/names"` after the `diaglog-leaf` line, and `names-leaf` in the header's rule list with one sentence (`internal/names` imports the standard library only).
- `scripts/check-gates-selftest.sh`, block 22: `m7_probe "$label" internal/names/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/names imports $m/internal/oidctest" names-leaf`.
- Prove it by hand now (the selftest reads a commit): write `internal/names/probe_m7.go` (`package names`, a blank import of `github.com/ericfitz/agentmesh/internal/oidctest`), run `bash scripts/m7-exit-checks.sh --deps-only`, expect exit 1 and a `deps_violation=github.com/ericfitz/agentmesh/internal/names imports github.com/ericfitz/agentmesh/internal/oidctest ... [rule names-leaf]` line and no other rule; delete the probe.

- [ ] **Step 6: Verify**

Run: `rg -n '\bstore\.(FileNameRule|NameRule|TextRule|MaxNameBytes)\b' --type go .`
Expected: no output.

Run: `rg -n '\b(FileNameRule|NameRule|TextRule|MaxNameBytes)\b' --type go internal/store | rg -v 'names\.'`
Expected: no output (no declaration, forwarder or dangling comment in the old home).

Run: `go list -deps ./cmd/agentmesh-mcponly | rg 'agentmesh/internal/store'`
Expected: no output, exit 1 (the MCP-only client no longer links the Store contract).

Run: `go build ./... && go vet ./... && make test && make test-conformance`
Expected: every package `ok` (the conformance suites run on both engines; `sqlstore` changed, so a skipped Postgres run is not a pass).

Run: `for s in m4 m5 m6 m7 m8 m10; do bash scripts/$s-exit-checks.sh --deps-only || echo "FAILED $s"; done`
Expected: `deps_ok=1` six times (m10 also `modules=14`), no `FAILED` line.

- [ ] **Step 7: Commit**

```bash
git add internal/names internal/store internal/core internal/server internal/slackbridge internal/credential internal/profile internal/repoconfig internal/cli internal/conformance scripts/m7-exit-checks.sh scripts/check-gates-selftest.sh
git commit -m "refactor(names): the name and text rules move from internal/store to the leaf internal/names (Eric 2026-12-03, #84)"
```

The `names-leaf` mutation of block 22 is proved on a commit by the selftest run of Task 8 Step 6.

### Task 2: The `agentmesh-server` binary

**Files:**
- Create: `cmd/agentmesh-server/main.go`, `cmd/agentmesh-server/main_test.go`
- Modify: `Makefile` (`.PHONY`, new `build-server`, `verify`), `scripts/vet-tags.sh:18`, `.gitignore`, `.dockerignore`

**Interfaces:**
- Consumes: `cmd.Run(ctx, args, environ, stdout, stderr) int`, `cmd.WithAbort`, `cmd.AbortFrom` (`internal/server/cmd/cmd.go:40-60`), `version.Version`.
- Produces: package `main` in `cmd/agentmesh-server` with `func run(args, environ []string, stdout, stderr io.Writer) int`, `func serverSignalContext() context.Context`, `var forceExitAfter = 15 * time.Second`; `make build-server` writes `./agentmesh-server`.

- [ ] **Step 1: Write the failing tests** in `cmd/agentmesh-server/main_test.go`

```go
func TestRunVersion(t *testing.T)                 // "version", "-v", "--version": exit 0, stdout == version.Version+"\n", stderr empty
func TestRunServesWithoutACommand(t *testing.T)   // run(nil, nil, ...): exit 2, stderr contains "exactly one of sqlite or postgres is required"
func TestRunReadsTheEnvironmentWithoutArguments(t *testing.T)
// run(nil, []string{"AGENTMESH_SERVER_SQLITE=" + filepath.Join(t.TempDir(), "x.db")}, ...): exit 2, stderr contains "listen is required"
func TestRunAdmin(t *testing.T)                   // {"admin"}: exit 2, stderr contains "a subcommand is required"
func TestRunRefusesTheServerWord(t *testing.T)    // {"server"} and {"server","admin","users","list"}: exit 2, stderr contains `unexpected argument "server"`, stdout empty
func TestRunHelp(t *testing.T)                    // {"help"}, {"-h"}: exit 0, stdout contains "-listen" and "-registration", stderr empty
func TestServerSignalHelper(t *testing.T)         // moved from /main_test.go:243-257, unchanged
func TestServerSecondSignal(t *testing.T)         // moved from /main_test.go:259-331, unchanged
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./cmd/agentmesh-server/`
Expected: FAIL (the package has no non-test files; `run` is undefined).

- [ ] **Step 3: Write `cmd/agentmesh-server/main.go`**

`main` is `os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))`. `run`: exactly one argument that is `version`, `-v` or `--version` prints `version.Version` and returns 0; exactly `help` calls `cmd.Run` with `[]string{"-h"}`; everything else is `cmd.Run(serverSignalContext(), args, environ, stdout, stderr)`. Copy `serverSignalContext` and `forceExitAfter` from `/main.go:34-56` with their comments, replacing `agentmesh server` by `agentmesh-server`. The root `main.go` keeps its own copy until Task 7. Package comment: `// Command agentmesh-server is the API server and its host commands (ADR 0030 Decision 6). It is built into the container image only; the commands are in internal/server/cmd.`

- [ ] **Step 4: Run the tests**

Run: `go test ./cmd/agentmesh-server/`
Expected: `ok`.

- [ ] **Step 5: Build wiring**

- `Makefile`: add `build-server` to `.PHONY`; new target after `build-mcponly`:
  `build-server: ## Build the agentmesh-server binary (no cgo; the API server, shipped only in the container image)` with recipe `go build -trimpath -o agentmesh-server ./cmd/agentmesh-server`; in `verify`, add `$(MAKE) build-server` after `$(MAKE) build-mcponly`.
- `scripts/vet-tags.sh:18`: build `./cmd/agentmesh-server` instead of `.` (the tagged `backend_<b>.go` files link only into the server binary once Task 7 lands); fix the header comment.
- `.gitignore`: add `/agentmesh-server`. `.dockerignore`: add `agentmesh-server` and `agentmesh-mcponly`.

- [ ] **Step 6: Verify**

Run: `make build-server && ./agentmesh-server version && make vet-tags`
Expected: the version line; `vet-tags: ok`.

Run: `for s in m4 m5 m6 m7 m8 m10; do bash scripts/$s-exit-checks.sh --deps-only || echo "FAILED $s"; done`
Expected: `deps_ok=1` six times (m10 also `modules=14`), no `FAILED` line: the new main breaks no existing import rule.

- [ ] **Step 7: Commit**

```bash
git add cmd/agentmesh-server Makefile scripts/vet-tags.sh .gitignore .dockerignore
git commit -m "feat(server): agentmesh-server binary over internal/server/cmd (ADR 0030 Decision 6, #84)"
```

### Task 3: The program name in the server's and the clients' texts

**Files:**
- Modify: `internal/server/cmd/cmd.go` (86, 93 and the comments at 35-37), `internal/server/cmd/admin.go` (28, 56, 63, 67, 75, 106, 115, 125, 138, 146, 186, 266, 327, 347, 416, 442, 453, 479), `internal/server/cmd/ca.go:21`, `internal/server/cmd/doc.go`, `internal/core/signingkeys/manager.go:40`, `internal/mcpcli/check.go:99`, `internal/mcpcli/help.go` (155, 425, 429, 439), `api/arazzo.yaml` (45, 1645)
- Test: `internal/server/cmd/cmd_test.go`, `internal/server/cmd/logging_test.go:109`, `internal/core/signingkeys/manager_test.go:135`, `internal/mcpcli/check_test.go:103`, `main_test.go` (root)

**Interfaces:**
- Produces: `const Program = "agentmesh-server"` in `internal/server/cmd/doc.go`; every usage line, flag-set name and error prefix of the package is built from it.

- [ ] **Step 1: Write the failing tests**

```go
// internal/server/cmd/cmd_test.go
func TestUsageNamesTheBinary(t *testing.T)
// Run(ctx, []string{"-h"}, nil, &out, &errb) == 0; out starts with
//   "usage: agentmesh-server [flags] | admin [flags] SUBCOMMAND [args] | version\n" and contains "-listen"
// Run(ctx, []string{"admin"}, ...) == 2; stderr starts with "agentmesh-server admin: a subcommand is required: "
// Run(ctx, []string{"bogus"}, ...) == 2; stderr == "agentmesh-server: unexpected argument \"bogus\"\n"

// main_test.go (root), beside TestNoUnboundedLogsRemain and built the same way
func TestNoRetiredServerCommandText(t *testing.T)
// non-test .go files under internal/ and cmd/ contain neither "agentmesh server admin" nor "agentmesh server: "
```

Change the three existing assertions to the new text: `logging_test.go:109` wants `agentmesh-server: log_file "`; `manager_test.go:135` wants `agentmesh-server admin ca csr`; `check_test.go:103` wants `an administrator runs agentmesh-server admin reset-credential nobody first)`.

- [ ] **Step 2: Run them and see them fail**

Run: `go test . ./internal/server/cmd/ ./internal/core/signingkeys/ ./internal/mcpcli/`
Expected: FAIL in all four packages, each failure quoting the old text (`TestNoRetiredServerCommandText`, `TestUsageNamesTheBinary`, `TestServerLogFileUnwritableExits2`, the manager test, `TestCheckSteps`).

- [ ] **Step 3: Rename**

Add `Program`. In `internal/server/cmd`, replace the literal `agentmesh server admin` by `Program + " admin"` and `agentmesh server` as a flag-set name or error prefix by `Program` (comments included). Leave `cmd.go:270` (`agentmesh server listening on`) alone. Give the serve flag set (`cmd.go:86`) a `fs.Usage` that prints the usage line of Step 1 and then `fs.PrintDefaults()`. In `manager.go:40`, `check.go:99`, `help.go` and `api/arazzo.yaml`, `agentmesh server admin X` becomes `agentmesh-server admin X`; rewrap `help.go` paragraphs to their existing width.

- [ ] **Step 4: Run the tests**

Run: `go test . ./internal/server/... ./internal/core/signingkeys/ ./internal/mcpcli/ ./internal/arazzotest/ ./internal/e2e/`
Expected: `ok` for each (`TestHelpExamples` compares `help.go`'s `>` lines with real output, so it proves `check.go` and `help.go` agree).

- [ ] **Step 5: Commit**

```bash
git add internal/server/cmd internal/core/signingkeys internal/mcpcli api/arazzo.yaml main_test.go
git commit -m "refactor(server): usage and error texts name agentmesh-server (ADR 0030 Decision 6, #84)"
```

### Task 4: The e2e fixture runs the server binary

**Files:**
- Modify: `internal/e2e/e2e_test.go` (55-60, 132-156, 174-190, 244-275, 308-309, 347, 409-413), `internal/e2e/trust_test.go` (58, 151, 211), `internal/e2e/workflows_test.go` (141, 153, 176, 235), `internal/e2e/zz_examples_test.go` (191, 210), `internal/e2e/slack_test.go` (109, 162, 163), `internal/e2e/helper_test.go:55`, `internal/e2e/mcponly_test.go:45`

**Interfaces:**
- Consumes: `./cmd/agentmesh-server` (Task 2).
- Produces, in `e2e_test.go`:

```go
var serverBin string                                                   // the built agentmesh-server
func runBin(bin, home, stdin string, args ...string) result           // runIn's body with the binary as a parameter
func runServer(home string, args ...string) result                    // runBin(serverBin, home, "", args...)
func mustRunServer(t testing.TB, home string, args ...string) result  // fails unless exit 0
func startProcBin(t *testing.T, bin, home string, args ...string) *proc // startProc's body; startProc keeps binPath
```

- [ ] **Step 1: Build the third binary in `runMain`** (`go build -trimpath -o <root>/agentmesh-server ./cmd/agentmesh-server`, `CGO_ENABLED=0`, same error handling as the two builds there) and add the helpers above; `runIn` becomes `runBin(binPath, ...)`.

- [ ] **Step 2: Move every server call to the server binary**

- `run(home, "server", "admin", X...)` becomes `runServer(home, "admin", X...)`; `mustRun(t, home, "server", "admin", X...)` becomes `mustRunServer(t, home, "admin", X...)` (15 sites, listed under Files).
- `e2e_test.go:308-309` and `trust_test.go:58-60`: the argument list loses its leading `"server"` and the process is `serverBin` (`exec.Command(serverBin, ...)`, `startProcBin(t, serverBin, ...)`).
- `bootstrapCA` (`e2e_test.go:244-275`) mixes two binaries: its steps become `{bin string; args []string}`; `ca init` and `ca sign` run `binPath`, `admin ... ca csr` and `admin ... ca install` run `serverBin`.
- Fix the comments that say `agentmesh server` or "the binary's server" where they now mean `agentmesh-server`.

- [ ] **Step 3: Verify nothing is left and the counts hold**

Run: `rg -n '"server", *"(admin|-listen)"' internal/e2e`
Expected: no output.

Run (`$LOG` is a file in the session scratch directory): `go test -count=1 -v ./internal/e2e/ >"$LOG" 2>&1; bash scripts/m6-exit-checks.sh "$LOG" && bash scripts/m10-exit-checks.sh "$LOG"`
Expected: `sequence=16`, `exitcodes=11`, `mcponly=9`, `help=6`, `fail=0`, `pkg_ok=1`, `deps_ok=1`.

- [ ] **Step 4: Commit**

```bash
git add internal/e2e
git commit -m "test(e2e): run the server and its host commands from agentmesh-server (#84)"
```

The tests that call `cmd.Run` or `cmd.RunWith` in process (`internal/client/server_test.go`, `internal/client/human_test.go`, `internal/mcpcli/server_test.go`, `internal/cli/register_test.go`, `login_test.go`, `human_test.go`, `internal/e2e/slack_test.go:74`, `internal/conformance/bus/*`, `internal/server/cmd/*`) pass no `server` word and need no change.

### Task 5: The CATS harness runs the server binary

**Files:**
- Modify: `scripts/cats-harness.sh` (198-206, 242, 277-290, 307-322, and the header's description of what `up` builds), `scripts/cats-harness-selftest.sh` (64, 163), `scripts/cats-precommit-selftest.sh` (41, 410), `scripts/cats-precommit.sh:33`

**Interfaces:**
- Produces: in `cats-harness.sh`, `ams() { "$DIR/agentmesh-server" "$"; }` beside `am`; `$DIR/agentmesh-server` beside `$DIR/agentmesh`.

- [ ] **Step 1: Make the selftest expect the new process name (the failing test)**

In `case_server_argv` (`scripts/cats-harness-selftest.sh:366`), before the `-set` loop: `case "$cmd" in "$D/agentmesh-server -listen "*) ;; *) fail "the server is not $D/agentmesh-server: $cmd" ;; esac`. Change nothing else yet: the selftests' cleanup must still match the old process name while the harness still starts it.

- [ ] **Step 2: Run it and see it fail**

Run: `make cats-selftest`
Expected: FAIL in the `server-argv` case with `the server is not .../agentmesh-server`.

- [ ] **Step 3: Change the harness and the selftests' process patterns together**

- The four `pgrep -f` patterns of the two selftests (`cats-harness-selftest.sh` 64 and 163, `cats-precommit-selftest.sh` 41 and 410) become `.../agentmesh-server ` (trailing space, so the client binary `agentmesh` never matches): `"$TMP/[^ ]*/agentmesh-server "`, `"$D/agentmesh-server "`, `"$HOOKTMP/[^ ]*/agentmesh-server "`.

- `do_up`: after the existing build, `go build -trimpath -o "$DIR/agentmesh-server" ./cmd/agentmesh-server` with the same failure handling (`die 3 "go build failed"`).
- `am server admin ...` becomes `ams admin ...` (lines 285, 289, 312, 314, 316). `am ca init` and `am ca sign` stay on the client binary.
- The start (line 321) is `"$DIR/agentmesh-server" -listen "127.0.0.1:$PORT" -sqlite "$db" ...`.
- `server_alive` matches `*"$DIR/agentmesh-server "*`; its comment and the `jq` comment at 329 follow. The `jq` filter itself is unchanged (the listening line keeps its text).

- [ ] **Step 4: Run**

Run: `make cats-selftest`
Expected: exit 0, both selftests' summary lines. `case_second_up_refused` (a second `up` exits 3 while the first server lives) is what proves `server_alive` still recognizes the process.

State (Definition of Done D): `up` over a failed run's leftovers and `down` depend on `server_alive`; with the old pattern they would report "cleaned leftovers (pid dead)" for a live server and leave it holding the port. The selftest's second-up and leftover cases cover it.

- [ ] **Step 5: Commit**

```bash
git add scripts/cats-harness.sh scripts/cats-harness-selftest.sh scripts/cats-precommit-selftest.sh scripts/cats-precommit.sh
git commit -m "test(cats): the harness builds and runs agentmesh-server (#84)"
```

### Task 6: The image builds `agentmesh-server`

**Files:**
- Modify: `Dockerfile` (10, 14, 19), `Makefile` (43-44), `scripts/docker-smoke.sh`, `deploy/docker-compose.yml` (6-17, 36), `.github/workflows/publish-image.yml:80`, `.github/workflows/ci.yml` (the `docker-smoke` job, 104-110), `README.md:13`

**Interfaces:**
- Consumes: `./cmd/agentmesh-server` (Task 2), the texts of Task 3.
- Produces: image entrypoint `/agentmesh-server`; local tag `agentmesh-server:local`.

- [ ] **Step 1: Change the smoke test first (it is the image's test)** in `scripts/docker-smoke.sh`

- `IMAGE="agentmesh-server:smoke"`.
- Precondition at the top: `command -v go >/dev/null || fail "go is not installed: the root CA tool is built on the host until agentmesh-deploy holds it (ADR 0030 Decision 7)"`.
- New `TOOLS` temp directory, made and removed like `DATA`; after step 1, `(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$TOOLS/agentmesh" .)`.
- New step 2c: `expect_exit "$NAME-nocfg" 2 'unexpected argument "server"' "$IMAGE" server -listen 0.0.0.0:8420`.
- Step 3: `--entrypoint /agentmesh-server "$IMAGE" version`. New step 3b: `docker run --rm --entrypoint /agentmesh "$IMAGE" version` must exit non-zero (`fail "the image still holds the client binary"` otherwise).
- Step 4b: `ca init -dir "$DATA/ca"` and `ca sign -dir "$DATA/ca" "$DATA/intermediate.csr" >"$DATA/intermediate.pem"` run `"$TOOLS/agentmesh"` on the host; the two `admin ... ca csr|install` commands run in the image through a renamed helper `server_run` (`--entrypoint /agentmesh-server`), without the word `server`.
- Step 4c: the four texts are `agentmesh-server: awskms:` and so on.
- Step 7: `docker exec "$NAME" /agentmesh-server admin -sqlite /data/agentmesh.db ...` (two commands).
- Header comment: say that the root tool comes from a host build.

- [ ] **Step 2: Run it and see it fail**

Run: `make docker-smoke`
Expected: FAIL at step 2c or 3 (the image still has `/agentmesh` and no `/agentmesh-server`).

- [ ] **Step 3: Change the image and its users**

- `Dockerfile`: build `./cmd/agentmesh-server` to `/out/agentmesh-server` (same `-trimpath`, `-tags "${BUILD_TAGS}"` and `-ldflags`; `scripts/m9-exit-checks.sh` needs the `internal/version.Version` string to stay); `COPY --from=build /out/agentmesh-server /agentmesh-server`; `ENTRYPOINT ["/agentmesh-server"]`; `CMD []`.
- `Makefile`: `docker-image` builds and documents `agentmesh-server:local`.
- `deploy/docker-compose.yml`: `image: agentmesh-server:local`; in the header comment `--entrypoint /agentmesh-server`, `$RUN admin ca csr ...`, `$RUN admin ca install ...`; the `agentmesh ca init|sign` lines stay (the host's client, `make build`). `command`, service names and settings are unchanged.
- `publish-image.yml:80`: `--entrypoint /agentmesh-server`.
- `ci.yml` `docker-smoke` job: add the `actions/setup-go` step the neighboring jobs use (same pinned commit, `go-version-file: go.mod`) before `make docker-smoke`.
- `README.md:13`: the image name in the `docker run` line.

- [ ] **Step 4: Run**

Run: `make docker-smoke && make release-lint`
Expected: `docker-smoke: ok`; actionlint and shellcheck clean.

State (D): a second smoke run and a killed one behave as before (named containers removed first and by the trap); the trap now also removes `TOOLS`.

Not in the tree: Eric's machine-local stack (`.local/docker/compose.yml:27` `image: agentmesh:local`, `.local/docker/admin.sh:11` `/agentmesh server admin`) is git-ignored and stops working with this task. Do not edit it; name both lines in the task report so Eric changes them (`agentmesh-server:local`, `/agentmesh-server admin`).

- [ ] **Step 5: Commit**

```bash
git add Dockerfile Makefile scripts/docker-smoke.sh deploy/docker-compose.yml .github/workflows/publish-image.yml .github/workflows/ci.yml README.md
git commit -m "build(docker): the image holds agentmesh-server only (ADR 0030 Decision 6, #84)"
```

### Task 7: Remove `server` from the client

**Files:**
- Modify: `main.go`, `main_test.go`, `internal/cli/cli.go` (14-17)
- Test: `main_test.go`, `internal/e2e/e2e_test.go` (or a new `internal/e2e/noserver_test.go`, `//go:build !windows` like the package)

**Interfaces:**
- Consumes: Tasks 2, 4, 5 and 6 (nothing runs the client's `server` any more).
- Produces: root `run` is `cli.Main(signalContext(), args, environ, os.Stdin, stdout, stderr)` and nothing else; the root package no longer imports `internal/server/cmd`.

- [ ] **Step 1: Write the failing tests**

```go
// main_test.go (root)
func TestServerCommandIsGone(t *testing.T)
// {"server"}, {"server","admin"}, {"server","-h"}: exit 2, stderr contains `unknown command "server"`, stdout empty;
// !strings.Contains(usage, "|server|")

// internal/e2e
func TestClientHasNoServerCommand(t *testing.T)
// r := run(fx.homeA, "server", "-listen", "127.0.0.1:0"); r.code == 2; r.err contains `unknown command "server"`
```

In `TestUsageListsEveryCommand` drop `"server"` and make the count 22.

- [ ] **Step 2: Run them and see them fail**

Run: `go test . -run 'TestServerCommandIsGone|TestUsageListsEveryCommand'`
Expected: FAIL (`server` still dispatches; 22 names against a usage that lists it).

- [ ] **Step 3: Remove**

- `main.go`: delete the `cmd` import, `forceExitAfter`, `serverSignalContext` and the `server` branch of `run`; fix the package comment (`// Command agentmesh is the client: the CLI, the stdio MCP server and the hooks.`) and `signalContext`'s comment.
- `main_test.go`: delete `TestUsageListsServer`, `TestRunServerRejectsMissingFlags`, `TestUsageListsServerAdmin`, `TestServerSignalHelper`, `TestServerSecondSignal` (Task 2 holds the last two) and the `cmd` import.
- `internal/cli/cli.go`: remove `server|` from `Usage` and the two comment lines about `server`.

- [ ] **Step 4: Run**

Run: `go test . ./internal/cli/ ./internal/e2e/ && go list -deps . | rg -c 'internal/server/cmd|jackc/pgx/v5/stdlib|slack-go'`
Expected: `ok` three times; `rg` prints nothing and exits 1 (the client no longer links the server command, the Postgres driver or slack-go).

Run: `for s in m4 m5 m6 m7 m8 m10; do bash scripts/$s-exit-checks.sh --deps-only || echo "FAILED $s"; done`
Expected: `deps_ok=1` six times, no `FAILED` line.

- [ ] **Step 5: Commit**

```bash
git add main.go main_test.go internal/cli/cli.go internal/e2e
git commit -m "feat!: agentmesh loses server and server admin (ADR 0030 Decision 6, #84)"
```

### Task 8: The import rules and their mutations

**Files:**
- Create: `scripts/m11-exit-checks.sh`
- Modify: `scripts/m4-exit-checks.sh` (header 19-25, `import_check` 76-82), `scripts/check-gates-selftest.sh` (block 12 at 363-377, the probes at 1599 and 1823, a new block 43 and its call at the end), `Makefile` (`verify` recipe and its `##` text)

**Interfaces:**
- Consumes: `deps_probe LABEL FILE IMPORT WANT [SCRIPT]` (`check-gates-selftest.sh:349`), which runs `SCRIPT --deps-only` and wants exit 1 and the line `WANT`.
- Produces: `scripts/m11-exit-checks.sh --deps-only` (its only mode): prints `deps_ok=1` and exits 0, or prints one `deps_violation=<binary import path> links <package> [rule full|interim]` line per hit and exits 1; any other argument list prints `usage: ... --deps-only` on stderr and exits 2; a `go list` failure exits 2 naming the pattern.

- [ ] **Step 1: Write `scripts/m11-exit-checks.sh`**

Header comment: ADR 0030 Proposal 5, the two clauses, ruling 3 of this plan, Eric's no-exception decision for `internal/store`, and what plans 2 and 3 change. Two arrays at the top drive it:

```bash
FULL=(./cmd/agentmesh-mcponly)   # plan 2 adds ./cmd/agentmesh-deploy; plan 3 moves . here
INTERIM=(.)                      # plan 3 deletes this clause
```

For each pattern, read `go list -deps PATTERN` once and match every line:

- `full` forbids `^$MOD/internal/store(/|$)` (the contract package included: Task 1 took the name rules out of it, so no client needs it), `^$MOD/internal/server(/|$)`, `^$MOD/internal/core(/|$)` and `^github.com/jackc/pgx(/|$)`; it skips exactly `$MOD/internal/core/notify`, the ADR's one exception.
- `interim` forbids exactly what the split removed from the client's set: `$MOD/internal/server/cmd`, `$MOD/internal/server/config`, `$MOD/internal/server/telemetry`, `$MOD/internal/store/postgres`, `$MOD/internal/core/notify/pgnotify`, `$MOD/internal/core/inspect`, `$MOD/internal/slackbridge`, `^$MOD/internal/slackapi(/|$)`, `github.com/jackc/pgx/v5` (that package exactly), `^github.com/jackc/pgx/v5/(stdlib|pgxpool)$`, `^github.com/jackc/puddle/`, `^github.com/slack-go/slack(/|$)`, `^go\.opentelemetry\.io/`.

- [ ] **Step 2: Prove each clause by hand in the working tree** (the selftest cannot see uncommitted files)

For each row: write the probe file (`package mcpcli` or `package main`, one blank import), run `bash scripts/m11-exit-checks.sh --deps-only`, check exit code and line, delete the probe.

| Probe file | Import | Exit | Line |
|---|---|---|---|
| (none) | | 0 | `deps_ok=1` |
| `internal/mcpcli/probe_m11.go` | `$MOD/internal/store/sqlstore` | 1 | `deps_violation=$MOD/cmd/agentmesh-mcponly links $MOD/internal/store/sqlstore [rule full]` |
| `internal/mcpcli/probe_m11.go` | `$MOD/internal/server` | 1 | `... links $MOD/internal/server [rule full]` |
| `internal/mcpcli/probe_m11.go` | `$MOD/internal/core/rules` | 1 | `... links $MOD/internal/core/rules [rule full]` |
| `internal/mcpcli/probe_m11.go` | `github.com/jackc/pgx/v5/pgconn` | 1 | `... links github.com/jackc/pgx/v5/pgconn [rule full]` |
| `internal/mcpcli/probe_m11.go` | `$MOD/internal/core/notify` | 0 | `deps_ok=1` |
| `internal/mcpcli/probe_m11.go` | `$MOD/internal/store` | 1 | `... links $MOD/internal/store [rule full]` |
| `probe_m11.go` (root) | `$MOD/internal/server/cmd` | 1 | `deps_violation=$MOD links $MOD/internal/server/cmd [rule interim]` |
| `probe_m11.go` (root) | `$MOD/internal/store/postgres` | 1 | `deps_violation=$MOD links $MOD/internal/store/postgres [rule interim]` |
| `probe_m11.go` (root) | `github.com/jackc/pgx/v5/stdlib` | 1 | `deps_violation=$MOD links github.com/jackc/pgx/v5/stdlib [rule interim]` |

Also: no arguments, `x` and `--deps-only extra` each exit 2 with a `usage:` line.

- [ ] **Step 3: Extend m4** (`scripts/m4-exit-checks.sh`)

Replace the six per-binary lines of `import_check` by one loop over `. ./cmd/agentmesh-mcponly ./cmd/agentmesh-server` that calls `check_deps "$b"` for `internal/respcheck`, `internal/arazzotest`, `internal/trusttest` and `internal/bus/local`. Header: the two "both binaries" paragraphs become three binaries, plus a paragraph for `internal/bus/local` (test-only: the conformance suite's core-level transport; ADR 0030 Proposal 2).

Run: `bash scripts/m4-exit-checks.sh --deps-only`
Expected: `deps_ok=1`.

- [ ] **Step 4: Add the mutations** to `scripts/check-gates-selftest.sh`

- Block 12 (`block_deps_rule_fires`), four more `deps_probe` lines: `cmd/agentmesh-server/probe_m4.go` importing `$m/internal/respcheck` (want `deps_violation=$m/cmd/agentmesh-server imports $m/internal/respcheck`), and `internal/bus/local` imported from `probe_m4.go`, `cmd/agentmesh-mcponly/probe_m4.go` and `cmd/agentmesh-server/probe_m4.go` (want `deps_violation=<that package> imports $m/internal/bus/local`).
- Beside the probes at lines 1599 and 1823, one `cmd/agentmesh-server/probe_m4.go` probe each for `internal/arazzotest` and `internal/trusttest`.
- New block 43, `block_m11_deps_rule_fires`, label `m11-deps-rule-fires`, built like block 33's first half (`check-gates-selftest.sh:1200-1223`): the clean-tree check, the eight exit-1 rows of Step 2 through `deps_probe ... m11-exit-checks.sh`, the one exit-0 exception row written out as block 33 does for `internal/core/notify`, the three usage cases, then `finish` and `revert`. Add a `# --- 43. m11-deps-rule-fires ---` comment that states the two clauses, and call the block after `block_provenance_gates_fire`.

- [ ] **Step 5: Put the rule under `make verify`**

In the `verify` recipe add `bash scripts/m11-exit-checks.sh --deps-only` after the m10 line; in its `##` text add `build-server` and "the m11 client import rule".

Run: `bash scripts/m11-exit-checks.sh --deps-only && make release-lint`
Expected: `deps_ok=1`; shellcheck clean (`release-lint` globs `scripts/*.sh`).

- [ ] **Step 6: Commit, then run the selftest on the commit**

```bash
git add scripts/m11-exit-checks.sh scripts/m4-exit-checks.sh scripts/check-gates-selftest.sh Makefile
git commit -m "test(gates): m11 client import rule; m4 covers agentmesh-server and bus/local (ADR 0030 Proposals 2 and 5, #84)"
```

Run in the background (minutes; the pre-push bound is 5400 s): `make check-gates-selftest`
Expected: `selftest: ok deps-rule-fires`, `selftest: ok m7-deps-rule-fires` (Task 1's `names-leaf` probe), `selftest: ok m11-deps-rule-fires`, `selftest: ok cats-gates-fire` (block 40 runs Task 5's selftests) and the last line `check-gates-selftest: OK`. A failure is fixed in a new commit and the selftest run again.

### Task 9: CLAUDE.md and the done gate

**Files:**
- Modify: `CLAUDE.md`

- [ ] **Step 1: Correct every sentence of `CLAUDE.md` that this plan made false**

Find them: `rg -n 'agentmesh server|server admin|agentmesh:local|build-mcponly|both binaries|main\.go|m10 dependency rule|vet-tags|store\.MaxNameBytes' CLAUDE.md`. At least:

- the opening line (one Go CLI and stdio MCP server, plus a separate `agentmesh-server` binary);
- Build (`make build-server`, `cmd/agentmesh-server`, image only);
- Done gate (`build-server`; the m4 rule covers three binaries and keeps `internal/bus/local` out of each; the m11 rule: full clause for `agentmesh-mcponly`, interim clause for the client until local mode goes);
- "Run the server" and "Host commands" (`agentmesh-server [flags]`, `agentmesh-server admin ...`); the shutdown sentence (`serverSignalContext` in `cmd/agentmesh-server/main.go`);
- `make docker-image` (`agentmesh-server:local`) and the docker-smoke sentence (host-built root tool);
- the m6 exit-checks sentence about the e2e test ("builds the binary" is three binaries; `cmd.Run` is what `cmd/agentmesh-server`'s `main` calls);
- the CATS sentence (builds `agentmesh` and `agentmesh-server`);
- the m4 and key-provider sentences that name `.` as the binary that links the backends (`vet-tags` builds `./cmd/agentmesh-server`);
- a new line under Commands for `scripts/m11-exit-checks.sh --deps-only` and block 43.

- the request-bounds sentence (`names.MaxNameBytes`), and a new Design line for `internal/names` (the four rules, standard library only, rule `names-leaf` in `scripts/m7-exit-checks.sh`, mutation in selftest block 22; no client package imports `internal/store`).

Do not restate global rules; keep each fact where it is now.

- [ ] **Step 2: The done gate**

Run: `make verify`
Expected: last line `verify: OK` (the Postgres suites must have run; a skip is not a pass).

- [ ] **Step 3: Commit**

```bash
git add CLAUDE.md docs/adr/0030-network-only-server-and-separate-engines.md
git commit -m "docs: CLAUDE.md for the agentmesh-server split and internal/names (#84)"
```

- [ ] **Step 4: Record the checks the push selects**

Run in the background: `make pre-push-checks`
Expected: `windows-test`, `verify-linux` and `gates-selftest` are all selected and pass (or "already passed"). `windows-test` needs the test VM and the Keychain items (`docs/windows-test.md`); if it cannot run here, say so and leave it to Eric, never skip it silently. Report unpushed commits; pushing is Eric's.

## Left for the later plans

- Plan 2: `./cmd/agentmesh-deploy` joins `FULL` in `scripts/m11-exit-checks.sh` and the m4 loop; `agentmesh ca` moves out of the client; the smoke test's host-built root tool becomes `agentmesh-deploy ca`.
- Plan 3: `.` moves from `INTERIM` to `FULL` and the interim clause is deleted.
- Plan 4: `docs/` (find the stale commands with `rg -n 'agentmesh server' docs README.md`, ADRs excepted), `docs/release.md` and the `IMAGE_REPOSITORY` value, the release preflight.
