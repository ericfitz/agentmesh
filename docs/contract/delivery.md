# Delivery

How messages reach the sessions of an identity: sessions, subscriptions,
cursors, receive, acknowledgement, peek and watch. Message order is
`seq` (message-01, message-02).

## Sessions

**delivery-01** Subject to delivery-46 and delivery-47, `open_session` creates a session for the calling identity and returns its id, display name, a resume token (returned once, stored as a hash) and its lease expiry. It takes an optional `hint` (a name), an optional resume token, and an optional `context` (a map of lines, bounded like message `metadata`): the session's default context for the revisions it writes (task-62).

**delivery-02** A session's display name is the identity's name for its first open session, then `<name>-2`, `<name>-3` and so on; with a hint, `<name>/<hint>`, then `<name>/<hint>-2` and so on. The server picks the first that no open or resumable session of the identity holds. The hint never affects access. A display name is unique only among the identity's own open and resumable sessions: it may equal another identity's display name (identity `bob`'s second session `bob-2` and the first session of an identity named `bob-2`), so a client identifies a sender by `sender` (and, on a relayed message, `origin.relayed_by`), never by `display_name` (Eric, 2026-12-18).

**delivery-03** A session's lease runs `session_lease_seconds` (default 60) from its last activity: open, receive, peek, an armed watch, `touch_session`, or a write that names the session (delivery-08). A session whose lease has run out (plus a 5 second skew allowance) is *lapsed*: it is no longer live (`operations.md` shows it offline) but it can be resumed for `session_retention_hours` (default 24) after the lapse. After that, or after `close_session`, it is gone.

**delivery-04** A valid resume token lets the caller resume its live session or, subject to delivery-47, its lapsed session. The session keeps its id, display name, cursors and pending batch. A successful resume issues a new token and invalidates the old one. It ends any armed watch with `replaced` on every replica within 3 seconds (delivery-32). A token belonging to another identity or to a closed, expired or unknown session is ignored. The request then follows the rules for opening a new session. If it succeeds, the response reports `resumed` false.

**delivery-05** `close_session` ends the session at once: its cursors and pending batch are discarded (the identity's acked marks, delivery-21, stay), and its watch, if armed, ends with `replaced`. Closing the caller's lapsed session ends it and prevents resume. Closing an already closed or gone session succeeds (delivery-07).

**delivery-06** Every delivery operation names its session; a session of another identity is `not_found` (access-40).

**delivery-07** A delivery operation other than `open_session` that names a lapsed session of the caller is refused with `session_lapsed`; the client resumes it with its resume token (delivery-04). One that names a gone session is refused with `not_found`. The exception is `close_session`, which ends a lapsed session of the caller and succeeds on a gone session (delivery-05).

**delivery-08** A request to a mutating operation may carry the header `Agentmesh-Session: <session id>` naming one of the caller's own sessions. It applies to every mutating operation except the OAuth endpoints, `open_session` (which creates or resumes the session), and `close_session`, `touch_session`, `receive`, `peek` and `watch`, which name their session in the path. The session id is a selector, not a credential: the bearer token authenticates, and the header only chooses among the sessions of the token's identity. It is checked as the delivery operations check `session_id` (delivery-06, delivery-07): a session of another identity, or one that is gone, is `not_found` (access-40); a lapsed session is `session_lapsed`. A request naming a live session counts as activity on it (delivery-03). `set_status` requires the header (access-41), and its absence is `validation`; on every other operation it is optional. A write without it has no session: the message or revision it writes carries no `session` and no `display_name`, no session default context applies to it (task-62, status-03, delivery-01), and own-message exclusion (delivery-25) does not apply to it, so every session of the identity is delivered it.

**delivery-09** A `receive` racing an `open_session` resume of the same session is serialized with it (api-72) and the resume wins: if the resume commits first, the `receive` proceeds on the resumed session (same id, cursors and pending batch, delivery-04); if the `receive` is evaluated first against a lapsed session, it answers `session_lapsed` (delivery-07), and the client resumes and retries. A `receive` never undoes a resume.

**delivery-46** Each identity can have at most 200 unclosed sessions. Under the identity lock, `open_session` excludes sessions whose retention has ended from the count. A successful request closes them and discards their delivery state. A new session that would exceed the limit is refused with `conflict` (409). No session is evicted. A valid resume uses its existing slot. A client that knows a session id can close that live or lapsed session to free a slot.

**delivery-47** Each replica applies `max_sessions_per_identity` (default 10, range 1 to 100) to the identity's live sessions. The database clock determines when a session lapses, including the allowance in delivery-03. At or above the limit, a fresh open or a resume of a lapsed session returns `conflict` and changes nothing. The refused token stays usable while the session remains resumable. A live session can still resume. Closing a live session or letting it lapse frees a slot. Lowering the setting closes nothing.

## Subscriptions

**delivery-10** Subscriptions belong to the identity, not the session: every session of the identity is delivered the identity's subscribed channels.

**delivery-11** `subscribe` to a channel needs `read` (access table). It takes `from`: `now` (the default; only messages after the subscription) or `oldest` (everything still retained). Subscribing to a subscribed channel succeeds and changes nothing, `from` included.

**delivery-45** Each replica applies `max_subscriptions_per_identity` (default 10, range 1 to 100) to subscriptions to live channels. The identity's own inbox and tag feed do not count. Losing `read` keeps the subscription and its slot (delivery-15). Deleting a channel frees its slot immediately (channel-12). After checking access, `subscribe` to an already subscribed channel still succeeds (delivery-11). At or above the limit, adding a subscription returns `conflict` and changes nothing. Lowering the limit keeps all subscriptions. The identity can still receive and unsubscribe, and can add a subscription once the count falls below the limit.

**delivery-12** An agent's subscribe to a `memory` channel is refused with `validation`; agents are never delivered memory channels through receive, peek or watch, even when they hold `read` (they search instead). Humans may subscribe to memory channels.

**delivery-13** `unsubscribe` removes the subscription and the cursors of every session of the identity on that channel, so a later `subscribe` with `from: oldest` starts again from the oldest retained message. Unsubscribing an unsubscribed channel the identity may see succeeds and changes nothing; for a channel it may not see, `unsubscribe` answers `not_found` unless the identity holds a subscription to it (access-15). An identity that unsubscribes from its own inbox is refused with `conflict` (channel-09).

**delivery-14** An identity is subscribed to its own inbox from its creation, while `inboxes` is enabled (channel-06).

**delivery-15** When an identity loses `read` on a subscribed channel, the subscription stays but nothing more is delivered from that channel, and the cursor stays where it is, until `read` returns; the messages committed in between are delivered then, unless retention removed them. A batch already handed out follows delivery-24: when it is handed out again, the messages of that channel are left out, and acknowledging it does not move the channel's cursor past them. This governs channel subscriptions; delivery-28 governs the tag feed.

## Tag subscriptions

**delivery-16** A tag subscription is a set of 1 to 10 tag patterns that must all match a message's tags. A pattern is a tag, or a tag prefix ending in `*`. An identity may hold up to 32 sets; adding a 33rd is refused with `conflict` (not retryable). A message matching any of them is delivered once.

**delivery-17** Tag subscriptions match only messages of type `chat` on `chat` channels the identity may `read` at the moment of delivery, and never messages on a channel the identity subscribes to directly (those arrive through the channel).

**delivery-18** A tag set matches only messages committed after the set was added. Removing a set and adding it again starts again from that moment.

**delivery-19** A message delivered through a tag subscription carries `matched_tags`: the tags of the sets it satisfied.

## Cursors and acknowledgement

**delivery-20** Each session has one cursor per subscribed channel and one for its tag feed: the highest seq it has acknowledged there.

**delivery-21** Each identity has an *acked mark* per subscribed channel and one for its tag feed: the highest seq any of its sessions has acknowledged there. A new session (not a resume) starts each cursor from the identity's acked mark, or, with none, from where the subscription began (delivery-11), limited by the catch-up window it asks for (delivery-37 to delivery-44).

**delivery-37** `open_session` takes `backlog`: `recent` (the default), `none` or `all`. It applies to a new session only; a resume (delivery-04) restores the session's exact cursors and ignores it.

**delivery-38** With `backlog: recent`, each of the new session's cursors (per subscribed channel, and the tag feed) starts at the latest of: the start of delivery-21; just below the oldest message younger than `catchup_max_age_hours` (default 24); and just below the N most recent messages the session would be delivered there (delivery-43).

**delivery-43** In delivery-38, N is the channel's catch-up bound (delivery-41), or the session's requested `catchup_messages` when that is lower (delivery-42).

**delivery-44** When more messages are eligible than the limit of delivery-38 allows, the most recent ones are delivered and the older ones are skipped.

**delivery-39** With `backlog: none`, every cursor of the new session starts at the newest committed message: only messages committed after the open are delivered. With `backlog: all`, delivery-21 applies with no age limit: everything above the acked marks that retention still holds, up to the channel's catch-up bound (delivery-41) of the most recent.

**delivery-40** Messages a catch-up window skips are reported in the session's first batch on each channel as a gap (delivery-27) with reason `catch_up`, distinct from reason `retention`. Skipping moves only the new session's cursors; the identity's acked marks move when that session acknowledges, as usual. `catchup_max_age_hours` is a server setting.

**delivery-41** A channel's *catch-up bound* is the server setting `catchup_max_messages` (1 to 10000, default 100), or the channel's own `catchup_max_messages` when that is set and lower. A channel admin sets or clears the channel's value (1 to 10000); a value above the server setting is accepted and has no effect while the server setting is lower. The tag feed uses the server setting. No session receives more catch-up messages on a channel than its bound, whatever it asks for.

**delivery-42** `open_session` takes an optional `catchup_messages` (1 to 10000): the session's own limit per channel, applied only when lower than the channel's bound.

**delivery-22** `receive` hands out a *batch*: the next messages above the session's cursors across its subscriptions and tag feed, in seq order, at most `count` (1 to 100, default 20) and at most 1 MiB of messages, except that the first message is always included whatever its size. It returns the batch and a batch token. The server keeps the batch as a list of message ids, and every hand-out builds the messages from current state (delivery-24).

**delivery-23** A session has at most one pending batch. A `receive` without `ack` while a batch is pending hands out the same batch and token again, rebuilt as delivery-24 says; the token is returned even when the rebuilt batch has no messages, so it can always be acknowledged. Only a `receive` with no pending batch and nothing to deliver returns no token. A `receive` with `ack` set to the pending batch's token first advances the session's cursors, and the identity's acked marks, to the end of the batch as first handed out (except as delivery-24 says), then hands out the next batch. Even if the batch is empty, a token means the client must acknowledge it and receive again, because only a response without a token means nothing is waiting.

**delivery-24** The batches of a session are numbered in order, and a token names its session and its batch number. An `ack` is judged in this order: the token of the session's pending batch acknowledges that batch once (below); a token of this session naming a batch at or below its highest acknowledged batch succeeds and changes nothing more; any other token is refused with `validation` and changes nothing. Two concurrent receives on one session are serialized: both see the same pending batch, and one ack advances it once. A batch handed out again is rebuilt at each hand-out from its stored message ids: a message the session may no longer read (delivery-15 for channel subscriptions, delivery-28 for the tag feed) or one that was deleted is left out, and a redacted message is handed out in its redacted form; "may read" here and in delivery-15, delivery-27 and delivery-28 includes the scope gate (access-01 step 2). Acknowledging the batch token advances the cursors the batch advanced at its first hand-out, except that whether a channel's `read` was lost is judged at acknowledgement time, per channel: a message left out of any hand-out of the batch because `read` was lost keeps that channel's cursor below it, and a channel the session may not read at acknowledgement does not advance at all; the messages are delivered when `read` returns (delivery-15). This holds for channel subscriptions only: the tag feed follows delivery-28 and is never held back for a lost `read`. An acknowledgement never moves a cursor backward and never recreates a cursor that `unsubscribe` removed (delivery-13): a channel unsubscribed after the batch was handed out is not advanced by its acknowledgement, even when it was subscribed again in between, and keeps the cursor its new subscription set.

**delivery-25** `receive` leaves out messages whose sender is the receiving session, unless `include_own` is true. Messages from other sessions of the same identity, and messages written without a session (delivery-08), are delivered.

**delivery-26** `receive` takes an optional channel filter (a list of channels): only those channels are delivered in this batch; the other cursors do not move. A filter names at most 100 channels. Naming a channel follows access-15: a channel the caller may not see and holds no subscription to is `not_found`. A channel filter restricts delivery to those channels, so the tag feed is delivered only when the filter is absent. It also takes an optional `exclude_origin_system` (a name): messages whose `origin.system` equals it are left out of the batch (message-42), and their cursors pass them.

**delivery-27** When retention removed messages between a cursor and the next delivered message on a channel, the batch reports a gap: the channel, the seq range the session will never see, and the reason (`retention`, or `catch_up` from delivery-40). Tag-feed deliveries report only `catch_up` gaps. A hole left by a deletion (task-24, memory-05, a message deleted under channel-14) is not a gap: the deletion tombstone of a task or memory is how subscribers learn of it. Neither is the removal of superseded task revisions by task-70, because subscribers already have the newer revision, nor the removal of `notice` or `acl_change` messages from a `tasks` or `memory` channel by chat retention (channel-13). A gap entry for a channel the session may no longer read (delivery-24) is left out of the batch.

**delivery-28** A message of the tag feed that the session may no longer `read` at hand-out time is skipped silently and its cursor passes it. This applies to the tag feed only; a channel subscription follows delivery-15.

## Peek and watch

**delivery-30** `peek` returns, per channel and for the tag feed, how many messages are waiting above the session's cursors, without handing out a batch or moving a cursor. Messages of the pending batch are not counted.

**delivery-31** `watch` is a long poll on one session: it returns as soon as a message the session would be delivered (delivery-22, delivery-25, delivery-26) is committed above `after` (a seq; without `after` the watch starts at the session's cursors), or when `timeout` passes (at most `watch_max_seconds`, default 50). It answers a wake (the highest seq, a count and the channels), a timeout (no content), or `replaced`. A wake reports the exact highest seq and channels. Its `count` stops at 100 and `count_capped` is true when at least 100 messages are waiting. A stopping replica can answer with an early timeout, and the client arms again. A `timeout` above `watch_max_seconds` is `validation` naming `timeout`, and a replica that holds too many watches refuses another with a retryable `unavailable` (ADR 0005 Decision 5).

**delivery-32** A session has at most one armed watch. A new watch on the session ends the earlier one with `replaced`, on every replica within 3 seconds; a replaced watcher must not retry. Resuming a session also ends its armed watch with `replaced` on every replica within 3 seconds. (Target parked by ADR 0007: not gated.)

**delivery-33** The pending batch never wakes a watch. Wakes that arrive within 2 seconds of each other are merged into one answer.

**delivery-34** `watch` takes the same channel filter and `exclude_origin_system` as `receive` (delivery-26). A client that parks a session (agentbus's park) watches only the session's inbox.

**delivery-35** A message committed on any replica wakes a matching watch on any replica: the answer is sent within 3 seconds of the commit, merge window included (delivery-33). Correctness never depends on the wake: `receive` and `peek` read committed state. (Target parked by ADR 0007: not gated.)

**delivery-36** An armed watch counts as session activity (delivery-03) until its requested timeout, even when it is answered sooner.

## Decisions

### Limit channel subscriptions per identity

- The security and database reviews of receive found that each subscription can add five pages of work while other operations wait for the identity lock (ADR 0005 Decision 48).
- Eric chose a configurable subscription limit with a default of 10 on 2026-12-16 (delivery-45). A separate row limit per receive would require repeating the access checks in SQL. Leaving subscriptions unbounded would leave the time other operations wait unbounded too.

### Own messages are the session's, not the identity's
- Sources: archive Decision 45 (`include_own` defaults to false, own meaning the identity); agentbus (own meaning the registered name, one per subagent); identity-03 (subagents are sessions of one identity).
- Options: own = same identity; own = same session.
- Choice: same session, delivery-25.
- Reason: with subagents as sessions of one identity, excluding by identity would hide a parent's and its subagents' messages from each other.
- Call: proposal

### No client-offered cursors
- Sources: archive Decisions 17 and 44 (a client may offer a cursor; the server checks and falls back), `session open -cursor CH=SEQ`.
- Options: keep; drop.
- Choice: dropped; resume tokens (delivery-04) and acked marks (delivery-21) cover the use.
- Reason: one way to restore delivery state, with nothing to validate from the client.
- Call: proposal

### Resume rotates the token
- Sources: archive Decision 40 and 79 (the resume token restores cursors, display name and pending batch, valid while the row is retained).
- Choice: kept, plus rotation on each resume, delivery-04.
- Reason: a copied token works at most until the session's own next resume.
- Call: proposal

### Park as a watch filter
- Sources: agentbus ADR 0025 decision 3 (a parked session wakes only for direct messages); archive (park is client state; no message wakes a parked session, since there were no inboxes).
- Choice: the server has no park state; the client watches the inbox only (delivery-34), using the channel filter both `receive` and `watch` take.
- Reason: with inboxes back (channel-05), agentbus's behavior returns with no new server state.
- Call: proposal

### Unsubscribe clears cursors; a lost read keeps the subscription
- Sources: archive #68 (unsubscribe deletes the identity's session cursors); archive behavior on revoked rows (unsubscribe still allowed, access-15).
- Choice: delivery-13 and delivery-15.
- Reason: a resubscribe from oldest really starts from oldest; a temporary revocation does not silently drop a standing subscription.
- Call: proposal

### Tag subscriptions: chat only, bounded
- Sources: agentbus ADR 0009 decisions 3 to 7 and ADR 0031 (sets AND, any set matches, chat channels only, deduplicated against channel subscriptions, matches after creation); archive limit of 10 tags per set.
- Choice: kept, delivery-16 to delivery-19, with prefix patterns (archive `tagPrefixRe`) and a limit of 32 sets per identity.
- Reason: the limit bounds the per-message matching work.
- Call: proposal (the limit); carried over (the rest)

### Sleep and wake grace stay client-side
- Sources: agentbus ADRs 0022 and 0023 (sessions survive laptop sleep; a grace window after a wake).
- Choice: no server rule. A laptop that sleeps lets its sessions lapse (delivery-03) and resumes them with their tokens (delivery-04) within `session_retention_hours`.
- Reason: the server's clock does not sleep; resumption covers what agentbus's local rows needed.
- Call: proposal

### Wake latency across replicas
- Sources: archive Decision 10 (a doorbell), `pgnotify` (Postgres `LISTEN/NOTIFY`); Oracle has no equivalent.
- Choice: the 2-second merge window of delivery-33 stays; delivery-35 becomes "within 3 seconds of the commit" (commit to answer, merge included), and a replaced watch ends within the same 3 seconds (delivery-32); the mechanism per engine is the builder's.
- Reason: a testable promise that both engines can keep (notification on Postgres, polling on Oracle, where detection adds up to one poll interval). The first draft promised 2 seconds for the wake while merging for 2 seconds, which cannot both hold.
- Call: Eric, 2026-12-06 (keep the merge window, widen the bound to 3 seconds)

### Server-initiated MCP notifications (#13)
- Choice: out of the server contract; the MCP repository builds on `watch` (`sources.md`).
- Call: proposal

### Catch-up window for new sessions
- Sources: archive Decision 75 (a new session continues from the identity's acked mark, so nothing retained is missed); Eric (2026-12-06): an agent offline for a month is working on something new, and a month of backlog at connect is wrong.
- Choice: delivery-37 to delivery-44: a server window by age (`catchup_max_age_hours`, default 24) and count (`catchup_max_messages`, default 100), applied per channel and keeping the most recent; the session chooses `recent` (the window), `none` or `all` at open; skipped messages are reported as `catch_up` gaps.
- Reason: Eric asked for a configurable, recency-biased window and an explicit choice at connection time. Per channel, so a busy channel does not starve a quiet one.
- Call: Eric, 2026-12-06 (the window, recency bias and the per-connection choice); proposal (the defaults, per channel, the `all` option and the gap reason)
- Addendum (Eric, 2026-12-06): a server-wide setting and a per-channel setting each bound `catchup_max_messages`; delivery-41. The session's own `catchup_messages` (delivery-42) and capping `all` at the bound are proposals.

### A write names its session by header
- Sources: review of the contract (2026-12-06): no write named its session, so message `session` and `display_name`, own-message exclusion (delivery-25), default context (task-62) and the inspector's session had no source.
- Options: an optional `session` member on every write; a header; deriving the session from the token.
- Choice: delivery-08: the optional header `Agentmesh-Session`, checked like `session_id` (`not_found`, `session_lapsed`), counted as activity, required by `set_status`. Without it the write has no session, no default context applies and every session of the identity is delivered it.
- Reason: a token belongs to an identity, not a session; a header covers writes with no body. The id only selects among the caller's own sessions, so it needs no secrecy.
- Lease: every write that names the session renews its lease (delivery-03), with no throttle; a skipped renewal could lapse a session early.
- Call: Eric, 2026-12-06

### A lost read: channel subscriptions wait, the tag feed skips
- Sources: review of the contract (2026-12-06): delivery-15 said the messages in between are delivered when `read` returns, delivery-28 said they are skipped and the cursor passes them.
- Choice: delivery-15 governs channel subscriptions (the cursor stops); delivery-28 governs the tag feed, which matches by the identity's reads at hand-out.
- Call: proposal

### Deletions are not gaps
- Sources: oracle review of 2026-12-06: a deleted task's earlier revisions leave holes in seq that a gap report would present as lost data.
- Choice: delivery-27: only retention and catch-up are gaps; a deletion is told by its tombstone message.
- Call: proposal

### A pending batch is rebuilt at every hand-out
- Sources: security review of the contract (2026-12-06): a pending batch was returned as it was first built, so a batch made just before a revocation, a deletion or a redaction could be handed out afterward, including after a lost response or a resume.
- Options: store the batch bytes; store message ids and build at each hand-out; drop a pending batch when access changes.
- Choice: delivery-22 to delivery-24 and delivery-15: the batch is a list of message ids; each hand-out leaves out messages the session may no longer read or that were deleted and shows redacted messages redacted; an acknowledgement advances the cursors the batch advanced at its first hand-out, except a channel whose `read` was lost, whose cursor stays below the messages left out.
- Reason: access applies at every disclosure, and a revoked channel's messages are still delivered once `read` returns (delivery-15).
- Call: proposal

### A pending batch always carries its token
- Sources: security review of the contract (2026-12-06): a redelivered batch rebuilt to no messages had no token, so it could not be acknowledged and stalled the session.
- Choice: delivery-23: the token is returned whenever a batch is pending, even with no messages; only an idle receive returns none.
- Call: proposal

### A receive racing a resume
- Sources: review of the contract (2026-12-06): delivery-04 resumes a session and delivery-07 refuses a lapsed one, with nothing for a `receive` that arrives while the resume runs; api-72 serializes concurrent requests.
- Options: the receive fails whenever a resume is in progress; the order of commit decides; the receive always proceeds.
- Choice: delivery-09: the order of commit decides (api-72), the resume always takes effect, and a `receive` evaluated first on a lapsed session answers `session_lapsed`.
- Reason: it is the answer delivery-07 and api-72 already imply; no new state, and a client that loses the race resumes and retries.
- Call: proposal

### Acknowledgement and a lost read
- Sources: security review of the contract (2026-12-06): delivery-24 did not say when "read was lost" is judged (a revoke then restore before the acknowledgement), whether a gap entry for a channel the session can no longer read is dropped, or whether "may read" includes the scope gate; the store needs per-batch (channel, end seq) rows, because cursors also pass messages a batch never held (own messages, `exclude_origin_system`, tag-feed skips).
- Choice: delivery-24: judged at acknowledgement time, per channel; a message left out of any hand-out of the batch for a lost `read` keeps that channel's cursor below it; a channel not readable at acknowledgement does not advance; gap entries for a channel the session may no longer read are left out (delivery-27); "may read" includes the scope gate; acknowledged tokens are remembered for the life of the session (superseded by "Acknowledgement by batch number, and the tag feed" below).
- Reason: a message the session was never shown must not be skipped by an acknowledgement; per channel, so one revoked channel does not hold back the others.
- Call: proposal

### A channel filter and the tag feed
- Sources: review of the contract (2026-12-06): delivery-26 let a `receive` filter restrict delivery to named channels, but said nothing of the tag feed, which is not a channel.
- Choice: delivery-26: the tag feed is delivered only when the filter is absent; a filter names at most 100 channels. `watch` without `after` starts at the session's cursors (delivery-31); a 33rd tag-subscription set is `conflict` (delivery-16).
- Call: proposal

### Maintenance lease ideas from agentbus
- Sources: agentbus ADR 0034 and the maintenance lease takeover design (2026-11-28; Eric chose ranked takeover): one process per data directory holds a lease row and runs the tick; a process takes an expired lease or outranks the holder (version, then kind, equal rank never preempts); a clean exit releases the lease; a take or a release is a conditional write guarded by the owner read; the tick steps are idempotent, so a short overlap is harmless; a TUI that cannot embed never ticks.
- Options: adopt the ranked takeover; adopt the lease and clean release only; leave the mechanism to the builder and keep the contract's observable promises.
- Choice: not adopted as rules. The contract keeps what a client or operator can observe: one replica at a time runs maintenance under the maintenance lock (health-05), and health reports `degraded` when no replica has completed maintenance for three intervals (health-04), which covers a stalled maintenance holder. Adapted as guidance to the builder: the lock is a lease that expires if the holder dies, a clean shutdown releases it, a take is a conditional write, and the steps are idempotent. Ranked takeover and the embedding-key exception are not adopted.
- Reason: agentbus ranked processes because old binaries and development builds shared one data directory; replicas of one deployment run one version behind one database, and during a rolling upgrade a short overlap is harmless because every maintenance step is idempotent.
- Call: proposal

### Acknowledgement by batch number, and the tag feed
- Sources: security review of the contract (2026-12-06): delivery-24 remembered every acknowledged token for the life of the session, which is unbounded; the keep-below sentence read as covering the tag feed, which delivery-28 never holds back; chat retention of `notice` and `acl_change` messages on task and memory channels was not a stated gap.
- Choice: delivery-24 (batches numbered in order; a token names its session and batch number; an `ack` at or below the highest acknowledged batch succeeds and changes nothing; any other token is `validation`; the keep-below rule is for channel subscriptions only; an acknowledgement never moves a cursor backward or recreates a cursor removed by unsubscribe); delivery-27 (removal of `notice` and `acl_change` messages by chat retention is not a gap); range citations of delivery-21 and the OpenAPI cover delivery-43 and delivery-44.
- Reason: a high-water mark needs constant storage; the tag feed and channel subscriptions already differ (delivery-28, delivery-15); an unsubscribe must stay final.
- Call: proposal

### Order of acknowledgement cases
- Sources: security review of the contract (2026-12-06): delivery-24 called every token above the highest acknowledged batch invalid, which read as refusing the pending batch's own token; an unsubscribe and resubscribe before the acknowledgement was unstated.
- Choice: delivery-24 (pending token acknowledges once; an earlier token of the session is a no-op; anything else is `validation`; a channel unsubscribed after hand-out is not advanced by the acknowledgement, even if subscribed again).
- Reason: the normal client path must be unambiguous; a new subscription's cursor is set by `subscribe`, never by an older batch.
- Call: proposal
