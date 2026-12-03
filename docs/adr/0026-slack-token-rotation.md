# ADR 0026: Slack bridge token rotation

Status: Accepted 2026-12-03 (issue #23; see the decisions at the end). The design brief follows; nothing is built.

## Context

The bridge reads two static token files at start and requires an `xoxb-` bot token. A Slack app with rotation on issues a 12-hour access token and a single-use refresh token (each refresh returns a new refresh token; the old one dies after a short grace period). Constraints from the issue: the refresh token cannot live in a read-only file, replicas must not consume one refresh token twice, a client secret becomes a setting, the Store would hold a Slack credential (as `signing_keys` did), and the refresh call must pass through the `internal/slackapi` port.

## Decisions needed (design brief under `docs/superpowers/specs/` and an ADR 0009 addendum follow the answers)

1. Storage of the token pair: a Store row written in the transaction that consumes the old refresh token (option A, recommended: durable, shared by replicas, the same trade-off the issue states as "database read access equals the administrator flag"), or a mounted file the single refresher rewrites (option B: no credential in the database, but replicas on separate hosts cannot share it).
2. Refresher election: the holder of the `slack-bridge` Store lock (option A, recommended: no new lock) or a dedicated lock.
3. Bootstrap: a host command that seeds the row (A, recommended) or a token file read once when the row is empty.
4. Does the `xapp-` Socket Mode token rotate? The Slack docs say app-level tokens may; this must be confirmed against a real app before design is frozen.
5. Failure states: keep serving until the access token expires, then `unavailable` (retryable) with a health entry; `invalid_refresh_token` is not retryable and needs the operator. Confirm.
6. Refresh margin ahead of expiry (for example one hour).

## Consequences

Schema goes into `0001_initial.sql` in place on both engines (pre-release rule). `slackfake` gains expiry and refresh-token rotation. Setup and recovery text goes into `docs/ops/slack-bridge.md`.

## Eric's decisions of 2026-12-03

1. Storage: a Store row written in the transaction that consumes the old refresh token.
2. Refresher: the holder of the `slack-bridge` Store lock.
3. Bootstrap: a host command seeds the row.
4. The `xapp-` token is treated as static; confirm against a real Slack app before the design brief is frozen.
5. Failure states confirmed as proposed.
6. Refresh margin: one hour before expiry.

The design brief and the ADR 0009 addendum follow.
