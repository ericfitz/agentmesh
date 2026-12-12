// Command agentmesh-server is the agentmesh API server: serve, admin schema
// apply and version. Exit status 0 is success, 1 failure, 2 usage.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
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

const usageText = "usage: agentmesh-server serve --config <file> | admin schema apply --config <file> [--take-over <holder>] | version"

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

// run is the command line: args without the program name, env as
// KEY=VALUE entries.
func run(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	usage := func(msg string) int {
		_, _ = fmt.Fprintf(stderr, "agentmesh-server: %s\n%s\n", msg, usageText)
		return exitUsage
	}
	if len(args) == 0 {
		return usage("missing command")
	}
	switch args[0] {
	case "version":
		if len(args) > 1 {
			return usage("version: unexpected argument 2")
		}
		_, _ = fmt.Fprintf(stdout, "agentmesh-server %s\n", version)
		return exitOK
	case "serve":
		cfg, _, msg := parseFlags("serve", args, 1, false)
		if msg != "" {
			return usage(msg)
		}
		return serve(ctx, cfg, env, stdout, stderr)
	case "admin":
		switch {
		case len(args) < 2:
			return usage("unknown admin command: admin (want admin schema apply)")
		case args[1] != "schema":
			return usage("unknown admin command: " + nameOr(args[1], 2) + " (want admin schema apply)")
		case len(args) < 3:
			return usage("unknown admin command: admin schema (want admin schema apply)")
		case args[2] != "apply":
			return usage("unknown admin command: " + nameOr(args[2], 3) + " (want admin schema apply)")
		}
		cfg, takeOver, msg := parseFlags("admin schema apply", args, 3, true)
		if msg != "" {
			return usage(msg)
		}
		return adminApply(ctx, cfg, takeOver, env, stdout, stderr)
	}
	if commandName.MatchString(args[0]) {
		return usage("unknown command: " + args[0])
	}
	return usage("unknown command (argument 1)")
}

// parseFlags parses args[from:]: --config <file> (required) and, when
// allowed, --take-over <holder>, each also as -name and name=value. msg
// names what is wrong without printing a value.
func parseFlags(cmd string, args []string, from int, allowTakeOver bool) (cfg, takeOver, msg string) {
	seen := map[string]bool{}
	for i := from; i < len(args); i++ {
		a, pos := args[i], i+1
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			return "", "", fmt.Sprintf("%s: unexpected argument %d", cmd, pos)
		}
		name, value, hasValue := strings.Cut(a, "=")
		bare := strings.TrimLeft(name, "-")
		known := bare == "config" || (bare == "take-over" && allowTakeOver)
		if !known || !flagName.MatchString(name) {
			if flagName.MatchString(name) {
				return "", "", fmt.Sprintf("%s: unknown flag %s", cmd, name)
			}
			return "", "", fmt.Sprintf("%s: unknown flag (argument %d)", cmd, pos)
		}
		if seen[bare] {
			return "", "", fmt.Sprintf("%s: --%s is given twice", cmd, bare)
		}
		seen[bare] = true
		if !hasValue {
			if i+1 >= len(args) {
				return "", "", fmt.Sprintf("%s: --%s needs a value", cmd, bare)
			}
			i++
			value = args[i]
		}
		if bare == "config" {
			cfg = value
		} else {
			takeOver = value
		}
	}
	if cfg == "" {
		return "", "", cmd + ": --config <file> is required"
	}
	if seen["take-over"] && takeOver == "" {
		return "", "", cmd + ": --take-over needs a non-empty holder"
	}
	return cfg, takeOver, ""
}
