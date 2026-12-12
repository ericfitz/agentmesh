# ADR 0006: JOSE library for `private_key_jwt` client assertions

- Status: accepted
- Date: 2026-12-12
- Decided by: Eric (human decision, ADR 0005 Decision 21), on Task A.7 Step 1 of `docs/superpowers/plans/2026-12-12-first-slice-part-2.md`

## Context

`private_key_jwt` client authentication (`identity-28`, RFC 7523) verifies compact-serialized JWS client assertions signed with `EdDSA` (Ed25519) or `ES256` (ECDSA on P-256) against keys registered in `credential_keys`. The server must parse and verify compact JWS signatures without permitting algorithm confusion (`alg: none`, `HS256`, `RS256`, or a mismatch with the selected key), header-embedded keys (`jwk`, `jku`, `x5c`, `x5u`), critical headers (`crit`), duplicate JSON members, or oversized inputs.

Two options were weighed: adopting `github.com/go-jose/go-jose/v4` for compact JWS parsing and signature verification only, or writing ~80–120 lines directly on Go's standard library (`crypto/ed25519`, `crypto/ecdsa`, `encoding/base64`).

## Decision

Adopt `github.com/go-jose/go-jose/v4` at **`v4.1.9` or newer** (within v4) solely for compact JWS parsing and signature verification inside `internal/oauth/assertion.go`. The module is added to `go.mod` when Task A.7 implements `VerifyAssertion` (not in this ADR commit).

No `go-jose` types cross the `internal/oauth` package boundary.

## Dependency review (verified live)

Checked in an isolated scratch module (`go 1.27.5`) importing `github.com/go-jose/go-jose/v4@latest`:

- **Module and version:** `github.com/go-jose/go-jose/v4 v4.1.9`
- **Transitive module dependencies (`go list -m all`):** none — zero third-party transitive dependencies; only `github.com/go-jose/go-jose/v4 v4.1.9` and the Go standard library.
- **Imported non-stdlib packages (`go list -deps`):** `github.com/go-jose/go-jose/v4`, `github.com/go-jose/go-jose/v4/cipher`, `github.com/go-jose/go-jose/v4/json`.
- **Vulnerability scan (`govulncheck ./...` via `tools.mod`):** `No vulnerabilities found.` All six published `go-jose` advisories are fixed at or before `v4.1.6`. Once added to `go.mod` in Task A.7, `make vuln` (`make check`) scans the dependency on every commit.

## API surface and boundary conditions

### Allowed `go-jose` calls

`internal/oauth/assertion.go` calls only:

1. `jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.EdDSA, jose.ES256})`
2. `(*jose.JSONWebSignature).Verify(pub)` where `pub` is a validated standard-library `ed25519.PublicKey` or `*ecdsa.PublicKey` (curve `elliptic.P256()`) built through validating constructors from the client's stored `credential_keys` (`kty`, `crv`, `x`, `y`) — never a raw struct literal.

`internal/oauth` never calls `ParseSigned` (deprecated), `ParseSignedJSON`, `ParseDetached`, `VerifyMulti`, `UnsafePayloadWithoutVerification`, `JSONWebKey` / `JSONWebKeySet` unmarshaling, `go-jose/v4/jwt`, or any JWE/encryption API.

### What `go-jose` v4.1.9 enforces (verified against v4.1.9 source)

- **Compact serialization only (`jws.go:399–446`):** `ParseSignedCompact` requires three dot-separated unpadded base64url segments; JWS JSON serialization and multi-signature objects are rejected.
- **Algorithm allow-list and `alg: none` (`jws.go:258, 306–309`):** `sanitized` requires a non-empty `signatureAlgorithms` slice and matches `alg` strictly against it. `alg: "none"`, missing `alg`, `HS256`, `RS256`, or any algorithm outside `[EdDSA, ES256]` fails `ParseSignedCompact` with `ErrUnexpectedSignatureAlgorithm`. Because `Verify` only ever receives `ed25519.PublicKey` (for `EdDSA`) or `*ecdsa.PublicKey` (for `ES256`), an HMAC key (`[]byte`) can never be passed.
- **Curve match and signature shape (`asymmetric.go:498–507, 567–613`):** `EdDSA` verifies via `ed25519.Verify`; `ES256` asserts `pub.Curve == elliptic.P256()`, enforces an exact 64-byte signature (`r || s`, 32 bytes each), hashes with SHA-256, and verifies via `ecdsa.Verify`. (Both require valid constructed keys: `Verify` panics on a 31-byte `ed25519.PublicKey` or an `*ecdsa.PublicKey` with nil `X`/`Y`.)
- **Duplicate JSON keys in the protected header (`json/decode.go:638–643, 1028–1033`):** `go-jose/v4/json` rejects duplicate object members during unmarshaling.
- **No implicit key fetching or trusting:** `go-jose` makes no network requests for `jku`/`x5u`, and `Verify(pub)` verifies strictly against the caller-supplied `pub`, never against `Header.JSONWebKey`.

### What our code enforces before and after `go-jose`

