# ADR 0030 Plan 2: `agentmesh-deploy`, the Linux-only Server and Issue #87 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `agentmesh-deploy`, the standalone tool that deploys a local agentmesh server into Docker or Rancher Desktop (root CA tool, `up`, `down`, `status`, `logs`, `admin`), and move `agentmesh ca` into it. Before that: close issue #87 (an anchor-only mode of the gate selftest inside `make verify`, and two more paths in the `gates-selftest` pre-push rule), and build Eric's platform decision of 2026-12-04: `agentmesh-server` is Linux only, so Windows stops building and testing server code and `make verify` on a Mac runs the server tests in a Linux container.

**Architecture:** `cmd/agentmesh-deploy` is a thin main over a new package `internal/deploy`. The tool renders one compose file and its env files into a state directory under the agentmesh config directory and drives `docker compose` through one runner (`os/exec`, no Docker SDK). Nothing is bind-mounted: the root certificate and the Dex configuration go into named volumes as tar streams (`docker compose cp -`), the intermediate key is created inside the trust volume by the server image's own `admin ca csr`, and the request and the certificate cross over standard output and standard input, so the same steps work on macOS, Linux and Windows. The tests run the tool against a fake `docker` that is the Go test binary itself (it runs in the Windows VM), and one tagged test runs it against real Docker.

The platform work rests on one computed fact, the server-only package set (what the server binary links and no client binary does), which `tools/pkgsets` derives from `go list`; every native target and the Windows guest job take their package list from it, and `scripts/verify-linux.sh --tree` runs the rest on Linux.

**Tech Stack:** Go (`CGO_ENABLED=0`), `docker` and `docker compose` CLI, bash gate scripts, `golang.org/x/crypto/bcrypt` (the Dex password hash).

**Spec:** `docs/adr/0030-network-only-server-and-separate-engines.md` (Decisions 7, 8 and 11, Proposals 5, 6 and 7); the ADR's addendum of 2026-12-04 (decisions 13 to 17 and the test classification rule); issue #87 with Eric's decision of 2026-12-04. This is plan 2 of 4: plan 1 (the server split) is built, plan 3 removes local mode and SQLite, plan 4 is windows-test, release, installers and docs.

## Global Constraints

