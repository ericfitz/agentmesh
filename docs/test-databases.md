# Test databases

The store suite runs every store test on two engines:

- **Postgres**, in local Docker.
- **Oracle**: one Always Free Autonomous Database (ADB) in OCI. It is a transaction-processing database with mTLS required, running version 23 or later. It lives in its own compartment.

## Local Postgres

The Postgres side is the `postgres` service of `deploy/compose.yaml` (image `postgres:18` pinned by digest). By ADR 0009 (`scripts/lib/pg-target.sh`), each checkout gets its own container, volume and loopback port:

- **Main checkout** (`.git` is a directory): compose project `agentmesh-dev`, published on `127.0.0.1:55433`.
- **Linked worktree** (`.git` is a file): compose project `agentmesh-wt-<8-hex>` and loopback port in `55434..56433` derived from the canonical worktree path.

`scripts/dev-db.sh up` is the only step that prepares it, and `make preflight` (every store run with postgres selected), `make api-test-postgres`, `scripts/cats-gate.sh` and `scripts/dev-up.sh` all run it. It refuses a Docker endpoint that is not a local unix socket, starts the service and waits for its health check, then, over the container's own socket:

- creates the database `agentmesh_test` and the login role `am_test_admin` if missing (CREATEROLE, CREATE on that database, member of `pg_signal_backend`, not a superuser; its `createrole_self_grant` is `set, inherit`), and sets its password on every run;
- makes the development database `agentmesh_dev` for the compose server (the owner login `agentmesh_owner`, the schema `agentmesh_owner`, the role `agentmesh_runtime` and the runtime login `agentmesh_app`);
- writes the `postgres` key of `.local/test-db.json` (including that checkout's port), keeping every other key.

The passwords live in `~/.keys/` (`AGENTMESH_TEST_PG_PW` for `am_test_admin`, `AGENTMESH_DEV_PG_SUPER_PW`, `AGENTMESH_DEV_PG_OWNER_PW` and `AGENTMESH_DEV_PG_APP_PW`); `dev-db.sh` generates a missing one atomically with `ln` and never replaces an existing one.

| Run | What happens |
| --- | --- |
| Second run | Reuses the running container's published port (no probe, no recreate), updates only the logins' password verifiers (same passwords, new salts), and rewrites the same `postgres` key in `.local/test-db.json`. |
| Port collision | The main checkout fails fast naming `55433` so it never drifts off `55433`. A linked worktree probes up to 32 consecutive ports in `55434..56433` (serialized across fresh container startups by `~/.keys/.agentmesh-pg-port.lock`) and writes the bound port to `.local/test-db.json`; if all 32 are busy, it fails. |
| Overlapping runs | Runs in the same checkout serialize on its per-project lock (`~/.keys/.agentmesh-dev-db.lock` for main, `~/.keys/.agentmesh-dev-db-<project>.lock` for a worktree; wait up to 120 s). Runs in different worktrees hold distinct project locks, containers, ports and `.local/test-db.json` files and run in parallel without blocking each other. |
| Failed run leftovers | Every SQL step is idempotent; a stopped/created container is restarted or recreated on a free port keeping its `pgdata` volume; temporary files are never read; a lock left by a `SIGKILL`ed run is named in the refusal and removed by hand. |

`make dev-down` stops this checkout's stack and keeps its volume; `scripts/dev-down.sh --purge` removes its containers and volume (run it before removing a worktree). `scripts/dev-down.sh --prune` removes containers and volumes left behind by deleted worktrees (matching `agentmesh-wt-*` labels against `git worktree list` and disk; never touches `agentmesh-dev` or any live worktree).

The rest of this page covers the ADB. Its names (OCI profile, region, compartment, display name and database name) are machine-local. They live in `.local/test-adb.json` and appear nowhere in the repository.

## Provisioning

```
bash scripts/provision-test-adb.sh [--oci-only]
```

Every run that reaches OCI needs Eric's `Approve:` line first. One `Approve:` line covers the first `--oci-only` run and the first run with the account phase; every other run that reaches OCI, a run after a stop or a manual step included, needs a new one. `--oci-only` is the only flag: it runs the OCI phase alone.

### Preconditions

Before any OCI call, the script checks:

- the tools `oci`, `jq`, `openssl` and `unzip` are on the PATH, at or above their minimum versions;
- `.local/test-adb.json` holds the five keys `oci_profile`, `oci_region`, `compartment_name`, `adb_display_name` and `adb_db_name`, and nothing else;
- the keys directory has mode 700;
- without `--oci-only`, `go` is on the PATH (the account phase builds `tools/adbsetup`).

### What a run does

1. Finds the compartment, or creates it under the tenancy.
2. Checks the Always Free ADB limit.
3. Writes the admin password file.
4. Creates the database.
5. Writes the binding.
6. Waits until the database is available. It waits through states such as `STOPPING` and `UPGRADING`, and starts a stopped database. It also waits through `RESTARTING`. `AVAILABLE_NEEDS_ATTENTION` or any other state the script does not know fails the run, naming the state.
7. Generates a wallet for this one database and unpacks it.
8. Writes a copy of the result to `.local/test-db.json`.
9. The account phase, unless `--oci-only` was given, and only after the OCI phase succeeded (never after a stop or a failure). It builds `tools/adbsetup` into the staging directory, writes `~/.keys/AGENTMESH_TEST_ADB_PW` once if it is missing (create-once, like the admin password file), and runs the binary through `scripts/with-keys.sh`. The binary logs in as `ADMIN` once, creates the account `am_test_admin` when it is absent (an account that exists never gets a new password), issues its grants, and runs the acceptance step as the account: a throwaway owner, runtime user and role, recorded in the copy as `acceptance_run` before their first create and dropped at the end. Its exit status selects the outcome: 0 done; 5, 6 and 7 a stop with its manual step (below); 3, 4 and any other status a failure.

It prints names only, never an id or a secret.

### Create-once (Eric's decision)

The script only ever creates. It never replaces, deletes or overwrites:

- the admin password file;
- the binding's ids;
- a database.

The script still never rewrites the admin password file: the one change to it is the edit by the operator's own hand under the step of status 7 (or status 6's fallback). The one thing it may rewrite is the wallet. When the wallet's provenance does not hold, the script generates it again, together with the wallet password file. The new wallet is unpacked into staging and moved into place. The admin password file is untouched.

