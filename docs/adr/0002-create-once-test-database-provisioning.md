# ADR 0002: Create-once test database provisioning

- Status: accepted
- Date: 2026-12-07
- Decided by: Eric (human decision)

## Context

The first version of `scripts/provision-test-adb.sh` recovered rare states on its own. It replaced a reclaimed database, adopted an existing one (`--adopt`), and reset the ADMIN password (`--reset-admin-password`). Two review rounds found about 30 problems, almost all in those paths. Each path rewrote the only copy of the ADMIN password or the binding, based on cloud state the script cannot read unambiguously: a 404 that may mean "no permission", a create reply that may have been lost. Every guard added for one case opened another.

## Decision

The script is create-once.

- It only ever creates. It never replaces or deletes a credential file, the binding or a database. The one exception: it may regenerate the wallet, and the wallet password with it, through a staging directory when the wallet's provenance does not hold. Then it also rewrites the binding's two wallet provenance fields (`wallet_adb_ocid`, `wallet_sha256`); the binding's ids are never rewritten.
- It has no `--adopt` and no `--reset-admin-password`. `--oci-only` remains.
- In any state it cannot settle unambiguously, it stops and prints the exact manual step (the stop says what the run already did, or that it changed nothing): for example, once the bound database is gone, remove the binding and the admin password file to start over, or reset ADMIN in the console. Among these states are: the bound database is gone or unreadable; there is no binding but a database of the display name exists; the binding exists while the password file is missing, or the reverse. `docs/test-databases.md` lists every stop with its step.
- The authoritative binding is one machine-wide file in `~/.keys/`, shared by every checkout. `.local/test-db.json` is a copy rewritten on each successful run.

A binding recorded by hand (confirmed by Eric, 2026-12-08). After the stop for an admin password file without a binding, the operator may write the binding by hand, as `docs/test-databases.md` describes. This is a manual operator step, not a script feature: the script has no path that adopts a database, and it still binds only a database it created. The step is allowed only for the one database that an OCI Audit event for `CreateAutonomousDatabase`, made by the operator's own principal, ties to the original create; a creation time only narrows the candidates and never identifies one. Such a binding is not proven to match the kept password until the first ADMIN login.

The account phase (Eric, 2026-12-08). Create-once also covers the phase that creates the test account in the database, which is part of the same script: the account and its key file are each created once, and an account that exists is never given a new password. Two decisions belong to it.

- The tool attempts ADMIN's login once per run. If the database refuses it as a wrong password, or as a locked or expired account, the run changes nothing and stops, and it never reports this as a failed connection. Each manual step below begins in the console with the database whose OCID equals `adb_ocid` in the binding file; the operator compares the two, and on a mismatch changes nothing. For a wrong password, the manual step is to set ADMIN's password in the console to the value already in the admin password file and to run again. For a locked or expired ADMIN (ORA-28000, ORA-28001, ORA-28002) that step cannot work, because the console refuses to reuse a recent password. Eric decided on 2026-12-09: the operator unlocks ADMIN in the console with a new password, writes that password into the admin password file by hand, and runs again. The database is kept; nothing is terminated and this is not a start-over. Create-once is relaxed for the admin password file only, and only for the operator's hand: the operator reads and edits the file oneself and never pastes the password into a chat or an agent's prompt, and no tool ever rewrites the file. The binding, the test account and the account's key file are unchanged. When the console refuses the file's value in the wrong-password case, the operator takes the same new-password step (the controller's application of the decision). `dbreset --as-admin` follows the same rule. This replaces Eric's ruling of 2026-12-08 (plan gap 39), which treated a locked or expired ADMIN as a start-over.
- Starting over, once the bound database is gone, also removes the test account's key file, with the binding and the admin password file. The account in a new database gets a new password.

## Consequences

- A reclaim of the Always Free database, after about 90 idle days, needs a short manual step.
- A password file that belongs to another database is detectable only by presence. The script never rewrites that file, so a mismatch cannot be created by the script.
