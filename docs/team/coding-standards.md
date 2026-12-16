# Server coding standards

Use these rules when changing the agentmesh server. File and line references
point to the part 1 baseline at `327be2b`. The [working agreement](working-agreement.md)
covers reviews, shared database locks and integration.

## Start with the contract

1. Find the rule in `docs/contract/`. Preserve its identifier, even if the
   rule is withdrawn. When the wire format changes, update the contract
   and bring `api/openapi.yaml` into agreement with it
   (`docs/contract/README.md:3–7,13–21`).
2. Run `make generate` and inspect the generated diff. Commit the generated
   files with the change. Never patch them by hand. Use the exact
   `operationId` from the source document. For example, the Go method
   `GetLiveness` implements `getLiveness`. The embedded spec can change
   capitalization, so use the generated operation ID table at runtime
   (`docs/adr/0001-api-generator.md:12–18`, `internal/handlers/server.go:16–21`).
3. Distinguish invalid input from features deferred to a later slice.
   Reject unknown members of closed objects and test the refusal, including
   nested members (`internal/middleware/reqjson/reqjson_test.go:52–54`).
   An unsupported operation returns `501` without side effects. For a known
   but unsupported input, name it in the `501` response
   (`docs/superpowers/specs/2026-12-06-first-slice-design.md:408–413`).

The archive is a reference for ideas only. Do not copy its implementation
or add compatibility or migration paths for the archive or agentbus
(`CLAUDE.md:3–5`).

## Keep decisions in the owning package

- **Access.** Use `internal/access` for authorization. Treat a missing
  operation row, server or unknown principal kind, or invalid permission
  bit as a refusal. Test the error and absence of a grant. Handlers with
  their own credential checks must still perform them
  (`internal/access/decide.go:127–146`, `internal/access/decide_test.go:237–250`).
- **HTTP errors.** Use `internal/problem` for status and body mapping.
  It handles RFC 9457 problems and the distinct OAuth error responses
  (`internal/problem/problem.go:1–3,16–23`, `internal/problem/problem_test.go:13–14`).
- **Storage.** Keep engine-specific SQL in the store behind
  `internal/store/dialect`. Handlers should never choose SQL by engine.
  Use the database clock for persisted times, expiration and lease
  comparisons. The dialect's `Now()` uses the current wall clock even
  inside a transaction (`internal/store/dialect/dialect.go:48–53`,
  `internal/store/pg/dialect.go:26–29`, `internal/store/ora/dialect.go:28`).
- **Secrets.** Keep credentials out of arguments, logs, error messages
  and test artifacts. Even a path segment can contain a token. Use the
  test recipes that run `with-keys.sh --scan` and `sentinel-scan.sh`.
  The literal-value scan misses encoded values, the command's own
  output and files outside the scan directory (`internal/middleware/logging.go:115–118`,
  `scripts/with-keys.sh:4–15`, `Makefile:178–185`).

## Prove the behavior

Use the Go version in `go.mod:3` (currently 1.27), `gofmt` and the checked-in
lint settings. Write in American English. Use `crypto/rand` for credentials
(`.golangci.yml:3–39`).

For each in-scope rule, write a `TestRule_<area>_<NN>` conformance test
that runs on Postgres and Oracle ADB. For example, `TestRule_identity_22`
uses `storetest.EachEngine`, creates a unique identity and checks the
stored hash without printing the token
(`internal/store/tokens/store_store_test.go:71–92`). List deferred rules
by ID in the plan and explain each engine skip
(`docs/superpowers/specs/2026-12-06-first-slice-design.md:408–411,523–524`).
For a bug fix, reproduce the failure in a regression test, then show the
same test passing with the fix.

Run `make selected-print` to see the additional suites and acquire the
corresponding locks before `make check`. The full check always runs lint,
generation verification, unit checks (including the Linux build) and
vulnerability scanning (`Makefile:58–99`). For a standalone run
that must exercise a live engine, set `GOFLAGS=-count=1` so a cached
pass cannot stand in for a database connection. The release script
already sets it (`scripts/release-check.sh:106,132`), and so do the
`store-test` and `api-test-*` recipes (`-count=1` in their `gotestsum`
arguments), so a gate log never shows a cached package.
