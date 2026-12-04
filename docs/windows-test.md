# Windows tests in the local VM (`make windows-test`)

`make windows-test [COMMIT=rev]` runs the Windows checks of a commit (default
`HEAD`) in a dedicated Windows 11 arm64 test VM under VMware Fusion, unattended:
no Fusion window, no copying, no shutdown by hand. Decisions and rationale:
`docs/superpowers/specs/2026-11-15-local-ci-design.md`, section 3.

It is not part of `make verify` (its selftest is). `make pre-push-checks` runs it when the commits to push touch the Windows path set (the header of `scripts/pre-push.sh` lists it; a `_windows` file or a windows build line directly in a server-only directory (`SERVER_ONLY_DIRS`) selects nothing; it includes `internal/{procs,credential,sessionstate,fileacl,filelock,atomicfile,diaglog,trust,profile,repoconfig}/**`, `internal/auth/keys/**`, `internal/pki/rootca/**` and `scripts/lib/devstate.sh`: `credential`, `sessionstate`, `trust`, `profile`, `repoconfig`, `auth/keys` and `pki/rootca` depend on the Windows retry in `internal/atomicfile`; `procs`, `fileacl`, `filelock` and `diaglog` do not (`diaglog` rotates files by rename through lumberjack, which Windows can refuse), and `scripts/lib/devstate.sh` is a shell library, not a package; ADR 0020), and `release/release.sh`'s preflight runs it. The pre-push hook starts no VM: it checks that the pushed commit has a recorded pass and, when it has none, prints the `make pre-push-checks TIP=<sha>` command to run first (GitHub closes the connection of a push that waits on a long hook).

## What it does

1. Resolves `COMMIT` to a full SHA, refuses the source VM, takes the lock (below),
   reads both passwords from the login Keychain.
2. `vmrun revertToSnapshot Baseline`, then `start nogui`, then polls
   `fileExistsInGuest` on the guest's PowerShell until a guest operation succeeds
   (bound: 600 s). It does not use `checkToolsState`: in the test VM that status
   stays `installed` after boot while guest operations already work (2026-11-20).
3. Packs `git archive COMMIT` into a zip, copies it and
   `scripts/windows-test/job.ps1` to `C:\amt` in the guest.
