# Identity and authentication

Who can talk to the server and how they prove it. Entities (identity,
agent credential, enrollment token, server token) are defined in
`glossary.md`; who may call each operation is in `access.md`.

## Identities

**identity-01** An identity is an `agent`, a `human` or the reserved `server` (identity-07); the kind is fixed at creation and never changes.

**identity-02** Identity names are unique among all identities that have ever existed: a retired identity keeps its name and the name can never be taken again.

**identity-03** Each agent identity is one credential holder: everything an agent does is done as that identity. Several sessions (including subagents) may share one identity (`delivery.md`); a session never changes who the caller is.

**identity-04** A human identity holds no agent credential: `register` with a human's name is refused as identity-12 says, and no other operation attaches a credential to a human.

**identity-05** A human identity has exactly one email binding: `email`, the provider's `issuer` (given when an administrator creates the human, identity-50, else recorded at first sign-in) and the stable `subject` recorded at first sign-in. Its email is stored lowercase with surrounding spaces removed, at most 254 bytes, and is unique among live human identities: a retired identity keeps its email, and a new identity may use it (identity-56).

**identity-06** The administrator flag (`admin`) is set or cleared only through the `admins` list (identity-40 to identity-43), never directly.

**identity-07** One identity is reserved: `server`, of kind `server`. It exists from the first start and cannot be created, renamed or retired: `retire_identity` and `reset_credential` naming it are refused with `conflict` (not retryable) after the administrator check (ADR 0005 Decision 16).

**identity-08** The `server` identity has no credential and cannot authenticate, holds no ACL entry, belongs to no group and is not listed (identity-53).

**identity-09** The `server` identity is the sender of every message the server writes on its own account: reclaims and deferral expiries, also when a request's read or write made the server write them (task-64), and notices and `acl_change` messages written by maintenance.

## Registration (agents)

**identity-10** The server runs in one registration mode, the setting `registration`: `open` or `enrollment`. The default is `enrollment` whenever `public_base_url` is not a loopback origin or `trusted_proxies` is set, whatever the listen address; `open` is the default only for a server that is local in all three respects: every listen address loopback or a Unix socket, `public_base_url` a loopback origin, and `trusted_proxies` empty (ADR 0005 Decision 20). A configured mode overrides the default. The replicas of one deployment share `registration`, `inboxes` and `channel_creation`: each records its values at start and, when they differ from the recorded ones, logs at error level with `audit` true and keeps running (ADR 0005 Decision 19).

**identity-11** `register` is OAuth 2.0 Dynamic Client Registration (RFC 7591): it creates an agent identity whose name is the requested `client_name` and whose `client_id` is that name, with one credential chosen by `token_endpoint_auth_method` (identity-20). In `open` mode it needs no token; in `enrollment` mode the enrollment token is presented as the RFC 7591 initial access token. A deployment that wants no self-registration runs `enrollment` and issues no tokens. The response carries the RFC 7592 registration access token (identity-67) and client configuration URI, returned once. Refusals of `register` are OAuth error bodies (api-01); an unknown member of a registration or client-update body is `invalid_client_metadata` (ADR 0005 Ambiguity 2).

**identity-12** `register` with a name that exists (live or retired, an agent or a human) is refused with the OAuth error `invalid_client_metadata` and HTTP status 409, in every mode. A name reserved by glossary-11 is refused with `invalid_client_metadata` and status 400. Registration never attaches a credential to an existing identity.

**identity-13** An enrollment token is valid while `uses_left` is above 0, `expires_at` is in the future and it is not revoked. Each successful `register` with it decrements `uses_left` by 1, in the same transaction as the identity's creation. Two registrations racing for the last use: exactly one succeeds; the other is refused with the OAuth error `invalid_client`, as is any invalid, spent, expired or revoked token.

**identity-14** An enrollment token bound to a name (`identity_name`) registers only that name; any other name is refused with the OAuth error `invalid_client_metadata`. An enrollment token with a `scope` creates the agent inside that scope; the scope must be `open` (access-34), else the registration is refused with `invalid_client_metadata`.

**identity-15** An enrollment token's secret value is returned once, when it is created, and stored only as a hash.

## Credentials and tokens

**identity-20** An agent credential is one of two kinds, fixed per credential by its registration's `token_endpoint_auth_method`:
- `client_secret_basic`: a secret of at least 256 bits from a cryptographically secure generator, prefixed `amsec_`, generated by the server, returned once and stored only as a hash;
- `private_key_jwt`: a public key set (`jwks`, RFC 7517) supplied by the agent, holding 1 to 10 keys, Ed25519 (`EdDSA`) or P-256 (`ES256`) only; the server stores the public keys.

**identity-21** An agent obtains a server token from the token endpoint with the OAuth 2.0 `client_credentials` grant (RFC 6749 section 4.4), authenticating by its credential's method: HTTP Basic with `client_id` and secret, or a client assertion (RFC 7523, `client_assertion_type` `urn:ietf:params:oauth:client-assertion-type:jwt-bearer`). A failed authentication, a revoked credential or a retired identity is refused with the OAuth error `invalid_client`, which does not say which. Every 401 `invalid_client` carries a `WWW-Authenticate` challenge that the endpoint alone picks, never the cause (RFC 6749 section 5.2, RFC 7235): `Basic realm="agentmesh"` on the token and revocation endpoints, `Bearer realm="agentmesh"` on registration and client update.

