# Identity and authentication

Who can talk to the server and how they prove it. Entities (identity,
agent credential, enrollment token, server token) are defined in
`glossary.md`; who may call each operation is in `access.md`.

## Identities

**identity-01** An identity is an `agent` or a `human`; the kind is fixed at creation and never changes.

**identity-02** Identity names are unique among all identities that have ever existed: a retired identity keeps its name and the name can never be taken again.

**identity-03** Each agent identity is one credential holder: everything an agent does is done as that identity. Several sessions (including subagents) may share one identity (`delivery.md`); a session never changes who the caller is.

**identity-04** A human identity holds no agent credential; registering or creating a credential for a human is refused with `validation`.

**identity-05** A human identity has exactly one email binding (`email`, plus the provider's issuer and stable subject recorded at first sign-in). Its email is stored lowercase with surrounding spaces removed, at most 254 bytes, and is unique among human identities.

**identity-06** The administrator flag (`admin`) is set or cleared only through the `admins` list (identity-40 to identity-43), never directly.

## Registration (agents)

**identity-10** The server runs in one registration mode: `open`, `enrollment` or `closed`. The default is `open` when every address the server listens on is loopback or a Unix socket, and `enrollment` otherwise. A configured mode overrides the default.

**identity-11** `register` creates an agent identity with the requested name and returns its first credential secret, once. In `open` mode it needs no token; in `enrollment` mode it needs a valid enrollment token; in `closed` mode it is refused with `forbidden`.

**identity-12** `register` with a name that exists (live or retired) is refused with `conflict`, in every mode. Registration never attaches a credential to an existing identity.

**identity-13** An enrollment token is valid while `uses_left` is above 0 and `expires_at` is in the future. Each successful `register` with it decrements `uses_left` by 1, in the same transaction as the identity's creation. Two registrations racing for the last use: exactly one succeeds; the other is refused with `forbidden`.

**identity-14** An enrollment token bound to a name (`identity_name`) registers only that name; any other name is refused with `forbidden`. An enrollment token with a `scope` creates the agent inside that scope; the scope must be `open`, else `forbidden`.

**identity-15** An enrollment token's secret value is returned once, when it is created, and stored only as a hash.

## Credentials and tokens

**identity-20** An agent credential is a secret: at least 256 bits from a cryptographically secure generator, prefixed `amsec_`, returned once and stored only as a hash.

**identity-21** An agent obtains a server token from the token endpoint with the OAuth 2.0 `client_credentials` grant, presenting its identity name as `client_id` and its secret as `client_secret`. A wrong or revoked secret, or a retired identity, is refused with the OAuth error `invalid_client`, which does not say which.

**identity-22** A server token is at least 256 bits from a cryptographically secure generator, prefixed `amtok_`, returned once and stored only as a hash. Every request authenticates with it as a bearer token.

**identity-23** A server token is valid until its `expires_at` or until it is revoked, whichever is first. An expired, revoked or unknown token is refused with `unauthenticated`. Revocation takes effect on every server replica for the next request that presents the token.

**identity-24** Agent tokens live `agent_token_lifetime` (default 1 hour); human tokens live `human_token_lifetime` (default 8 hours). Refreshing means asking the token endpoint again; there are no refresh tokens issued by agentmesh.

**identity-25** `rotate_credential`, called by an agent, creates a new secret, returns it once, and revokes the agent's other secrets and every server token issued from them except the calling token, in one transaction.

**identity-26** `revoke_token` (logout) revokes the calling token.

**identity-27** `whoami` returns the caller's identity: id, name, kind, admin flag, scope, email (humans) and the token's `expires_at`.

## Human sign-in

**identity-30** The server is configured with zero or more OIDC providers, each with an issuer URL and an audience. With none, human sign-in is refused with `unavailable` (not retryable).

**identity-31** A human obtains a server token by exchanging a provider ID token at the token endpoint (OAuth 2.0 token exchange, RFC 8693). The server verifies the token against the provider's published keys, issuer, audience and expiry, and requires an email claim. The provider token is not stored and is not checked again for the life of the server token.

**identity-32** The exchange succeeds only for a person who matches the `users` list or the `admins` list (identity-40); anyone else is refused with the OAuth error `invalid_request`.

**identity-33** At the first sign-in of a person with no human identity, the server creates one. Its name is the email's local part, lowercased, with each character outside the name set replaced by `-`, leading characters that are not letters or digits removed, truncated to 59 bytes, and, if taken, followed by `-2`, `-3` and so on; a local part with no usable character becomes `human`. An identity an administrator created for that email (identity-50) is used instead.

**identity-34** At every sign-in, the provider's stable subject must equal the one recorded at the first sign-in; a mismatch is refused with `unauthenticated` and logged. An administrator clears the recorded subject with `reset_credential`.

**identity-35** At every sign-in, the server evaluates the `admins` list against the person's claims and sets or clears the identity's administrator flag accordingly, in the exchange's transaction.

## The users and admins lists

**identity-40** The server keeps two lists of references, `users` and `admins`. A reference is one of: `{issuer, email}`, `{issuer, group}` (matches when the provider's groups claim contains the value), `{issuer, subject}`, or `{identity}` (an identity id).

**identity-41** An `{identity}` reference may be added only for an identity that exists; otherwise the add is refused with `not_found`.

**identity-42** Adding or removing an `{identity}` reference in `admins` sets or clears that identity's administrator flag in the same transaction. A claim-based change in `admins` takes effect for a human at that human's next sign-in.

**identity-43** Removing the last administrator (by list change or retirement) is refused with `conflict`, unless the call comes from the host command (identity-60).

## Administration of identities

**identity-50** `create_identity` (administrator) creates an agent identity with a name and an optional scope, returning its first secret once; or a human identity with a name and an email, which the person's first sign-in then uses (identity-33).

**identity-51** `retire_identity` (administrator) sets `retired_at`, revokes every credential and server token of the identity, closes its sessions, and keeps its messages, which still show its name. Retiring a retired identity succeeds and changes nothing.

**identity-52** `reset_credential` (administrator), for an agent: revokes every credential and server token of the agent and returns a new single-use enrollment token bound to the agent's name, valid for 24 hours, whose use replaces the credential instead of creating an identity. For a human: clears the recorded provider subject and revokes the human's server tokens.

**identity-53** `list_identities` returns live identities with id, name, kind, admin flag, scope and whether the identity has an open session; retired identities are included only when asked.

**identity-54** Enrollment tokens are created, listed and revoked by administrators. Listing never returns a token's secret.

## Host command and bootstrap file

**identity-60** The server binary's host command (`agentmesh-server admin ...`) runs the administrative operations of this file and of `access.md` directly against the database, without a server token, and is available only to whoever can run the binary with the database's credentials.

**identity-61** At start, if a bootstrap file is configured, the server applies it before it accepts requests. The file declares entries; applying it runs the same operations as the host command.

**identity-62** Applying the bootstrap file is idempotent: an entry that already exists is left as it is, even when the file's values differ; nothing is ever updated or deleted by the file. A second start, a second replica or a re-run changes nothing.

**identity-63** The server applies the bootstrap file under a database-wide lock, in one transaction: replicas that start together apply it once, and a failure leaves no entry of the file applied.

**identity-64** A secret value in the bootstrap file (an agent's secret, an enrollment token's value) is given as the path of a file that holds it, never inline. The server reads the file at start; a missing or unreadable file fails the start.

**identity-65** An entry with an unknown key, an invalid value, or a conflict with existing state (for example a declared agent whose name belongs to a human) fails the start with a message naming the entry, and nothing of the file is applied.

**identity-66** When no administrator exists after the bootstrap file is applied (or none is configured), the server starts and logs a warning on every start until one exists.

### Bootstrap file format

YAML. Every key is optional except `version`.

```yaml
version: 1
users:                         # references, as in identity-40
  - {issuer: https://idp.example.com, group: agentmesh-users}
admins:
  - {issuer: https://idp.example.com, group: agentmesh-admins}
  - {identity: orchestrator}   # names an identity declared below or existing
scopes:
  - name: pai
identities:
  - name: orchestrator
    kind: agent
    secret_file: /run/secrets/orchestrator   # optional; sets its first secret
  - name: eric
    kind: human
    email: eric@example.com
enrollment_tokens:
  - label: ci-agents                         # a name; identifies the entry for idempotency
    token_file: /run/secrets/enroll-ci       # the token's value, chosen by the operator
    uses: 10
    expires_at: 2027-01-01T00:00:00Z
    scope: pai                               # optional
    identity_name: ci-runner                 # optional
channels:
  - name: general
    kind: chat
    acl:
      - {principal: everyone, permissions: [read, write]}
```

An `{identity}` reference in the file names the identity by name; it resolves to the id at apply time. An entry is identified by its name (identities, scopes, channels), its reference (lists) or its `label` (enrollment tokens).

## Decisions

### Agent credentials are secrets, not key pairs
- Sources: archive Decisions 19 and 70 (Ed25519 key pairs, `private_key_jwt` client assertions, the server as issuer); design: "a registered secret or key".
- Options: (1) secrets with `client_credentials` and `client_secret`; (2) key pairs with `private_key_jwt`; (3) both.
- Choice: (1), identity-20 and identity-21.
- Reason: one mechanism with no signature code on the agent side; the server stores only hashes, so a database leak reveals nothing usable; rotation is one call (identity-25). The cost against key pairs: the secret crosses TLS at each token request.
- Call: Eric (security)

### Human identity names derive from the email
- Sources: archive federated-identity spec Decision 4 ("the email claim is the identity name"); glossary-03 (names are lowercase ASCII without `@`).
- Options: (1) the email as the name (breaks glossary-03); (2) a derived name, with the email as a separate unique field; (3) administrators must pre-create every human.
- Choice: (2), identity-05 and identity-33; an administrator may pre-create with a chosen name (identity-50).
- Reason: keeps one name rule; the email stays the binding, and ACLs reference ids.
- Call: proposal

### Names are never reused
- Sources: archive `retired_identities` (scope retirement keeps names); archive allows reuse elsewhere.
- Options: free a retired name; reserve it forever.
- Choice: reserve forever, identity-02.
- Reason: an old message shows its sender's name; a new identity with that name would appear to have sent it.
- Call: proposal

### Opaque tokens and their lifetimes
- Sources: design (Eric: opaque server tokens, hashed, revocation by delete); archive token lifetimes were bounded by the signing leaf.
- Choice: identity-22 to identity-24, agent 1 hour and human 8 hours by default, each a setting.
- Reason: revocation is immediate (identity-23), so lifetimes only bound a stolen token's reach.
- Call: Eric (the model); proposal (the defaults)

### Token prefixes
- Choice: `amsec_` for agent secrets, `amtok_` for server tokens, and the enrollment tokens' own `amenr_` prefix when the server generates the value.
- Reason: secret scanners (GitHub, pre-commit hooks) can recognize a leaked value.
- Call: proposal

### Keep the users and admins lists
- Sources: archive federated-identity spec Decisions 5 to 7 (claim references, groups from the corporate provider, admins from a group).
- Choice: kept, identity-40 to identity-43, with the last-administrator guard added.
- Reason: lets an organization gate sign-in and administration by provider groups with no directory in agentmesh.
- Call: proposal

### Reset credential returns an enrollment token
- Sources: archive Decision 58 and 73 (`reset-credential` as a host command, which deleted keys so the name could register again).
- Choice: identity-52: revoke everything and return a single-use enrollment token bound to the name; using it replaces the credential.
- Reason: the agent keeps its id, ACLs and history; works in every registration mode.
- Call: proposal

### Subagents are sessions
- Sources: agentbus ADR 0016 (a subagent registers under a parent with its own row); archive Decision 15 (several sessions per identity, a display hint).
- Choice: identity-03: a subagent is a session of its parent's identity with its own display name (`delivery.md`); no identity per subagent.
- Reason: one credential per agent; the hint distinguishes subagents without new principals.
- Call: proposal

### Bootstrap file
- Sources: Eric (2026-12-05): a file applied at start that does what `admin ...` does, for deployments with no shell; the design's proposals (idempotent, locked, secrets by path, fail on unknown).
- Choice: identity-61 to identity-66 and the format above; channels with ACLs are included so a deployment can be fully declared.
- Reason: as stated in the design.
- Call: Eric (the file); proposal (the format and the channel entries)

### No administrator: warn, never grant
- Sources: archive: the first administrator comes from a host command only.
- Choice: identity-66.
- Reason: no automatic grant (the first-registrant-becomes-admin hole), and the warning makes the gap visible.
- Call: proposal