4. Runs `job.ps1` as the unelevated guest user `test`. Its 9 steps all run even
   after a failure: `go vet` and the unit tests of the native packages (the
   output of `go run ./tools/pkgsets native` in the guest) on arm64 and then
   with `GOARCH=amd64` (x64 under Prism). It builds, vets and tests no server
   code: the server runs on Linux only (ADR 0030 addendum of 2026-12-04), so
   `internal/server/cmd`, `internal/store/postgres`, `internal/slackbridge` and
   the other server-only packages are outside it, and so are the key-provider
   tag vets; the parse check of every tracked `.ps1`
   under Windows PowerShell 5.1 and PowerShell 7; the `release\test-install.ps1`
   `-SelfTest`; the install harness under both hosts. The x64 claim covers `go vet`
   and `go test` only: the installer harness still sees an arm64 machine.
   `go test` runs with `-work`, so go leaves its temporary build directory in
   place: deleting it could fail on a test binary that a scanner still holds,
   and go would exit 1 with every test passed (issue #62).
5. Copies `results.txt`, `job.out` (UTF-16, converted on the host) and the step
   logs back, prints the summary, powers the VM off and removes the lock.

## One-time setup

The VM is a fresh Windows 11 arm64 install (Eric's decision of 2026-11-15; it is
not a clone of his general-use VM), dedicated to testing: everything in it is
eligible for deletion. The script refuses any `.vmx` inside
`~/Virtual Machines.localized/Windows 11 64-bit Arm.vmwarevm` (the source VM).
Default path:
`~/Virtual Machines.localized/Windows 11 Test VM.vmwarevm/Windows 11 Test VM.vmx`
(`AGENTMESH_WINDOWS_TEST_VMX` overrides it). The guest needs Go, git, Windows
PowerShell 5.1 (built in), PowerShell 7 (`pwsh.exe` on PATH) and VMware Tools, and
a local account `test`. The VM is encrypted, so every `vmrun` call needs `-vp`.

Keychain items (the commands prompt for the value, so nothing is echoed or read
from a file; `-U` makes them update an item that already exists):

```
security add-generic-password -U -s agentmesh-windows-test -a vm-encryption -T /usr/bin/security -w
security add-generic-password -U -s agentmesh-windows-test -a guest-test -T /usr/bin/security -w
```

`vm-encryption` is the VM's encryption password; `guest-test` is the password of
the guest account `test`. Check that a non-interactive read works (exit 0, no
prompt; click "Always Allow" once if one appears):

```
security find-generic-password -s agentmesh-windows-test -a vm-encryption -w >/dev/null
```

vmrun receives the passwords on its command line (`-vp`, `-gp`), so they are
visible to other processes of this Mac while a call runs. The script never prints
or logs them.

## The snapshot

`Baseline` is the snapshot every run reverts to. Take it with the VM powered off,
after the guest holds a warm Go module cache and build cache. A run whose results
carry `GOMODCACHE-MISS` (a module `go.sum` names is not in the guest's
module cache) still passes, only slower, and its summary says
`Baseline stale: refresh it (docs/windows-test.md)`.

Refresh `Baseline`. `vmrun` is not on `PATH`; every `vmrun` call below uses these
variables (set them in the shell you work in):

```
VMRUN="/Applications/VMware Fusion.app/Contents/Library/vmrun"
VMX="$HOME/Virtual Machines.localized/Windows 11 Test VM.vmwarevm/Windows 11 Test VM.vmx"
VMPW=$(security find-generic-password -s agentmesh-windows-test -a vm-encryption -w)
```

1. Start the VM and log in as `test` (`"$VMRUN" -T fusion -vp "$VMPW" start "$VMX"`; with
   the Fusion window if you prefer).
2. In the guest, as `test`, from a current checkout: `go mod download`, then
   `go mod download <module>@<version>` for every `go.sum` line that does not end in
   `/go.mod` (a bare `go mod download` skips modules the staleness probe of `job.ps1`
   still requires, so `GOMODCACHE-MISS` stays), then warm
   the build cache: `go vet ./...`, the same with
   `-tags awskms,gcpkms,azurekms,hashivault`, and `go test -run XXX ./...`, each
   for `GOARCH` arm64 and amd64.
3. Power the VM off (`"$VMRUN" -T fusion -vp "$VMPW" stop "$VMX" soft`).
4. On the Mac:

   ```
   "$VMRUN" -T fusion -vp "$VMPW" deleteSnapshot "$VMX" Baseline
   "$VMRUN" -T fusion -vp "$VMPW" snapshot "$VMX" Baseline
   ```

`deleteSnapshot`, `snapshot` and `revertToSnapshot` can fail once with "Cannot read the virtual
machine configuration file"; the script retries a revert once, so do the same by
hand.

## Lock and state directory

State lives in `$AGENTMESH_DEV_STATE`, else
`${XDG_STATE_HOME:-$HOME/.local/state}/agentmesh-dev`:

- `logs/windows-test/<sha>/`: `summary.txt`, `vmrun.log` (redacted calls and
  answers), `src.zip`, `results.txt`, `job.out.txt`, `guest/` (one log per step).
  A run clears its commit's directory first.
- `passes/windows-test/<sha>`: empty file, recorded on exit 0. A run removes its
  commit's earlier record first, so the file always reflects the latest run.
- `windows-test.lock`: `pid start_epoch` of the running script.

Rules: a second run while the lock's PID is alive is refused (exit 2, naming the
PID). The VM running with no lock is refused too (exit 2; stop it with
`"$VMRUN" -T fusion -vp "$VMPW" stop "<vmx>" hard`, with the variables of the
snapshot section). A lock whose PID is dead, or whose PID a younger process reused
(the process started after the lock's `start_epoch`), is stale: the next run clears
the lock, powers the VM off if it is running (logged in `vmrun.log`) and proceeds.
The lock logic is shared with `verify-linux.sh` in `scripts/lib/devstate.sh`; a PID
of another user counts as live. SIGINT and SIGTERM power the VM off and
remove the lock. If that power-off fails and `vmrun list` still shows the VM (or
cannot be read), the lock stays, so the next run sees a stale lock and stops the VM;
if the VM is not listed there is nothing to repair and the lock goes. SIGKILL leaves
both the VM and the lock, which the next run repairs as above. The
lock is written under a short mutex directory `windows-test.lock.d`; a run killed
with SIGKILL inside that few-millisecond window leaves it and the next run says
which directory to remove.

## Exit codes

- 0: every step passed (the pass is recorded).
- 1: a step failed; the summary names the failed steps and tests.
- 2: usage or a precondition failed: no vmrun, no VM, missing or wrong Keychain
  item or password, source VM path, VM already running, live lock, malformed lock.
- 3: infrastructure failure: guest operations never ready, a guest copy failed, the job or a
  vmrun call timed out, the results are incomplete or malformed. No pass is
  recorded. The script powers the VM off; if that fails while the VM runs, the
  lock stays and the next run stops the VM first.

Environment: `AGENTMESH_WINDOWS_TEST_TOOLS_TIMEOUT` (600 s),
`AGENTMESH_WINDOWS_TEST_RUN_TIMEOUT` (2700 s), `AGENTMESH_WINDOWS_TEST_CALL_TIMEOUT`
(120 s), `AGENTMESH_WINDOWS_TEST_POLL_SECONDS` (5), `AGENTMESH_VMRUN`,
`AGENTMESH_SECURITY`, `AGENTMESH_WINDOWS_TEST_VMX`, `AGENTMESH_DEV_STATE`,
`AGENTMESH_DEV_MUTEX_TRIES` (50 polls, 0.1 s apart, for the lock's mutex directory;
1 to 4 digits), `AGENTMESH_STOP_GRACE` (whole seconds, default and maximum 10: after a TERM or
an interrupt, how long the cleanup waits for the running `vmrun` call before it kills it; a
non-number is exit 2; the cleanup then needs at most 10 s plus the 120 s hard stop, under the
150 s `pre-push.sh` allows).

## Tests

`make windows-test-selftest` runs the script against a fake `vmrun` and a fake
`security` (`scripts/testdata/windows-test/`). It is part of `make verify`. It needs no VM and no Keychain
item. `job.ps1` has no host test: it runs only in the guest.
