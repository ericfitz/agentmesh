# ADR 0004: Rulings before part 2 of the first slice

- Status: accepted
- Date: 2026-12-11
- Decided by: Eric (human decisions), on the open questions left by the part 1 reviews

## Context

Part 1 (the server foundation) merged into main at bfb4802. Its reviews left five questions that only Eric could settle, recorded in issues #30, #20, #31, #34 and #38. Each changes the contract, the configuration rules or the frozen first-slice design, so each needed an explicit decision before part 2.

## Decisions

1. **The Unix socket serves local clients only (#30).** Every peer on the socket keeps the fixed rate-limit key `unix`. A reverse proxy must connect over TCP and be listed in `trusted_proxies`; it is not supported on the socket. `docs/deployment.md` will say so; no code change. Today a proxy on the socket already fails safe: the key `unix` is chosen before `trusted_proxies` or `X-Forwarded-For` is read.
2. **X-Request-Id is a UUID (#20).** Contract change to api-60. A client's `X-Request-Id` must be a UUID in the RFC 9562 canonical form: 36 characters, lowercase hexadecimal with hyphens, any version. Anything else is malformed and is replaced with a server-made id, as api-60 already does for malformed ids. The server makes its own ids in the same form (today they are 32 hexadecimal characters without hyphens, so this is a code change). Because a UUID cannot carry a secret prefix (`amtok_`, `amsec_`, `amreg_`, `amenr_`), no secret can become a correlation id in the access log.
3. **A Postgres `db_connect` refuses `passfile=`, `service=` and `servicefile=` (#31).** The configuration check refuses them with an error naming the parameter. The key file stays the only way to give the password. The matching libpq environment variables (`PGPASSFILE`, `PGSERVICE`, `PGSERVICEFILE` and the rest) are a separate open question in #30.
4. **Postgres requires `sslmode=verify-full` (#34).** The configuration check refuses any other `sslmode`, and an absent one, unless an explicit development setting allows plaintext. Only local development and test configurations set it (the compose stack and the test harness), and the server names it in its startup log. This matches Oracle, which already requires TCPS on every address.
5. **The test-selection map gains two rows (#38).** This changes the frozen selection table (Task 24 Step 1 of `docs/superpowers/plans/2026-12-07-first-slice-part-1-foundation.md`). `internal/store/%` also selects api-test (Postgres), so a store change runs the API suite in `make check`. `scripts/db-reset.sh`, `scripts/with-keys.sh` and the Makefile (for its store-test recipe) also select store-test. The rows live in the Makefile's selection map; the plan's table is updated to match.

## Implementation notes (from the security review of this ADR, not rulings)

- Decision 2: server-made ids are version 4 UUIDs from `crypto/rand`. Uppercase is malformed and replaced, not folded. The OpenAPI document's `X-Request-Id` pattern and its example change to an explicit lowercase UUID pattern (not `format: uuid` alone). Future secret formats must never be UUID-shaped.
- Decisions 3 and 4: judge the driver's parsed configuration, not the raw string: refuse repeated keys and the URL alias `ssl`, compare keys the way the driver does (case-sensitive), and pass only when TLS verifies chain and host name for every host and fallback. pgx's connection-string allow-list is a fail-closed way to do it. A Unix-socket Postgres host carries no TLS; the plan states whether it is refused or allowed only under the development setting.
- Decision 4's development setting relaxes only the `sslmode` rule, is refused with `db_engine` oracle, and is logged at warn by `serve` and `admin schema apply`. The plan states whether an `AGENTMESH_SERVER_` environment variable may set it.

## Consequences

- Decisions 2 to 5 are code, contract or design changes, and each lands with tests in part 2's work (or earlier, as a small task of its own).
- Decision 1 needs only a sentence in `docs/deployment.md`.
- Issues #30, #20, #31, #34 and #38 record the ruling, and each closes when its change lands on main.

## Rulings for the implementation plan (Eric, 2026-12-11)

These answer the two questions the implementation notes left to the plan.

6. **The development setting is `db_allow_plaintext`** (`true` or `false`, default `false`), and `AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT` may set it like any other key. The environment can already override `db_connect`, so the variable grants nothing new; the warn line at startup shows it is on.
7. **A Unix-socket Postgres host counts as plaintext.** It is refused unless `db_allow_plaintext` is `true`. Production uses TCP with `sslmode=verify-full`, even on the database's own host.
8. **The `db_connect` allow-list is minimal:** `host`, `port`, `dbname`, `sslmode`, `sslrootcert` and `application_name`. Any other key is refused (client certificates, `hostaddr` and `target_session_attrs` included) until a deployment needs it. (Controller's correction, 2026-12-12: `connect_timeout` was in the list Eric approved and is dropped. The connector sets the dial timeout itself and overwrites it, so the key would have no effect.)
9. **The Postgres connector applies the same allow-list**, not only the configuration check, so no key in `db_connect` can be `passfile=`, `service=`, an alias, a repeat or an unknown key, whichever path reaches the driver. The driver still reads libpq environment variables and home-directory files for what the string leaves unset; the allow-list does not cover those (#30). The TLS judgment stays in the configuration check, because the test harness connects in plain text; every production path loads the configuration first.