Inspecting and probing `v4.1.9` revealed specific gaps that `ParseSignedCompact` and `Verify` do **not** reject on their own, so `internal/oauth/assertion.go` (and `CheckJWKS` in Task A.1) enforces all of the following:

1. **8192-byte input bound, segment alphabet, and strict base64url before parsing:** `len(raw) <= 8192` is checked before any splitting, decoding, or `go-jose` call. Our pre-check splits into exactly three dot-separated segments, verifies each segment is non-empty and contains only ASCII `[A-Za-z0-9_-]` (Go's `base64.RawURLEncoding.Strict()` still ignores `\r` and `\n`, and `go-jose` accepted LF inside segments and trailing CRLF), and decodes all three with `base64.RawURLEncoding.Strict()` so non-canonical trailing bits are refused (`jws.go:174, 196, 424–439`).
2. **Strict protected-header ALLOW-list (`alg`, `kid`, `typ` only):** `go-jose` v4.1.9 accepts `jwk`, `jku`, `x5c`, `x5u`, `zip`, `nonce`, `crit: []`, `crit: ["b64"]`, `b64: false` even without `crit` (verifying an unencoded payload), and `"ALG": "none"` alongside `alg` (`shared.go:178, 412–479`, `jws.go:311–335`, `signing.go:462`), skips `null` header values (`shared.go:414`), and stores `x5c` unexported outside `ExtraHeaders`. Before calling `ParseSignedCompact`, our code validates that the decoded protected-header bytes are valid UTF-8, parses the JSON object strictly (rejecting duplicate members and trailing data), compares **unescaped** member names case-sensitively (so `"\u006264"` is decoded to `"b64"` and rejected, and `"ALG"` is rejected), and accepts **only** `alg`, `kid`, and `typ`. Any other header key — including `jwk`, `jku`, `x5c`, `x5u`, `crit`, `b64`, `zip`, and `nonce`, regardless of value (`null`, `[]`, `false`) — is refused. `alg` must be the string `"EdDSA"` or `"ES256"`; `typ`, when present, must be a string.
3. **Validating key constructors and Ed25519 small-order check:** Keys are constructed through validating constructors at registration, rotation (`CheckJWKS`, Task A.1), and load from `credential_keys` before `Verify` is ever called: `Ed25519` requires decoded `x` of exactly 32 bytes and rejects the eight small-order Ed25519/Curve25519 points; `P-256` decodes 32-byte `x` and `y` and validates the uncompressed point is on P-256 (`ecdh.P256().NewPublicKey` / `ecdsa.PublicKey` constructed from validated coordinates, never an unchecked struct literal).
4. **Key lookup and `kid` matching:** Candidate keys are loaded strictly from the form `client_id` (validated against `glossary-03`), never from an unverified `iss` claim in the assertion payload. When `kid` is present in the protected header, it must be a non-empty string of at most 128 bytes (`null`, `""`, non-string, or oversized values are refused); only the stored key matching both `kid` and the header `alg` is tried (duplicate non-empty `kid`s within a client's key set are refused by `CheckJWKS` in Task A.1). When `kid` is absent, only stored keys matching `alg` are tried. An unknown `kid` returns the same `oauth.ErrClient` (`invalid_client`) as a bad signature.
5. **Strict claims decoding and error hygiene:** After `Verify(pub)` returns the verified payload bytes, our own strict JSON decoder (not `go-jose/v4/jwt` and not case-insensitive `encoding/json` struct unmarshaling, which would accept `"ISS"` as `"iss"`) validates UTF-8, rejects duplicate members and trailing data, matches claim names with exact case-sensitive comparison (`iss`, `sub`, `aud`, `exp`, `iat`, `nbf`, `jti`), and enforces `identity-28` (required claims, `iss == sub == client_id`, single-value `aud`, integer numeric dates within range, `exp`/`iat`/`nbf` bounds, `jti` length). `go-jose` error strings are never copied into OAuth error responses or log lines (they can echo attacker-controlled bytes, such as `ErrUnexpectedSignatureAlgorithm.Got`); every parse or verification failure maps to `oauth.ErrClient` (`invalid_client`).

## Rejected alternative: standard library only

Building compact JWS parsing and `EdDSA`/`ES256` signature verification directly on `crypto/ed25519`, `crypto/ecdsa`, and `encoding/base64` would take roughly 80–120 lines and add zero external modules.

It was rejected because:

- Hand-written JWS framing and fixed-width ECDSA `r || s` parsing are subtle cryptographic plumbing with higher review and maintenance cost than calling a single audited `ParseSignedCompact` + `Verify` pair.
- Future slices (human sign-in OIDC ID-token verification) will need broader JWS/JWKS verification where a standard JOSE library avoids growing bespoke cryptographic code.
- `go-jose` v4.1.9 adds zero third-party transitive dependencies and passes `govulncheck` cleanly, eliminating the primary supply-chain downside of adopting a library.

## Rule for replacing it

Because `go-jose` is confined to `internal/oauth/assertion.go` and never appears in exported types, if a future release introduces an unpatched vulnerability, adds unwanted transitive dependencies, or violates any condition above, `ParseSignedCompact` and `Verify` can be replaced with the standard-library implementation in a superseding ADR without changing callers or tests.