Any state the script cannot settle unambiguously stops the run, and the script prints the manual step for Eric. A stop before the run's first change says "nothing changed". A later stop, or any failure after the run's first change, names what the run already did (wrote the admin password file, created the compartment or the database, wrote the binding, started the database).

## Repeated, overlapping and failed runs

| Run | What happens |
| --- | --- |
| A second run | Changes nothing. It makes no create, update, start or wallet call, and the key files, the binding and the wallet stay byte-identical. |
| Overlapping runs | Only one run at a time on the machine, enforced by the lock directory `~/.keys/.agentmesh-provision.lock`. A second run fails naming the lock, with no cloud call. A run stopped by a signal, a closed output or a closed pipe releases the lock. A lock left by a process killed outright is removed by hand once no run is active. |
| A failed wallet step | The next run writes the wallet without creating another database. |
| A failed create, or a lost create reply | The admin password file is kept, since the create may have reached OCI. The binding does not exist, so the next run stops (see below). |
| The account phase, a second run | Keeps the account and its key file (byte-identical), issues the grants again and runs the acceptance step again with a new throwaway run. |
| The account phase, overlapping runs | The provisioning lock admits one run at a time. The phase merges its keys into `.local/test-db.json` under `.local/test-db.json.lock`, which it shares with `scripts/dev-db.sh`, waiting up to about 10 seconds for it. |
| The account phase, a run after a failed one | The retry record in `.local/test-db.json` names the throwaway run a killed or failed run left (`acceptance_run`) and lists only the names whose create returned without error (`acceptance_created`), updated after each one. The next run drops the listed names alone, never a name derived from the run id, before it creates a new run, and removes the record once they are dropped (or when the list is empty). A name that collided with an existing object, or whose create reply was lost, is never listed: a user created by a lost reply is left to `dbreset`'s sweep by the age in its run id. The two keys live and die together: a run that keeps one keeps the other, and both are removed only once the listed names are dropped. When a drop of the listed names is refused, the record and its list are kept, `reset_as_admin` becomes true, and the run prints the listed names and the command `dbreset --engine oracle --acceptance <run id> --as-admin`, an explicit operator step that reads the record of that run id and drops exactly the listed names as `ADMIN`, never an object found by the run id. A run killed after a create returned and before the list was updated leaves an unlisted user or role; `dbreset`'s stale-run sweep (by the time in the run id) removes users and roles alike. A record whose list is malformed or names another run's objects is refused and left as it is, with nothing dropped: the stale-run sweep clears its objects, and the operator then deletes both keys. A half record of this database (a list without its run id, or a run id without its list) is refused with nothing dropped: the operator checks the copy, lets the stale-run sweep (`make db-reset`) remove the objects, then deletes the remaining key by hand. A record for another database is set aside whatever it holds. Every other `amtest_` name is left to `dbreset`. |