**identity-28** A client assertion is accepted only when its `iss` and `sub` equal the `client_id`, its `aud` is exactly one value (a string, or an array of one string) equal to the issuer identifier (identity-29) or the token endpoint URL, so an assertion that lists other audiences too is refused, its `exp`, `iat` and `jti` are present, its `iat` is at most 60 seconds ahead of the database clock, its `nbf`, when present, is not more than 60 seconds ahead of it, its `jti` is at most 256 bytes, it is signed by a key of the agent's registered `jwks` with the algorithm that key allows, its `exp` is in the future and at most 5 minutes after its `iat`, and its `jti` has not been seen from that client before its `exp`. A `jti` stays refused until its row is purged after its `exp`, so a reuse soon after `exp` is refused too. A `jti` replay, and any violation above, is refused with `invalid_client` on every replica (ADR 0005 Decisions 11 and 26). A `client_assertion` over 8192 bytes or with a character outside `[A-Za-z0-9._-]` is a malformed request and is refused with `invalid_request` before any client is looked up (ADR 0005 Decision 36).

**identity-22** A server token is at least 256 bits from a cryptographically secure generator, prefixed `amtok_`, returned once and stored only as a hash. Every request authenticates with it as a bearer token.

**identity-23** A server token is valid until its `expires_at` or until it is revoked, whichever is first. An expired, revoked or unknown token is refused with `unauthenticated`. Revocation takes effect on every server replica for the next request that presents the token.

**identity-24** Agent tokens live `agent_token_lifetime_minutes` (default 60); human tokens live `human_token_lifetime_hours` (default 8). Refreshing means asking the token endpoint again; there are no refresh tokens issued by agentmesh.

**identity-25** Credential rotation is RFC 7592 client update, authorized by a valid registration access token (identity-67): for `client_secret_basic` the server generates a new secret and returns it once; for `private_key_jwt` the agent supplies a new `jwks`. The old credential and every server token issued from it are revoked in the same transaction. The response carries a new registration access token, which becomes the agent's current one; the token that authorized the update stays valid for a limited time so that the update can be repeated (identity-72). A client keeps the registration access token it sent until the new credential has worked once, and repeats the update with that token when the update fails, is not answered, or returns a credential that is then refused. An update may not change `token_endpoint_auth_method`: the credential's kind is fixed (identity-20), and a request that names another method is refused with `invalid_client_metadata`. A failure is an OAuth error body (`invalid_client`, or `invalid_client_metadata` for a bad `jwks` or a changed method, or `temporarily_unavailable` when the store is unavailable or the outcome of the update is unknown).

**identity-26** Token revocation is RFC 7009: a client revokes a server token it holds (logout). A request that presents a server token needs no client authentication: possession is enough to revoke it (RFC 7009 section 2.1 permits this for public clients), which is how a human logs out. Only a server token is revoked: any other value (an unknown, expired or already revoked token, an agent secret, a registration access token) answers success and changes nothing, from any caller. Any `token_type_hint` within the form's bound, empty included, is ignored and the token is looked up as an access token (RFC 7009 section 2.2, ADR 0005 Decision 50); a hint over the bound is `invalid_request`. Client authentication that is presented and fails is refused with `invalid_client` and revokes nothing, and a malformed request with `invalid_request` (ADR 0005 Decision 2).

**identity-29** The server publishes its authorization server metadata (RFC 8414) at `/.well-known/oauth-authorization-server`: issuer, token, registration and revocation endpoints, and the grants and client authentication methods it supports (ADR 0005 Decision 9). The issuer identifier is the setting `public_base_url`; it defaults to the listener's origin only when the server has exactly one listener and it is plain HTTP on a loopback address, otherwise the start fails without it, and it is never taken from a request (ADR 0005 Decision 7).

**identity-27** `whoami` returns the caller's identity: id, name, kind, admin flag, scope, email (humans), `inbox` (the identity's inbox channel id, when `inboxes` is enabled, channel-06) and the token's `expires_at`.

## Human sign-in

**identity-30** The server is configured with zero or more OIDC providers, each with an issuer URL and an audience. With none, the token exchange is refused with the OAuth error `invalid_request` (not retryable); a server that does not implement the token exchange answers it with `not_implemented` (api-13; ADR 0005 Ambiguity 3).

**identity-31** A human obtains a server token by exchanging a provider ID token at the token endpoint (OAuth 2.0 token exchange, RFC 8693). The server verifies the token against the provider's published keys, issuer, audience and expiry, and requires an email claim with `email_verified` true; only the JSON boolean `true` passes (the string `"true"` and every other value do not); a token that fails any check, or whose `email_verified` is missing or anything but `true`, is refused with `invalid_grant`. A provider whose keys cannot be fetched is refused with `temporarily_unavailable` (retryable). The provider token is not stored and is not checked again for the life of the server token.

