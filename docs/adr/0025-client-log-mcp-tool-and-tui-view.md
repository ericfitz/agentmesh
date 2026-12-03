# ADR 0025: MCP tool and TUI view for the client diagnostic log

Status: Accepted 2026-12-03 as option A (issue #78; see the decision at the end).

## Context

ADR 0022 gives each client process a JSON diagnostic file (`mcp-<pid>.log`, `tui-<pid>.log`, `hook-<pid>.log`) read today with `agentmesh logs [-follow] [-kind] [-pid] [-n]`; the state file records `log_file`. Issue #78 proposes a 27th MCP tool and a TUI log view.

Constraints: the 26 tool schemas are shared by both editions and held by `TestToolCoverage`; `agentmesh-mcponly` has no `logs` command; an MCP tool result goes into the model's context, and log records may name file paths and server errors; the TUI imports only `internal/bus` and `internal/version` (rule in `scripts/m8-exit-checks.sh`), so it cannot read files itself.

## Options

- A: no tool, no view; keep `agentmesh logs` (and document it in the agent help). Zero cost, no new surface.
- B: an MCP tool `logs` (read-only, last N records of the session's own log, filtered by level), full edition only. Costs a 27th tool across coverage tests, m6 gates and schemas; it exposes log text to the model.
- C: B plus a TUI view. The TUI cannot import the log reader, so the entry (`internal/cli/tui.go`) would pass a reader function in, widening the TUI's allowlist.

## Recommendation (the controller's)

A for now. The agent can already run `agentmesh logs` through its shell, and the MCP-only edition has the file path in the `check` output. Revisit B when an agent without a shell needs it.

## Open questions for Eric

1. Is there a concrete need for model-readable logs inside MCP, or is `agentmesh logs` enough?
2. If B: may the tool return records to the model, and should it be limited to the session's own log, error level and above, with a size cap?
3. If C: may the TUI allowlist grow by one injected reader?

## Eric's decisions of 2026-12-03

Option A: no MCP tool and no TUI view; `agentmesh logs` stays.
