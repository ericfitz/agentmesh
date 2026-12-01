package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/client/localmode"
	"github.com/ericfitz/agentmesh/internal/mcpserver"
	"github.com/ericfitz/agentmesh/internal/version"
)

// Usage is the top-level usage: the command line, then OpGrammar. `server` is
// dispatched by package main (it is the API server, not a client command);
// every other name is a case of Main.
const Usage = "usage: agentmesh <install|uninstall|config|register|login|mcp|server|ca|watch|wait|stop-hook|subagent-hook|session-start-hook|park|unpark|session|channels|scopes|bridges|signing-keys|identities|send|receive|history|search|memories|tasks|health|status|agent-status|tui|logs|version|help> [flags]\n" + OpGrammar

// runFunc is the shape of every command.
type runFunc func(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int

// commands is the dispatch table of Main: the commands of this package plus
// `mcp`. `help` and `version` are handled in Main itself.
var commands = map[string]runFunc{
	"install":            RunInstall,
	"uninstall":          RunUninstall,
	"config":             RunConfig,
	"register":           RunRegister,
	"login":              RunLogin,
	"mcp":                runMCP,
	"watch":              RunWatch,
	"wait":               RunWait,
	"stop-hook":          RunStopHook,
	"subagent-hook":      RunSubagentHook,
	"session-start-hook": RunSessionStartHook,
	"park":               RunPark,
	"unpark":             RunUnpark,
	"session":            RunSession,
	"channels":           RunChannels,
	"scopes":             RunScopes,
	"bridges":            RunBridges,
	"signing-keys":       RunSigningKeys,
	"ca":                 RunCA,
	"identities":         RunIdentities,
	"send":               RunSend,
	"receive":            RunReceive,
	"history":            RunHistory,
	"search":             RunSearch,
	"memories":           RunMemories,
	"tasks":              RunTasks,
	"health":             RunHealth,
	"status":             RunStatus,
	"agent-status":       RunAgentStatus,
	"tui":                RunTUI,
	"logs":               RunLogs,
}

// Main dispatches args[0] (v1 main.go run). An empty or unknown command is
// exit 2 with the usage on stderr; help and version print to stdout and exit 0.
func Main(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, Usage)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		return emit(stdout, stderr, Usage+"\n")
	case "version", "-v", "--version":
		return emit(stdout, stderr, version.Version+"\n")
	}
	run, ok := commands[args[0]]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "agentmesh: unknown command %q\n%s\n", args[0], Usage)
		return 2
	}
	return run(ctx, args[1:], environ, stdin, stdout, stderr)
}

// runMCP is `agentmesh mcp [-profile P] [-identity I] [-log-file PATH]`: the stdio MCP server.
// The protocol owns stdout, so a failure is exit 1 with one line on stderr and
// nothing on stdout; the server's own diagnostics go to its log file.
func runMCP(ctx context.Context, args []string, environ []string, _ io.Reader, _, stderr io.Writer) int {
	opts, code := mcpOptions(args, environ, stderr)
	if code != -1 {
		return code
	}
	if err := mcpIdentityGuard(opts.Client); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	opts.Client.Local = localmode.Open
	if err := mcpserver.Run(ctx, opts); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// mcpOptions parses `mcp`'s flags into the server's options; the code is -1 to
// proceed, else the exit code.
func mcpOptions(args, environ []string, stderr io.Writer) (mcpserver.Options, int) {
	fs := newFlagSet("mcp", stderr)
	o := client.Options{Environ: environ}
	client.Flags(fs, &o)
	logFile := fs.String("log-file", "", "diagnostic log file (default: AGENTMESH_LOG_FILE, then <data dir>/logs/mcp-<pid>.log)")
	if err := fs.Parse(args); err != nil {
		return mcpserver.Options{}, parseExit(err)
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "agentmesh mcp: unexpected argument %q\n", fs.Arg(0))
		return mcpserver.Options{}, 2
	}
	return mcpserver.Options{Client: o, Edition: mcpserver.EditionFull, LogFile: *logFile}, -1
}

// mcpIdentityGuard is Decision 16: the agent's server never runs as the OS
// login name, which belongs to the human (the TUI's identity). A resolution
// failure is left for mcpserver.Run to report; with no known login name there
// is nothing to compare.
func mcpIdentityGuard(o client.Options) error {
	return mcpserver.IdentityGuard(o, osUserName(), "agentmesh mcp")
}

// isOSLogin reports whether identity is the OS login name (Decision 16); with
// no known login name nothing is.
func isOSLogin(identity string) bool {
	login := osUserName()
	return login != "" && identity == login
}

// emitDone is emit for a command whose action is already complete and
// idempotent (login, register): on a failed write the message says so, and that
// running the command again prints the line.
func emitDone(stdout, stderr io.Writer, text, done string) int {
	if _, err := io.WriteString(stdout, text); err != nil {
		_, _ = fmt.Fprintf(stderr, "agentmesh: writing the result to standard output failed: %v; %s completed, only the confirmation line was lost; running the same command again prints it\n", err, done)
		return 1
	}
	return 0
}

// emit writes a command's result to standard output: a failed write is exit 1
// with the cause on standard error (issue #44).
func emit(stdout, stderr io.Writer, text string) int {
	if _, err := io.WriteString(stdout, text); err != nil {
		_, _ = fmt.Fprintf(stderr, "agentmesh: writing the result to standard output failed: %v\n", err)
		return 1
	}
	return 0
}
