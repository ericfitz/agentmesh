# ADR 0027: Sidecar mode for the mcp-only client

Status: Proposed, postponed 2026-12-03 (issue #21; waits for a need). Nothing is decided or built.

## Context

Issue #21 (split from #12, 2026-10-27) runs the mcp-only client's MCP server as a network sidecar with mutual TLS between agent and sidecar. The draft brief is `docs/superpowers/specs/2026-10-27-mcp-sidecar-design.md`; its section 5 lists seven decisions. Making the MCP server a network endpoint amends ADR 0001 decision 3 (stdio only), an architectural change.

## Open questions for Eric (the brief's section 5, in order)

1. May the MCP server be a network endpoint in sidecar mode (amends ADR 0001 decision 3)?
2. What does the server accept from a sidecar (an ordinary agent identity, or something narrower)?
3. What authenticates the agent-to-sidecar hop (pinned client certificates, TLS 1.3)?
4. Should a `sidecar connect` stdio bridge exist, for MCP clients that cannot present a client certificate?
5. How many agents may one sidecar serve?
6. What happens to the sidecar CA key?
7. Is a container image published for the sidecar?

## Recommendation

Do not build it now. The issue itself says to wait for a need. The simpler designs already shipped (the mcp-only client per ADR 0015, and the certificate hierarchy of ADR 0019) cover the cases seen so far; if a need appears, answer the brief's section 5 then.

## Eric's decisions of 2026-12-03

Stays postponed until there is a need; the seven decisions are unanswered.