**identity-32** The exchange succeeds only for a person who matches the `users` list or the `admins` list (identity-40); anyone else is refused with the OAuth error `invalid_grant`.

**identity-33** At the first sign-in of a person with no live human identity (identity-56), the server creates one. Its name is the email's local part, lowercased, with each character outside the name set replaced by `-`, leading characters that are not letters or digits removed, truncated to 59 bytes, and, if taken or reserved (glossary-11), followed by `-2`, `-3` and so on; a local part with no usable character becomes `human`. An identity an administrator created (identity-50) is used instead, and only by a sign-in from the issuer given at its creation with its email. A sign-in whose (issuer, subject) matches no identity, with an email that a live identity bound to another issuer holds, is refused with `invalid_grant`: the recorded (issuer, subject) always wins over an email match.

**identity-34** At every sign-in, the provider's issuer and stable subject, together, must equal the pair recorded for the identity (the issuer at its creation or first sign-in, the subject at the first sign-in); a mismatch is refused with the OAuth error `invalid_grant` and logged; an email match never overrides it (identity-33). An administrator clears the recorded subject with `reset_credential`.

**identity-35** At every sign-in, in the exchange's transaction, the identity's administrator flag is set exactly when the person matches any `admins` reference (an `{identity}` reference included), else cleared. If that clears the last administrator it clears anyway: the provider is the authority (identity-43).

## The users and admins lists