## Stops and their manual steps

The script stops on each state below and prints the manual step shown. "Start over" means: remove `~/.keys/agentmesh-adb-binding.json`, `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW` and `~/.keys/AGENTMESH_TEST_ADB_PW` once the bound database is gone. Either terminate it in the console, but only once you have matched its OCID to `adb_ocid` in the binding (recorded from its create), or wait until OCI has reclaimed it.

No step advises removing the admin password file on local evidence alone. Every checkout on the machine shares that file, so a create from any of them may have used it. A creation time alone never makes a database yours: only the audited create links one to the file.

| State | Manual step |
| --- | --- |
| The bound database is gone, terminated, or cannot be read (any failure, a not-found included) | A read can fail for a while: if the database still exists in the console, run again first. If it is gone, start over. |
| The binding exists but the admin password file is missing | In the OCI console, open the database whose OCID equals `adb_ocid` in `~/.keys/agentmesh-adb-binding.json`, comparing the two yourself; if they differ, change nothing, in the console or in any file. Then reset the `ADMIN` password in the console (this also unlocks `ADMIN`). Write it to `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW` as one line, `export AGENTMESH_TEST_ADB_ADMIN_PW='<password>'`, with mode 600. Generate the password yourself, in your own terminal, never in or by an agent's session, in the generator's form: 24 letters and digits, with an upper-case letter, a lower-case letter and a digit, without "admin". Write it into the file yourself, in an editor in your own terminal, not with a shell command and not from an agent's session; check afterwards that the editor left no backup or swap file in `~/.keys/`. Never paste the password into a chat or an agent's prompt. No tool writes this file. |
| The admin password file exists without a binding. This is the state after a failed create, or a create whose reply was lost, from any checkout on the machine. | Keep the file: the script will not continue while it stands alone. If this file may have been written or edited by hand, for any reason (the steps of statuses 6 and 7, or the stop for a missing admin password file), its modification time dates that write, not the create: do not bind and do not terminate from this step; keep the file and leave every candidate untouched. Such a file has no further step here: the stop stays until Eric decides. Only for a file never written or edited by hand does the following apply. The file's modification time, which the message prints in UTC, only narrows the candidates; allow a few minutes of clock slack around it. Search every OCI profile (tenancy) that any checkout on the machine uses, in each tenancy's home region (Always Free databases exist only there), across every compartment. OCI Search, with a structured query on `autonomousdatabase` resources whose `timeCreated` is near that time, is the quick way. To search Audit, Logging Search over the `_Audit` log with subcompartments included is the quick way: from the root compartment, `search "<tenancy_ocid>/_Audit_Include_Subcompartment"` (`oci audit event list` covers one compartment, without subcompartments). The searching principal needs read access to audit events across the whole tenancy (the root compartment and every subcompartment): Logging Search returns fewer results, without an error, for a compartment it cannot read. A candidate is yours only when it is independently linked to the original create: a `CreateAutonomousDatabase` Audit event with a success (2xx) status, whose `data.resourceId` is that database's OCID, made at that time by the principal of that profile (each tenancy has its own); the display name and database name, checked on the database itself (not in the event), are the ones your configuration held then; and exactly one such database. If exactly one is so linked, record its binding by hand (below), or terminate it and, once it is `TERMINATED`, remove the file and run again. If the file was never written or edited by hand, no `CreateAutonomousDatabase` Audit event with a success (2xx) status by that profile's principal around that time means no database was created from the file, and the file may be removed, only when all of these hold: the search ran at least 1 hour after the printed modification time (Audit ingestion lag); the file is younger than the tenancy's Audit retention; the search covered every compartment, subcompartments included, of each tenancy, in its home region, with audit read access across the whole tenancy; and the database search found no candidate either. Otherwise the result is uncertain: keep the file. If you are uncertain, keep the password file and leave every database and binding untouched. |
| No binding, but one or more databases of the display name exist in the compartment in any state but `TERMINATED` (`TERMINATING` included). This includes the window after a lost create reply. | The script will not use them or create another next to them. Choose different names (`adb_display_name` and `adb_db_name`) in `.local/test-adb.json` and run again. Leave every database found untouched. |
| Status 5: the account `am_test_admin` exists and its login with `~/.keys/AGENTMESH_TEST_ADB_PW` is refused (a wrong password; the account locked; its password expired or about to expire) | In the OCI console, open the database whose OCID equals `adb_ocid` in `~/.keys/agentmesh-adb-binding.json`, comparing the two yourself; if they differ, change nothing, in the console or in any file. Then, as `ADMIN`, in the console's SQL tool, drop the user `am_test_admin`, then run the script again, which creates it with the password in the key file. The account keeps the database's `DEFAULT` profile, so this step is expected about once a year. Until then the store suite and `dbreset` fail at their own dial, naming the code and saying "run the provisioning script while no suite is running"; the script's own stop then prints this step. Roles that the old account created and still holds can then be dropped only by `ADMIN` (`dbreset --engine oracle --run <id> --as-admin`). Nothing in the database is changed. |
| Status 6: `ADMIN`'s login is refused as a wrong password (ORA-01017) | In the OCI console, open the database whose OCID equals `adb_ocid` in `~/.keys/agentmesh-adb-binding.json`, comparing the two yourself; if they differ, change nothing, in the console or in any file. Then set `ADMIN`'s password there to the value already in `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW` (the password change also unlocks `ADMIN`), and run the script again. No tool rewrites the key file: read the value from the file yourself, and never paste it into a chat or an agent's prompt. If the console refuses that value, as it refuses a recent password, take the step of status 7 instead. Nothing was changed. |
| Status 7: `ADMIN` is locked, or its password expired or is about to expire (ORA-28000, ORA-28001, ORA-28002, or an `EXPIRED` account status) | In the OCI console, open the database whose OCID equals `adb_ocid` in `~/.keys/agentmesh-adb-binding.json`, comparing the two yourself; if they differ, change nothing, in the console or in any file. Then set a new `ADMIN` password in the console (this also unlocks `ADMIN`). The step of status 6 cannot serve: the console refuses to set a recent password again. Generate the password yourself, in your own terminal, never in or by an agent's session, in the generator's form: 24 letters and digits, with an upper-case letter, a lower-case letter and a digit, without "admin". Write it into the file yourself, in an editor in your own terminal, not with a shell command and not from an agent's session; check afterwards that the editor left no backup or swap file in `~/.keys/`. Never paste the password into a chat or an agent's prompt. No tool writes this file. Before the next run, write it into `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW`, keeping the file's one line, `export AGENTMESH_TEST_ADB_ADMIN_PW='<password>'`, and its mode 600; then run the script again. The edit moves the file's modification time (see the lone-file row). The database is kept: nothing is terminated and there is no start-over. Nothing was changed. |
| The binding does not hold: another region, tenancy, compartment name, display name or database name; or the database is not Always Free, not OLTP, not version 23 or later, or does not require mTLS | Set the configuration back to the bound values, or start over. If mTLS is not required, require it in the console. |

