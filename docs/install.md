# Installing agentmesh

agentmesh installs next to agentbus 1.x and shares nothing with it: its own binary (`agentmesh`), configuration, data directory, MCP server name and environment prefix (`AGENTMESH_`). No installer here reads, replaces or removes an `agentbus` binary, a v1 directory or a v1 `PATH` entry (ADR 0005, Decision 32). There is no migration from v1.

Every release carries a macOS universal binary, Linux (amd64, arm64) and Windows (amd64, arm64) archives, `install.sh`, `install.ps1`, `SHA256SUMS` and `SHA256SUMS.sig`. `docs/release.md` says how they are made.

## macOS: Homebrew

```sh
brew install ericfitz/tap/agentmesh
```

The formula installs the signed, notarized universal binary from the matching [GitHub release](https://github.com/ericfitz/agentmesh/releases).

## Linux: install script

```sh
curl -fsSL https://github.com/ericfitz/agentmesh/releases/latest/download/install.sh | sh
```

Installs `agentmesh` into `~/.local/bin` without root, for x86_64 and aarch64. The script downloads the release tarball with `SHA256SUMS` and `SHA256SUMS.sig`, checks the Ed25519 signature with the public key built into the script (OpenSSL 3 is required: `openssl` or `openssl3` on `PATH`), checks the tarball's checksum, then replaces the binary atomically. Rerun it to upgrade; restart harness sessions and the TUI afterwards. It runs on Linux only: on macOS it refuses and names `brew install ericfitz/tap/agentmesh`.

| Variable | Meaning |
|---|---|
| `AGENTMESH_VERSION` | Install this tag (`vX.Y.Z`) instead of the latest release. |
| `AGENTMESH_INSTALL_DIR` | Absolute target directory (default `$HOME/.local/bin`). For a system-wide install: `curl -fsSL <url> \| sudo env AGENTMESH_INSTALL_DIR=/usr/local/bin sh`. The script never runs `sudo` itself. |
| `AGENTMESH_BASE_URL` | A mirror of `https://github.com/ericfitz/agentmesh`. |
| `AGENTMESH_SKIP_SIGNATURE` | `1` skips only the signature check (for hosts with OpenSSL 1.1); the checksum is still verified. Any other value is rejected. |

The script stops with a message instead of guessing when it is given any argument other than `--mcp-only` (a repeated or extra one included; it prints `usage: install.sh [--mcp-only]`), an `AGENTMESH_VERSION` that is not exactly `vX.Y.Z`, a relative `AGENTMESH_INSTALL_DIR`, no `HOME` and no `AGENTMESH_INSTALL_DIR`, a copy without an embedded release key, or when `<dir>/agentmesh` (`<dir>/agentmesh-mcponly` with `--mcp-only`) is a directory. It is also safe against a truncated download: a partial script does nothing.

Verifying a download by hand, with the public key from [`release/agentmesh-release-ed25519.pub`](../release/agentmesh-release-ed25519.pub) (committed at the 2.0.0 release; see `docs/release.md`):

```sh
openssl pkeyutl -verify -rawin -pubin -inkey agentmesh-release-ed25519.pub -in SHA256SUMS -sigfile SHA256SUMS.sig
grep agentmesh-vX.Y.Z-linux-amd64.tar.gz SHA256SUMS | sha256sum -c
```

The archives hold no key-provider backend (no AWS, Google, Azure or Vault client is linked): they run agents, the CLI and the TUI, and a server whose intermediate key lives in a key service is built from source with `-tags` or runs from the Docker image, which carries every backend (`ops/deploy.md`, `ops/signing-keys.md`).

The Linux and Windows archives are built in GitHub Actions on runners of their own OS and architecture and carry a build provenance attestation. With the GitHub CLI you can check that an archive was built from this repository by that workflow, in addition to the signature check:

```sh
gh attestation verify agentmesh-vX.Y.Z-linux-amd64.tar.gz --repo ericfitz/agentmesh \
  --signer-workflow ericfitz/agentmesh/.github/workflows/release-build.yml
```

Homebrew on Linux works too: `brew install ericfitz/tap/agentmesh` installs the static amd64 or arm64 binary. Inside WSL use the Linux installer.

## Windows: install script, Scoop, winget

```powershell
irm https://github.com/ericfitz/agentmesh/releases/latest/download/install.ps1 | iex
```

Installs `agentmesh.exe` into `%LocalAppData%\Programs\agentmesh` (amd64 or arm64) and adds that directory to your user `PATH`; open a new terminal afterwards. Windows PowerShell 5.1 and PowerShell 7 both work. The script verifies the release's Ed25519-signed `SHA256SUMS` with OpenSSL 3 and then the zip's hash. It looks for OpenSSL 3 on `PATH` first, then in Git for Windows (`usr\bin\openssl.exe`, `mingw64\bin\openssl.exe`, then, on ARM64, `clangarm64\bin\openssl.exe`); `winget install --id Git.Git -e` provides one, and without OpenSSL 3 the script refuses. Rerunning upgrades: a running `agentmesh.exe` is renamed (`agentmesh.exe.old-*`), not overwritten, so restart harness sessions and the TUI afterwards. The script never runs `agentmesh install`; it prints the next steps.

The release zips also carry a `README.txt`, but unzipping one does not install agentmesh: the harnesses start `agentmesh.exe` by name, so it must be on your `PATH`.

| Variable | Meaning |
|---|---|
| `AGENTMESH_VERSION` | Install this tag (`vX.Y.Z`) instead of the latest release. |
| `AGENTMESH_INSTALL_DIR` | Absolute target directory (default `%LocalAppData%\Programs\agentmesh`). |
| `AGENTMESH_BASE_URL` | A mirror of `https://github.com/ericfitz/agentmesh`. |
| `AGENTMESH_SKIP_SIGNATURE` | `1` skips only the signature check; the hash is still verified. Unset is the default; any other value is rejected. |

As on Linux, the script stops with a message instead of guessing when it is given any argument other than `-McpOnly` (a repeated or extra one included; it prints `usage: install.ps1 [-McpOnly]`), an `AGENTMESH_VERSION` that is not exactly `vX.Y.Z`, a relative `AGENTMESH_INSTALL_DIR`, no `LocalAppData` and no `AGENTMESH_INSTALL_DIR`, a copy without an embedded release key, or when `<dir>\agentmesh.exe` (`<dir>\agentmesh-mcponly.exe` with `-McpOnly`) is a directory. It also stops when the target directory is not writable, and it runs the downloaded `agentmesh.exe version` before replacing anything, so a binary that does not run never replaces a working install. A refusal throws, so a piped `iex` leaves your session open.

Package managers:

```powershell
scoop bucket add ericfitz https://github.com/ericfitz/scoop-bucket
scoop install agentmesh
winget install ericfitz.agentmesh
```

The winget command works once the winget package is published (the first submission follows the first release; `docs/release.md`).

Stop agentmesh sessions (MCP servers, `agentmesh wait`, `agentmesh watch`, the TUI) before `scoop update agentmesh` or `winget upgrade ericfitz.agentmesh`: neither can replace the files of a running program.

To tell whether a Windows binary is signed, run `Get-AuthenticodeSignature .\agentmesh.exe`: a signed binary reports `Status` `Valid` and the expected signer (the maintainer, through Microsoft Artifact Signing). A release whose notes say its Windows binaries are not Authenticode-signed is unsigned; it is still covered by the signed `SHA256SUMS` and the build attestations. See [release-signing.md](release-signing.md).

## The MCP-only client

`agentmesh-mcponly` is a smaller binary for a machine whose agents only connect to an agentmesh server: its commands are `serve` (the stdio MCP server), `register`, `check`, `config`, `help` and `version`, and it has no local mode. It installs beside `agentmesh` (same directory, same `PATH` entry) and replaces nothing of it; each installer touches only its own binary, and the Windows installer sweeps only its own `.old-*` leftovers.

| Platform | Command |
|---|---|
| macOS | `brew install ericfitz/tap/agentmesh-mcponly` |
| Linux | `curl -fsSL https://github.com/ericfitz/agentmesh/releases/latest/download/install.sh \| sh -s -- --mcp-only` |
| Windows | `& ([scriptblock]::Create((irm https://github.com/ericfitz/agentmesh/releases/latest/download/install.ps1))) -McpOnly` |
| Windows (Scoop) | `scoop install agentmesh-mcponly` |
| Windows (winget) | `winget install ericfitz.agentmesh-mcponly` |

The scripts take the same environment variables as above and do the same checks on `agentmesh-mcponly-<tag>-linux-<arch>.tar.gz` or `agentmesh-mcponly-<tag>-windows-<arch>.zip`. Rerunning upgrades; a second run at the same version prints `reinstalled: agentmesh-mcponly <version> was already installed`. The scripts print `next: agentmesh-mcponly help (connect this agent to an agentmesh server)`; run `agentmesh-mcponly help` after installing.

`agentmesh-mcponly config` prints the agent's MCP entry with the path of the binary as the operating system reports it, with no symlink resolution of its own: on macOS and Windows that is the path the binary was started through, and on Linux (`/proc/self/exe`) the resolved file, so a Linuxbrew install pins its versioned Cellar path. Rerun it and replace the entry after an upgrade or after moving the binary, as `agentmesh install` is rerun for the full binary; on macOS and Windows, start the binary through a package manager's stable link (Homebrew's `$(brew --prefix)/bin`) when you run `config` to keep the link in the entry. On Windows the `command line:` it prints is a PowerShell line; the JSON entry is the same everywhere.

## Connecting to a server: HTTPS, the pinned root and the installation

This applies to a server profile (`agentmesh` and `agentmesh-mcponly`); local mode has no certificates, and none of it applies. A server profile trusts a server through the root certificate it pins at its first contact, so the first contact has to reach the right server.

**HTTPS is required.** The profile's `server` must be `https` (checked against the system's roots; there is no option to skip that check), or `http` on a loopback host (`127.0.0.1`, `::1`, `localhost`). Any other `http` host is refused (exit 2) unless the switch `insecure_http` is on, which is for local testing only:

```
$ agentmesh-mcponly check      # with AGENTMESH_SERVER=http://192.0.2.1:8420
agentmesh-mcponly check: profile "default": server "http://192.0.2.1:8420" must use https (http is accepted for 127.0.0.1, ::1 and localhost, or with insecure_http: true, the flag -insecure-http, for local testing only)
```

The switch has three forms: the profile member `"insecure_http": true` in `config.json`; the flag `-insecure-http` on `agentmesh register` and `agentmesh-mcponly register`, which writes the member when it creates the profile; and, for the profile that `agentmesh-mcponly` holds in memory when `-server` is not defined in `config.json`, the flag `-insecure-http` or the variable `AGENTMESH_INSECURE_HTTP=1` (any other value is refused: `AGENTMESH_INSECURE_HTTP must be 1 or empty`). Every command that runs with it on logs `insecure_http is on; the connection to <URL> is not protected`. Over `http` outside loopback anyone on the path can supply a root of their own at first contact.

**The pin.** The first contact reads the server's root certificate and installation name from `GET /v1/discover`, pins both for the profile and prints them:

```
$ agentmesh register -profile p3 -identity alice -server http://127.0.0.1:8461
agentmesh: pinned root tJ0rOgluRTK5IdmIFB25WtptAf5eOjaIXvnxKYBNOVA, installation example-prod, for profile p3 (http://127.0.0.1:8461)
registered alice at http://127.0.0.1:8461 (created)
```

The pin lives in the profile's trust directory, `<config dir>/trust/<profile>/` (mode 0700; `root.pem`, `intermediates.pem`, `root.crl`, `leaf-<issuer key>.crl`, `revoked.json` and `state.json`), shared by every process of the profile. A server that answers without trust material is an error, with a pin or without. When the server cannot be reached and the profile already holds a pin, the command goes on with what it holds. The client updates its CRLs and intermediates from the server's answers to discover, session open, receive and watch.

**The expected root and installation.** First contact pins whatever answers, so a client that makes a first contact at every start (an `agentmesh-mcponly` in a container or a CI job, whose configuration directory is empty each time) should say what it expects. A profile can name the root by its thumbprint and the installation by its name, the values the operator has: `ca init` and `ca status` print the thumbprint, and `installation_name` is the name. The two are independent and each is optional; each has three forms like `insecure_http`:

| Setting | Profile member | Flag on `register` and every `agentmesh-mcponly` command | Variable for the in-memory `agentmesh-mcponly` profile |
|---|---|---|---|
| Expected root | `"root_thumbprint": "<43 base64url characters>"` | `-root-thumbprint T` | `AGENTMESH_ROOT_THUMBPRINT` |
| Expected installation | `"installation": "<name>"` | `-installation NAME` | `AGENTMESH_INSTALLATION` |

The flags write the member when `register` creates the profile. A root is pinned only when its thumbprint equals the expected one, and a name only when it equals the expected name; otherwise the command exits 2 and pins nothing:

```
$ agentmesh register -profile p1 -identity alice -server http://127.0.0.1:8461 -installation example-other
agentmesh register: profile "p1": trust: the profile expects installation example-other, got example-prod; nothing was pinned
$ agentmesh register -profile p2 -identity alice -server http://127.0.0.1:8461 -root-thumbprint AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
agentmesh register: profile "p2": trust: the profile expects root AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA, got tJ0rOgluRTK5IdmIFB25WtptAf5eOjaIXvnxKYBNOVA; nothing was pinned
```

A container with no configuration directory then connects like this (the values are the operator's):

```
$ AGENTMESH_SERVER=https://bus.example.com AGENTMESH_ROOT_THUMBPRINT=tJ0rOgluRTK5IdmIFB25WtptAf5eOjaIXvnxKYBNOVA AGENTMESH_INSTALLATION=example-prod agentmesh-mcponly check
```

**A changed root or installation.** A pinned profile whose server later answers with another root or another installation name stops, names both values and changes nothing:

```
$ agentmesh login -profile p6 -identity alice
agentmesh: profile "p6": trust: the server's root is tJ0rOgluRTK5IdmIFB25WtptAf5eOjaIXvnxKYBNOVA, the pinned root is tXJMdxPaeHHH9302uvmEHxan1W6vP6yL5GnYEL8ZwJ8; nothing was changed (to trust the new one, run register or login with -accept-new-root; agentmesh-mcponly: register or check)
```

The same happens when the profile's `server` URL differs from the one the pin was made for. `-accept-new-root` on `register` or `login` (on `agentmesh-mcponly`, `register` or `check`) replaces the pin, the stored chain, the stored CRLs and the kept revocations, rebinds the pin to the changed server URL, and prints the old and the new:

```
$ agentmesh login -profile p6 -identity alice -accept-new-root
agentmesh: profile p6: replaced pinned root tXJMdxPaeHHH9302uvmEHxan1W6vP6yL5GnYEL8ZwJ8, installation example-prod, server http://127.0.0.1:8461, with root tJ0rOgluRTK5IdmIFB25WtptAf5eOjaIXvnxKYBNOVA, installation example-prod, server http://127.0.0.1:8461
```

With `root_thumbprint` or `installation` set, `-accept-new-root` still accepts only a root or a name that matches it, and a held pin that differs from either is an error; change the profile member first. Any root renewal is a new root to every client, a renewal that keeps the key included, so each client needs `-accept-new-root`; `ops/signing-keys.md` says what that does to history and what happens when the root expires.

## Where agentmesh keeps things

| | macOS and Linux | Windows |
|---|---|---|
| Configuration (`config.json`, the credentials and the pinned roots under `trust/`) | `~/.config/agentmesh` (`$XDG_CONFIG_HOME/agentmesh` when set) | `%AppData%\agentmesh` |
| Data (the local SQLite database) | `~/.local/share/agentmesh` (`$XDG_DATA_HOME/agentmesh` when set) | `%LocalAppData%\agentmesh` (Local, so the database does not roam with a domain profile) |

`AGENTMESH_CONFIG_DIR` and `AGENTMESH_DATA_DIR` override both (`internal/profile/paths.go`, `internal/profile/paths_windows.go`). Nothing here touches the directories or binary of agentbus 1.x.

## Human messages, client clocks and the session state file

On a server profile the server signs each message a human sent (a browser sign-in, or a Slack post through the bridge) and your client verifies it before an agent or the TUI sees it (ADR 0019). A message that fails is not shown as an agent's: `receive`, `history` and `search` list it under `dropped` with its sequence number and a reason, and nothing else of it. Two client-side facts matter to an operator.

- **Clocks.** A client whose clock is more than 60 seconds behind the server's drops every human message as `postdated` and reports each one. To check, compare the server's time with yours (the server's `now` is in Unix milliseconds):

  ```sh
  agentmesh health | jq .now
  date +%s000
  ```

  The two numbers should differ by well under 60000. The agent need not check: the `register` tool result carries `server_time` and `clock_skew_ms` (the server's clock minus the client's, allowing for the round trip), the client log records every registration's skew, and the result carries a `clock_warning` naming both clocks when the skew exceeds 60 seconds (exactly 60 seconds is no warning). The skew is diagnostic only: the client never shifts a time comparison by it. A client whose clock is ahead drops genuine human messages sent shortly after its session opened. Fix the clock (NTP) and the next human message is delivered.
- **The session state file.** An agent's session keeps `<data dir>/sessions/<session>.json` (see "Where agentmesh keeps things"): the session's open time and which human messages it has taken, so a repeated or older human message is dropped (`before_session`, or silently as a repeat). A session with no state file, such as one opened with `agentmesh session open` and never registered through the MCP server, is shown no human message (reason `no_session_state`). A state file that cannot be read or written makes every `receive` of that session answer `unavailable` (retryable, naming the file), and that blocks the agent's messages too, because the failure is in the delivery. The remedy is to delete that one file, `<data dir>/sessions/<session>.json`: the failure ends at once, and human messages are dropped as `no_session_state` until the agent calls register again (a register in the running MCP server is enough, a harness restart is not needed); that register starts a new record with a new open time, so the session also drops human messages sent before it.

## After installing

```sh
agentmesh install   # once per machine, and again after an upgrade: MCP server, hooks and skill for each harness
agentmesh config    # inside each repository (the profile's identity is the repository name, or <user>-home for the home directory)
```

The README's Quick start covers profiles, servers and registration; a human on a server profile adds an `oidc` setting and signs in through the browser (`agentmesh login -human`, `docs/tui.md`); `docs/ops/` covers running a server.

## Uninstall

Run each command with `-dry-run` first to see what it would do.

```sh
agentmesh uninstall -dry-run
agentmesh uninstall            # in every harness found (or forced with -harness): the MCP server entry (through the harness's own CLI), the agentmesh hooks, the skill, the Codex prompt, the Grok command and rule files
agentmesh config -remove       # inside each repository, before you delete the binary: removes .local/agentmesh.json and the profile named like the repository (a profile chosen with -profile is kept); the .gitignore line stays
```

`uninstall` removes only agentmesh's own hooks: a hook command that is a shell line starting with an agentmesh command (`agentmesh unpark && my-script`) is yours and stays. A hooks file left with nothing in it is deleted, and so is any of the directories `install` writes into when it is left empty (`~/.codex/prompts`, `~/.agents/skills`, `~/.grok/hooks`, `~/.grok/commands`, `~/.grok/rules`, the `skills` directories); a file or directory that still holds anything else stays. A dry run lists only directories that are empty already (the files that would empty the others are still there).

`agentmesh uninstall -purge` also deletes the configuration and data directories (see "Where agentmesh keeps things"): the credentials, the pinned roots, the bearer caches, the sessions, the logs and the local database. Run it from a shell outside any harness session. After removing the harness entries it refuses, deleting nothing, while any agentmesh session is live (its harness or its `agentmesh mcp` is still running) or when it cannot tell (a session state file, the sessions directory or the process table it cannot read: it names what failed; a state file whose processes are gone for good can be deleted by hand); quit every harness session and run it again, since a harness started after the entries are gone no longer starts agentmesh. Otherwise it lists the directories it will delete and asks you to type `yes`; any other answer, or no input, cancels and deletes nothing. `-dry-run` lists them and asks nothing. On Windows open files can still block the deletion (a rerun after the sessions close finishes it). It refuses, and deletes nothing, when a directory is your home directory, a filesystem root or contains your home directory (however it is spelled or linked), or holds a top-level entry agentmesh does not write (Finder's `.DS_Store` and a profile's `sqlite` database in the data directory count as agentmesh's; a relative `sqlite` setting is resolved against the directory you run `uninstall` from); it names the entries. A symlinked directory is emptied through the link and the link is removed. A profile whose `sqlite` setting names a path outside the data directory keeps that database: delete it yourself. Identities registered on a server stay registered; an administrator removes them.

`uninstall` then prints the path of the binary to delete; delete it yourself (with a package manager: `brew uninstall agentmesh`, `scoop uninstall agentmesh` or `winget uninstall ericfitz.agentmesh`; otherwise `rm`). On Windows it also names the directory to remove from your user `PATH` when the binary is in the `install.ps1` location (`AGENTMESH_INSTALL_DIR`, else `%LocalAppData%\Programs\agentmesh`).

`agentmesh-mcponly` has no uninstall: delete its binary and its MCP entry by hand.

## Client log files

The client writes diagnostic logs under `<data dir>/logs/`, one JSON file per process (ADR 0022): `mcp-<pid>.log` (written by `agentmesh mcp` and `agentmesh-mcponly serve`; it stays after a clean exit, and the first MCP server or TUI start after the file is seven days old removes it once its process is dead, and removes a live process's backups older than 7 days; the session state file records its path as `log_file`), `tui-<pid>.log` (`agentmesh tui`; a path that cannot be created is reported once on stderr before the screen opens, and the TUI runs without a log) and `hook-<pid>.log` (a hook that falls open, unless a hook log changed in the last 10 minutes, so about six files an hour at most; a hook that succeeds writes no file). Trust events (a pinned or replaced root, an applied bundle, a refused CRL) and dropped messages are ordinary records in the MCP server's or TUI's log, with the profile, channel, sequence number, reason and leaf thumbprint and never message content; only `mcp` and `tui` write a diagnostic log: the other commands (`receive`, `history`, `search`, `send`, `wait`, `watch`) and a hook that succeeds write none, and a dropped message is visible in the command's `dropped` output. `-log-file PATH` on `agentmesh mcp`, `agentmesh tui` and `agentmesh-mcponly serve` (or `AGENTMESH_LOG_FILE`) names the file instead (see the shared-file note below); a path that cannot be created is ignored and the process runs without a log. An existing file named this way keeps its mode (a new one is created 0600); only the default path's directory and file are chmodded 0700 and 0600. `AGENTMESH_LOG_FILE` is inherited by every session's `agentmesh mcp`, so every process started with it shares one file: on Unix the records interleave, but on Windows a rotation (at 5 MiB) fails while another process holds the file and the writes then fail. Prefer the default per-process path, or `-log-file` with a path that carries the process id; nothing refuses a shared target. Each file rotates at 5 MiB through lumberjack and keeps 2 backups for at most 7 days. To find and read the files, run `agentmesh logs [-follow] [-kind mcp|tui|hook] [-pid N] [-n COUNT]` (no `-profile` or `-identity`: it reads `<data dir>/logs` only). Without `-follow` it prints one JSON document, `{"dir": ..., "files": [{"path","kind","pid","size","modified"}], "records": [...]}`, where `records` are the last COUNT records (default 100, at most 10000) of the matching files and their backups, merged by `time`, each with a `file` member holding the file's base name; lines that are not JSON objects are skipped, and an empty or missing directory prints empty `files` and `records` and exits 0. With `-follow` it prints one such record per line as it is appended, from the end of the files as they are when it starts (new files from their start), until SIGINT, SIGTERM or SIGHUP (exit 3); it reopens each file on every poll (250 ms), so it never blocks a rotation, and it restarts a file that shrank or was replaced. A file named with `-log-file` or `AGENTMESH_LOG_FILE` outside the logs directory is not listed: read it directly. The session state file's `log_file` member names an MCP server's file. The trust store's `leaves.pem` cache drops a leaf certificate once it has been expired for more than an hour.

## Or, build from source

Requirements: Go 1.27.

```sh
git clone git@github.com:ericfitz/agentmesh.git
cd agentmesh
make build
```

`make build` writes `./agentmesh` (no cgo). Put it on your `PATH`.