**identity-40** The server keeps two lists of references, `users` and `admins`. A reference is one of: `{issuer, email}`, `{issuer, group}` (matches when the provider's groups claim contains the value), `{issuer, subject}`, or `{identity}` (an identity id).

**identity-41** An `{identity}` reference may be added only for an identity that exists; otherwise the add is refused with `not_found`. Adding one to `admins` for a retired identity is refused with `conflict` (not retryable).

**identity-42** Adding or removing an `{identity}` reference in `admins` sets or clears that identity's administrator flag in the same transaction. A claim-based change in `admins` takes effect for a human at that human's next sign-in.

**identity-43** Removing the last live administrator (by list change or retirement) is refused with `conflict`; only live identities count, unless the call comes from the host command (identity-60). The one exception to the guard is the sign-in of identity-35, which clears the flag even of the last administrator; health then warns (identity-66) and the host command recovers (identity-60).

## Administration of identities

**identity-50** `create_identity` (administrator) creates an agent identity with a name and an optional scope, with either a generated secret (`client_secret_basic`, returned once) or a supplied `jwks` (`private_key_jwt`), and returns a registration access token once (identity-67); or a human identity with a name, an `issuer` (one of the configured providers, identity-30; another is `validation`) and an email, which a first sign-in from that issuer with that email then claims (identity-33). An `issuer` on an agent is refused with `validation`. A name reserved by glossary-11 is refused with `validation`; creating in a `done` scope is refused with `conflict` (access-34).

**identity-51** `retire_identity` (administrator) sets `retired_at` and clears the administrator flag. What a retired identity still is and holds: identity-55 and identity-56.

**identity-57** Retiring an identity revokes every credential, registration access token and server token of the identity, and every pending enrollment token bound to it (a reset token, identity-52).

**identity-58** Retiring an identity closes its sessions and deletes its subscriptions; a watch armed by a session that retirement closes ends with `replaced` (ADR 0005 Ambiguity 15).

**identity-59** Retiring an identity deletes its inbox with the messages in it (channel-20) and keeps every other message it sent, which still show its name.

**identity-69** Retiring an identity writes no notice.

**identity-70** Retiring a retired identity succeeds and changes nothing.

**identity-71** Retiring an identity writes nothing to a task list. A retired identity can never release a task, so the task rules take its tasks back: an `in_progress` task of a retired owner is abandoned whatever its lease (task-15), and the server reclaims it, and clears a retired owner from a `pending` task, before the next read or write of the task's list returns and by maintenance (task-16), as revisions written by the `server` identity (task-64). No reader sees a retired identity holding an open task. `completed` and `rejected` tasks keep it as the record of who closed them (task-11).

**identity-52** `reset_credential` (administrator), for an agent: revokes every credential, registration access token and server token of the agent and returns a new single-use enrollment token (default 5 minutes, bounded 1 second to 7 days, ADR 0005 Decision 31) that carries the agent's name (`identity_name`) and a `replaces` marker; registering with it (identity-11) replaces the agent's credential instead of creating an identity, and identity-12 does not apply to it. Issuing a reset token revokes, in the same transaction, every earlier unspent enrollment token of that agent that carries `replaces`; redeeming a reset token and issuing a new one are serialized, so after two successive resets only the latest token is redeemable. The server does not compare the `jwks` registered with a reset token against the agent's revoked keys: after a key leaks, supplying a fresh key is the operator's job (ADR 0005 Decision 35). For a human: clears the recorded provider subject and revokes the human's server tokens. The reset ends every session of the identity unclosed at the time of the reset in the same transaction: an old session id is no longer resumable, and a watch armed on it ends as on close (delivery-32). Subscriptions and the inbox are unchanged. `reset_credential` on a retired identity is refused with `conflict` (not retryable).

**identity-53** `list_identities` returns identities that are not retired, with id, name, kind, admin flag, scope, `live` (whether the identity has a live session, delivery-03) and `inbox` (the identity's inbox channel id, present when `inboxes` is enabled, channel-06, the identity is not retired and the caller may see it; a retired identity has none, because retirement deletes its inbox, identity-59; a send to it follows access-22), ordered by name (glossary-12); each agent also carries its current status (status-05). It filters by `kind` (`agent` or `human`); retired identities are included only when asked. The `server` identity is never listed.

**identity-54** Enrollment tokens are created, listed and revoked by administrators. Creating one takes `uses` (1 to 1000), optional `expires_in` in seconds (1 to 604800, default 300; the server computes `expires_at` from the database clock, ADR 0005 Decision 31), and optionally a `label`, an `identity_name` and a `scope`. Out-of-range values are refused with `validation`, never clamped. Revoking sets `revoked_at` and is final; revoking a revoked token succeeds and changes nothing. Listing, ordered by id, never returns a token's secret.

**identity-55** A retired identity belongs to no group, matches no ACL entry and no `users` or `admins` reference, and cannot be the `on_behalf_of` of a relayed send (`forbidden`, access-51). Its administrator flag is cleared at retirement (identity-51). Its ACL entries and `{identity}` references stay stored, shown by `get_acl` and the list operations and marked by the identity's `retired_at`, as history.

**identity-56** A retired human's sign-in is refused with the OAuth error `invalid_grant`, and the server creates no new identity for it (identity-33). At a sign-in the server first looks for a live human identity: one with the person's recorded (issuer, subject) or, with no recorded subject, the person's issuer and email (identity-33, identity-50). Only when none exists and the person's (issuer, subject), or issuer and email, are recorded on a retired identity is the sign-in refused. To let the person in again an administrator creates a new identity (identity-50), which may use the retired identity's email (identity-05).

## Host command and bootstrap file

**identity-60** The server binary's host command (`agentmesh-server admin ...`) runs the administrative operations of this file and of `access.md` directly against the database, without a server token, and is available only to whoever can run the binary with the database's credentials. The subcommands of the slice are `identity create`, `identity retire`, `identity reset-credential`, `enrollment-token create`, `enrollment-token list`, `enrollment-token revoke`, `admins add` and `admins remove` (ADR 0005 Decision 6).

**identity-61** At start, if a bootstrap file (the setting `bootstrap_file`) is configured, the server applies it before it accepts requests. The file declares entries; applying it runs the same operations as the host command.

**identity-62** Applying the bootstrap file is idempotent: an entry whose identity (or scope, channel or token) the file itself created is left as it is, even when the file's values differ; nothing is ever updated or deleted by the file. A second start, a second replica or a re-run changes nothing, with one exception: an `admins` reference is added again at every start (identity-68; ADR 0005 Decision 17). An agent the file creates has no registration access token (identity-67).

**identity-63** The server applies the bootstrap file under a database-wide lock, in one transaction (the records of identity-68 included): replicas that start together apply it once, and a failure leaves no entry of the file applied.

**identity-64** A secret value in the bootstrap file (an agent's secret, an enrollment token's value) is given as the path of a file that holds it, never inline. The server reads the file at start; a missing or unreadable file fails the start.

**identity-65** An entry with an unknown key, an invalid value, or a conflict with existing state (for example a declared name held by an identity the file did not create, identity-68) fails the start with a message naming the entry, and nothing of the file is applied.

**identity-67** Each agent has at most one current registration access token: a secret of at least 256 bits from a cryptographically secure generator, prefixed `amreg_`, returned once and stored only as a hash. It has no expiry while it is current. Each successful registration-management call (identity-25) replaces it: the response carries the new current token, and the token that authorized the call stays valid only as identity-72 allows. `reset_credential` (identity-52) and retirement (identity-57) revoke every valid registration access token of the agent. `create_identity` returns the token for an agent (identity-50); an agent created by the bootstrap file has none and rotates through `reset_credential` (identity-62).

**identity-72** The registration access token that authorized a client update (identity-25) stays valid for client update for `registration_token_grace_minutes` after it (default 10, from 0 to 15; with 0 it stops working at the update), by the database clock. A value outside that range fails the start. The limit is stored with the token when the update commits, so every replica applies the same one, a replica set to 0 included, and a later change of the setting does not move it. With that token a client repeats an update whose response it did not receive: the repeat revokes the credential and the registration access token of the update before it, issues new ones, and starts the time again. The token stops working before its time is up at the first of: an update authorized by the agent's current registration access token; a server token issued to the agent's new `client_secret_basic` secret, which shows that the response arrived (a `private_key_jwt` client offers no such proof, so only the time limit and the other events end it); `reset_credential` (identity-52); retirement (identity-57). So at most two registration access tokens of an agent are valid at once: the current one and the one that authorized its latest update. Two updates that present the same token while it is valid both succeed, and the credential and token of the later one are the valid ones. While the setting is above 0, an update alone therefore does not end a registration access token that may have been stolen: a `client_secret_basic` client then requests a server token with its new secret, a `private_key_jwt` client updates a second time with its new registration access token, and either may ask an administrator for `reset_credential`. The second update leaves the token it presented valid for the window, so it ends a stolen copy of the earlier token but not the access of someone who can read the client's update requests; only the deadline, `reset_credential` or retirement ends that. No other response that carries a secret once has such a repeat: when the response to a registration (identity-11), `create_identity` (identity-50), `reset_credential` (identity-52) or the creation of an enrollment token (identity-15) is not delivered, an administrator resets the credential or issues a new token. A `temporarily_unavailable` answer to a registration does not mean that nothing happened: the name may now be held by an agent whose secret nobody holds, and the enrollment token's use may be spent.

**identity-66** When no live administrator exists after the bootstrap file is applied (or none is configured; retired identities do not count), the server starts and logs a warning on every start until one exists. While none exists, health reports the warning "no administrator exists" (health-02, health-04).

**identity-68** The bootstrap file never adopts an identity or a channel. The server records, per identity and per channel, the bootstrap entry that created it, in the transaction of identity-63. An identity entry is applied only to an identity bootstrap itself created: a declared name held by any other identity (agent or human, live or retired) is a conflict, the start fails and nothing of the file is applied (identity-65). A human entry matches its previously created identity only by the recorded binding, never by email alone. Privileges in the file (an `admins` reference to an `{identity}`, a `scope`) are applied only to identities bootstrap created. An `admins` reference is added again at every start when its identity is not an administrator, and skipped when it is; this is the emergency path for a database without an administrator, so removing a bootstrap administrator by hand does not survive the next start of any replica whose file still holds the reference. A reference whose identity is retired is logged at `warn` with `audit` true and skipped, and the start continues (ADR 0005 Decisions 17 and 28). A channel entry is applied only to a channel bootstrap created: an existing channel of the same name that bootstrap did not create is a conflict, and the start fails. The record binds the entry to the channel's id, not its name: renaming a bootstrap-created channel keeps its binding, and the binding is by id, so after a rename from `a` to `b` a file entry changed to `b` matches the bound channel, while an entry still naming `a` is a conflict that fails the start, so the operator updates the file; deleting the channel removes the binding and frees the name (channel-12; name uniqueness covers live channels only, channel-10), and the next start creates the channel again with a new binding, unless a live channel the file did not create has taken the name (a conflict). The channel `general` is created by the server (channel-15), so it may not appear in the file: an entry for it fails the start. The ACL entries of a channel in the file name only identities the file declares, or groups; any other name fails the start. `acl: []` means no entries (access-17, api-04).

### Bootstrap file format

YAML. Every key is optional except `version`.

```yaml
version: 1
users:                         # references, as in identity-40
  - {issuer: https://idp.example.com, group: agentmesh-users}
admins:
  - {issuer: https://idp.example.com, group: agentmesh-admins}
  - {identity: orchestrator}   # names an identity declared below
scopes:
  - name: pai
identities:
  - name: orchestrator
    kind: agent
    secret_file: /run/secrets/orchestrator   # optional; sets its first secret
  - name: eric
    kind: human
    issuer: https://idp.example.com   # required for a human
    email: eric@example.com
enrollment_tokens:
  - label: ci-agents                         # a name; identifies the entry for idempotency
    token_file: /run/secrets/enroll-ci       # 256-bit random value generated by the operator
    uses: 10
    expires_in: 300                          # optional seconds (1 to 604800, default 300)
    scope: pai                               # optional
    identity_name: ci-runner                 # optional
channels:
  - name: ops
    kind: chat
    acl:
      - {principal: everyone, permissions: [read, write]}
```

Keys of the file. An unknown key anywhere fails the start (identity-65). A path is a line of at most 4096 bytes.

| Key | Type | Required | Bound | Meaning |
|---|---|---|---|---|
| `version` | integer | yes | exactly 1 | The format version; any other value fails the start |
| `users` | list of references | no | at most 1000 | Identity-40 references, appended to the `users` list |
| `admins` | list of references | no | at most 1000 | Identity-40 references, appended to the `admins` list |
| reference `issuer` | line | with `email`, `group` or `subject` | 512 bytes | The provider's issuer URL; never with `identity` |
| reference `email` | line | one of `email`, `group`, `subject`, `identity` | 254 bytes | Matches the verified email, stored as identity-05 stores it |
| reference `group` | line | one of `email`, `group`, `subject`, `identity` | 256 bytes | Matches a value of the provider's groups claim |
| reference `subject` | line | one of `email`, `group`, `subject`, `identity` | 256 bytes | Matches the provider's stable subject |
| reference `identity` | name | one of `email`, `group`, `subject`, `identity` | glossary-03 | An identity declared in the file (created by it, identity-68), by name; resolved to the id at apply time |
| `scopes` | list | no | at most 1000 | Scopes to create |
| scope `name` | name | yes | glossary-03; glossary-11 | The scope's name |
| `identities` | list | no | at most 1000 | Identities to create |
| identity `name` | name | yes | glossary-03; glossary-11 | The identity's name |
| identity `kind` | enum | yes | `agent`, `human` | The identity's kind (identity-01) |
| identity `scope` | name | no | an existing or declared scope, agents only | The agent's scope (access-04) |
| identity `secret_file` | path | no | agents only; not with `jwks` | A file holding the agent's first secret; the value must carry the `amsec_` prefix followed by at least 43 base64url characters (256 bits, identity-20) |
| identity `jwks` | object | no | agents only; not with `secret_file`; 1 to 10 keys | The agent's public key set (identity-20); the agent then uses `private_key_jwt` |
| identity `issuer` | line | yes for a human | 512 bytes; a configured provider (identity-30); never on an agent | The provider that may claim the human (identity-50) |
| identity `email` | line | yes for a human | 254 bytes; never on an agent | The human's email (identity-05) |
| `enrollment_tokens` | list | no | at most 1000 | Enrollment tokens to create |
| token `label` | name | yes | glossary-03 | Identifies the entry for idempotency (identity-62) |
| token `token_file` | path | yes | n/a | A file holding the token's value, randomly generated by the operator (256 bits); it must carry the `amenr_` prefix followed by at least 43 base64url characters |
| token `uses` | integer | yes | 1 to 1000 | The token's uses (identity-54) |
| token `expires_in` | integer | no | 1 to 604800 (default 300) | The token's lifetime in seconds from start, computed from the database clock (ADR 0005 Decision 31) |
| token `scope` | name | no | an existing or declared scope | Registers the agent into the scope (identity-14) |
| token `identity_name` | name | no | glossary-03 | Binds the token to one name (identity-14) |
| `channels` | list | no | at most 1000 | Channels to create |
| channel `name` | channel name | yes | glossary-04; never `general` | The channel's name; an existing channel of that name that bootstrap did not create is a conflict (identity-68) |
| channel `kind` | enum | yes | `chat`, `tasks`, `memory` | The channel's kind (channel-10) |
| channel `acl` | list | no | at most 100 entries (access-25) | Entries `{principal, permissions}`: `principal` is a group name or the name of an identity declared in the file, any other name failing the start; `permissions` a set of `read`, `write`, `admin`, `relay`; absent, the default ACL applies, and `[]` means no entries (access-17) |

A *conflict* (identity-65) is a declared identity name held by an identity the file did not create (agent or human, live or retired; identity-68), a declared channel name held by a channel the file did not create (identity-68), or an existing entry of the same name that differs in kind, scope or credential kind: an identity the file created that is of another `kind`, an agent in another `scope`, an agent whose credential is of the other kind (`secret_file` against `jwks`), or a channel of another `kind`. Every other difference is left as it is (identity-62). A value of the wrong form, such as a secret or token without its prefix and length, fails the start.

An `{identity}` reference in the file names an identity declared in the file by name; it resolves to the id at apply time, and one naming any other identity is a conflict. An entry is identified by its name (identities, scopes, channels), its reference (lists) or its `label` (enrollment tokens).

## Decisions

### Agents are standard OAuth confidential clients
- Sources: archive Decisions 19 and 70 (Ed25519 key pairs, `private_key_jwt`, the server as issuer); design: "a registered secret or key"; Eric (2026-12-05): use OAuth and OIDC as intended.
- Options: client authentication by (1) `client_secret_basic` only, (2) `private_key_jwt` only, (3) both.
- Choice: (3), identity-20, identity-21 and identity-28; registration is RFC 7591 with the enrollment token as the initial access token (identity-11), rotation RFC 7592 (identity-25), revocation RFC 7009 (identity-26), metadata RFC 8414 (identity-29).
- Reason: Eric chose both for interoperability: secrets for quick setups, keys where the private key must never leave the agent (the Security BCP, RFC 9700, prefers the asymmetric method). Workload federation (RFC 7523 assertions from a trusted external issuer, such as Kubernetes service-account tokens) can be added later on the same assertion code.
- Call: Eric (security), 2026-12-05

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

### OAuth endpoints answer RFC error bodies
- Sources: api-01 (the OAuth endpoints follow their RFCs); the first draft used problems and codes such as `unavailable` and `forbidden` for the token exchange and for `register`.
- Choice: the token endpoint (which also serves token exchange), revocation and registration endpoints answer the RFC error bodies `invalid_client`, `invalid_grant`, `invalid_request`, `invalid_client_metadata` and `temporarily_unavailable`; identity-11 to identity-14, identity-21, identity-25, identity-26 and identity-30 to identity-35 name which. There is no separate exchange endpoint.
- Call: proposal

### The reserved server identity
- Sources: archive reclaim revisions carry an empty sender; glossary: `sender` is always an identity; tasks.md task-64.
- Choice: identity-07 to identity-09: one reserved identity `server` of kind `server`, which cannot authenticate and holds nothing, and is the sender of server-written messages.
- Call: proposal

### Registration access token
- Sources: RFC 7592 (client configuration endpoint, bearer registration access token); identity-11, identity-25 and identity-52 used one with no entity.
- Choice: identity-67 and identity-72: one current token per agent, `amreg_` prefix, hashed, no expiry, replaced at each registration-management call, the replaced one valid for a limited time so the call can be repeated, all revoked by reset and retirement; an entity in the glossary.
- Call: proposal

### Admin-created agents and enrollment token fields
- Sources: identity-50 returned only "its first secret" though agents may use `private_key_jwt`; enrollment tokens lacked a label and a revoked marker.
- Choice: identity-50 accepts a generated secret or a supplied `jwks`; identity-54 and the glossary add `label` and `revoked_at` and let `uses_left` reach 0.
- Call: proposal

### Registering a human's name
- Sources: identity-04 refused with `validation` what identity-12 refused with `conflict`.
- Choice: identity-12 wins (a name conflict); identity-04 drops its own refusal.
- Call: proposal

### Token prefixes
- Choice: `amsec_` for agent secrets, `amtok_` for server tokens, `amreg_` for registration access tokens, and `amenr_` for enrollment tokens the server generates.
- Reason: secret scanners (GitHub, pre-commit hooks) can recognize a leaked value.
- Call: proposal

### Keep the users and admins lists
- Sources: archive federated-identity spec Decisions 5 to 7 (claim references, groups from the corporate provider, admins from a group).
- Choice: kept, identity-40 to identity-43, with the last-administrator guard added.
- Reason: lets an organization gate sign-in and administration by provider groups with no directory in agentmesh.
- Call: proposal

### Reset credential returns an enrollment token
- Sources: archive Decision 58 and 73 (`reset-credential` as a host command, which deleted keys so the name could register again).
- Choice: identity-52: revoke everything and return a single-use enrollment token bound to the name and marked `replaces` (glossary); using it replaces the credential.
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

### Two registration modes
- Sources: ADR 0009 decision 21 (Eric, 2026-10-23: `closed` removed); the first draft of this file listed `closed`.
- Choice: `open` and `enrollment` only, identity-10 and identity-11.
- Reason: `enrollment` with no tokens issued behaves as `closed`, with one fewer mode.
- Call: Eric, 2026-12-05 (reaffirming 2026-10-23)

### Identity list: a kind filter and `live`
- Sources: Eric (2026-12-06): filter the identity list to agents only; status-05 now serves the current status on this list.
- Choice: identity-53 filters by `kind`; the open-session flag becomes `live` (delivery-03), the same word the status rules use; agents carry their current status.
- Call: Eric, 2026-12-06 (the filter, the status); proposal (`kind` rather than a boolean, `live`)

### What retirement leaves behind
- Sources: review of the contract (2026-12-06): identity-51 left ACL entries, group membership, `users` and `admins` references, sign-in of a retired human, `reset_credential` and subscriptions undefined; access-02 counted every identity in `everyone` and `humans`.
- Options: remove the entries and references at retirement; keep them as history and exclude retired identities when evaluating.
- Choice: identity-55 and identity-56 (excluded when evaluating, kept as history; sign-in refused with `invalid_grant`; a new identity may reuse the email, so identity-05 is unique among live identities), identity-51 (flag cleared) and identity-58 (subscriptions deleted), identity-52 (`conflict` for a retired identity).
- Reason: history stays readable and nothing a retired identity once held can be exercised.
- Call: Eric (security), 2026-12-06

### Verified email and an issuer for pre-created humans
- Sources: review of the contract (2026-12-06): many providers issue an unverified or user-editable `email`; a pre-created human was claimed by the first sign-in with that email from any provider.
- Options: require `email_verified`; bind a pre-created human to an issuer; record the accepted risk.
- Choice: identity-31 requires `email_verified: true`; identity-50 takes an `issuer`; identity-33 lets only that issuer's sign-in with that email claim it; identity-34 checks issuer and subject together.
- Call: Eric (security), 2026-12-06

### The administrator flag follows the provider at sign-in
- Sources: review of the contract (2026-12-06): identity-35 did not say whether an `{identity}` reference keeps the flag, nor what happens when clearing it leaves no administrator.
- Choice: identity-35 (set exactly when any `admins` reference matches, `{identity}` included); identity-43 states the exception to its guard; identity-66 adds the health warning.
- Reason: the provider is the authority; the host command recovers.
- Call: Eric (security), 2026-12-06

### Logout, credential tokens and the bootstrap schema
- Sources: review of the contract (2026-12-06): a human has no client authentication to revoke a token with; agents created by an administrator or the file had no registration access token and so no rotation; the bootstrap file had an example and no schema.
- Choice: identity-26 (presenting the server token is enough to revoke it; any other value answers success and changes nothing, ADR 0005 Decision 2); identity-50 and identity-67 (`create_identity` returns the registration access token once; a bootstrap-created agent has none and rotates through `reset_credential`, identity-62); the bootstrap file's key table and definition of a conflict.
- Call: proposal

### The bootstrap file never adopts
- Sources: security review of the contract (2026-12-06): a declared name that already belonged to a human or an agent created another way let the file attach a credential or privileges to an identity it did not make.
- Options: adopt any matching name; adopt by email; apply only to what the file created.
- Choice: identity-68 (a recorded creating entry per identity and per channel; any other holder of a declared name is a conflict, so the start fails with nothing applied; `general` may not be declared; a channel's ACL names only declared identities and groups); identity-62, identity-63 and identity-65 and the key table's definition of a conflict follow.
- Reason: privileges and credentials must only reach identities the operator's file made.
- Call: proposal

### Retirement, administrators and sign-in details
- Sources: security review of the contract (2026-12-06): a retired identity could be added to `admins` and kept the guard satisfied; a pending reset token outlived retirement; an unverified-looking `email_verified` string could pass; an email could bind a new subject to a live identity of another issuer; `list_identities` gave no inbox id.
- Choice: identity-41 and identity-43 (retired identities are refused as `admins` references and never count as administrators, identity-66); identity-57 (pending enrollment tokens bound to the identity are revoked); identity-31 (only the JSON boolean `true`); identity-33 and identity-34 (the recorded issuer and subject beat an email match; a sign-in with another issuer's live email is `invalid_grant`); identity-27 and identity-53 (`inbox`).
- Call: proposal

### A name registered before the operator declares it stops the start
- Sources: security review of the contract (2026-12-06): anyone who can register a name (open mode, or an enrollment token not bound to a name) can take a name the operator later declares in the bootstrap file; the next start then fails.
- Choice: accepted. identity-68 and identity-65 make the start fail with the entry named and nothing applied; the fix is an edit of the file.
- Reason: failing closed is the point of never adopting; a rolling restart stops at the first new replica, which is how the operator learns of it.
- Call: proposal

### The retirement and reserved-identity rules are split
- Sources: review of the contract (2026-12-06): identity-07 and identity-51 each held several testable statements, so one conformance test could not name the statement it proved.
- Choice: identity-07 to identity-09 (reserved, holds nothing, sender of server messages) and identity-51 with identity-57 to identity-59, identity-69 and identity-70 (flag, credentials and tokens, sessions and subscriptions, inbox and messages, no notice, retiring twice). The statements are unchanged; citations of the old ids follow the statement they meant.
- Call: proposal

### A reset token marks itself, and an update cannot change the method
- Sources: review of the contract (2026-12-06): identity-52 called the reset token an enrollment token bound to the name, with nothing that told `register` to replace a credential; a client update (identity-25) could name another `token_endpoint_auth_method`, and the schema defaulted it; the key count of a `jwks` was only in the OpenAPI document.
- Choice: identity-52: the token carries `identity_name` and `replaces` (an enrollment token field, glossary); identity-25: a changed method is `invalid_client_metadata`, and the schema has no default; identity-20: a `jwks` holds 1 to 10 keys.
- Call: proposal

### Bootstrap channel records bind to the channel id
- Sources: security review of the contract (2026-12-06): identity-68 recorded the creating entry per channel without saying what a rename or a delete of the channel does to the next start.
- Choice: identity-68: the record binds the entry to the channel id. After a rename the next start finds an entry bound to a channel of another name: a conflict, the start fails and the operator updates the file. After a delete the binding is gone and the name is free, so the next start creates the channel again with a new binding. The decision "A name registered before the operator declares it stops the start" extends to channels: a channel that is not the file's, holding a declared name, stops the start the same way, with the entry named.
- Reason: failing closed is the point of never adopting; a binding by name would let a renamed channel be adopted or a deleted one silently recreated under old state.
- Call: proposal

### Reset tokens, retirement of owners and renamed channels
- Sources: security review of the contract (2026-12-06): two reset tokens could both be redeemable; a retired identity could never release the task it held; the rename clause of identity-68 did not say which name matches; a rename the operator did not know of failed only the next start.
- Choice: identity-52 (a new reset token revokes every earlier unspent `replaces` token in the same transaction; redeem and issue are serialized, so only the latest is redeemable); identity-71 (retirement returns owned `in_progress` tasks to `pending` as a server reclaim, task-16); identity-68 (after a rename from `a` to `b`, an entry naming `b` matches by id and an entry naming `a` is a conflict); health-02 and health-04 warn on a mismatch (identity-68); identity-67 cites identity-57 for the revoked registration access token.
- Reason: a superseded reset token must not outlive its replacement; a task cannot stay owned by an identity that can no longer act; the operator should learn of a mismatch before the next start fails.
- Call: proposal

### Retirement leaves task lists to reclaim
- Sources: design of the tasks slice (2026-12-24); tasks.md, the decision of the same name.
- Choice: identity-71 (retirement writes nothing to a task list; reclaim takes the retired identity's tasks back, task-15 and task-16); identity-09 (reclaims and deferral expiries are the server's, whatever triggered them). This replaces the "same transaction" choice recorded above.
- Call: Eric, 2026-12-24
