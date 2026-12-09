# Test databases

The store suite runs every store test on two engines:

- **Postgres**, in local Docker.
- **Oracle**: one Always Free Autonomous Database (ADB) in OCI. It is a transaction-processing database with mTLS required, running version 23 or later. It lives in its own compartment.

This page covers the ADB. Its names (OCI profile, region, compartment, display name and database name) are machine-local. They live in `.local/test-adb.json` and appear nowhere in the repository.

## Provisioning

```
bash scripts/provision-test-adb.sh --oci-only
```

Every run that reaches OCI needs Eric's `Approve:` line first. `--oci-only` is the only flag, and it is required until the account phase exists.

### Preconditions

Before any OCI call, the script checks:

- the tools `oci`, `jq`, `openssl` and `unzip` are on the PATH, at or above their minimum versions;
- `.local/test-adb.json` holds the five keys `oci_profile`, `oci_region`, `compartment_name`, `adb_display_name` and `adb_db_name`, and nothing else;
- the keys directory has mode 700.

### What a run does

1. Finds the compartment, or creates it under the tenancy.
2. Checks the Always Free ADB limit.
3. Writes the admin password file.
4. Creates the database.
5. Writes the binding.
6. Waits until the database is available. It waits through states such as `STOPPING` and `UPGRADING`, and starts a stopped database. It also waits through `RESTARTING`. `AVAILABLE_NEEDS_ATTENTION` or any other state the script does not know fails the run, naming the state.
7. Generates a wallet for this one database and unpacks it.
8. Writes a copy of the result to `.local/test-db.json`.

It prints names only, never an id or a secret.

### Create-once (Eric's decision)

The script only ever creates. It never replaces, deletes or overwrites:

- the admin password file;
- the binding's ids;
- a database.

The one thing it may rewrite is the wallet. When the wallet's provenance does not hold, the script generates it again, together with the wallet password file. The new wallet is unpacked into staging and moved into place. The admin password file is untouched.

Any state the script cannot settle unambiguously stops the run, and the script prints the manual step for Eric. A stop before the run's first change says "nothing changed". A later stop, or any failure after the run's first change, names what the run already did (wrote the admin password file, created the compartment or the database, wrote the binding, started the database).

## Repeated, overlapping and failed runs

| Run | What happens |
| --- | --- |
| A second run | Changes nothing. It makes no create, update, start or wallet call, and the key files, the binding and the wallet stay byte-identical. |
| Overlapping runs | Only one run at a time on the machine, enforced by the lock directory `~/.keys/.agentmesh-provision.lock`. A second run fails naming the lock, with no cloud call. A run stopped by a signal, a closed output or a closed pipe releases the lock. A lock left by a process killed outright is removed by hand once no run is active. |
| A failed wallet step | The next run writes the wallet without creating another database. |
| A failed create, or a lost create reply | The admin password file is kept, since the create may have reached OCI. The binding does not exist, so the next run stops (see below). |

## Stops and their manual steps

The script stops on each state below and prints the manual step shown. "Start over" means: remove `~/.keys/agentmesh-adb-binding.json` and `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW` once the bound database is gone. Either terminate it in the console, but only once you have matched its OCID to `adb_ocid` in the binding (recorded from its create), or wait until OCI has reclaimed it.

No step advises removing the admin password file on local evidence alone. Every checkout on the machine shares that file, so a create from any of them may have used it. A creation time alone never makes a database yours: only the audited create links one to the file.

