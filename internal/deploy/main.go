package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/ericfitz/agentmesh/internal/version"
)

// Program is the binary's name.
const Program = "agentmesh-deploy"

type command func(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int

// commands is the dispatch table.
var commands = map[string]command{
	"ca":   runCA,
	"up":   runUp,
	"down": runDown, "status": runStatus, "logs": runLogs, "admin": runAdmin,
}

// commandHelp is one line per entry of commands (TestUsageListsEveryCommand).
var commandHelp = map[string]string{
	"ca":     "the offline root CA tool: init, sign, revoke",
	"down":   "stop the deployment, keeping its volumes and trust material; -purge removes them after a typed yes: [-name N] [-purge]",
	"status": "show the deployment and whether it answers (exit 1 when not): [-name N]",
	"logs":   "show a service's log: [-name N] [-follow] [-n N] [server|postgres|dex]",
	"admin":  "run an agentmesh-server admin command in the running server; /dev/stdin reads this tool's standard input: [-name N] ARGS... (use -- before server flags)",
	"up":     "create the trust material and start the server: [-name N] [-postgres DSN] [-port N] [-listen ADDR] [-image REF] [-human EMAIL] [-dex-port N] [-wait D] [-set name=value]...",
}

// usage is the first line (every command, then version and help) and one line
// per command.
func usage() string {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "usage: %s <%s> [flags]\n", Program, strings.Join(append(append([]string{}, names...), "version", "help"), "|"))
	for _, n := range names {
		fmt.Fprintf(&b, "  %-8s %s\n", n, commandHelp[n])
	}
	b.WriteString(notes)
	return b.String()
}

// notes is what the per-command lines cannot say.
const notes = `
Environment:
  AGENTMESH_DEPLOY_POSTGRES  the -postgres URL, which keeps its password off the command line
  AGENTMESH_DOCKER           the docker binary to run (default: docker)

up remembers what it was given: a flag you do not give keeps the value recorded by the
last run. To clear one: -postgres "" (back to the sibling Postgres), -human "" (no human
sign-in), -set name= (drop a setting).
`

// commandUsage is the help of one command: its line and the notes.
func commandUsage(name string) string {
	return fmt.Sprintf("usage: %s %s\n  %s\n%s", Program, name, commandHelp[name], notes)
}

// Main runs one command. Exit codes: 0 done; 2 usage; 1 any other failure
// (a command may define more).
func Main(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usage())
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help", "version", "-v", "--version":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "%s: %s takes no arguments\n%s", Program, args[0], usage())
			return 2
		}
		switch args[0] {
		case "help", "-h", "--help":
			return emit(stdout, stderr, usage())
		}
		return emit(stdout, stderr, version.Version+"\n")
	}
	run, ok := commands[args[0]]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n%s", Program, args[0], usage())
		return 2
	}
	if name := args[0]; name != "ca" && len(args) > 1 {
		switch args[1] {
		case "-h", "-help", "--help":
			return emit(stdout, stderr, commandUsage(name))
		}
	}
	return run(ctx, args[1:], environ, stdin, stdout, stderr)
}

// emit writes a result to standard output; a failed write is exit 1.
func emit(stdout, stderr io.Writer, s string) int {
	if _, err := io.WriteString(stdout, s); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: writing to standard output failed: %v\n", Program, err)
		return 1
	}
	return 0
}

// exitCode prints err as "agentmesh-deploy: <err>" (unless it is errSilent) and
// returns its exit code: 2 for a usageError (a refused input), else 1.
func exitCode(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	if !errors.Is(err, errSilent) {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", Program, err)
	}
	var u *usageError
	if errors.As(err, &u) {
		return 2
	}
	return 1
}
