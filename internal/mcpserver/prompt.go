package mcpserver

// ConfigPrompt is the full edition's `config` MCP prompt (/agentmesh:config in
// Claude Code) and the body of the Grok command's `config`: it runs
// `agentmesh config`, registers and arms the background wait.
const ConfigPrompt = configPromptHead + configStepWait + configPromptTail

// ConfigPromptCodex is ConfigPrompt for Codex (/prompts:agentmesh config):
// Codex has no idle wake, so its step 3 is receive at the end of each task.
const ConfigPromptCodex = configPromptHead + configStepCodex + configPromptTail

const configPromptHead = `Set up Agentmesh for this repository:
1. Run ` + "`agentmesh config`" + ` in a shell. Inside a git repository it selects a profile
   for the repository and prints the next step: ` + "`agentmesh register`" + ` when the
   profile talks to a server and holds no credential yet.
2. Call the register tool, then pass the returned "session" on every later
   Agentmesh call. Call receive right after registering, whenever you finish
   a task and before you ask the user a question; pass each batch's token as
   ack on your next receive.
`

// configStepWait is step 3 for every harness except Codex; configStepCodex is
// Codex's (no idle wake, so no background wait).
const configStepWait = `3. So new messages wake you while idle, run ` + "`agentmesh wait`" + ` with Bash
   run_in_background; no timeout is needed. When it exits 0, call receive,
   handle what concerns you, and start it again; on exit 3 or 4 do nothing; on
   exit 2 read stderr, do not restart it in a loop, and tell the user if it
   persists. Never poll receive from model turns to wait. The using-agentmesh
   skill is the full protocol.
`

const configStepCodex = `3. Codex has no idle wake: call receive at the end of each task. The
   using-agentmesh skill is the full protocol.
`

const configPromptTail = `Set your status with set_status at the start of each task; a subagent or a
session registered with a hint does not. Before ending a session with a handoff,
set your status to idle with set_status, then run ` + "`agentmesh park`" + ` as your last
agentmesh action, after the final send or memory write; your next prompt,
register, or any agentmesh tool call except receive unparks.
If the register tool is missing, tell the user to run ` + "`agentmesh install`" + `
from a shell and restart the harness.`