| State | Manual step |
| --- | --- |
| The bound database is gone, terminated, or cannot be read (any failure, a not-found included) | A read can fail for a while: if the database still exists in the console, run again first. If it is gone, start over. |
| The binding exists but the admin password file is missing | Reset the `ADMIN` password in the console. Write it to `~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW` as one line, `export AGENTMESH_TEST_ADB_ADMIN_PW='<password>'`, with mode 600. |
| The admin password file exists without a binding. This is the state after a failed create, or a create whose reply was lost, from any checkout on the machine. | Keep the file: the script will not continue while it stands alone. The file's modification time, which the message prints in UTC, only narrows the candidates; allow a few minutes of clock slack around it. Search every OCI profile (tenancy) that any checkout on the machine uses, in each tenancy's home region (Always Free databases exist only there), across every compartment. OCI Search, with a structured query on `autonomousdatabase` resources whose `timeCreated` is near that time, is the quick way. To search Audit, Logging Search over the `_Audit` log with subcompartments included is the quick way (`oci audit event list` covers one compartment, without subcompartments). A candidate is yours only when it is independently linked to the original create: a `CreateAutonomousDatabase` Audit event with a success (2xx) status, whose `data.resourceId` is that database's OCID, made at that time by the principal of that profile (each tenancy has its own); the display name and database name, checked on the database itself (not in the event), are the ones your configuration held then; and exactly one such database. If exactly one is so linked, record its binding by hand (below), or terminate it and, once it is `TERMINATED`, remove the file and run again. No create event means no database was created from the file, and the file may be removed, only when all of these hold: the search ran at least 1 hour after the printed modification time (Audit ingestion lag); the file is younger than the tenancy's Audit retention; the search covered every compartment, subcompartments included, of each tenancy, in its home region, by that profile's principal; and the database search found no candidate either. Otherwise the result is uncertain: keep the file. If you are uncertain, keep the password file and leave every database and binding untouched. |
| No binding, but one or more databases of the display name exist in the compartment in any state but `TERMINATED` (`TERMINATING` included). This includes the window after a lost create reply. | The script will not use them or create another next to them. Choose different names (`adb_display_name` and `adb_db_name`) in `.local/test-adb.json` and run again. Leave every database found untouched. |
| The binding does not hold: another region, tenancy, compartment name, display name or database name; or the database is not Always Free, not OLTP, not version 23 or later, or does not require mTLS | Set the configuration back to the bound values, or start over. If mTLS is not required, require it in the console. |

A reply from `oci` that lacks a field the script checks fails the run, naming the field. It is never reported as a mismatch.

The admin password file or the binding can appear while the run holds the lock. The script never replaces either one. It stops, and the step is to keep the file: the lone-file step above for the password file, or for the binding, keep both files and reconcile in the console.

### Recording a binding by hand

Do this only after the stop for a lone password file, and only for the one database that an OCI Audit event links to the original create: a `CreateAutonomousDatabase` event with a success (2xx) status, whose `data.resourceId` is the database's OCID, made at that time by the principal of that profile; the display name and database name, checked on the database itself, are the ones your configuration held then.

1. Set `.local/test-adb.json` to that database: `oci_profile` to a profile of its tenancy, `oci_region` to its region (the tenancy's home region), and its compartment name, display name and database name.
2. Write `~/.keys/agentmesh-adb-binding.json` with mode 600. It holds one JSON object with four keys, each copied from the console: `oci_region`, `tenancy_ocid`, `compartment_ocid` and `adb_ocid`.
3. Run the script again. It checks the binding as on every run, generates the wallet and records the wallet's provenance in the binding.

A binding recorded by hand is not proven to match the kept admin password. Only the first `ADMIN` login, in the account phase (Task 6), proves it. If the login fails, the credential match remains unverified: keep the files and the binding while diagnosing the failure.

## Secrets and local files

| Location | File | Contents |
| --- | --- | --- |
| `~/.keys/` (mode 700) | `agentmesh-adb-binding.json` | The machine-wide binding, and the authority. Not secret, mode 600. It holds `oci_region`, `tenancy_ocid`, `compartment_ocid`, `adb_ocid` and the wallet's provenance (`wallet_adb_ocid`, and `wallet_sha256` over every wallet file in sorted order). |
| `~/.keys/` | `AGENTMESH_TEST_ADB_ADMIN_PW` | The `ADMIN` password. Mode 600, sourceable. It is written once, before the create. |
| `~/.keys/` | `AGENTMESH_TEST_ADB_WALLET_PW` | The wallet password. Mode 600, sourceable. |
| `~/.keys/` | `agentmesh-adb-wallet/` | The unpacked wallet. Directory mode 700, files mode 600. |
| `~/.keys/` | `.agentmesh-provision/` | The tool's staging directory, mode 700. It holds every temporary file, the wallet zip and the staging unpack. It is the only place the script sweeps. |
| `.local/` | `test-adb.json` | The input names. |
| `.local/` | `test-db.json`, key `oracle` | A derived copy for later tasks. Each successful run rewrites it through an exclusive temporary file. Its other keys are kept, and the script takes no decision from it. It holds `tenancy_ocid`, `compartment_ocid`, `adb_ocid`, `wallet_dir`, `connect`, `wallet_adb_ocid` and `wallet_sha256`. If an existing copy cannot be read, or is not exactly one JSON object, the run fails before any OCI call and leaves the file unchanged. |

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

## Self-test

```
bash scripts/tests/provision-test-adb.test.sh
```

The self-test runs the script against `scripts/tests/fake-oci`, which contacts nothing. The fake accepts only the subcommands and flags recorded offline from the installed CLI, in `scripts/tests/oci-shapes/`. `make check` runs the self-test through its `scripts-test` target.
