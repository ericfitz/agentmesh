// Command agentmesh-server is the agentmesh API server: serve, admin
// subcommands and version. Exit status 0 is success, 1 failure, 2 usage.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

const usageText = "usage: agentmesh-server serve --config <file> | admin <group> <verb> --config <file> [flags] | version"

// commandName and flagName are the forms an unknown command or flag must
// have to be named in a message; anything else is reported by its position,
// so no argument's value is ever printed.
var (
	commandName = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
	flagName    = regexp.MustCompile(`^-{1,2}[a-z][a-z-]{0,31}$`)
)

// nameOr is s when it is a command name, else "(argument pos)".
func nameOr(s string, pos int) string {
	if commandName.MatchString(s) {
		return s
	}
	return fmt.Sprintf("(argument %d)", pos)
}

func usageError(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "agentmesh-server: %s\n%s\n", msg, usageText)
	return exitUsage
}

// run is the command line: args without the program name, env as
// KEY=VALUE entries.
func run(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usageError(stderr, "missing command")
	}
	switch args[0] {
	case "version":
		if len(args) > 1 {
			return usageError(stderr, "version: unexpected argument 2")
		}
		_, _ = fmt.Fprintf(stdout, "agentmesh-server %s\n", version)
		return exitOK
	case "serve":
		vals, msg := parseFlagSet("serve", args, 1, flagSpec{})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return serve(ctx, vals["config"], env, stdout, stderr)
	case "admin":
		return runAdmin(ctx, args, env, stdout, stderr)
	}
	if commandName.MatchString(args[0]) {
		return usageError(stderr, "unknown command: "+args[0])
	}
	return usageError(stderr, "unknown command (argument 1)")
}

type flagSpec struct {
	required []string
	optional []string
}

func emptyFlagMsg(cmd, flag string) string {
	if flag == "take-over" {
		return cmd + ": --take-over needs a non-empty holder"
	}
	return fmt.Sprintf("%s: --%s needs a non-empty value", cmd, flag)
}

// parseFlagSet parses args[from:]: --config <file> (always required) plus any
// flags in spec, each accepted as --name, -name, or name=value. msg names the
// offending flag or position without ever printing a value.
func parseFlagSet(cmd string, args []string, from int, spec flagSpec) (map[string]string, string) {
	allowed := make(map[string]bool, 1+len(spec.required)+len(spec.optional))
	allowed["config"] = true
	for _, f := range spec.required {
		allowed[f] = true
	}
	for _, f := range spec.optional {
		allowed[f] = true
	}

	seen := make(map[string]bool, len(allowed))
	vals := make(map[string]string, len(allowed))
	for i := from; i < len(args); i++ {
		a, pos := args[i], i+1
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			return nil, fmt.Sprintf("%s: unexpected argument %d", cmd, pos)
		}
		name, value, hasValue := strings.Cut(a, "=")
		bare := strings.TrimLeft(name, "-")
		if !allowed[bare] || !flagName.MatchString(name) {
			if flagName.MatchString(name) {
				return nil, fmt.Sprintf("%s: unknown flag %s", cmd, name)
			}
			return nil, fmt.Sprintf("%s: unknown flag (argument %d)", cmd, pos)
		}
		if seen[bare] {
			return nil, fmt.Sprintf("%s: --%s is given twice", cmd, bare)
		}
		seen[bare] = true
		if !hasValue {
			if i+1 >= len(args) {
				return nil, fmt.Sprintf("%s: --%s needs a value", cmd, bare)
			}
			i++
			value = args[i]
		}
		vals[bare] = value
	}
	if vals["config"] == "" {
		return nil, cmd + ": --config <file> is required"
	}
	for _, req := range spec.required {
		if !seen[req] {
			return nil, fmt.Sprintf("%s: --%s is required", cmd, req)
		}
		if vals[req] == "" {
			return nil, emptyFlagMsg(cmd, req)
		}
	}
	for _, opt := range spec.optional {
		if seen[opt] && vals[opt] == "" {
			return nil, emptyFlagMsg(cmd, opt)
		}
	}
	return vals, ""
}

// parseIntFlag parses a base-10 integer flag value without echoing the value on error.
func parseIntFlag(cmd, flag, raw string) (int, string) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Sprintf("%s: --%s must be an integer", cmd, flag)
	}
	return n, ""
}

// parseInt64Flag parses a base-10 int64 flag value without echoing the value on error.
func parseInt64Flag(cmd, flag, raw string) (int64, string) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Sprintf("%s: --%s must be an integer", cmd, flag)
	}
	return n, ""
}