- Decision 7, verbatim: "A new Go binary, `agentmesh-deploy` (`cmd/agentmesh-deploy`), in this repository and in the release archives next to `agentmesh` and `agentmesh-mcponly`, configures and deploys a local server into Docker or Rancher Desktop. It absorbs the offline root CA tool (`agentmesh ca`), creates the trust material and drives the `docker` CLI. The tests use it too."
- Proposal 6: local deployment only; `docker` and `docker compose` CLI, no Docker SDK; the tests run against a fake `docker`; macOS, Linux and Windows. Commands `ca init|sign|revoke` ("today's `agentmesh ca`, unchanged rules and lock"), `up [-postgres DSN] [-port N] [-image REF] [-listen ADDR] [-name N] [-set name=value]...`, `down [-purge]`, `status`, `logs`, `admin ...`. `up` "never rewrites a profile silently".
- Proposal 7 (Definition of Done D): a second `up` against a running deployment changes nothing and says so; `up` after a failed `up` reuses the trust material it finds and recreates the containers; overlapping runs are serialized by a lock in the state directory; `down` keeps the database volume and the trust material; `down -purge` removes both after an exact `yes`.
- ADR 0030 addendum, decision 13 (Eric 2026-12-04): `agentmesh-server` runs on Linux only (the container image, linux/amd64 and linux/arm64); `agentmesh`, `agentmesh-mcponly` and `agentmesh-deploy` stay supported on Windows x64 and arm64, macOS arm64 and Linux. Server code is neither built nor tested for Windows; on a Mac it is built and tested for Linux only, in a container with a sibling Postgres. Removing the `_windows.go` and `_darwin.go` code of the server packages is issue #98: no task of this plan deletes or edits such a file.
- From Task 3 on, a package whose tests link server-only code does not run natively on a Mac (`internal/e2e`, `internal/server/cmd`, `internal/conformance/...` and the others `go run ./tools/pkgsets native` leaves out). Run one with `bash scripts/verify-linux.sh --tree --log FILE -- go test ...` (or `make test-linux CMD='go test ...'`); never with a native `go test`. From Task 4 on, a test in a package a client links that needs server-only code goes in a `*_linux_test.go` file.
- Issue #87, Eric 2026-12-04: (1) an anchor-only mode of `scripts/check-gates-selftest.sh` in which each `mutate_*` helper checks that its anchor occurs exactly once and runs no test, run inside `make verify`; (2) `api/arazzo.yaml` and `api/openapi.yaml` join the `gates-selftest` path rule of `scripts/pre-push.sh`, covered in `scripts/pre-push-selftest.sh`.
- Out of scope, do not touch: SQLite and local mode (plan 3: the server still takes `-sqlite`, `make test` stays Docker-free, the built-in `default` profile stays local, `agentmesh install` still writes it); `release/build-archive.sh`, `release.sh` `BIN_NAMES`, the installers, `publish-image.yml` (plan 4); `api/openapi.yaml`, `internal/gen`; the m10 allowlist; `docs/` except this plan, ADR 0020, `docs/windows-test.md`, ADR 0030's status line and the two `docs/ops` files Task 7 names; the selftest's, the CATS harness's and the pre-commit hook's native runs of server code on a Mac (plan ruling 22).
- `go.mod` changes in exactly one way: `golang.org/x/crypto` becomes a direct requirement (Task 11). `make tidy-check` must stay clean.
- Pre-release rule: no shim. `agentmesh ca` becomes an unknown command (Task 7).
- No secret (a database password, a DSN, a `-set` value, the Dex password) is ever an argument of a `docker` call or printed. Secrets live in owner-only files of the state directory.
- No private name from the machine-local stack under `.local/docker` appears in tracked files (no user id, no email address, no `agentbus2` name).
- Every commit keeps `make verify` green. `make docker-smoke` is not part of `verify`; Task 7 keeps it green. Work lands on `main`, no PRs.
- Done gate: `make verify` on the final commit, then `make pre-push-checks` (this plan's diff selects all three checks).
- `scripts/check-gates-selftest.sh` in its full mode tests a commit, not the working tree: run it only after committing.
- Shell: zsh runs the Bash tool (no word splitting of `$VAR`; a bare word starting with `=` is a command path); scripts are bash with `set -euo pipefail` and absolute paths; search with `rg PATTERN PATH`; no GNU `timeout` or `sha256sum`; shellcheck SC1091 is accepted; `docker build` must run before tests after a Dockerfile edit. Long commands run in the background and are waited for, never polled with `sleep`.
- American English. Messages of the tool start with `agentmesh-deploy: ` on standard error; results go to standard output.

### The tool's names (plan rulings 2 to 6; every task uses these)

| Thing | Value |
|---|---|
| Deployment name (`-name`) | default `default`; rule `^[a-z0-9][a-z0-9-]{0,31}$` |
| Compose project | `agentmesh-deploy-<name>` |
| State directory | `<config dir>/deploy/<name>/` (0700), `<config dir>` from `profile.ConfigDir` |
| Lock file | `<config dir>/deploy/<name>.lock` (never deleted) |
| Files in the state directory | `deployment.json`, `root/` (the root CA directory), `intermediate.pem`, `compose.yml`, `server.env`, `postgres.env`, `dex.yaml`, `dex-password` |
| Installation name | `deploy-<name>` |
| Root common name | `agentmesh-deploy <name> root` |
| Services | `server`, `postgres` (no external DSN), `dex` (a human is set) |
| Volumes (compose names) | `trust` at `/trust` (server), `pgdata` at `/var/lib/postgresql/data`, `dexcfg` at `/etc/dex/deploy`, `dexdata` at `/var/dex` |
| Postgres image | the reference in `deploy/docker-compose.yml` (`cgr.dev/chainguard/postgres:latest@sha256:0926ac72...`), database, user `agentmesh` |
| Dex image | `ghcr.io/dexidp/dex:v2.45.1@sha256:8499afd690c437f52301efd2b05b2455da5bd2dfc20332cd697dc9937f808462` (v2.46.0 and later hang on refresh: `docs/tui.md`) |
| Dex client, issuer name | client id `agentmesh-deploy`, public, redirect `http://127.0.0.1:8765/callback`; server issuer entry name `dex` |
| Default image | `ghcr.io/ericfitz/agentmesh-server:<version.Version>` when the version is `X.Y.Z`; any other version has no default |
| Docker binary | `AGENTMESH_DOCKER`, else `docker` |
| Exit codes | 0 done; 1 a failure (Docker, the server did not answer, a cancelled purge); 2 usage or a refused input; `admin` returns the server command's own code |

### The docker calls (the tool makes exactly these; the fake answers exactly these)

`C` stands for `compose -p <project> -f <state dir>/compose.yml --project-directory <state dir>`.

| Id | Arguments | Standard input, output |
|---|---|---|
| D1 | `version --format {{.Server.Version}}` | |
| D2 | `compose version --short` | |
| D3 | `compose -p <project> ps -a --format json` | out: one JSON object per line, or one array (`Service`, `State`, `ID`) |
| D4 | `volume ls -q --filter label=com.docker.compose.project=<project>` | out: volume names |
| D5 | `C up --no-start --remove-orphans` | |
| D6 | `C cp - server:/trust` | in: a tar with `root.pem`, mode 0444 |
| D7 | `C cp - dex:/etc/dex/deploy` | in: a tar with `config.yaml`, mode 0444 |
| D8 | `C up -d --wait postgres` | |
| D9 | `C run --rm --no-deps -T server admin ca csr` | out: the request, PEM |
| D10 | `C run --rm --no-deps -T server admin ca install /dev/stdin` | in: the certificate, PEM |
| D11 | `C up -d --remove-orphans` | |
| D12 | `C exec -T server /agentmesh-server admin create-human <email>` | |
| D13 | `inspect --format {{.Image}} <container id>` | out: `sha256:...` |
| D14 | `image inspect --format {{.Id}} <image reference>` | out: `sha256:...` |
| D15 | `C logs [--follow] --tail <n> <service>` | |
| D16 | `C exec -T server /agentmesh-server admin <args>...` | the tool's own standard input and output |
| D17 | `compose -p <project> down --remove-orphans` | |
| D18 | `compose -p <project> down -v --remove-orphans` | |

These forms were run against Docker 29.10.1 and Compose 5.8.1 on 2026-12-04 while this plan was written: D5, D6 and D7 on created, never started containers; D9 and D10 (`ca install -` is refused, `/dev/stdin` works); `create-human` prints `<email> created`, then `<email> already exists` (exit 0 both times); `ca install` prints `installed ...`, then `unchanged <thumbprint>`; D13 equals D14 for a running container (the containerd image store included); D18 removes the project's volumes without the compose file; a `NAME='value'` line of an `env_file` reaches the container literally (JSON, `$`, `#` and spaces included). A file copied with mode 0600 is unreadable to the image's user, so D6 and D7 set the mode in the tar.

## Review Focus

- A person who ran `down -purge` and a new `up` follows the printed fix and the client works again. With `root_thumbprint` in the profile, `-accept-new-root` alone is refused (`docs/install.md`: "change the profile member first"), so the message must name the member. Task 11 (`TestProfileRootMismatch`), Task 14 (phase `new-root` runs the printed steps against real Docker).
- A deployment name that Docker already holds but this configuration directory did not create (a test's temporary config directory against the user's real deployment; a state directory deleted by hand): refused before anything is written or started, never adopted. Task 10 (`TestUpRefusesForeignDeployment`).
- A plain `up` after `up -postgres DSN -human EMAIL` and a `down`: the same deployment comes back; the server is not moved to an empty sibling database and Dex is not dropped. Task 9 (`TestMergeOptions`), Task 10 (`TestUpAfterDownRestoresDeployment`).
- A client test file gains an import of server-only code, and its whole package silently leaves the Windows and macOS runs (the native set is computed, so nothing fails). Task 4 (`make platform-check`, `TestRealCheckPasses`, the probe of selftest block 44).
- `make verify` passes on a Mac although no server test ran: the package selection failed or came back empty and `go test` ran nothing, or a test failed inside the container and the wrapper exited 0. Task 3 (selftest case `tree-fail`, the three mutations of block 44, and the `ok` lines of `internal/e2e` and `internal/conformance/bus` in the real `make test-linux` output).

---

## Eric's decisions of 2026-12-04 (recorded in the ADR 0030 addendum; not the planner's)

- Decision 13: the server is Linux only (Global Constraints). Tasks 2 to 5.
- Decision 14: the root-mismatch notice names the `root_thumbprint` member to change; there is no `up -accept-new-root`. Task 11.
- Decision 15: a `-listen` address that is not loopback gets `registration=enrollment` unless `-set registration=open`. Plan ruling 7 states the rest.
- Decision 16: `make deploy-e2e` is part of `make verify`. Plan ruling 12 states the rest.
- Decision 17: the windows-test path rule gains the deploy tool's paths (Task 13) and loses the server-only paths (Task 5).

## Plan rulings (the planner's, not Eric's; he may overrule)

1. **`agentmesh ca` leaves the client in this plan** (Task 7). The ADR says the deploy tool absorbs it, and a client that keeps a second copy of the root tool would drift from it.
2. **Package layout.** `cmd/agentmesh-deploy/main.go` over `internal/deploy` (package `deploy`). The package imports `internal/profile`, `internal/pki`, `internal/pki/rootca`, `internal/fileacl`, `internal/filelock`, `internal/atomicfile`, `internal/version`, the standard library and `golang.org/x/crypto/bcrypt`; it must not import `internal/cli` (which links local mode and would break the m11 full clause).
3. **No bind mounts and no host user id.** Named volumes, tar streams and standard input (Architecture). The intermediate key exists only in the `trust` volume. The image gains a directory `/trust` owned by its user (Task 14), so a new `trust` volume is writable by it.
4. **State.** The names of the table above. All options of a deployment, secrets included, are one owner-only file, `deployment.json`; the compose and env files are rendered from it and nothing else.
5. **`up` is sticky.** A flag that is not given keeps the value of the deployment's last `up`; a flag that is given replaces it; `-postgres ""`, `-human ""` and `-set name=` clear one value. So "a second `up` changes nothing" holds for a plain `up`, and a plain `up` after `down` restores the deployment (Review Focus 3).
6. **Flags beyond the ADR's:** `-human EMAIL` (Decision 11), `-dex-port N` (default 5556), `-wait D` (default 60s: how long `up` waits for the server). The DSN may also come from `AGENTMESH_DEPLOY_POSTGRES` (the flag wins), so a password need not be an argument.
7. **`-listen`.** `127.0.0.1` (the default) gives the URL `http://localhost:<port>` and `registration=open`. Any other address must be one IP address that is not `0.0.0.0` or `::`; the URL is then `http://<address>:<port>`, the profile gets `insecure_http` unless the address is `::1`, and registration is `enrollment` unless `-set registration=open` is given (Eric's decision 15).
8. **Profile.** `up` reconciles the profile named `default` and no other, whatever `-name` is (a test gives each deployment its own `AGENTMESH_CONFIG_DIR`). It writes the profile when there is none, adds or replaces `oidc` on a profile that already points at this deployment and says so, and changes nothing else, ever (Task 11).
9. **One root per deployment**, so `up` signs with `sameInstallation` set: a deployment that lost its `trust` volume gets a new key under the same name.
10. **The intermediate is renewed by `up`** when the stored certificate has less than 30 days left; the signed certificate is kept in the state directory and reinstalled (`unchanged`) rather than signed again.
11. **`agentmesh uninstall -purge` refuses while a deployment's state directory exists** and names `agentmesh-deploy down -purge` (Task 12); it would otherwise refuse with "entries agentmesh does not write".
12. **The real-Docker test is `make deploy-e2e`, part of `make verify`** (Eric's decision 16; `verify` already needs Docker; it adds one image build and about two minutes). It is a tagged test (`deploye2e`), so `make test`, `verify-linux` and the Windows job never run it. `make verify` also runs in the dispatch-only `ci.yml` job `verify` and in `release.sh`'s preflight, both on a host with Docker; `scripts/ci-gate-negative.sh` fails at the conformance suites, before it.
13. **Gates.** `./cmd/agentmesh-deploy` joins the m11 full clause and the m4 loop; a new m11 clause `sdk` keeps the Docker SDK and testcontainers out of it (Proposal 6). The windows-test path rule gains `internal/deploy/**` and `cmd/agentmesh-deploy/**` (Eric's decision 17).
14. **Archives and installers wait for plan 4.** `make build-deploy` builds the tool for `verify`, the e2e fixture, CATS and the smoke test.
15. **Docs.** This plan corrects `CLAUDE.md`, `docs/ops/signing-keys.md` and `docs/ops/admin-bootstrap.md` (only `agentmesh ca`, which would otherwise name a command that does not exist) and `deploy/docker-compose.yml`'s comments. The tool's `help` is its guide until plan 4 writes `docs/`.
16. **Default image.** `ghcr.io/ericfitz/agentmesh-server:<version>` for a release build (`X.Y.Z`); any other build (`2.0.0-dev`) has no default, and `up` without `-image` and without a recorded image exits 2 naming `-image` and `make docker-image`. The repository variable `IMAGE_REPOSITORY` is `ghcr.io/ericfitz/agentbus` today; plan 4 must make it and the constant agree.
17. **Anchor mode reads a snapshot.** `--anchors-only` checks the working tree's tracked content through a throwaway worktree of `git stash create` (or `HEAD`), so no code path of the script can write to the developer's tree.
18. **The server-only set is computed.** A package is server-only when `./cmd/agentmesh-server` (four key-provider tags, linux) links it and no client binary does; a package is native on a system when its test binary there links none of them. `tools/pkgsets` (standard library only) computes both; nothing lists them by hand except `SERVER_ONLY_DIRS` in `scripts/pre-push.sh`, which `platform-check` compares with the graph. Until plan 3 the core, the handlers and the SQLite engine are client code (local mode links them) and stay native.
19. **`*_linux_test.go`** is where a client package keeps a test that needs server-only code; the file name is the build constraint, and it selects the `verify-linux` pre-push check by the existing `*_linux*.go` rule. One named exception, `internal/server` (two constants of `internal/slackapi` in its bounds table), stays native until plan 3.
20. **On a Mac `make verify` runs everything Linux-only through `scripts/verify-linux.sh --tree`**: `make test` and the conformance suites on a snapshot of the working tree, and the three `check-gates` steps that run server tests. Client packages are tested twice there (natively and on Linux); that costs minutes and saves a second selection.
21. **A host `AGENTMESH_TEST_POSTGRES_DSN` is honored on a Mac** by passing it into the container with a loopback host rewritten to `host.docker.internal`, so the negative gate and `ci-sim.sh` keep their meaning.
22. **Not moved in this plan:** `make check-gates-selftest` (its direct `go test` calls), the CATS harness and its pre-commit hook, `make test-race`, and `make test-conformance` run by hand still build and run server code natively on a Mac. Plan 3 rewrites the selftest's blocks and the CATS target for Postgres and moves them then. Issue #98 is blocked until that is done.
23. **`make build-server` builds a Linux binary on every host**; `vet`, `lint` and `build-all` cover the native set natively and every package for Linux (`vet-cross` gains a Linux lint).
24. **`test-server` and `test-linux` join the Makefile gate targets** of the pre-push rule (`gate_blocks`), which is Eric's table: a change of their recipes selects `gates-selftest`.

## Question for Eric (the plan builds the default; his answer changes plan 3, not this plan)

**How client tests that need a server are classified.** Proposals 1 and 9 (approved 2026-12-03) have the client tests start the handler in the test process and run that way in the Windows VM, with server code as a test dependency. Decision 13 turns server code off there. The ADR addendum records the default this plan builds: a test whose binary links server-only code is a server test and runs on Linux only. Today that moves 37 test functions of `internal/cli`, `internal/client` and `internal/mcpcli` to Linux (Task 4). After plan 3 removes local mode, the same rule puts about 580 of the 847 tests of `internal/cli`, `internal/mcpserver`, `internal/tui`, `internal/client` and `internal/mcpcli` on Linux only (a function-level scan of today's tests); what stays native on Windows and macOS is the operating-system code and the tests that use a fake.

- Option A (the default, recommended): the rule as written. Plan 3 inherits it; Proposal 9's Postgres for the VM goes.
- Option B: server code stays a permitted test-only dependency of client tests on Windows and macOS. The client tests keep running there, but the core, the handlers and the Postgres engine must keep compiling and passing there, which contradicts decision 13 and blocks issue #98.
- Option C: option A, plus a small black-box suite in plan 4 that runs the client binaries in the VM against the image on the Mac (`agentmesh-deploy up -listen`).

Recommendation: A now, and decide C when plan 4 is written.

---

### Task 1: Issue #87, the anchor-only mode and the two paths

**Files:**
- Modify: `scripts/check-gates-selftest.sh`, `scripts/pre-push.sh` (header path rules, `select_checks`), `scripts/testdata/pre-push/rows.txt`, `Makefile`, `docs/adr/0020-local-ci.md`, `CLAUDE.md`
- Create: `scripts/check-gates-anchors-selftest.sh`

**Interfaces:**
- Produces: `scripts/check-gates-selftest.sh --anchors-only` (no other argument; exit 0 with the last line `check-gates-selftest: anchors OK (<n> checked)`, exit 1 with `check-gates-selftest: anchors FAILED (<n> checked)` after one `selftest: FAIL <label>: ...` line per bad anchor, exit 2 on a usage error); make targets `anchors-check` and `check-gates-anchors-selftest`, both in `verify`.

- [ ] **Step 1: Write the mode's selftest** `scripts/check-gates-anchors-selftest.sh`

Model it on `scripts/check-gates-signal-selftest.sh` (same header style, `cases: N passed: N failed: N`, exit 1 on a failure). Setup: `git clone -q` the repository into a temporary directory, copy the working tree's `scripts/check-gates-selftest.sh` over the clone's and commit it there (`git -C <clone> -c user.name=selftest -c user.email=selftest@localhost commit -qam script`; skip the commit when the copy changed nothing), so a restore keeps the script under test and `git status --porcelain` starts empty; put fakes of `go`, `make` and `docker` first on `PATH` that append their arguments to a log and exit 97. Each case runs `bash <clone>/scripts/check-gates-selftest.sh --anchors-only` and then restores the clone (`git checkout -- . && git clean -fdq`).

| Case | Change in the clone (uncommitted) | Expect |
|---|---|---|
| `clean` | none | exit 0; last line matches `^check-gates-selftest: anchors OK \(([0-9]+) checked\)$` with the number at least 100; the fakes' log is empty; `git status --porcelain` is empty; `git worktree list` has one line |
| `edit-survives` | append `// note` to `internal/core/access/decide.go` | exit 0; the file still ends with `// note` |
| `anchor-twice` | append `// if !p.Admin {` to `internal/core/access/decide.go` | exit 1; output has `admin-flag-ignored` and `occurs 2 times (want 1) in internal/core/access/decide.go`; last line starts `check-gates-selftest: anchors FAILED` |
| `anchor-absent` | replace `if !p.Admin {` by `if !p.IsAdmin {` in that file | exit 1; `occurs 0 times (want 1)` |
| `multi-line-twice` | append the four lines of the `arazzo-criteria-fire` anchor to `api/arazzo.yaml` | exit 1; `arazzo-criteria-fire` and `occurs 2 times` |
| `file-gone` | delete `internal/arazzotest/testdata/refuse-operation-path.arazzo.yaml` | exit 1; `arazzo-refusal-fixture-missing` |
| `spec-scope-twice` | append a line `      operationId: listChannels` to `api/openapi.yaml` | exit 1; `summary-missing` |
| `usage` | run with `--anchors-only extra` | exit 2; `usage:` on standard error |

- [ ] **Step 2: Run it and see it fail**

Run: `bash scripts/check-gates-anchors-selftest.sh`
Expected: every case fails (`--anchors-only` is taken for a commit name: exit 2).

- [ ] **Step 3: Add the mode to `scripts/check-gates-selftest.sh`**

- Arguments: `[COMMIT]` as today, or exactly `--anchors-only`. The outer signal wrapper passes the arguments on unchanged.
- In the mode the worktree is a snapshot of the working tree's tracked content: `snap=$(git -C "$ROOT" -c user.name=selftest -c user.email=selftest@localhost stash create)`, then `git worktree add --detach "$wt" "${snap:-HEAD}"`. `cleanup` does not call `docker` in the mode (a full run may own the container).
- One counter for both modes: `anchor_once LABEL FILE FROM` reads `$wt/FILE`, counts whole-string occurrences of `FROM` by length arithmetic (the method `mutate_unit_block` uses now; read the file as `mutate_lint_multi` does so trailing newlines survive), adds one to a global count, and on a count other than 1 calls `problem LABEL "anchor text occurs <n> times (want 1) in FILE: FROM"` and returns 1 (the script runs under `set -e`: every caller uses it in a condition). A missing file is `problem LABEL "file absent from the snapshot: FILE"`, with ` (untracked in the working tree: git add it)` appended when `$ROOT/FILE` exists.
- Every covered helper calls `anchor_once` in both modes in place of its own count (this replaces the `grep -cF` counts of `mutate_auth_block`, `mutate_replicas_block`, `mutate_file` and `sites_probe`, which count lines, and the presence check of `mutate_block`: the issue's "Related" paragraph) and, in the mode, returns straight after it, before any write or test. Covered: `mutate_block` (so `inproc_mutation_block`), `mutate_auth_block`, `mutate_replicas_block`, `mutate_file` (returns 1 in the mode, so a caller's `then` branch never runs; `mutate_lint_block` is covered through it), `mutate_unit_block`, `mutate_lint_multi`, `mutate_pen`, `sites_probe` (when its FROM is not empty), `mutate_rm_block` (the anchor is the file: absent is a problem), `mutate_spec_block` (the scope line exactly once, then FROM exactly once in the span, as now; it counts as one anchor and stops before the write).
- In the mode `revert` and `finish` do nothing, and only the blocks whose body calls a covered helper run. In those blocks every statement that writes into the worktree or runs a command and is not a covered-helper call (a probe, a `sed`, `awk`, `cp` or `printf` into `$wt`, `go test`, `make -C`, `bash "$wt/..."`, `cats_selftest_run`, `lint_run`) is wrapped in `if ! anchors_only; then ... fi` (`anchors_only` is a function testing the mode's flag). The fakes of Step 1 prove the wrapping for `go`, `make` and `docker`; the snapshot makes a missed write harmless.
- Not covered, and listed by name in the header comment: the `sed` mutations of `search_mutation_block` and the blocks that mutate with `sed` or `awk` directly or only add probe files (they have no anchor text that must be unique).
- The end of the mode: the FAILED line and exit 1 when a problem was recorded or the count is 0, else the OK line.

- [ ] **Step 4: Run the selftest and the mode**

Run: `bash scripts/check-gates-anchors-selftest.sh && bash scripts/check-gates-selftest.sh --anchors-only`
Expected: `cases: 8 passed: 8 failed: 0`; then `check-gates-selftest: anchors OK (<n> checked)` within about 30 seconds and `git status --porcelain` unchanged by the run. An anchor the mode reports in the real tree is a real finding: lengthen that anchor in the script until it is unique (as commit 88aac2d did) and name it in the report.

- [ ] **Step 5: Makefile**

Add to `.PHONY` and as targets: `anchors-check: ## Every mutation anchor of scripts/check-gates-selftest.sh occurs exactly once in the working tree (seconds; part of verify; issue #87)` with recipe `bash scripts/check-gates-selftest.sh --anchors-only`, and `check-gates-anchors-selftest: ## The anchor-only mode against a clone with broken anchors (part of verify)` with recipe `bash scripts/check-gates-anchors-selftest.sh`. In `verify` add `$(MAKE) anchors-check` after `$(MAKE) generate-check` and `$(MAKE) check-gates-anchors-selftest` after `$(MAKE) check-gates-signal-selftest`; extend the `##` text of `verify` ("the mutation anchors", "the five harness selftests").

- [ ] **Step 6: The pre-push path rule**

- `scripts/testdata/pre-push/rows.txt` first (the failing test): `api-arazzo | api/arazzo.yaml | gates-selftest`, `api-openapi | api/openapi.yaml | gates-selftest`, `api-other | api/vacuum-ruleset.yaml | none`.
- Run: `make pre-push-selftest`. Expected: the two new rows fail (`selected 'none', want 'gates-selftest'`).
- `scripts/pre-push.sh`: add `| api/arazzo.yaml | api/openapi.yaml` to the first `case` of `select_checks`; in the header, add both paths to the `gates-selftest` rule with the sentence "api/arazzo.yaml and api/openapi.yaml are files the selftest's mutations anchor on (Eric 2026-12-04, issue #87)" and add `2026-12-04` to the list of dates on the "Path rules (pinned; ..." line.
- `docs/adr/0020-local-ci.md`: one dated line under the later decisions: Eric, 2026-12-04, issue #87: the two paths join the `gates-selftest` rule, and `make verify` checks every mutation anchor (`anchors-check`).
- Run: `make pre-push-selftest`. Expected: `failed: 0`.

- [ ] **Step 7: `CLAUDE.md`**

In the done-gate sentence add `anchors-check` and make "the four harness selftests" five (`check-gates-anchors-selftest`); in the `make check-gates-selftest` sentence add the `--anchors-only` mode in one clause.

- [ ] **Step 8: Verify and commit**

Run: `make release-lint && make verify`
Expected: shellcheck clean; `verify: OK`.

```bash
git add scripts/check-gates-selftest.sh scripts/check-gates-anchors-selftest.sh scripts/pre-push.sh scripts/testdata/pre-push/rows.txt Makefile docs/adr/0020-local-ci.md CLAUDE.md
git commit -m "test(gates): anchor-only mode of the selftest in verify; api/arazzo.yaml and api/openapi.yaml select gates-selftest (#87)"
```

- [ ] **Step 9: The full selftest on the commit** (every helper changed)

Run in the background: `make check-gates-selftest`
Expected: the last line `check-gates-selftest: OK`. A failure is fixed in a new commit and the run repeated.

State (Definition of Done D): the mode leaves nothing (its worktree is removed by the same `cleanup`); two runs at once use two temporary directories; a killed run leaves a worktree that `git worktree prune` clears, as the header already says.

### Task 2: `tools/pkgsets`, the server-only and native package sets

**Files:**
- Create: `tools/pkgsets/main.go`, `tools/pkgsets/sets.go`, `tools/pkgsets/sets_test.go`

**Interfaces:**
- Produces the command (standard library only; it imports no package of this module, as `tools/catscheck`):

```
go run ./tools/pkgsets server-only [-dirs]        # the server-only packages, one per line, sorted
go run ./tools/pkgsets native [-goos G] [-dirs]   # the packages that build and test on G (default: go env GOOS)
go run ./tools/pkgsets check                      # the gate of Task 4
```

`-dirs` prints `./relative/dir` (`.` for the root) in place of import paths. Exit 0; 1 a violation (`check`); 2 usage, a `go list` failure, or an empty set (`pkgsets: no server-only package: the selection is broken`), so no caller ever gets an empty list with exit 0.

```go
// lister runs `go list` with GOOS=goos and CGO_ENABLED=0 and returns its standard output.
type lister func(goos string, args ...string) ([]byte, error)

var clients = []string{".", "./cmd/agentmesh-mcponly"} // Task 13 adds ./cmd/agentmesh-deploy
const serverBinary = "./cmd/agentmesh-server"
const serverTags = "awskms,gcpkms,azurekms,hashivault"

// nativeDespite lists a package that counts as native although its tests link the named server-only packages.
// A stale entry (the package no longer links them, or they are no longer server-only) fails check.
var nativeDespite = map[string][]string{
	// Two constants of the Slack port in the bounds table. The package ships in the client through local mode
	// until plan 3, which makes it server-only and deletes this entry.
	"internal/server": {"internal/slackapi"},
}

// serverOnly: the module's packages in `go list -deps -tags serverTags serverBinary` and in no client's `go list -deps`, all for linux.
func serverOnly(ls lister) ([]string, error)
// linkSets: for every package of `./...` under goos, the module packages its test binary links (`go list -deps -test`),
// itself included; a package without tests links its own dependencies.
func linkSets(ls lister, goos string) (map[string][]string, error)
// native: for linux every package; else the packages whose link set holds no server-only package (nativeDespite applied).
func native(ls lister, goos string) ([]string, error)
// check returns one line per violation: for darwin and windows, a package some client links (go list -deps of clients
// under that goos) that is not native there: "platform_violation=<package> [<goos>] is linked by a client and its tests link <server-only package>";
// and a stale nativeDespite entry.
func check(ls lister) ([]string, error)
```

`check` prints the violations and exits 1, or prints `platform_ok=1 server_only=<n> native_darwin=<n> native_windows=<n>`.

- [ ] **Step 1: Write the failing tests** (`sets_test.go`; the first group runs against a fake `lister` that answers from literal strings in the test, the harness's own tests: Definition of Done C)

```go
func TestServerOnlyIsServerMinusClients(t *testing.T) // server deps {a, b, c}, client deps {a}: {b, c}; packages outside the module are ignored
func TestServerOnlyEmptyIsAnError(t *testing.T)       // server deps within client deps: an error containing "no server-only package"
func TestNativeLinuxIsEverything(t *testing.T)        // goos linux: every listed package, the server-only ones included
func TestNativeDropsTestLinkers(t *testing.T)         // p links server-only b only through its test binary ("p [p.test]", "p.test" entries): p is not native on windows
func TestNativeKeepsPackagesWithoutTests(t *testing.T)
func TestNativeDespite(t *testing.T)                  // an entry keeps its package native; an entry for a package that links none of its names is a check violation naming it
func TestCheckNamesPackageAndSystem(t *testing.T)     // client-linked p whose windows tests link b: "platform_violation=<module>/p [windows] is linked by a client and its tests link <module>/b"
func TestListFailureIsAnError(t *testing.T)           // the lister returns an error for windows: native and check return it; main exits 2
func TestDirsOutput(t *testing.T)                     // -dirs: "." for the module root, "./internal/x" for a package

// against the real module (the real `go list`)
func TestClientsMatchM11(t *testing.T)   // clients, as a set, equals FULL and INTERIM of scripts/m11-exit-checks.sh together (parse the two array lines)
func TestRealServerOnly(t *testing.T)    // holds internal/server/cmd, internal/store/postgres, internal/slackbridge, internal/keyprovider/awskms and cmd/agentmesh-server;
                                         // does not hold internal/core, internal/server, internal/store/sqlite, internal/pki
func TestRealNative(t *testing.T)        // windows and darwin: hold internal/fileacl, internal/credential, internal/server, internal/core, the root package;
                                         // lack internal/e2e, internal/conformance/bus, internal/server/cmd, internal/store/postgres
func TestRealCheckBeforeTheSplit(t *testing.T) // check reports exactly internal/cli, internal/client and internal/mcpcli, each for darwin and windows (Task 4 turns this into "no violation")
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./tools/pkgsets/`
Expected: FAIL (undefined names).

- [ ] **Step 3: Implement.** One `go list` call per set (`go list -deps -test -f ...  ./...` gives every test binary's dependencies at once; strip the ` [x.test]` suffix of a recompiled package). The real lister passes the caller's environment plus `GOOS` and `CGO_ENABLED=0`, and sets no other variable. A package whose files are all excluded on a system (`internal/e2e` on Windows) is not in that system's sets.

- [ ] **Step 4: Verify**

Run: `go test -count=1 ./tools/pkgsets/ && go run ./tools/pkgsets server-only | wc -l && go run ./tools/pkgsets native -goos windows | wc -l && go vet ./tools/pkgsets/ && GOOS=windows go vet ./tools/pkgsets/`
Expected: `ok`; 14 server-only packages; the Windows native count (all packages less the 14, less the packages whose tests link them: about 70); vet clean.

- [ ] **Step 5: Commit**

```bash
git add tools/pkgsets
git commit -m "feat(tools): pkgsets computes the server-only and native package sets from the import graph (ADR 0030 addendum 2026-12-04, #84)"
```

### Task 3: On a Mac, the server tests run in a Linux container

**Files:**
- Modify: `scripts/verify-linux.sh`, `scripts/verify-linux-selftest.sh`, `scripts/testdata/verify-linux/docker`, `scripts/check-gates.sh`, `Makefile`, `scripts/check-gates-selftest.sh`, `scripts/pre-push.sh` (`gate_blocks` and the header's list of gate targets), `scripts/testdata/pre-push/rows.txt` (only if it has rows for Makefile gate targets), `docs/adr/0020-local-ci.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: `go run ./tools/pkgsets native [-dirs]` (Task 2).
- Produces:
  - `scripts/verify-linux.sh --tree [--log FILE] [-- COMMAND...]`: runs COMMAND (default `make test test-conformance`) in the linux/arm64 Go container on a read-only snapshot of the working tree. Exit 0 the command passed; 1 it failed; 2 usage or a precondition; 3 infrastructure. The container's output goes to standard output as it comes and to the log (default `<state dir>/logs/verify-linux/tree/<pid>.log`).
  - `scripts/check-gates.sh [--server|--host] [--list]`: no group runs all six steps; `--server` runs the three that run server tests (`postgres-unreachable-fails`, `unit-tests-exclude-conformance`, `transport-env-rejects-unknown`); `--host` the other three (`no-skip-in-test-wiring`, `generator-reacts-to-schema`, `postgres-no-docker-fails`); `--list` prints the selected step names and runs nothing.
  - make targets `test-linux [CMD='...']`, `test-server`; `test`, `vet`, `lint`, `build-all`, `build-server` and `check-gates` change as below.

- [ ] **Step 1: Selftest cases first** (`scripts/verify-linux-selftest.sh`, against the fake `docker`; extend the fake so it records the environment variable `AGENTMESH_TEST_POSTGRES_DSN` it was started with and the file list of the directory mounted at `/src`)

| Case | Setup | Expect |
|---|---|---|
| `tree-ok` | a clean fixture repository | exit 0; one `run` call mounts a directory at `/src:ro` and ends with `make test test-conformance`; the fake's output lines appear on standard output; no pass file is recorded; the snapshot directory is removed |
| `tree-snapshot` | an uncommitted edit, an untracked file, an ignored file, a tracked file deleted from disk | the mounted file list has the edit's content and the untracked file, and lacks the ignored and the deleted file |
| `tree-fail` | the fake's test container exits 1 | exit 1; standard output ends with `verify-linux: tree FAILED` |
| `tree-command` | `--tree -- go test ./x` | the `run` call ends with `go test ./x` |
| `tree-log` | `--tree --log F` | `F` holds the container's output |
| `tree-dsn` | `AGENTMESH_TEST_POSTGRES_DSN=postgres://u:pw@127.0.0.1:5433/db` in the caller | no Postgres container is started; the test container saw `postgres://u:pw@host.docker.internal:5433/db`; no recorded argument contains `pw`; the `run` call has `--add-host host.docker.internal:host-gateway` |
| `tree-dsn-remote` | the variable names `db.example` | passed through unchanged |
| `tree-overlap` | two runs at once | both exit 0 (names carry the PID; no lock) |
| `tree-term` | the fake's test container sleeps; SIGTERM to the script | exit 143; the fake's calls include the `rm -f` of both containers and `network rm`; the snapshot directory is gone |
| `tree-usage` | `--tree extra`, `--log` without `--tree` | exit 2 |

Run: `make verify-linux-selftest`. Expected: the new cases fail.

- [ ] **Step 2: Implement `--tree` in `scripts/verify-linux.sh`**

- The snapshot: the files `git ls-files -co --exclude-standard -z` names that exist, copied to a temporary directory (the working tree as it is: `release/test-pipeline.sh` does the same); it replaces the `git archive` step, and everything after it (network, Postgres, caches, timeout, cleanup, signals) is shared with the commit mode. The snapshot has no `.git`.
- No pass is recorded and no per-commit lock is taken (a pass is a fact about a commit).
- Postgres: the sibling container as now, unless the caller's `AGENTMESH_TEST_POSTGRES_DSN` is set: then none is started and the variable is passed by name (`-e AGENTMESH_TEST_POSTGRES_DSN`, the value in the docker client's environment, never an argument) with a host of `127.0.0.1` or `localhost` replaced by `host.docker.internal`. This keeps `scripts/ci-gate-negative.sh` (an unreachable DSN must fail `verify`) and `scripts/ci-sim.sh` (a Postgres on a host port) working on a Mac.
- Output: streamed in tree mode (`> >(tee -a "$LOG")`, so the background child the cleanup stops is still the docker client and not `tee`); the last line is `verify-linux: tree OK` or `verify-linux: tree FAILED`. The commit mode keeps its summary-only output. The selftest's stop wrapper sends TERM to every descendant, so a stopped `make check-gates` reaches this script's cleanup (case `tree-term`).
- Header: the mode, its exit codes and its state paragraph (a second run is a new run; overlapping runs do not share names; a killed run leaves the containers and network the header already names, and its snapshot directory).

- [ ] **Step 3: The groups of `scripts/check-gates.sh`**

Two arrays name the groups; the dispatch at the end runs the selected one. Before anything runs, the script checks that every function named `check_*` (`declare -F`) is in exactly one group, and exits 2 with `check-gates: step <function> is in no group` otherwise. An unknown argument is exit 2 with a usage line. The steps themselves do not change.

- [ ] **Step 4: Makefile**

```make
# The packages that build and test on this host (every package on Linux; elsewhere those whose tests link no
# server-only code: ADR 0030 addendum of 2026-12-04). A failed or empty selection fails the target.
define NATIVE
pk="$$(go run ./tools/pkgsets native $(1))" && [ -n "$$pk" ] || { echo "$@: the package selection failed (go run ./tools/pkgsets native)"; exit 1; }
endef

build-all:   ## Compile the native packages, and every package for Linux
	@$(call NATIVE); go build $$pk
	GOOS=linux go build ./...
build-server: ## Build the agentmesh-server binary for Linux (no cgo; it runs on Linux only and ships only in the container image)
	GOOS=linux go build -trimpath -o agentmesh-server ./cmd/agentmesh-server
vet:         ## go vet over the native packages (vet-cross vets every package for Linux)
	@$(call NATIVE); go vet $$pk
lint:        ## golangci-lint v2 default linters over the native packages (vet-cross lints every package for Linux)
	@$(call NATIVE,-dirs); golangci-lint run $$pk
test:        ## Unit tests of the native packages, without internal/conformance (no Docker needed)
	@$(call NATIVE); go test $$(printf '%s\n' $$pk | grep -v '^github.com/ericfitz/agentmesh/internal/conformance')
test-linux:  ## CMD (default: make test test-conformance) on the working tree in a Linux container with a sibling Postgres (needs Docker)
	bash scripts/verify-linux.sh --tree $(if $(CMD),-- $(CMD))
test-server: ## Every test that runs on Linux only. On Linux: the conformance suites here (make test ran the rest). Elsewhere: make test-linux
	@if [ "$$(go env GOHOSTOS)" = linux ]; then $(MAKE) test-conformance; else $(MAKE) test-linux; fi
check-gates: ## (the present help text) On a host that is not Linux the three steps that run server tests run in the Linux container
	@if [ "$$(go env GOHOSTOS)" = linux ]; then bash scripts/check-gates.sh; else bash scripts/verify-linux.sh --tree -- bash scripts/check-gates.sh --server && bash scripts/check-gates.sh --host; fi
```

`PKGS_UNIT` goes. In `verify`, `$(MAKE) test-conformance` becomes `$(MAKE) test-server`; `vet-cross` gains the line `GOOS=linux golangci-lint run ./...` after its two Linux vets (fix what it finds in files only Linux builds, and name each fix in the report). `test-conformance`, `test-race` and `check-gates-selftest` keep their recipes: run by hand on a Mac they still run server code natively (plan ruling 22). In `scripts/pre-push.sh`, `test-server` and `test-linux` join the gate targets of `gate_blocks` and of the header's rule text.

- [ ] **Step 5: The selftest's mutations** (`scripts/check-gates-selftest.sh`)

- Run `make anchors-check`: every anchor this task's Makefile and `check-gates.sh` edits moved is reported; repair each (the block that mutates the conformance filter of the unit set anchors on the `test` recipe now).
- New block 44 `platform-selection-fires`, three mutations through `mutate_file` and one probe:
  1. `tools/pkgsets/main.go`: make `native` exit 1; `make -C "$wt" test` must exit non-zero with `the package selection failed`.
  2. `scripts/check-gates.sh`: add `check_probe() { :; }`; `bash "$wt/scripts/check-gates.sh" --list` must exit 2 with `is in no group`.
  3. `scripts/verify-linux.sh`: make the tree mode's failure branch exit 0; `AGENTMESH_DOCKER=<the fake> bash "$wt/scripts/verify-linux-selftest.sh"` must fail naming `tree-fail`.
  4. Unmutated: `--list --server` and `--list --host` are disjoint and together equal `--list`.

- [ ] **Step 6: Run it for real**

Run: `make verify-linux-selftest && make test && make test-linux`
Expected: the selftest's summary with 0 failed; `make test` prints no `internal/e2e`, `internal/server/cmd` or `internal/conformance` line on a Mac; `make test-linux` ends `verify-linux: tree OK`, and its output has `ok` lines for `internal/e2e`, `internal/server/cmd`, `internal/cli` and `internal/conformance/bus` (the proof the server tests ran: Review Focus 5). Note the wall time of `make test-linux` in the report.

Run: `make check-gates && make verify`
Expected: six `ok` lines (three from the container); `verify: OK`.

Run with a host variable: `AGENTMESH_TEST_POSTGRES_DSN='postgres://agentmesh:agentmesh@127.0.0.1:1/agentmesh?sslmode=disable&connect_timeout=2' make test-server`
Expected: exit non-zero, and the output has `postgres from AGENTMESH_TEST_POSTGRES_DSN is unreachable`.

- [ ] **Step 7: Docs, commit, and the full selftest on the commit**

`CLAUDE.md`: the Tests, Lint and Done gate entries (what runs natively, what runs in the container on a Mac, `make test-linux CMD=...` as the way to run one server package, `build-server` is a Linux binary, the DSN rule on a Mac). `docs/adr/0020-local-ci.md`: one dated line (Eric 2026-12-04, ADR 0030 addendum: on a host that is not Linux `make verify` runs the Linux-only tests through `verify-linux.sh --tree`).

```bash
git add scripts/verify-linux.sh scripts/verify-linux-selftest.sh scripts/testdata/verify-linux scripts/check-gates.sh scripts/check-gates-selftest.sh scripts/pre-push.sh scripts/testdata/pre-push/rows.txt Makefile docs/adr/0020-local-ci.md CLAUDE.md
git commit -m "feat(gates): on a host that is not Linux, verify runs the server tests in a Linux container; native targets take their packages from pkgsets (ADR 0030 addendum 2026-12-04, #84)"
```

Then, in the background: `time make check-gates-selftest`. Expected: `check-gates-selftest: OK`. Each `make check-gates` and each `make verify` it runs now starts a container: report the wall time against the 5400 s bound of `scripts/pre-push.sh`, and report an overrun instead of raising the bound. Blocks 5 and 6 (`ci-gate-negative-fires`, `ci-sim-fails-and-cleans-up`) run `make verify` in the worktree and are the ones this task can break; a block that no longer fires is fixed in a new commit.

State (Definition of Done D): tree mode records nothing, so a second run is a first run; two runs use two snapshots, networks and container names; a run killed with SIGKILL leaves `agentmesh-verify-linux-*-<pid>` objects and a snapshot directory under the temporary directory, removed by hand as the header says.

### Task 4: Linux-only test files in the client packages, and `platform-check`

**Files:**
- Create: `internal/cli/{human,signingkeys,trust,tui}_linux_test.go`, `internal/client/{human,probe,registration,server,trust}_linux_test.go`, `internal/mcpcli/{check,register,stdout}_linux_test.go`
- Rename (`git mv`; every test in the file needs a server): `internal/cli/login_test.go`, `register_test.go` and `renewal_test.go` to `*_linux_test.go`; `internal/mcpcli/check_fail_test.go` to `check_fail_linux_test.go`, `check_unix_test.go` to `check_linux_test.go` (its build line goes: the name says it), `server_test.go` to `server_linux_test.go` (helpers only)
- Modify: the files the moved tests leave; `tools/pkgsets/sets_test.go`; `Makefile` (`.PHONY`, `platform-check`, `verify`); `scripts/check-gates-selftest.sh` (block 44); `scripts/m8-exit-checks.sh` (header); `CLAUDE.md`

**Interfaces:**
- Consumes: `go run ./tools/pkgsets check` (Task 2), `make test-linux` (Task 3).
- Produces: the convention (ADR 0030 addendum): in a package a client links, a test that links server-only code is in a `*_linux_test.go` file; make target `platform-check` in `verify`.

What moves (a function-level scan of 2026-12-04; the compiler and the gate decide, the table is the expectation):

| Package | Tests that start a server through `internal/server/cmd` | Of |
|---|---|---|
| `internal/cli` | 12: `login_test.go` 1 of 1, `register_test.go` 4 of 4, `renewal_test.go` 1 of 1, `human_test.go` 2 of 4, `signingkeys_test.go` 1 of 9, `trust_test.go` 2 of 7, `tui_test.go` 1 of 11 (`TestRunTUIServerProfile`) | 280 |
| `internal/client` | 12: `human_test.go` 2 of 3, `probe_test.go` 2 of 4, `registration_test.go` 3 of 4, `server_test.go` 3 of 9, `trust_test.go` 2 of 20 | 106 |
| `internal/mcpcli` | 13: `check_test.go` 6 of 10, `check_fail_test.go` 1 of 1, `check_unix_test.go` 1 of 1, `register_test.go` 4 of 5, `stdout_test.go` 1 of 2 | 46 |

- [ ] **Step 1: The failing test**

In `tools/pkgsets/sets_test.go` replace `TestRealCheckBeforeTheSplit` by `TestRealCheckPasses`: `check` on the real module returns no violation, and `native` for windows and for darwin holds `internal/cli`, `internal/client` and `internal/mcpcli`.

Run: `go test ./tools/pkgsets/ -run TestRealCheckPasses`
Expected: FAIL, six violations.

- [ ] **Step 2: Move the tests**

- A test function moves, unchanged, to the `*_linux_test.go` file of its source file when it calls `startServer`, `startHumanServer`, `registerServerProfile` or `cmd.Run`/`cmd.RunWith` directly or through a helper; so do those helpers and the imports of `internal/server/...`. A helper that starts no server and that a native test calls (`writeKeyFile`, `freePort`, the TUI and trust-root helpers) stays in, or moves to, a file without the suffix: a renamed file keeps only what server tests use (on 2026-12-04 the only helper of the six renamed files that other files call is `startServer`, and its callers all move).
- Move nothing else, rewrite nothing and delete nothing: the count of `func Test` per package is the same before and after (`rg -c '^func Test' internal/cli/*_test.go | awk -F: '{s+=$2} END {print s}'` gives 280, and likewise 106 and 46).
- The loop: `GOOS=windows go vet ./internal/cli/ ./internal/client/ ./internal/mcpcli/` and the same for `GOOS=darwin` until both are clean (`go test -c -gcflags=-e -o /dev/null <package>` under `GOOS=windows` lists every error at once), then `go run ./tools/pkgsets check`.

- [ ] **Step 3: The gate**

`Makefile`: `platform-check: ## No package a client links has Windows or macOS tests that link server-only code (tools/pkgsets; ADR 0030 addendum 2026-12-04; part of verify)` with recipe `go run ./tools/pkgsets check`; in `verify` after the `m8-exit-checks.sh` line; `.PHONY`; the `##` text of `verify`.

`scripts/check-gates-selftest.sh` block 44 gains: the clean tree prints `platform_ok=1`; a probe file `internal/mcpcli/probe_platform_test.go` (`package mcpcli`, blank import of `$m/internal/server/config`) makes `go run ./tools/pkgsets check` exit 1 with `platform_violation=$m/internal/mcpcli [windows] is linked by a client and its tests link $m/internal/server/config`; the same probe named `probe_platform_linux_test.go` leaves it at exit 0.

- [ ] **Step 4: Verify**

Run: `go test -count=1 ./tools/pkgsets/ ./internal/cli/ ./internal/client/ ./internal/mcpcli/ && make platform-check && make vet-cross`
Expected: `ok` four times (the three client packages run natively again, without their server tests); `platform_ok=1 server_only=14 ...`; clean.

Run: `LOG=<a file in the session scratch directory>; bash scripts/verify-linux.sh --tree --log "$LOG" -- go test -count=1 -v ./internal/cli/ ./internal/client/ ./internal/mcpcli/ ; rg -c '^(=== RUN|--- PASS)' "$LOG"; for t in TestRunTUIServerProfile TestServerOpenExchangesAndCalls TestCheckSteps; do rg -c -- "--- PASS: $t " "$LOG"; done`
Expected: `verify-linux: tree OK`; each of the three named tests passed once on Linux. In the task report list every moved test by file.

`scripts/m8-exit-checks.sh` counts `TestRunTUIServerProfile` in the log it is given: say in its header that the log must come from a Linux run (`make test-linux CMD='go test -v ...'`), and change nothing else in it.

- [ ] **Step 5: Commit, then the full selftest on the commit**

`CLAUDE.md`: the convention and `platform-check` in the done gate; the `tools/pkgsets` entry.

```bash
git add internal/cli internal/client internal/mcpcli tools/pkgsets Makefile scripts/check-gates-selftest.sh scripts/m8-exit-checks.sh CLAUDE.md
git commit -m "test: server-backed client tests move to *_linux_test.go; platform-check keeps client packages native on Windows and macOS (ADR 0030 addendum 2026-12-04, #84)"
```

In the background: `make check-gates-selftest`. A block whose detecting test is now in a `*_linux_test.go` file reports that its mutation was not caught, because it runs `go test` natively: route that one `go test` through `bash "$wt/scripts/verify-linux.sh" --tree -- go test ...` (one helper, `go_test_linux`, that on a Linux host runs `go test` directly), commit, and name each such block in the report. None is expected: no moved test is named in the script except `TestRunTUIServerProfile`, which block 25 deletes from a recorded log.

### Task 5: Windows builds and tests no server code

**Files:**
- Modify: `Makefile` (`vet-cross`), `scripts/vet-tags.sh`, `scripts/windows-test/job.ps1`, `scripts/windows-test.sh`, `scripts/windows-test-selftest.sh`, `scripts/testdata/windows-test/**` (the recorded results name the steps), `scripts/pre-push.sh` (header, `select_checks`), `scripts/testdata/pre-push/rows.txt`, `tools/pkgsets/sets.go`, `tools/pkgsets/sets_test.go`, `.github/workflows/ci.yml` (the `signing-key-tags` comment), `docs/windows-test.md`, `docs/adr/0020-local-ci.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: `go run ./tools/pkgsets native [-goos windows] [-dirs]`, `server-only -dirs`.
- Produces: `SERVER_ONLY_DIRS=(...)` in `scripts/pre-push.sh` (one line, sorted, the output of `go run ./tools/pkgsets server-only -dirs` without the leading `./`); a third rule of `pkgsets check`: `platform_violation=scripts/pre-push.sh SERVER_ONLY_DIRS lacks <dir>` and `... names <dir>, which is not server-only`.

- [ ] **Step 1: Failing tests**

- `scripts/testdata/pre-push/rows.txt`: `server-windows-file | internal/server/cmd/listen_windows.go | none`, `server-windows-test | internal/server/cmd/keyfile_windows_test.go | none`, `postgres-any-go | internal/store/postgres/x_windows.go | none`, `client-windows-file | internal/fileacl/acl_windows.go | windows-test` (keep the row the table already has for a client `_windows` file if there is one), and a row for a file under a server-only directory whose build line names windows, in the form the table uses for build lines.
- `tools/pkgsets/sets_test.go`: `TestPrePushDirsMatch` (the real module: no violation), `TestPrePushDirsDrift` (a fake `pre-push.sh` text lacking `internal/slackbridge` and naming `internal/cli`: both lines).
- `scripts/windows-test-selftest.sh` and its recorded results: the steps are `vet-arm64`, `test-arm64`, `vet-amd64`, `test-amd64` and whatever else `job.ps1` runs today, without `vet-tags-arm64` and `vet-tags-amd64`; a recorded result that still names a `vet-tags` step is refused as an unknown step if `scripts/windows-test.sh` checks step names (`rg -n 'vet-tags' scripts/windows-test.sh`), else the case is only the changed expectation.

Run: `make pre-push-selftest; go test ./tools/pkgsets/; make windows-test-selftest`
Expected: the new rows and tests fail.

- [ ] **Step 2: `vet-cross` and `vet-tags`**

```make
vet-cross:   ## go vet and golangci-lint of every package for Linux (amd64, arm64), and of the native packages for Windows; the client binaries compile for Windows and macOS (part of verify)
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...
	GOOS=linux golangci-lint run ./...
	@$(call NATIVE,-goos windows); GOOS=windows GOARCH=amd64 go vet $$pk && GOOS=windows GOARCH=arm64 go vet $$pk
	@$(call NATIVE,-goos windows -dirs); GOOS=windows golangci-lint run $$pk
	for t in windows/amd64 windows/arm64 darwin/arm64; do GOOS=$${t%/*} GOARCH=$${t#*/} go build . ./cmd/agentmesh-mcponly || exit 1; done
	$(MAKE) vet-tags
```

(Task 6 adds `./cmd/agentmesh-deploy` to the build line.) `scripts/vet-tags.sh`: the loop is Linux only; its header says why (the server runs on Linux only: ADR 0030 addendum of 2026-12-04). `.github/workflows/ci.yml`: the `signing-key-tags` comment says "on linux".

- [ ] **Step 3: The guest job** (`scripts/windows-test/job.ps1`)

The package list of the vet steps and of the test steps is `@(go run ./tools/pkgsets native)` (in the guest `go env GOOS` is windows); a failed or empty list fails the job with `pkgsets native failed or returned no packages (exit N)`, as the `go list` check does today. The `internal/conformance` filter goes (no conformance package is native on Windows), and so do the two `vet-tags` steps. Update `scripts/windows-test.sh` where it names the steps, and `docs/windows-test.md` (what the guest runs, and that it runs no server code).

- [ ] **Step 4: The path rule** (`scripts/pre-push.sh`)

- `SERVER_ONLY_DIRS` as under Interfaces. In `select_checks`, a file under one of these directories never selects `windows-test` through `*_windows*.go` or through its build line (the other rules, `go.mod`, `*.ps1` and the client directories, are unchanged).
- Header: the windows-test rule ends with "A `_windows` file or a windows build line under a server-only directory (`SERVER_ONLY_DIRS`, checked against the import graph by `make platform-check`) selects nothing: the server runs on Linux only (Eric 2026-12-04, ADR 0030 addendum)"; add `2026-12-04` to the dates if Task 1 has not.
- `tools/pkgsets`: the third rule of `check`.
- `docs/adr/0020-local-ci.md`: one dated line: Eric, 2026-12-04, ADR 0030 addendum: the windows-test rule drops the server-only paths; the guest job vets and tests the native packages only.

- [ ] **Step 5: Verify**

Run: `make vet-cross && make pre-push-selftest && make windows-test-selftest && go test -count=1 ./tools/pkgsets/ && make platform-check && make release-lint && make anchors-check`
Expected: clean; `failed: 0` twice; `ok`; `platform_ok=1`; shellcheck and actionlint clean; `anchors OK`.

Run: `GOOS=windows go build ./cmd/agentmesh-server`
This still compiles today; nothing in `verify`, the guest job or the release runs it any more. Do not delete the `_windows.go` files of the server packages: issue #98.

Run in the background, if the test VM and its Keychain items are available: `make windows-test`
Expected: the summary lists the four steps and no `internal/server/cmd`, `internal/store/postgres` or `internal/slackbridge` package. If it cannot run here, say so in the report; the recorded results of the selftest were then edited by hand and not taken from a real run, and Task 15 runs it.

- [ ] **Step 6: Commit**

`CLAUDE.md`: `vet-cross`, `vet-tags`, `make windows-test` (the native set, no server packages), the pre-push sentence.

```bash
git add Makefile scripts/vet-tags.sh scripts/windows-test scripts/windows-test.sh scripts/windows-test-selftest.sh scripts/testdata/windows-test scripts/pre-push.sh scripts/testdata/pre-push/rows.txt tools/pkgsets .github/workflows/ci.yml docs/windows-test.md docs/adr/0020-local-ci.md CLAUDE.md
git commit -m "feat(gates)!: Windows builds and tests no server code: vet-cross, vet-tags, the guest job and the windows-test path rule take the native set (ADR 0030 addendum 2026-12-04, #84)"
```

### Task 6: The `agentmesh-deploy` binary with `ca`, `version` and `help`

**Files:**
- Create: `cmd/agentmesh-deploy/main.go`, `cmd/agentmesh-deploy/main_test.go`, `internal/deploy/doc.go`, `internal/deploy/main.go`, `internal/deploy/main_test.go`, `internal/deploy/ca.go`, `internal/deploy/ca_test.go`, `internal/deploy/ca_key_test.go`, `internal/deploy/ca_key_unix_test.go`, `internal/deploy/ca_key_windows_test.go`
- Modify: `Makefile` (`.PHONY`, `build-deploy`, `verify`), `.gitignore`, `.dockerignore`

**Interfaces:**
- Consumes: `internal/cli/ca.go` and its four test files as the source to copy (they stay in place until Task 7).
- Produces, in package `deploy`:

```go
const Program = "agentmesh-deploy"
// Main runs one command. Exit codes: Global Constraints.
func Main(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int
// commands is the dispatch table; later tasks add up, down, status, logs and admin to it and to usage.
var commands map[string]func(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int
func usage() string // "usage: agentmesh-deploy <ca|version|help> [flags]\n" plus one line per command
```

- [ ] **Step 1: Write the failing tests**

```go
// internal/deploy/main_test.go
func TestMainVersion(t *testing.T)        // {"version"}: exit 0, stdout == version.Version+"\n", stderr empty
func TestMainHelp(t *testing.T)           // {"help"}: exit 0, stdout starts with "usage: agentmesh-deploy <" and names every key of commands
func TestMainNoCommand(t *testing.T)      // nil: exit 2, stderr starts with "usage: agentmesh-deploy <", stdout empty
func TestMainUnknownCommand(t *testing.T) // {"bogus"}: exit 2, stderr == "agentmesh-deploy: unknown command \"bogus\"\n" + usage()
func TestUsageListsEveryCommand(t *testing.T) // every key of commands, "version" and "help" appear in usage()'s first line; nothing else does
```

Copy `internal/cli/ca_test.go`, `ca_key_test.go`, `ca_key_unix_test.go` and `ca_key_windows_test.go` into `internal/deploy` (package `deploy`): every expected text says `agentmesh-deploy ca` where it said `agentmesh ca`; `TestHelpVersionStdoutFailure` is not copied (it tests the client). Replace what they take from `internal/cli`'s test helpers by local code.

```go
// cmd/agentmesh-deploy/main_test.go
func TestRunVersion(t *testing.T) // run([]string{"version"}, nil, strings.NewReader(""), &out, &errb) == 0 and out == version.Version+"\n"
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/ ./cmd/agentmesh-deploy/`
Expected: FAIL (`undefined: Main`).

- [ ] **Step 3: Write the package**

- `internal/deploy/doc.go`: `// Package deploy is agentmesh-deploy: the offline root CA tool and the local deployment of a server into Docker through the docker CLI (ADR 0030 Decision 7). It imports no client command package and no server, core or Store package (rule m11).`
- `internal/deploy/ca.go`: `internal/cli/ca.go` with package `deploy`, an unexported `runCA` of the `commands` shape, and `agentmesh-deploy ca` in every usage line, prefix and hint. The rules, the exit codes and the `caRestrict` and `caReadKey` hooks do not change.
- `internal/deploy/main.go`: `Main` handles `version`, `-v`, `--version`, `help`, `-h`, then `commands`.
- `cmd/agentmesh-deploy/main.go`: `func run(args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int` calls `deploy.Main` with a context cancelled by `os.Interrupt` and `syscall.SIGTERM`; `main` is `os.Exit(run(os.Args[1:], os.Environ(), os.Stdin, os.Stdout, os.Stderr))`. Package comment: `// Command agentmesh-deploy configures and deploys a local agentmesh server into Docker or Rancher Desktop and holds the offline root CA tool (ADR 0030 Decision 7); the commands are in internal/deploy.`

- [ ] **Step 4: Build wiring**

`Makefile`: `build-deploy` in `.PHONY`; target `build-deploy: ## Build the agentmesh-deploy binary (no cgo; the local deployment tool and the root CA tool)` with recipe `go build -trimpath -o agentmesh-deploy ./cmd/agentmesh-deploy`; in `verify` add `$(MAKE) build-deploy` after `$(MAKE) build-server` and name it in the `##` text. `.gitignore`: `/agentmesh-deploy`. `.dockerignore`: `agentmesh-deploy`.

- [ ] **Step 5: Verify**

Run: `go test ./internal/deploy/ ./cmd/agentmesh-deploy/ && make build-deploy && ./agentmesh-deploy version && make vet-cross && go run ./tools/pkgsets native -goos windows | rg -c 'internal/deploy$|cmd/agentmesh-deploy$'`
Expected: `ok` twice; the version line; vet and the Windows lint clean; `2` (both new packages are native on Windows). Before running it, add `./cmd/agentmesh-deploy` to the client build line of `vet-cross` (Task 5).

Run: `go list -deps ./cmd/agentmesh-deploy | rg 'agentmesh/internal/(store|server|core|cli|client)(/|$)|jackc/pgx'`
Expected: no output.

- [ ] **Step 6: Commit**

```bash
git add cmd/agentmesh-deploy internal/deploy Makefile .gitignore .dockerignore
git commit -m "feat(deploy): agentmesh-deploy binary with the root CA tool (ADR 0030 Decision 7, #84)"
```

### Task 7: `agentmesh ca` leaves the client

**Files:**
- Modify (users): `internal/e2e/e2e_test.go` (the builds near 193-215, `bootstrapCA` at 262-300 and its comment), `scripts/cats-harness.sh` (242-243, 271-289, 308-311, the header's list of what `up` builds), `scripts/docker-smoke.sh` (header, the `go` precondition text, the `TOOLS` build after step 1, step 4b), `deploy/docker-compose.yml` (header comment), `internal/pki/rootca/lock.go:34`, `docs/ops/signing-keys.md`, `docs/ops/admin-bootstrap.md`, `CLAUDE.md` (the "Root CA tool" entry and the certificate hierarchy paragraph), `internal/atomicfile/readers_test.go` (the `"../cli/ca.go os.ReadFile": 1` entry and its comment go)
- Delete: `internal/cli/ca.go`, `internal/cli/ca_key_test.go`, `internal/cli/ca_key_unix_test.go`, `internal/cli/ca_key_windows_test.go`; `internal/cli/ca_test.go` keeps only `TestHelpVersionStdoutFailure`, moved to `internal/cli/cli_test.go` (or the file that holds the other `Main` tests)
- Modify (the client): `internal/cli/cli.go` (`Usage`, `commands`), `main_test.go`
- Test: `main_test.go`, `internal/e2e/e2e_test.go`

**Interfaces:**
- Consumes: `./cmd/agentmesh-deploy` (Task 6).
- Produces: `var deployBin string` in `internal/e2e/e2e_test.go` (the built `agentmesh-deploy`); `amd() { "$DIR/agentmesh-deploy" "$@"; }` in `scripts/cats-harness.sh`.

- [ ] **Step 1: Write the failing tests**

```go
// main_test.go (root)
func TestCACommandIsGone(t *testing.T)
// {"ca"}, {"ca","init","-dir","x"}: exit 2, stderr contains `unknown command "ca"`, stdout empty; !strings.Contains(usage, "|ca|")

// internal/e2e
func TestClientHasNoCACommand(t *testing.T)
// r := run(fx.homeA, "ca", "init", "-dir", t.TempDir()); r.code == 2; r.err contains `unknown command "ca"`
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test . -run TestCACommandIsGone`
Expected: FAIL (`ca` still dispatches).

- [ ] **Step 3: Repoint the users**

- `internal/e2e/e2e_test.go`: build `./cmd/agentmesh-deploy` to `<root>/agentmesh-deploy` in `runMain` exactly as the three builds there; `bootstrapCA`'s two root steps run `deployBin` (`{deployBin, []string{"ca", "init", ...}}`, `{deployBin, []string{"ca", "sign", ...}}`); its comment names `agentmesh-deploy ca`.
- `scripts/cats-harness.sh`: a third build line for `./cmd/agentmesh-deploy` with the same failure handling; `amd`; lines 284 and 288 call `amd ca ...`; header.
- `scripts/docker-smoke.sh`: the `TOOLS` build is `go build -trimpath -o "$TOOLS/agentmesh-deploy" ./cmd/agentmesh-deploy`; step 4b runs `"$TOOLS/agentmesh-deploy" ca init|sign`; the header and the precondition text say the root tool is `agentmesh-deploy ca`, built on the host because the image holds only `agentmesh-server`.
- `deploy/docker-compose.yml`: the two `agentmesh ca` lines become `agentmesh-deploy ca`, and the sentence about the host binary names `agentmesh-deploy` (`make build-deploy`).
- `internal/pki/rootca/lock.go:34`: `remove it if no agentmesh-deploy ca command is running`; fix any test that quotes the old text (`rg -n 'no agentmesh ca command' .`).
- `docs/ops/signing-keys.md` and `docs/ops/admin-bootstrap.md`: `agentmesh ca` becomes `agentmesh-deploy ca` in commands, prose and quoted output (`agentmesh ca: rootca: ...` becomes `agentmesh-deploy ca: rootca: ...`). Change nothing else in them (their `agentmesh server` lines are plan 4's).
- `CLAUDE.md`: the "Root CA tool" entry names `agentmesh-deploy ca init|sign|revoke` (`internal/deploy`, `make build-deploy`) and says the client has no `ca`; the certificate hierarchy paragraph's "the offline `agentmesh ca` tool" becomes `agentmesh-deploy ca`. Task 15 writes the rest of the tool's entry.

- [ ] **Step 4: Remove the command from the client**

Delete the files under Files; remove `ca|` from `Usage` and `"ca": RunCA` from `commands` in `internal/cli/cli.go`; remove the `../cli/ca.go` entry from the `stay` table of `TestReadersGoThroughAtomicfile` (`internal/atomicfile/readers_test.go:31-32`; a stale entry fails it). Nothing else names the deleted files (`rg -n 'cli/ca|RunCA|caRestrict|caReadKey' scripts internal Makefile release .github` shows only these two places).

- [ ] **Step 5: Verify**

Run: `rg -n '\bagentmesh ca\b' --glob '!docs/superpowers/**' --glob '!docs/adr/**' --glob '!HANDOFF.md' .`
Expected: no output.

Run (`$LOG` is a file in the session scratch directory; `internal/e2e` runs on Linux only since Task 3): `go test . ./internal/cli/ ./internal/pki/... ./internal/atomicfile/ && bash scripts/verify-linux.sh --tree --log "$LOG" -- go test -count=1 -v ./internal/e2e/; bash scripts/m6-exit-checks.sh "$LOG" && bash scripts/m10-exit-checks.sh "$LOG"`
Expected: `ok`; `sequence=16`, `exitcodes=11`, `mcponly=9`, `help=6`, `fail=0`, `deps_ok=1`.

Run: `make cats-selftest && make docker-smoke && make release-lint`
Expected: both selftests' summary lines; `docker-smoke: ok`; shellcheck clean.

- [ ] **Step 6: Commit**

```bash
git add main_test.go internal/cli internal/e2e internal/pki/rootca internal/atomicfile/readers_test.go scripts/cats-harness.sh scripts/docker-smoke.sh deploy/docker-compose.yml docs/ops/signing-keys.md docs/ops/admin-bootstrap.md CLAUDE.md
git commit -m "feat!: agentmesh loses ca; the root CA tool is agentmesh-deploy ca (ADR 0030 Decision 7, #84)"
```

Not in the tree: the machine-local stack's trust script under `.local/docker` calls `agentmesh ca` and stops working. Do not edit it; name it in the task report.

### Task 8: The docker runner, the fake docker and the state directory

**Files:**
- Create: `internal/deploy/docker.go`, `internal/deploy/docker_test.go`, `internal/deploy/state.go`, `internal/deploy/state_test.go`, `internal/deploy/state_unix_test.go`, `internal/deploy/state_windows_test.go`, `internal/deploy/fakedocker_test.go`, `internal/deploy/fakedocker_selftest_test.go`
- Modify: `internal/atomicfile/readers_test.go` (`"../deploy"` joins `dirs`; `stay` gains `"../deploy/ca.go os.ReadFile": 1` with the comment the `cli` entry had: a CSR or certificate file the operator names)

**Interfaces:**
- Produces (the names every later task uses):

```go
// docker.go
type docker struct {
	bin     string   // AGENTMESH_DOCKER, else "docker"
	environ []string // the tool's environment; every child gets exactly this
}
func newDocker(environ []string) docker
// run starts bin with args. err is a start failure (the binary is missing); otherwise exit is the child's status.
func (d docker) run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (exit int, err error)
// output is run with standard output captured; a non-zero exit is an error holding the first line of standard error.
func (d docker) output(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error)
// preflight is D1, then D2.
func (d docker) preflight(ctx context.Context) error

// state.go
const DefaultName = "default"
func validName(name string) error
type state struct {
	Name    string // the deployment name
	Project string // "agentmesh-deploy-" + Name
	Base    string // <config dir>/deploy
	Dir     string // Base/Name
}
func openState(environ []string, name string) (state, error) // resolves the paths; creates nothing
func (s state) compose(args ...string) []string              // the prefix C of the docker calls table, then args
func (s state) path(name string) string                      // filepath.Join(s.Dir, name)
// acquire takes Base/<Name>.lock: TryLock every 250 ms until it holds the lock or ctx ends.
// The first refusal writes the waiting notice to notice. release closes the file.
func acquire(ctx context.Context, s state, notice io.Writer) (release func(), err error)
// writeSecret writes data owner-only: atomicfile.Write(path, data, 0o600), then fileacl.OwnerOnly(path).
func writeSecret(path string, data []byte) error
// services lists a project's containers (D3): the service name, the state ("running", "exited", "created"...) and the id.
type service struct{ Service, State, ID string }
func (s state) services(ctx context.Context, d docker) ([]service, error)
```

- The fake docker (test only): `TestMain` in `fakedocker_test.go` runs `os.Exit(fakeDocker(os.Args[1:]))` when `AGENTMESH_FAKE_DOCKER_DIR` is set, else `m.Run()`. A test makes one with `newFake(t) *fake`, which returns the environment to pass to `Main` (`AGENTMESH_DOCKER=<os.Executable()>`, `AGENTMESH_FAKE_DOCKER_DIR=<dir>`, `AGENTMESH_CONFIG_DIR=<dir>`) and these helpers:

```go
func (f *fake) environ() []string
func (f *fake) calls() [][]string                 // every call's arguments, in order
func (f *fake) stdin(i int) []byte                // the standard input of call i
func (f *fake) set(key string, value any)         // a control value, see below
func (f *fake) services() map[string]string       // service -> state, as the fake holds it
func (f *fake) volumes() []string
```

The fake keeps its state in JSON files in its directory and answers the calls of the table in Global Constraints:

| Call | Answer |
|---|---|
| any call whose joined arguments contain a key of control `fail` (a map of substring to exit code) | that exit code, `fake failure` on standard error; nothing else happens |
| D1, D2 | print `29.0.0`, `5.0.0` |
| D3 | one JSON line per container it holds for the project |
| D4 | the project's volumes |
| D5 | every service of the compose file (a service is present when the file has the line `  <service>:`) gets a container in state `created` unless it has one; containers of services not in the file are removed; the volumes `trust`, `pgdata`, `dexcfg`, `dexdata` that the file names exist afterwards (as `<project>_<volume>`) |
| D6, D7 | record the tar's entries (name, mode, SHA-256) per service; fail (exit 1) when the service has no container |
| D8 | `postgres` is `running` |
| D9 | print the request of the fake's key (ECDSA P-256, made on first use with `pki.NewRequest`, kept with the `trust` volume and removed with it) for the installation name in `server.env` |
| D10 | parse standard input with `pki.ParseCertificatePEM`; exit 2 when its key is not the fake's; print `installed <thumbprint>` the first time and `unchanged <thumbprint>` after |
| D11 | every service of the file is `running`; a service that was already running keeps its id unless it is the server and control `image_id` (default `sha256:1`) changed since it started; the server's image id is the control value at that moment |
| D12, D16 | `create-human E` prints `E created`, then `E already exists`; any other `admin` call prints its arguments joined by spaces and exits with control `admin_exit` (default 0); exit 1 when the server is not running |
| D13, D14 | the server container's image id; control `image_id` |
| D15 | print `fake log line` |
| D17 | the containers are gone; the volumes stay |
| D18 | the containers and the volumes are gone |
| anything else | exit 64, `fake docker: unexpected call: <args>` on standard error |

- [ ] **Step 1: Write the failing tests**

```go
// fakedocker_selftest_test.go: the harness has its own tests (Definition of Done C)
func TestFakeRecordsCalls(t *testing.T)     // two calls through docker.run: calls() returns both argument lists in order; stdin(1) is what was piped
func TestFakeFailControl(t *testing.T)      // set("fail", map[string]int{"up --no-start": 7}): D5 exits 7, D1 still exits 0
func TestFakeUnexpectedCall(t *testing.T)   // "frobnicate": exit 64, stderr names the call
func TestFakeLifecycle(t *testing.T)        // with a two-service compose file: D5 -> created; D11 -> running; D17 -> no containers, volumes stay; D18 -> no volumes
func TestFakeRequestAndInstall(t *testing.T) // D9 parses as a request for the server.env installation name; a certificate signed for it installs, then is "unchanged"; one for another key exits 2

// docker_test.go
func TestDockerMissingBinary(t *testing.T)  // AGENTMESH_DOCKER=<a path that does not exist>: preflight error contains `cannot run` and `AGENTMESH_DOCKER`
func TestPreflightDaemonDown(t *testing.T)  // fail on "version --format": error contains `Docker is not running or not reachable`
func TestPreflightNoCompose(t *testing.T)   // fail on "compose version": error contains `the docker compose plugin is not available`

// state_test.go
func TestValidName(t *testing.T)   // ok: "default", "a", "e2e-123", 32 characters; refused: "", "A", "-a", "a_b", "a.b", 33 characters, "a/b"
func TestOpenState(t *testing.T)   // AGENTMESH_CONFIG_DIR=d, name "x": Base == d/deploy, Dir == d/deploy/x, Project == "agentmesh-deploy-x"; nothing was created
func TestComposePrefix(t *testing.T) // compose("ps") == {"compose","-p",Project,"-f",Dir/compose.yml,"--project-directory",Dir,"ps"}
func TestAcquireSerializes(t *testing.T)
// a holds the lock; b := acquire in a goroutine: after 600 ms b has not returned and notice contains
// `waiting for another agentmesh-deploy command on deployment "x"`; release a: b returns within 2 s
func TestAcquireCancelled(t *testing.T) // a holds; b with a context cancelled after 300 ms returns an error within 1 s
func TestServicesParsesBothShapes(t *testing.T) // D3 answering JSON lines and a JSON array give the same []service
// state_unix_test.go (//go:build !windows)
func TestWriteSecretMode(t *testing.T) // the file's mode is 0600
// state_windows_test.go
func TestWriteSecretOwnerOnlyWindows(t *testing.T) // acltest.AssertOwnerOnly(t, path)
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/`
Expected: FAIL (undefined names).

- [ ] **Step 3: Implement** `docker.go`, `state.go` and the fake to the Interfaces block. `validName` is the rule of the names table; the lock file is created with `os.MkdirAll(Base, 0o700)` and `internal/filelock.TryLock`. Every file the package writes through `atomicfile.Write` (`deployment.json`, `intermediate.pem`, the rendered files, `dex-password`) is read with `atomicfile.Read`, never `os.ReadFile` (`TestReadersGoThroughAtomicfile` now scans the package; later tasks keep to this). The three preflight errors: `cannot run "<bin>" (<error>): install Docker Desktop or Rancher Desktop in moby mode, or set AGENTMESH_DOCKER`; `Docker is not running or not reachable ("docker version" failed: <first line of its standard error>)`; `the docker compose plugin is not available ("docker compose version" failed)`. The waiting notice: `agentmesh-deploy: waiting for another agentmesh-deploy command on deployment "<name>" (lock <file>)`.

- [ ] **Step 4: Verify**

Run: `go test -count=1 ./internal/deploy/ ./internal/atomicfile/ && GOOS=windows go vet ./internal/deploy/ && GOOS=windows golangci-lint run ./internal/deploy/`
Expected: `ok` twice; clean.

- [ ] **Step 5: Commit**

```bash
git add internal/deploy internal/atomicfile/readers_test.go
git commit -m "feat(deploy): docker CLI runner, state directory and lock; a fake docker for the tests (ADR 0030 Proposals 6 and 7, #84)"
```

### Task 9: Options, their merge and the rendered files

**Files:**
- Create: `internal/deploy/options.go`, `internal/deploy/options_test.go`, `internal/deploy/render.go`, `internal/deploy/render_test.go`

**Interfaces:**
- Consumes: `state`, `writeSecret` (Task 8).
- Produces:

```go
// options is everything a deployment is made from; deployment.json holds it, owner-only.
type options struct {
	Version          int               `json:"version"` // 1; any other value is refused on load
	Image            string            `json:"image"`
	Listen           string            `json:"listen"`
	Port             int               `json:"port"`
	PostgresDSN      string            `json:"postgres_dsn,omitempty"`      // empty: the sibling container
	PostgresPassword string            `json:"postgres_password,omitempty"` // the sibling's, 48 hex characters
	Human            string            `json:"human,omitempty"`
	DexPort          int               `json:"dex_port,omitempty"`
	DexHash          string            `json:"dex_hash,omitempty"` // bcrypt of the password in dex-password
	Settings         map[string]string `json:"settings,omitempty"` // the -set pairs
}
// upFlags is what one `up` command line gave; a nil pointer is "not given".
type upFlags struct {
	Postgres, Image, Listen, Human *string
	Port, DexPort                  *int
	Set                            []string // "name=value", in order
	Wait                           time.Duration
}
// parseUp parses one command line and checks each given value on its own (the refusals of TestParseUpRefusals);
// it needs no state, so `up` refuses a bad flag before it calls docker.
func parseUp(args, environ []string) (name string, f upFlags, err error) // a usageError on a bad flag
// merge applies f to the recorded options (zero value: first run) and checks the rules that need both (TestMergeOptions).
func merge(recorded options, f upFlags, toolVersion string) (options, error)
func (s state) loadOptions() (o options, found bool, err error)
func (s state) saveOptions(o options) error // writeSecret
func (o options) url() string               // ruling 7
func (o options) probeURL() string          // "http://" + net.JoinHostPort(o.Listen, port) + "/v1/discover"
func (o options) registration() string      // Settings["registration"], else ruling 7's default
// rendered is the files of a deployment besides deployment.json; nil means "not part of this deployment".
type rendered struct{ Compose, ServerEnv, PostgresEnv, Dex []byte }
func render(s state, o options) (rendered, error)
type usageError struct{ msg string } // Main prints it and exits 2
```

- [ ] **Step 1: Write the failing tests**

```go
func TestParseUp(t *testing.T)
// flags not given are nil; "-port 9000 -set a=1 -set b=2 -name x" gives name "x", *Port == 9000, Set == {"a=1","b=2"};
// Wait defaults to 60s; "-wait 0" and a positional argument are usage errors;
// AGENTMESH_DEPLOY_POSTGRES=u sets Postgres when the flag is absent; the flag wins when both are given

func TestMergeOptions(t *testing.T) // table
// first run, no flags, tool version "2.1.0": Image "ghcr.io/ericfitz/agentmesh-server:2.1.0", Listen "127.0.0.1", Port 8420, no DSN, no human
// first run, tool version "2.0.0-dev", no -image: usageError containing "is not a release" and "-image"
// recorded {DSN d, Human h, Settings{a:1}}, no flags: unchanged (Review Focus 3)
// recorded DSN d, -postgres "": DSN empty; recorded Human h, -human "": Human and DexHash empty
// recorded Settings{a:1,b:2}, -set a= -set c=3: Settings{b:2,c:3}
// -human given with no DexPort recorded: DexPort 5556; -dex-port without a human (recorded or given): usageError "-dex-port needs -human"

func TestParseUpRefusals(t *testing.T) // each is a usageError whose text never contains the DSN or a -set value
// -port 0, 65536; -listen "0.0.0.0", "::", "host.example", ""; -postgres "host=x user=y" ("must be a postgres:// URL"),
// "postgres://u:p@localhost/db", "postgres://u:p@127.0.0.1/db", "postgres://u:p@[::1]/db" (each names host.docker.internal);
// -human "no-at", "a@b c", `a"@b`, "a'@b"; -set "x" (no =), "X=1", "a-b=1";
// -set listen=x, postgres=x, sqlite=x, root_certificate_file=x, intermediate_key_file=x, intermediate_key_uri=x, installation_name=x
//   ("is set by agentmesh-deploy itself");
// a DSN, a -set value or an image reference containing a single quote, a newline or a NUL
func TestMergeRefusesIssuersWithHuman(t *testing.T) // -set issuers=x while a human is recorded or given: usageError "is set by agentmesh-deploy itself (-human)"

func TestURLAndRegistration(t *testing.T)
// Listen 127.0.0.1, Port 8420: url "http://localhost:8420", probeURL "http://127.0.0.1:8420/v1/discover", registration "open"
// Listen 192.0.2.7: url "http://192.0.2.7:8420", registration "enrollment"; with Settings{registration:open}: "open"
// Listen ::1: url "http://[::1]:8420", registration "open"

func TestOptionsRoundTrip(t *testing.T)   // saveOptions then loadOptions is equal; the file is owner-only (mode 0600 off Windows)
func TestLoadOptionsRefusals(t *testing.T) // version 2, an unknown member, an empty file: an error naming the file; found is false only for an absent file

func TestRenderSibling(t *testing.T)
// Compose parses as YAML (gopkg.in/yaml.v3): name == Project; services are exactly server and postgres;
// server: image == o.Image, env_file [server.env], volumes ["trust:/trust"], ports ["127.0.0.1:8420:8420"],
//   restart unless-stopped, stop_grace_period 60s, depends_on postgres with condition service_healthy, no command, no extra_hosts;
// postgres: the pinned image, env_file [postgres.env], volume pgdata, the pg_isready healthcheck, no ports;
// ServerEnv lines, in this order, each NAME='value':
//   AGENTMESH_SERVER_LISTEN='0.0.0.0:8420'
//   AGENTMESH_SERVER_POSTGRES='postgres://agentmesh:<password>@postgres:5432/agentmesh?sslmode=disable'
//   AGENTMESH_SERVER_ISSUER='http://localhost:8420'
//   AGENTMESH_SERVER_REGISTRATION='open'
//   AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE='/trust/root.pem'
//   AGENTMESH_SERVER_INTERMEDIATE_KEY_FILE='/trust/intermediate.key'
//   AGENTMESH_SERVER_INSTALLATION_NAME='deploy-<name>'
//   then one AGENTMESH_SERVER_<UPPER NAME>='value' per setting, sorted by name (issuer and registration replace the lines above instead of repeating them);
// PostgresEnv: POSTGRES_DB='agentmesh', POSTGRES_USER='agentmesh', POSTGRES_PASSWORD='<password>'; Dex == nil
func TestRenderExternal(t *testing.T)
// no postgres service, no pgdata volume, PostgresEnv == nil; AGENTMESH_SERVER_POSTGRES is the DSN;
// server has extra_hosts ["host.docker.internal:host-gateway"]; Compose does not contain the DSN
func TestRenderHuman(t *testing.T)
// a dex service: the pinned image, command ["dex","serve","/etc/dex/deploy/config.yaml"], volumes dexcfg and dexdata,
// ports ["127.0.0.1:<DexPort>:5556"], a label agentmesh.deploy.dex-config == hex SHA-256 of Dex; server depends_on dex (service_started);
// ServerEnv has AGENTMESH_SERVER_ISSUERS='[{"name":"dex","issuer":"http://localhost:<DexPort>/dex","jwks_uri":"http://dex:5556/dex/keys","audience":"agentmesh-deploy","algorithms":["RS256"],"claims":{"email":"email","subject":"sub"}}]';
// Dex parses as YAML: issuer http://localhost:<DexPort>/dex, storage sqlite3 at /var/dex/dex.db, web.http 0.0.0.0:5556,
// oauth2.skipApprovalScreen true, enablePasswordDB true, one static password (email, hash == o.DexHash, username "human", userID "agentmesh-deploy-human"),
// one static client (id agentmesh-deploy, public, redirectURIs ["http://127.0.0.1:8765/callback"])
func TestRenderIsDeterministic(t *testing.T) // two calls give equal bytes
func TestRenderNonLoopbackListen(t *testing.T) // Listen 192.0.2.7: ports ["192.0.2.7:8420:8420"]; Listen ::1: ["[::1]:8420:8420"]
func TestPostgresImageMatchesComposeExample(t *testing.T) // the constant equals the image line of ../../deploy/docker-compose.yml
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/ -run 'TestParseUp|TestMerge|TestURL|TestOptions|TestLoadOptions|TestRender|TestPostgresImage'`
Expected: FAIL (undefined names).

- [ ] **Step 3: Implement** `options.go` and `render.go`. The compose file and the Dex file come from `text/template` (no YAML library in the binary). The volumes section lists only the volumes the services use. `merge` does not make secrets (the password and the hash are Task 10's and Task 11's); it carries the recorded ones over.

- [ ] **Step 4: Run the tests**

Run: `go test -count=1 ./internal/deploy/`
Expected: `ok`.

- [ ] **Step 5: Commit**

```bash
git add internal/deploy
git commit -m "feat(deploy): deployment options, the sticky merge and the rendered compose and env files (#84)"
```

### Task 10: `up`

**Files:**
- Create: `internal/deploy/up.go`, `internal/deploy/up_test.go`, `internal/deploy/trust.go`, `internal/deploy/trust_test.go`
- Modify: `internal/deploy/main.go` (`commands`, `usage`)

**Interfaces:**
- Consumes: Tasks 8 and 9; `rootca.Init`, `rootca.Root`, `rootca.Sign` (`internal/pki/rootca/rootca.go:47,94,169`), `pki.ParseRequestPEM`, `pki.ParseCertificatePEM`, `pki.EncodePEM`, `pki.Thumbprint`; the `caRestrict` and `caReadKey` hooks of `ca.go`.
- Produces:

```go
func runUp(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int
// ensureRoot makes the root in <state dir>/root when there is none; it returns the root's thumbprint.
func ensureRoot(s state, now time.Time) (thumbprint string, err error)
// rootTar is the D6 stream: one entry, root.pem, mode 0444, the root certificate as PEM.
func rootTar(s state) ([]byte, error)
// intermediate returns the certificate to install for the request csrPEM: the stored <state dir>/intermediate.pem when it is
// for the request's key and has more than 30 days left, else a new one signed by the root (sameInstallation true) and stored.
func intermediate(s state, csrPEM []byte, now time.Time) (certPEM []byte, signed bool, err error)
// afterUp is called on every successful up before the summary; changed is false on the no-op path.
// Task 11 puts the human and profile steps here.
var afterUp = func(ctx context.Context, s state, d docker, o options, thumbprint string, changed bool, stdout, stderr io.Writer) error {
	return nil
}
```

The steps of `up`, in order (each docker call is the id of the table):

1. `parseUp`; `validName`; `openState`; `newDocker`; `preflight` (D1, D2).
2. `acquire` the lock (released on return).
3. `loadOptions`. No `deployment.json`: when D3 or D4 prints anything, refuse (exit 1): `agentmesh-deploy: Docker already holds a deployment named "<name>" (project <project>) that this configuration directory (<config dir>) did not create; pick another -name, or remove it with: docker compose -p <project> down -v --remove-orphans`.
4. `merge`; a sibling deployment without a password gets one (24 random bytes, hex).
5. `ensureRoot`; `render`.
6. Nothing to do when all of these hold, checked in this order: the merged options equal the recorded ones; every file `render` returned equals the file on disk; D3 shows every service of the deployment `running`; D13 of the server's container equals D14 of `o.Image`; `GET o.probeURL()` answers 200 within 2 seconds; `intermediate.pem` exists with more than 30 days left. Then call `afterUp`, print `deployment <name> is already running at <url>; nothing changed` and exit 0. No file is written and no other docker call is made.
7. `saveOptions`; write `compose.yml` and the env files (`writeSecret`; a file `render` returned nil for is left as it is).
8. D5; D6.
9. Sibling: D8.
10. D9; `intermediate`; D10.
11. D11.
12. Poll `o.probeURL()` every 500 ms until 200 or `-wait`. On a timeout: `agentmesh-deploy: the server did not answer at <probe URL> within <wait>; its last log lines:`, then D15 (`--tail 20 server`) to standard error, exit 1.
13. `afterUp`; print `deployment <name> is up at <url> (image <image>, postgres <sibling container|external>)` and `root thumbprint <thumbprint>`.

A docker call that fails ends `up` with exit 1 and `agentmesh-deploy: docker <first three arguments after the compose prefix> failed (exit <n>)`; docker's own standard error has already been passed through.

- [ ] **Step 1: Write the failing tests** (each uses `newFake`; "answering" means the test listens on `127.0.0.1:0`, serves 200 on `/v1/discover` and passes that port as `-port`; every `up` passes `-image test:1`)

```go
func TestUpFirstRun(t *testing.T)
// answering: exit 0; the calls after the preflight are D3, D4, D5, D6, D8, D9, D10, D11, in that order, then none
// (the no-op checks D13 and D14 are not made on a first run);
// D6's tar has one entry root.pem, mode 0444, equal to <state>/root/root.pem's certificate;
// D10's standard input is a certificate for the fake's key, issued by the root, subject common name "deploy-default";
// stdout contains "deployment default is up at http://localhost:<port>" and "root thumbprint " + the root's thumbprint;
// the state directory holds deployment.json, root/root.pem, intermediate.pem, compose.yml, server.env, postgres.env

func TestUpSecondRunChangesNothing(t *testing.T) // Definition of Done D: second run
// after TestUpFirstRun's up, the same command again: exit 0, stdout contains "is already running" and "nothing changed";
// its calls are exactly D1, D2, D3, D13, D14; no file of the state directory changed (compare size and modification time);
// a plain `up` with only -name (no other flag) behaves the same

func TestUpOverlapIsSerialized(t *testing.T) // Definition of Done D: overlapping runs
// the test holds the lock (acquire); up runs in a goroutine: after 600 ms it has made only D1 and D2 and stderr has the waiting notice;
// release: it exits 0

func TestUpAfterFailedUp(t *testing.T) // Definition of Done D: leftovers of a failed run
// fail on "up -d --remove-orphans" (D11): exit 1, stderr contains "docker up -d --remove-orphans failed (exit";
// clear the control, up again: exit 0; root/root.pem is byte-identical to the first run's; D10's certificate is byte-identical
// to the first run's (the stored intermediate.pem was reused: no second signature); the up is not refused as foreign

func TestUpServerNeverAnswers(t *testing.T)
// nobody listens, -wait 1s: exit 1 within 5 s; stderr contains "did not answer" and "fake log line"; D15 was called with "--tail 20 server";
// then with a listener: up exits 0

func TestUpRefusesForeignDeployment(t *testing.T) // Review Focus 2
// the fake holds a container (and, in a second case, only a volume) of project agentmesh-deploy-default and the state directory is empty:
// exit 1, stderr contains "did not create" and "docker compose -p agentmesh-deploy-default down -v --remove-orphans";
// no call after D3 and D4; the state directory holds no deployment.json and no root

func TestUpAfterDownRestoresDeployment(t *testing.T) // Review Focus 3
// up -postgres postgres://u:pw@db.example/x -set a=1; D17 by hand on the fake; plain up: exit 0;
// server.env still has the DSN and AGENTMESH_SERVER_A='1'; compose.yml has no postgres service

func TestUpDeploysRebuiltImage(t *testing.T)
// up; set("image_id", "sha256:2"); the same up: stdout does not contain "nothing changed"; D11 was called again

func TestUpLostTrustVolume(t *testing.T) // state without volumes
// up; D18 by hand on the fake (the fake's key is gone); up: exit 0; D10's certificate is for the new key and is not the first one;
// root/root.pem is unchanged

func TestUpVolumesKeepThePassword(t *testing.T)
// up; D17 by hand; up: POSTGRES_PASSWORD in postgres.env is the same value both times

func TestUpRenewsNearExpiry(t *testing.T)
// up; replace intermediate.pem by a certificate for the fake's key signed with rootca.Sign(days 10) (get the key's request by running D9 through the runner); up:
// stdout does not contain "nothing changed"; D10 got a certificate that is valid for more than 300 days

func TestSecretsNeverOnArgv(t *testing.T)
// up -postgres postgres://u:s3cretpw@db.example/x -set inspection_token=tok3n: no argument of any recorded call and no byte of
// stdout or stderr contains "s3cretpw" or "tok3n"; the generated sibling password (another run) is in no call either

func TestUpPreflightFailures(t *testing.T) // Review Focus: Docker missing or down
// daemon down, no compose plugin, AGENTMESH_DOCKER pointing nowhere: exit 1 with the Task 8 message; the state directory was not created

func TestUpUsage(t *testing.T) // -name BAD, a refused -set, "-postgres x": exit 2, no docker call at all (not even D1)

// trust_test.go
func TestEnsureRootIsStable(t *testing.T)  // two calls: one root, the same thumbprint; root.key is owner-only
func TestIntermediateReuse(t *testing.T)   // same request twice: signed true, then false with equal bytes; another key: signed true
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/ -run 'TestUp|TestSecrets|TestEnsureRoot|TestIntermediate'`
Expected: FAIL (`undefined: runUp`).

- [ ] **Step 3: Implement** `trust.go` and `up.go` to the steps above; add `"up": runUp` to `commands` and `up` to `usage` with its flag line: `up [-name N] [-postgres DSN] [-port N] [-listen ADDR] [-image REF] [-human EMAIL] [-dex-port N] [-wait D] [-set name=value]...`.

- [ ] **Step 4: Run the tests**

Run: `go test -count=1 ./internal/deploy/ && GOOS=windows go vet ./internal/deploy/`
Expected: `ok`; clean.

- [ ] **Step 5: Commit**

```bash
git add internal/deploy
git commit -m "feat(deploy): up creates the trust material and starts the server and its Postgres (ADR 0030 Decision 8, Proposals 6 and 7, #84)"
```

### Task 11: The `default` profile and `-human`

**Files:**
- Create: `internal/deploy/profile.go`, `internal/deploy/profile_test.go`, `internal/deploy/human.go`, `internal/deploy/human_test.go`
- Modify: `internal/deploy/up.go` (`afterUp`, steps 4 and 8), `go.mod`, `go.sum`

**Interfaces:**
- Consumes: `afterUp`, `options`, `state`, D7 and D12 (Tasks 8 to 10); `profile.Load`, `Config.Save`, `profile.Profile`, `profile.OIDC` (`internal/profile/config.go`).
- Produces:

```go
// wantProfile is the default profile this deployment needs.
func wantProfile(o options, thumbprint, installation string) profile.Profile
// reconcileProfile compares the "default" entry of <config dir>/config.json with want and writes at most what ruling 8 allows.
// line goes to standard output when not empty; notice goes to standard error when not empty.
func reconcileProfile(configDir string, want profile.Profile) (line, notice string, err error)
// ensureHuman makes the Dex password (dex-password, owner-only, 24 hex characters) and its bcrypt hash (cost 10) when o has a
// human and no hash; it returns o with DexHash set.
func ensureHuman(s state, o options) (options, error)
// dexTar is the D7 stream: one entry, config.yaml, mode 0444.
func dexTar(dexYAML []byte) ([]byte, error)
```

`wantProfile`: `Name "default"`, `Mode server`, `Server o.url()`, `RootThumbprint`, `Installation`, `InsecureHTTP` per ruling 7, and with a human `OIDC{Issuer "http://localhost:<DexPort>/dex", ClientID "agentmesh-deploy", RedirectPort 8765, Scopes ["openid","email","offline_access"]}`.

`reconcileProfile`, by the state of the `default` entry (`<file>` is the path of `config.json`):

| The entry | Written | Printed |
|---|---|---|
| absent | the whole profile | line `profile default: written to <file>` |
| server mode, same `server`, same `root_thumbprint`, `oidc` equal to want's (or want has none) | nothing | nothing |
| the same, but `oidc` differs from a non-nil want's | only `oidc` | line `profile default: oidc set to <issuer> in <file>` |
| server mode, same `server`, another `root_thumbprint` | nothing | notice A |
| anything else (local mode, another server) | nothing | notice B |

Notice A (one line): `agentmesh-deploy: profile "default" in <file> pins root <old> for <url>, and this deployment's root is <new>; the profile was not changed. To use the new root: set "root_thumbprint" to <new> in <file>, then run agentmesh register -accept-new-root for each identity (the old database held its key; agentmesh login -accept-new-root does the same for an identity the new database already holds).`

Notice B (one line): `agentmesh-deploy: profile "default" in <file> is <a local-mode profile|a profile for <its server>>; it was not changed. To use this deployment, register under another profile: agentmesh register -profile NAME -server <url> -root-thumbprint <new> -installation <installation>`

A `config.json` that does not load is an error (`up` exits 1 naming the file after the deployment is up; nothing is rewritten).

- [ ] **Step 1: Write the failing tests**

```go
func TestProfileWritten(t *testing.T)
// no config.json: the file now has profiles.default == wantProfile(...); line contains "written"; mode 0600 (off Windows)
func TestProfileUnchanged(t *testing.T)     // reconcile twice: the second returns "", "" and the file's bytes are equal
func TestProfileKeepsOtherMembers(t *testing.T)
// config.json holds another profile, a tui object and default.identity "me": after an oidc update all three are still there
func TestProfileOIDCAdded(t *testing.T)     // the entry matches without oidc, want has one: only oidc changed; line contains "oidc set to"
func TestProfileRootMismatch(t *testing.T)  // Review Focus 1
// the entry pins another thumbprint: the file's bytes are unchanged; notice contains both thumbprints, `"root_thumbprint"`,
// "agentmesh register -accept-new-root" and "agentmesh login -accept-new-root"
func TestProfileLocalModeLeftAlone(t *testing.T) // default is {mode: local}: bytes unchanged; notice contains "local-mode" and "agentmesh register -profile"
func TestProfileOtherServerLeftAlone(t *testing.T)
func TestProfileBrokenConfig(t *testing.T)  // config.json is "{": an error naming the file; the file is unchanged

func TestEnsureHuman(t *testing.T)
// a human and no hash: dex-password holds 24 hex characters, owner-only; bcrypt.CompareHashAndPassword(DexHash, password) == nil;
// a second call changes neither; no human: nothing is written
func TestUpHuman(t *testing.T)
// answering up -human person@example.com: the calls include D7 (a tar with config.yaml, mode 0444, equal to <state>/dex.yaml) before D11
// and D12 with the address after the probe; stdout contains "human person@example.com" and the path of dex-password and not its content;
// config.json's default profile has the oidc block of wantProfile
func TestUpHumanSecondRun(t *testing.T) // the same up again: "nothing changed"; D7 and D12 are not called; dex.yaml is byte-identical
func TestUpHumanCleared(t *testing.T)   // up -human ""; compose.yml has no dex service; D11 ran; the profile's oidc block is still there (it is the user's)
func TestUpProfileNotices(t *testing.T) // an existing local default profile: up exits 0, stderr contains notice B, the file is unchanged
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/ -run 'TestProfile|TestEnsureHuman|TestUpHuman|TestUpProfile'`
Expected: FAIL (undefined names).

- [ ] **Step 3: Implement**

- Import `golang.org/x/crypto/bcrypt` and run `go mod tidy`: the module moves from the indirect block of `go.mod` to a direct requirement and no version changes.
- `up` step 4 calls `ensureHuman`; step 8 adds D7 when the deployment has a human; `afterUp` becomes: D12 when the deployment has a human and `changed` is true, then `reconcileProfile`, then with a human the line `human <email>: the Dex password is in <state dir>/dex-password; sign in with agentmesh login -human`.

- [ ] **Step 4: Run the tests**

Run: `go test -count=1 ./internal/deploy/ && make tidy-check && bash scripts/m10-exit-checks.sh --deps-only`
Expected: `ok`; tidy; `deps_ok=1` and `modules=14` (the MCP-only client's set did not grow).

- [ ] **Step 5: Commit**

```bash
git add internal/deploy go.mod go.sum
git commit -m "feat(deploy): up writes the default profile and, with -human, runs Dex and registers the human (ADR 0030 Decision 11, Proposal 6, #84)"
```

### Task 12: `down`, `status`, `logs`, `admin`, and `uninstall -purge`

**Files:**
- Create: `internal/deploy/down.go`, `internal/deploy/down_test.go`, `internal/deploy/status.go`, `internal/deploy/status_test.go`
- Modify: `internal/deploy/main.go` (`commands`, `usage`), `internal/cli/uninstall.go` (`configDirNames` near line 310, `planPurge`), `internal/cli/uninstall_test.go` (or the file that holds the purge tests)

**Interfaces:**
- Consumes: Tasks 8 to 11; D3, D15 to D18.
- Produces: `runDown`, `runStatus`, `runLogs`, `runAdmin` of the `commands` shape. Usage lines: `down [-name N] [-purge]`, `status [-name N]`, `logs [-name N] [-follow] [-n N] [server|postgres|dex]`, `admin [-name N] ARGS...` (the tool's flags come before the server's subcommand; a file argument is a path in the container, and `/dev/stdin` reads the tool's standard input).

Behavior:

- `down`: preflight, lock, D17, then `deployment <name> is down; its volumes and trust material are kept (remove them with agentmesh-deploy down -purge)`. With no state directory and nothing in D3: `no deployment named "<name>"`, exit 0.
- `down -purge`: preflight, lock, then list what goes (the volumes D4 prints, the state directory with the words `the root key`), and for an external database the line `the external database is not touched`. Nothing to remove (no volume, no state directory, D3 empty): say so, exit 0, no question. Otherwise print `Type yes to continue: ` and read one line (at most 4096 bytes) from standard input; anything but exactly `yes` (a trailing `\r\n` or `\n` removed) is `agentmesh-deploy: purge cancelled; nothing was removed`, exit 1. On `yes`: D18, then remove the state directory (the lock file stays), then `deployment <name> purged`; when the `default` profile's server is this deployment's URL add `profile default in <file> still points at it`.
- `status`: no lock. No `deployment.json`: `no deployment named "<name>" (run agentmesh-deploy up)`, exit 1. Otherwise one line each: `deployment <name> (<project>)`, `state <dir>`, `url <url>`, `image <image>`, `postgres sibling container` or `postgres external (<host:port/database>)` (no user, no password), `root <thumbprint>`, `intermediate until <RFC 3339>` or `intermediate none`, with a human `human <email> (Dex http://localhost:<port>/dex)`, one `<service> <state>` per expected service (`missing` when D3 lacks it), `answering yes|no` (the probe, 2 seconds). Exit 0 when every service is running and the probe answers, else 1.
- `logs`: no lock; D15 with `--tail <n>` (default 100) and `--follow` when asked, the service defaulting to `server`; a service that is not `server`, `postgres` or `dex` is exit 2. The exit code is docker's.
- `admin`: no lock; with no arguments exit 2; when D3 does not show `server` running: `agentmesh-deploy: deployment "<name>" is not running (agentmesh-deploy up)`, exit 1; else D16 with the tool's standard input, output and error, and its exit code.
- `agentmesh uninstall -purge`: `deploy` joins `configDirNames`; before the stranger check, when `<config dir>/deploy` holds at least one directory, refuse: `refusing -purge: <config dir>/deploy holds agentmesh-deploy deployments (<names>): remove each with agentmesh-deploy down -purge -name NAME first; nothing was deleted`.

- [ ] **Step 1: Write the failing tests**

```go
// down_test.go
func TestDownKeepsVolumesAndState(t *testing.T) // up, down: exit 0; D17 called, D18 not; the fake has no containers and still has trust and pgdata; deployment.json and root/ exist
func TestDownNothing(t *testing.T)              // no deployment: exit 0, "no deployment named"
func TestPurgeNeedsExactYes(t *testing.T)
// up; down -purge with stdin "", "y\n", "YES\n", "yes please\n", " yes\n": exit 1, "purge cancelled", D18 not called, the state directory intact;
// stdin "yes\n" and "yes\r\n": exit 0, D18 called, the state directory is gone, <config dir>/deploy/default.lock exists, the fake has no volume
func TestPurgeListsWhatGoes(t *testing.T)       // before the question stdout names agentmesh-deploy-default_trust, agentmesh-deploy-default_pgdata, the state directory and "the root key"
func TestPurgeNothingAsksNothing(t *testing.T)  // no deployment, stdin empty: exit 0, no "Type yes"
func TestPurgeExternalDatabase(t *testing.T)    // a DSN deployment: the list has "the external database is not touched" and never the DSN
func TestPurgeAfterLostState(t *testing.T)      // the state directory was deleted by hand, the fake still holds volumes: down -purge lists them and, on yes, D18 removes them
func TestPurgeThenUpMakesANewRoot(t *testing.T) // up, purge yes, up: the root thumbprint differs; stderr has notice A; config.json is unchanged

// status_test.go
func TestStatusRunning(t *testing.T)    // answering up, status: exit 0; lines "url http://localhost:<port>", "server running", "postgres running", "answering yes", "intermediate until 20"
func TestStatusDegraded(t *testing.T)   // D17 by hand: exit 1, "server missing", "answering no"
func TestStatusNone(t *testing.T)       // exit 1, "no deployment named"
func TestStatusRedactsDSN(t *testing.T) // postgres://u:s3cretpw@db.example:5432/x: "postgres external (db.example:5432/x)"; no "s3cretpw", no "u:"
func TestLogs(t *testing.T)             // logs: D15 "--tail 100 server"; logs -follow -n 5 postgres: "--follow --tail 5 postgres"; logs bogus: exit 2
func TestAdminPassesThrough(t *testing.T)
// up; admin users list: D16 ends with "admin users list", stdout is the fake's echo; set("admin_exit", 3): exit 3;
// admin with stdin "PEM" and "ca install /dev/stdin": the fake's recorded standard input is "PEM"
func TestAdminNotRunning(t *testing.T)  // no deployment, or after down: exit 1, "is not running"; admin with no arguments: exit 2

// internal/cli
func TestPurgeRefusesWithDeployments(t *testing.T) // <config dir>/deploy/default/ exists: the error contains "agentmesh-deploy down -purge" and "default"; nothing was deleted
func TestPurgeAllowsDeployLockFiles(t *testing.T)  // <config dir>/deploy holds only default.lock: the purge plan includes the config directory as before
```

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./internal/deploy/ ./internal/cli/ -run 'TestDown|TestPurge|TestStatus|TestLogs|TestAdmin'`
Expected: FAIL.

- [ ] **Step 3: Implement** the four commands and the `uninstall` refusal; add the commands to `commands` and `usage`.

- [ ] **Step 4: Run the tests**

Run: `go test -count=1 ./internal/deploy/ ./internal/cli/ && GOOS=windows go vet ./internal/deploy/ ./internal/cli/`
Expected: `ok` twice; clean.

- [ ] **Step 5: Commit**

```bash
git add internal/deploy internal/cli/uninstall.go internal/cli/uninstall_test.go
git commit -m "feat(deploy): down, down -purge, status, logs and admin; uninstall -purge refuses while a deployment exists (ADR 0030 Proposals 6 and 7, #84)"
```

### Task 13: The import rules, their mutations and the windows-test path rule

**Files:**
- Modify: `tools/pkgsets/sets.go` (`clients` gains `./cmd/agentmesh-deploy`; `TestClientsMatchM11` fails until it does), `scripts/m11-exit-checks.sh`, `scripts/m4-exit-checks.sh` (the binary loop near line 80 and its header), `scripts/check-gates-selftest.sh` (block 12 and block 43), `scripts/pre-push.sh` (header, `select_checks`), `scripts/testdata/pre-push/rows.txt`

**Interfaces:**
- Consumes: `deps_probe LABEL FILE IMPORT WANT [SCRIPT]` (`scripts/check-gates-selftest.sh`), which derives the probe's package name from its directory (`internal/deploy` is package `deploy`; a `cmd/` directory is `main`).
- Produces: `FULL=(./cmd/agentmesh-mcponly ./cmd/agentmesh-deploy)` and a third clause, `sdk`, in `scripts/m11-exit-checks.sh`: `./cmd/agentmesh-deploy` links no package matching `^github.com/(docker|moby|containerd|testcontainers)/`. Violation lines keep the form `deps_violation=<binary> links <package> [rule full|interim|sdk]`.

- [ ] **Step 1: Prove the rules by hand** (the selftest reads a commit; for each row write the probe, run `bash scripts/m11-exit-checks.sh --deps-only` or the m4 script, check, delete the probe; `$MOD` is `github.com/ericfitz/agentmesh`)

First change the scripts: `FULL` and the `sdk` clause in m11 (header: plan 2 added the deploy tool; the `sdk` clause is Proposal 6's "no Docker SDK dependency"), and `./cmd/agentmesh-deploy` in the m4 loop (header: four binaries).

| Probe file | Import | Script | Exit | Line |
|---|---|---|---|---|
| (none) | | m11, m4 | 0 | `deps_ok=1` |
| `internal/deploy/probe_m11.go` | `$MOD/internal/store` | m11 | 1 | `deps_violation=$MOD/cmd/agentmesh-deploy links $MOD/internal/store [rule full]` |
| `internal/deploy/probe_m11.go` | `$MOD/internal/core/rules` | m11 | 1 | `... links $MOD/internal/core/rules [rule full]` |
| `internal/deploy/probe_m11.go` | `$MOD/internal/server/config` | m11 | 1 | `... links $MOD/internal/server/config [rule full]` |
| `internal/deploy/probe_m11.go` | `github.com/testcontainers/testcontainers-go` | m11 | 1 | `deps_violation=$MOD/cmd/agentmesh-deploy links github.com/testcontainers/testcontainers-go [rule sdk]` |
| `cmd/agentmesh-deploy/probe_m4.go` | `$MOD/internal/trusttest` | m4 | 1 | `deps_violation=$MOD/cmd/agentmesh-deploy imports $MOD/internal/trusttest` |
| `cmd/agentmesh-deploy/probe_m4.go` | `$MOD/internal/bus/local` | m4 | 1 | `deps_violation=$MOD/cmd/agentmesh-deploy imports $MOD/internal/bus/local` |

- [ ] **Step 2: Add the mutations** to `scripts/check-gates-selftest.sh`: the two m4 rows as `deps_probe` lines in block 12 (`block_deps_rule_fires`); the four m11 rows in block 43 (`block_m11_deps_rule_fires`) after its existing probes, and the block's comment gains the deploy tool and the `sdk` clause.

- [ ] **Step 3: The windows-test path rule**

- `scripts/testdata/pre-push/rows.txt` first: `deploy-package | internal/deploy/x.go | windows-test`, `deploy-command | cmd/agentmesh-deploy/main.go | windows-test`.
- Run: `make pre-push-selftest`. Expected: the two rows fail.
- `scripts/pre-push.sh`: add `| internal/deploy/* | cmd/agentmesh-deploy/*` to the Windows `case` of `select_checks`; in the header's windows-test rule add `internal/deploy/**, cmd/agentmesh-deploy/** (the deploy tool's tests run in the guest against the fake docker: ADR 0030 Proposals 6 and 9; Eric 2026-12-04, decision 17 of the ADR 0030 addendum)`.
- Run: `make pre-push-selftest`. Expected: `failed: 0`.

- [ ] **Step 4: Verify and commit**

Run: `for s in m4 m5 m6 m7 m8 m10 m11; do bash scripts/$s-exit-checks.sh --deps-only || echo "FAILED $s"; done; go test ./tools/pkgsets/ && make platform-check && make anchors-check && make release-lint`
Expected: `deps_ok=1` seven times, no `FAILED` line; `ok`; `platform_ok=1`; `anchors OK`; shellcheck clean.

```bash
git add tools/pkgsets scripts/m11-exit-checks.sh scripts/m4-exit-checks.sh scripts/check-gates-selftest.sh scripts/pre-push.sh scripts/testdata/pre-push/rows.txt
git commit -m "test(gates): agentmesh-deploy under the m11 full clause, the m4 rule and a no-SDK clause; its paths select windows-test (ADR 0030 Proposals 5 and 6, #84)"
```

The mutations are proved on a commit by the selftest run of Task 15.

### Task 14: The image's `/trust` and the end-to-end test against real Docker

**Files:**
- Modify: `Dockerfile` (the `mkdir` at line 11, a `COPY --chown` after line 16), `Makefile` (`.PHONY`, `deploy-e2e`, `verify`)
- Create: `internal/deploy/e2e_real_test.go` (`//go:build deploye2e && !windows`)

**Interfaces:**
- Consumes: the whole tool; `agentmesh-server:local` (`make docker-image`); the `agentmesh` client built from the module root; `client.Options{HumanSignIn, HumanOpenBrowser}` as `internal/client/human_test.go` uses them.
- Produces: `make deploy-e2e`; the image directory `/trust`, owned by `65532:65532`.

- [ ] **Step 1: Write the test** `TestDeployEndToEnd`

One deployment, name `e2e<pid>`, its own `AGENTMESH_CONFIG_DIR` and `AGENTMESH_DATA_DIR` (temporary), two free ports (server, Dex) found by listening on `127.0.0.1:0`. The tool runs in process (`Main`); `docker` is the real one. `t.Cleanup` runs `docker compose -p agentmesh-deploy-e2e<pid> down -v --remove-orphans` whatever happened. The client binary is built once (`go build -trimpath -o <tmp>/agentmesh` in the module root). Phases, each a subtest that stops the test on failure:

| Phase | Steps | Asserts |
|---|---|---|
| `up` | `up -name N -port P -dex-port Q -image agentmesh-server:local -human person@example.com` | exit 0; `GET http://127.0.0.1:P/v1/discover` is 200; `config.json`'s `default` profile has the URL, the root's thumbprint, installation `deploy-N` and the `oidc` block; `docker inspect` of the server container shows user `nonroot` |
| `agent` | `agentmesh register -identity e2e-agent`, `agentmesh status` | both exit 0 (the pinned root and the installation name are accepted over the real chain) |
| `human` | `client.Open` with `HumanSignIn` and a `HumanOpenBrowser` that walks Dex's form with `net/http` and a cookie jar: GET the authorization URL, follow to the login form, POST `login` and `password` (from `dex-password`) to the form's action, follow redirects to `http://127.0.0.1:8765/callback` | the Bus opens and its status names `person@example.com` |
| `second-up` | the same `up` | exit 0, "nothing changed"; the server container's id and start time are unchanged |
| `commands` | `status`; `logs -n 50`; `admin admins list` | exit 0; `answering yes`; the log has `agentmesh server listening on`; exit 0 |
| `down-up` | `down`; plain `up -name N` | after `down` the probe is refused and `docker volume ls` still lists `_trust` and `_pgdata`; after `up` `agentmesh status` exits 0 for `e2e-agent` without a new `register` (the database and the trust material were kept) |
| `purge` | `down -name N -purge` with standard input `no`, then `yes` | exit 1 and the volumes remain; exit 0, `docker volume ls --filter label=com.docker.compose.project=...` prints nothing and the state directory is gone |
| `new-root` | `up` with the first phase's flags; then the steps notice A prints: set `root_thumbprint` in `config.json` to the new thumbprint, `agentmesh register -identity e2e-agent -accept-new-root`, `agentmesh status` | `up` exits 0 with notice A on standard error and `config.json` byte-identical before the manual edit; after the steps both client commands exit 0 |

If the `new-root` steps do not work as notice A states them, stop and report: the notice's text is then wrong, and its wording is Eric's decision 14 (the ADR addendum), not something to adjust silently.

- [ ] **Step 2: Run it and see it fail**

Run: `make docker-image && go test -tags deploye2e -count=1 -run '^TestDeployEndToEnd$' -v ./internal/deploy/`
Expected: FAIL in phase `up`: the server's `ca csr` cannot create `/trust/intermediate.key` (the image has no `/trust`; a new volume there belongs to root).

- [ ] **Step 3: The image**

`Dockerfile`: `mkdir -p /out/data /out/trust` in the build stage and `COPY --from=build --chown=65532:65532 /out/trust /trust` beside the `/data` line (no `VOLUME` for it), with a comment: the deploy tool mounts its `trust` volume here, and a new named volume takes the directory's owner (ADR 0030 Decision 7).

- [ ] **Step 4: The make target**

```make
deploy-e2e: ## agentmesh-deploy against real Docker: builds agentmesh-server:local, then TestDeployEndToEnd (part of verify; needs Docker and the pinned Postgres and Dex images)
	$(MAKE) docker-image
	go vet -tags deploye2e ./internal/deploy/
	go test -tags deploye2e -count=1 -timeout 20m -run '^TestDeployEndToEnd$$' -v ./internal/deploy/
```

Add it to `.PHONY`, and to `verify` after `$(MAKE) check-gates`; name it in the `##` text of `verify`. The test runs on the host on every system: it needs the `docker` CLI and links no server code.

- [ ] **Step 5: Run**

Run: `make deploy-e2e && make docker-smoke`
Expected: `--- PASS: TestDeployEndToEnd` with its eight phases; `docker-smoke: ok`. Afterwards `docker ps -a --filter name=agentmesh-deploy-e2e` and `docker volume ls --filter name=agentmesh-deploy-e2e` print nothing.

Run: `make test`
Expected: every package `ok`; the tagged test did not run (`go test -list . ./internal/deploy/ | rg -c TestDeployEndToEnd` prints nothing, exit 1).

- [ ] **Step 6: Commit**

```bash
git add Dockerfile Makefile internal/deploy/e2e_real_test.go
git commit -m "test(deploy): end-to-end test of agentmesh-deploy against real Docker in verify; the image owns /trust (ADR 0030 Proposals 1 and 6, #84)"
```

Not proved by any automated test, and said so in the task report: the tool against Docker Desktop on Windows and against Rancher Desktop (the Windows job runs the fake only); a person's sign-in through a real browser; `deploy-e2e` on the hosted runner of the dispatch-only `ci.yml` job `verify` (linux/amd64: the two pinned images must pull there).

### Task 15: CLAUDE.md, the ADR's status and the done gate

**Files:**
- Modify: `CLAUDE.md`, `docs/adr/0030-network-only-server-and-separate-engines.md` (the Status paragraph; the addendum's "How plan 2 builds decision 13" where the build departed from it), `scripts/docker-smoke.sh` and `.github/workflows/ci.yml` only if a comment there still says the root tool is temporary

- [ ] **Step 1: Correct every sentence of `CLAUDE.md` this plan made false, and add the tool**

Find them: `rg -n 'agentmesh ca|ca init|root CA tool|three binaries|m11|m4 import rule|docker-smoke|four harness|build-server|hooks-check' CLAUDE.md`. At least:

- the opening line (a third binary, `agentmesh-deploy`, ADR 0030 Decision 7);
- Build: `make build-deploy` (`cmd/agentmesh-deploy`, commands in `internal/deploy`);
- Done gate: `build-deploy`, `anchors-check` (Task 1 may already have it), `deploy-e2e` (builds the image; needs Docker and the pinned images), the m11 rule (the full clause now covers `agentmesh-mcponly` and `agentmesh-deploy`, the `sdk` clause), the m4 rule (four binaries);
- "Root CA tool": `agentmesh-deploy ca init|sign|revoke`; the client has no `ca`;
- a new Commands entry for the tool: the commands and flags of Tasks 10 to 12, the variables `AGENTMESH_DOCKER` and `AGENTMESH_DEPLOY_POSTGRES`, the exit codes, the state directory and lock, that `up` is sticky, and the fake docker (`TestMain` of `internal/deploy`);
- `make docker-smoke` (the root tool is `agentmesh-deploy`, built on the host) and the image sentence (`/trust`);
- the `scripts/m11-exit-checks.sh` entry (three clauses; plan 3 moves `.` to the full clause);
- the pre-push sentence if it lists paths;
- a Design line for `internal/deploy`: no bind mounts, the docker calls it makes, `deployment.json` holds secrets, it never imports `internal/cli`.

Do not restate global rules.

- [ ] **Step 2: The ADR's status**

In the Status paragraph of ADR 0030: plan 2 (`docs/superpowers/plans/2026-12-04-adr-0030-plan-2-deploy-tool.md`: `agentmesh-deploy`, the root CA tool's move, the `sdk` clause) is built, with the date; plans 3 and 4 are not. Its "plan rulings" are the builder's choices for "Left to the builder" and are recorded in the plan.

- [ ] **Step 3: The done gate**

Run: `make verify`
Expected: last line `verify: OK` (the Postgres suites and `deploy-e2e` must have run; a skip is not a pass). On a Mac the output must hold `verify-linux: tree OK` twice (the tests, then the gate steps) and `platform_ok=1`.

- [ ] **Step 4: Commit**

```bash
git add CLAUDE.md docs/adr/0030-network-only-server-and-separate-engines.md
git commit -m "docs: CLAUDE.md and ADR 0030 status for agentmesh-deploy (#84)"
```

- [ ] **Step 5: Record the checks the push selects**

Run in the background: `make pre-push-checks`
Expected: `windows-test`, `verify-linux` and `gates-selftest` are all selected and pass. `gates-selftest` must print `selftest: ok deps-rule-fires` and `selftest: ok m11-deps-rule-fires` (Task 13's probes) and `selftest: ok platform-selection-fires` (Tasks 3 and 4). `windows-test` needs the test VM and the Keychain items; if it cannot run here, say so and leave it to Eric, never skip it silently. It is the first real run of the guest job after Task 5 unless that task ran one: its summary must name no server-only package. Report unpushed commits; pushing is Eric's.

## Left for the later plans

- Issue #98 (the `_windows.go` and `_darwin.go` code of the server packages) waits for plan 3's move of the selftest and the CATS target to Linux (plan ruling 22).
- Plan 3 inherits the test classification of the ADR addendum: the tests it moves to an in-process handler are server tests (`*_linux_test.go`, or packages that leave the native set by themselves when local mode goes); `nativeDespite` loses `internal/server`; `SERVER_ONLY_DIRS` grows with the set (`platform-check` says by how much); Proposal 9's Postgres for the Windows VM is not built unless Eric chooses option B.
- Plan 3: `.` moves to the m11 full clause; the built-in `default` profile becomes `http://localhost:8420`; `agentmesh install` stops writing a profile and `agentmesh config` names `agentmesh-deploy up`; the black-box tests get their server from `agentmesh-deploy up -name ... -image agentmesh-server:local`; `scripts/docker-smoke.sh` moves from SQLite to the deploy tool's Postgres; the Dockerfile's `/data` goes with SQLite (`/trust` stays).
- Plan 4: `agentmesh-deploy` in `release/build-archive.sh`, `BIN_NAMES`, the installers and `publish-image.yml` (the constant of plan ruling 16 and `IMAGE_REPOSITORY` must agree); `make windows-test` with a Postgres for the VM; `docs/` (a local deployment guide, `docs/install.md`).
