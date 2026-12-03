# ADR 0028: MCP server-initiated notifications

Status: Accepted 2026-12-03 as option A for now (issue #13; measure harness support first). Nothing is built.

## Context

Agents learn of new messages through `receive` plus a background `agentmesh wait` (Decision 17; Codex has no idle wake). MCP lets a server push notifications to clients that declare support. Harness support varies and none is verified here.

## Options

- A: do nothing; the idle-wake protocol stays the only wake.
- B: `notifications/resources/updated` over resource subscriptions, one resource per subscribed channel (the standard mechanism, but it needs the tools-only server to also serve resources).
- C: logging or progress notifications (no new capability, but not meant for this, and clients may ignore or show them as noise).

## Constraints any option keeps

No memory channels for agents (Decision 20, the `Deliver` rule), no own messages unless requested, nothing while a session is parked, behavior unchanged when the client does not declare the capability, and the notification carries no message content (only that something is pending), so the existing `receive` path stays the one place content and signatures are verified.

## Recommendation (the controller's)

A until a harness is shown to act on the notification: the value is only real if a harness wakes an idle agent from it, which is exactly what the background wait does today. Measure that first (a small test server against Claude Code, Codex and Grok), then choose B.

## Open questions for Eric

1. Is a harness-verified need required before building (recommended), or build B speculatively?
2. If B: may the MCP server serve resources, which changes `Instructions` and the 26-tool-only coverage tables?
3. Should the notification replace `wait` on harnesses that act on it, or only supplement it?

## Eric's decisions of 2026-12-03

1. A harness-verified need is required before building: measure first (a small test server against Claude Code, Codex and Grok), then choose B. Questions 2 and 3 apply only if B is chosen later.