A reply from `oci` that lacks a field the script checks fails the run, naming the field. It is never reported as a mismatch.

The admin password file or the binding can appear while the run holds the lock. The script never replaces either one. It stops, and the step is to keep the file: the lone-file step above for the password file, or for the binding, keep both files and reconcile in the console.

### Recording a binding by hand

Do this only after the stop for a lone password file that was never written or edited by hand (for an edited file, the stop's step is to keep it and leave every candidate untouched), and only for the one database that an OCI Audit event links to the original create: a `CreateAutonomousDatabase` event with a success (2xx) status, whose `data.resourceId` is the database's OCID, made at that time by the principal of that profile; the display name and database name, checked on the database itself, are the ones your configuration held then.

1. Set `.local/test-adb.json` to that database: `oci_profile` to a profile of its tenancy, `oci_region` to its region (the tenancy's home region), and its compartment name, display name and database name.
2. Write `~/.keys/agentmesh-adb-binding.json` with mode 600. It holds one JSON object with four keys, each copied from the console: `oci_region`, `tenancy_ocid`, `compartment_ocid` and `adb_ocid`.
3. Run the script again. It checks the binding as on every run, generates the wallet and records the wallet's provenance in the binding.

A binding recorded by hand is not proven to match the kept admin password. Only the first `ADMIN` login, in the account phase, proves it. If that login is refused as a wrong password, the run stops with status 6; if `ADMIN` is locked or its password has expired, with status 7. Take the step that the stop prints (the rows above); keep the files and the binding.

## Login lockout

The test accounts keep the database's `DEFAULT` profile, whose limits, read on 2026-12-24 from `USER_PASSWORD_LIMITS` by the test owner and runtime logins, are `FAILED_LOGIN_ATTEMPTS` = 10 and `PASSWORD_LOCK_TIME` = 1 (day): ten failed logins in a row lock an account for a day.

## Secrets and local files

| Location | File | Contents |
| --- | --- | --- |
| `~/.keys/` (mode 700) | `agentmesh-adb-binding.json` | The machine-wide binding, and the authority. Not secret, mode 600. It holds `oci_region`, `tenancy_ocid`, `compartment_ocid`, `adb_ocid` and the wallet's provenance (`wallet_adb_ocid`, and `wallet_sha256` over every wallet file in sorted order). |
| `~/.keys/` | `AGENTMESH_TEST_ADB_ADMIN_PW` | The `ADMIN` password. Mode 600, sourceable. It is written once, before the create, and written by the operator's hand only under the row "the binding exists but the admin password file is missing" or under the step of status 7, status 6's fallback included. |
| `~/.keys/` | `AGENTMESH_TEST_ADB_PW` | The password of the account `am_test_admin`. Mode 600, sourceable. Written once by the account phase when it is missing; never rewritten. |
| `~/.keys/` | `.agentmesh-wallet-snap/` | The store harness's and the tools' per-run copies of the wallet. The root must be a real directory (no symlink), the caller's, mode 700; anything else fails the run. Each run snapshots the wallet there, dials from the snapshot and removes it at the end; a later run removes a leftover once it is a day old. The start-over step does not name it: a start-over leaves the wallet directory in place as well, and a snapshot is a copy of that wallet under the same protection. Remove the whole directory by hand whenever no suite and no tool is running. |
| `~/.keys/` | `AGENTMESH_TEST_ADB_WALLET_PW` | The wallet password. Mode 600, sourceable. |
| `~/.keys/` | `agentmesh-adb-wallet/` | The unpacked wallet. Directory mode 700, files mode 600. |
| `~/.keys/` | `.agentmesh-provision/` | The tool's staging directory, mode 700. It holds every temporary file, the wallet zip and the staging unpack. It is the only place the script sweeps. |
| `.local/` | `test-adb.json` | The input names. |
| `.local/` | `test-db.json`, key `oracle` | A derived copy for later tasks. Each successful run rewrites it through an exclusive temporary file. Its other keys are kept, and the script takes no decision from it. It holds `tenancy_ocid`, `compartment_ocid`, `adb_ocid`, `wallet_dir`, `connect`, `wallet_adb_ocid` and `wallet_sha256`, and the account phase's keys (`admin_user`, `identity_attr`, `identity_value`, `cloud_identity_checked`, `account_adb_ocid`, `session_limit`, `hnsw_needs_vector_memory`, `reset_as_admin`, `connector`, and, while a throwaway run exists, `acceptance_run` with `acceptance_created`, the names whose create returned without error). If an existing copy cannot be read, or is not exactly one JSON object, the run fails before any OCI call and leaves the file unchanged. |

Passwords reach `oci` only through `--from-json` input files in the staging directory, which is the run's `TMPDIR`. A password never appears as a command argument or in a child process's environment: the variable that holds it is never exported, even when the caller exported a variable of that name or runs with `allexport`. A generated password is 24 letters and digits and never contains "admin".

The script refuses to run when any of these is a symlink, has another mode, or is owned by another user:

- a key file;
- the binding file;
- a wallet file;
- the wallet directory.

The binding may hold only its known keys, each a non-empty string.

## Checks on every run

Every run checks the live database before it starts it or touches the wallet:

- the display name, exactly;
- the database name;
- Always Free;
- transaction processing (OLTP);
- mTLS required;
- version 23 or later.

With a binding, the region, the profile's tenancy and the compartment (read by its id) are checked first.

A new wallet is checked in staging before it is moved into place:

- every zip entry must be a regular file, with a name of letters, digits, `.`, `_` or `-` not starting with `.`;
- the zip listing, the wallet directory listing and every file digest must succeed in full: a failed listing or digest fails the run, and a partial digest is never recorded or accepted;
- the new wallet's digest is taken in staging, before the installed wallet and its password file are replaced, so a failed digest leaves that pair and the binding as they were;
- its service name must equal, in full, a service name taken from the connection values that the database reports.

Its provenance is recorded last.

## Idle stop and reclaim

OCI stops an Always Free ADB after a period without use. The next provisioning run starts it again.

OCI later reclaims (terminates) a database that stays stopped. The next run then stops because the bound database is gone, and Eric starts over as described above.

Always Free databases are created only in the tenancy's home region, so `oci_region` must name it. The quota, version and create messages say so.

## Wallet expiry

The wallet's certificates expire (OCI shows the date). The script checks only the wallet's provenance, not its expiry. When it expires, remove `~/.keys/agentmesh-adb-wallet/`; the next run generates a new wallet and wallet password. A kept wallet directory may hold only regular files with the names above; anything else fails the run until the directory is removed.

## Preflight

```
scripts/test-preflight.sh
```

`make store-test` runs it first (`make preflight` runs it alone). With `oracle` among `AGENTMESH_TEST_ENGINES` it checks the binding, the wallet directory and `AGENTMESH_TEST_ADB_PW` by name, mode and owner, reads the bound database by `adb_ocid` and makes the checks above on the reply, starts a `STOPPED` database and waits for it (at most 10 minutes), and waits for a `STARTING` one. A bound database that is gone or terminated fails the gate, printing `bash scripts/provision-test-adb.sh`. It creates nothing and writes no file in `~/.keys/`. With `postgres` among the engines it then runs `scripts/dev-db.sh up`; with postgres alone it makes no Oracle check and no OCI call.

## Privileges of a run's owners

On Oracle, each owner a test run creates is granted `CREATE SESSION`,
`CREATE TABLE`, `CREATE SEQUENCE`, `CREATE PROCEDURE` and the role `CTXAPP`
(the text index's wordlist preference needs it). `am_test_admin` can grant them
because the account phase gives it each with the admin option.

## Store suite on the ADB

Measured on 2026-12-09, from one machine, on the first conformance run (plan Task 7).

| Figure | Value | How |
| --- | --- | --- |
| Sessions, two suites at once | Peak 11 over two measured runs. Per run: the owner 1, the runtime user up to 5 (tests that open pools of their own beside the capped one are counted), and 2 `am_test_admin` sessions. Measured before the wake tests (plan Task 13), which raise the runtime user's count to 6 (see the worst case) | `TestOra_MeasureSessions`, sampling `GV$SESSION` every 200 ms while two Oracle store suites ran at once; both suites passed |
| Worst case, two suites at once | 18 to 26 under the ADR 0009 session budget: per store suite up to 2 `am_test_admin` + 1 owner (`ownerPoolCap = 1`) + 4 runtime + 2 to 4 across `Env.SecondPool` (`secondPoolCap = 2`, idle 1; `ExtraOwners` idle 0) = 9 to 11 at peak; per API pair suite `PairSessionBudget = 13` (7 fixed + 2 instances x (2 pool + 1 poller)). Two concurrent store suites peak at 18 to 22, one store suite plus one API pair at 22 to 24, and two API pairs at 26. A suite runs one test process at a time (`-p 1`), and no test starts another process. Any test whose pass criterion is performance must still take exclusive use of the ADB via an agentbus lease (`agentmesh/oracle-adb`; ADR 0009) | Counted from the pool caps in `internal/store/storetest/run.go` and `pair.go` and verified with two concurrent Oracle store runs |
| Session limit | 30: "Maximum of 30 simultaneous database sessions" for an Always Free Autonomous Database ([Oracle's Always Free documentation](https://docs.oracle.com/en/cloud/paas/autonomous-database/serverless/adbsb/autonomous-always-free.html), read 2026-12-09). Not readable from the database: the account gets ORA-00942 on `V$PARAMETER`, and `SESSIONS_PER_USER` is `UNLIMITED` | The worst case (18 to 26) stays under 30, so the harness pool cap stays 4; no refusal (ORA-00018, ORA-12516, ORA-02391) was seen |
| A new connection (dial, mTLS, login, session setup) | Median 0.58 s (0.54 s to 0.59 s over 5) | `TestOra_Figures`: `store.Open` with its ping |
| One-row primary-key `SELECT` on `probe` | Median 84 ms (78 ms to 169 ms over 20) | `TestOra_Figures`, on one held session |


`make store-test` runs the whole store test process, both engines, with `TZ=Asia/Kolkata` (a non-UTC zone without daylight saving time). go-ora sets an Oracle session's time zone at login to the process's local offset, and the store's session setup sets it back to UTC; `TestSession_TimeZone` fails when the process zone is UTC (the gate would prove nothing there), then checks that the Oracle session's time zone is `+00:00`. The test package embeds `time/tzdata`, so the zone needs no zoneinfo on the host.

What the run showed about Oracle sessions:

- go-ora's `Close` sends a logoff without a rollback, and an Oracle logoff commits an open transaction. Every Oracle session the store opens therefore closes its raw socket before go-ora's `Close`, so the logoff never reaches the server. The server then rolls the transaction back on its own, after `Close` has returned: its locks and its session slot can outlive `Close` for a while. A `DROP USER` right after a kill can meet such a lock (ORA-00604 over ORA-00054); the harness retries it like ORA-01940.
- go-ora runs `Commit` and `Rollback` under the transaction's context, and every call under its own context. Once that context has ended, go-ora sends a break, and the server answers the session's next call with ORA-01013. A session that saw an ended context is never reused: the store discards it (`InTx`, and the session's reset for any other call).
- `DROP ROLE` of a role that is already gone answers this account ORA-01924, not ORA-01919. The harness counts it as done only when the account no longer holds the role, and reports the absence as inferred; the provisioning script confirms it in `DBA_ROLES` as `ADMIN` before clearing its record.

## Resetting test runs (`dbreset`)

```
go run ./tools/dbreset --engine <postgres|oracle> (--run <run id> | --stale | --acceptance <run id>) [--as-admin]
make db-reset            # --stale on each engine AGENTMESH_TEST_ENGINES selects
make db-reset RUN=<id>   # --run <id> instead (scripts/db-reset.sh checks the id first)
```

Each store run creates `amtest_<run id>_*` users, a role and, on Postgres, schemas. The harness's teardown resets its own run with the same code (`storetest.Reset`). `make store-test` first runs `dbreset --stale` on each selected engine, so the next run finishes a run that died. The make targets run `scripts/db-reset.sh`, which loads only the engine's key through `scripts/with-keys.sh` and never passes `--as-admin`.

- `--run <id>` drops the names of that run.
- `--stale` drops every run whose id encodes a creation time more than 4 hours ago (`storetest.StaleAfter`, longer than the longest run).
- `--acceptance <id>` (Oracle only) drops exactly the names listed in the acceptance record (`acceptance_run`, `acceptance_created` in `.local/test-db.json`) of that run id, never a name found by the run id, and then removes both keys. The record is read under `.local/test-db.json.lock`. It is refused, naming the key, with nothing killed or dropped, when `acceptance_run` names another run, when one key is present without the other, when the list is not a list of that run's owner, runtime user or role, or when `account_adb_ocid` is not the binding's `adb_ocid`. With no record the command does nothing. An empty list drops nothing; the identity check still runs, then both keys are removed. The binding and the copy are read once, with the record, and that one target serves the record's check, the login and the identity check. The keys are removed only if the whole record (`acceptance_run`, the list and `account_adb_ocid`) is still the one read at the start; otherwise the newer record is kept and the command fails, saying the record changed during the reset (run it again). When another reset already removed both keys, the command says so and succeeds. Without `--as-admin`, a role whose absence is only inferred (ORA-01924, as above) keeps both keys and the command fails, naming the role. With `--as-admin`, `ADMIN` confirms the absence in `DBA_ROLES` before the keys are removed.

On Postgres, a schema named like a run owner but owned by another role is never dropped: the reset fails naming the schema and its owner. Roles are cluster-wide, so the test Postgres server holds one database: a role that owns objects in a second database cannot be dropped from the first, and the sweep fails (2BP01). The test server does not log the text of a failed statement (`log_min_error_statement=panic` in `deploy/compose.yaml`), because a failed `CREATE ROLE` of the harness carries a SCRAM verifier.

Every reset first checks the admin's identity on its pinned session: on Postgres, the loopback host and `current_database()`; on Oracle, the target check of the binding, the wallet and the recorded identity. A mismatch fails before any `DROP`, naming the expected and the found value. Then the admin lists the `amtest_` names it can see. On Postgres these are roles. On Oracle only names stored all in upper case count (a quoted mixed-case name is never the harness's); they are users from `ALL_USERS` and, for the account, the roles it holds (`USER_ROLE_PRIVS`); as `ADMIN`, the roles come from `DBA_ROLES`. The admin keeps only well-formed run names, grouped by run id. Each run is dropped through the admin's `DropRun`: sessions are killed first, then users, then the role. Already-gone answers count as done.

| Run | What happens |
| --- | --- |
| A second run | Finds nothing and drops nothing (exit 0). |
| Overlapping runs | Each finishes: a name the other dropped first counts as done. On Postgres a session advisory lock on the run serializes the drops of one run (concurrent `DROP ROLE` of one role can otherwise fail with XX000). |
| After a failed run | Whatever the failed run left (a role with no users, a runtime user with no owner, an extra owner alone with its schema) is found by its name and dropped. |

Exit statuses: 0 done, 2 a refused command line, 3 `ADMIN`'s connection failed before any login was answered, 4 any other failure, and 6 and 7 for `ADMIN`'s login (below). Under `go run` the shell sees 1 and go's line `exit status N`. Act on the step the tool prints.

### `--as-admin`: an explicit operator step

Some roles only `ADMIN` can drop, such as a role the old account created before status 5's step replaced it, or a record whose drop as the account was refused. `--as-admin` handles these. It is refused (exit 2) unless `.local/test-db.json` holds `oracle.reset_as_admin: true`, which only the provisioning script sets. Run it yourself:

```
scripts/with-keys.sh AGENTMESH_TEST_ADB_ADMIN_PW -- go run ./tools/dbreset --engine oracle --acceptance <run id> --as-admin
```

It needs none of `admin_user`, `session_limit` and `connector`, so it also works on the copy of an interrupted first run. It logs in as `ADMIN` once per run, through the same target check, and works over that one session. It reads `USER_USERS` before any kill or drop: `OPEN` and `OPEN & IN ROLLOVER` go on; an `EXPIRED` status is status 7; anything else, no row or a failed read is status 4, naming it. A lost session fails the run, and the next run is the next login. The tool writes no key file. It never changes `reset_as_admin`: the flag stays `true` after a reset, until the next run of the provisioning script that reads `DBA_ROLES` completely and finds no leftover role.

Its two stops refer to the rows of the table of stops above, with one difference: each step ends with running the same `dbreset` command again, never the provisioning script, whose own `ADMIN` login would be one more refused attempt.

- Status 6 (ORA-01017): the step of the row "Status 6".
- Status 7 (ORA-28000, ORA-28001, ORA-28002, or an `EXPIRED` status): the step of the row "Status 7".

The tool prints each step in full. The first sentence names the database whose OCID equals `adb_ocid` in the binding file. A failure before any login was answered is status 3, and its message says that one login attempt may have counted against `ADMIN`: do not repeat the run freely.

## Release check on the ADB

`make release-check` (see `docs/deployment.md`) uses the ADB twice: the store suite on both engines, and the API integration suite again with `AGENTMESH_API_ENGINE=oracle`. Both run `make preflight` first. The both-engine store target loads the Postgres and the ADB test passwords (`AGENTMESH_TEST_PG_PW` and `AGENTMESH_TEST_ADB_PW`); the Oracle API target loads the ADB password only; each through `scripts/with-keys.sh`, like every other run. The API target's default is Postgres, and its selector accepts `oracle` outside a release too (`make api-test AGENTMESH_API_ENGINE=oracle`). Which suites a change needs is the Makefile's selection map (`make selected-print`). The per-PR gate, `make check`, runs only the selected suites on Postgres: lint, generate-check, unit, vuln, then the store and API suites and the curated CATS gate when selected, and the image when selected. A path under `internal/store/ora/`, `internal/store/pg/`, `internal/store/dialect*` or `internal/store/schema/` (the SQL dialect code and the schema files) also runs the full store suite on Oracle (`make selected-print-oracle` shows it). Everything else on the ADB, including the catalog parity check (a both-engine store run compares the two applied catalogs), waits for `make release-check`, which runs at a part merge or before a release. A path under `internal/store/`, `internal/access/`, `internal/secret/`, the database tools, `go.mod`, `go.sum`, `deploy/compose.yaml`, `scripts/dev-db.sh`, `scripts/test-preflight.sh`, `scripts/db-reset.sh`, `scripts/with-keys.sh` or the `Makefile` selects the store suite, `internal/store/tokens/` alone its package's store tests, any non-Markdown path under `internal/store/` also the API suite (ADR 0004, Decision 5), and an unnamed path everything. Documentation paths, Markdown anywhere included, run nothing beyond lint.
