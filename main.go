// Command agentmesh is the client: the CLI, the stdio MCP server and the hooks.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/ericfitz/agentmesh/internal/cli"
)

const usage = cli.Usage

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

// signalContext is canceled by SIGINT or SIGTERM. Once it is canceled the
// signals are released, so a second one takes the default action and exits at
// once. It serves every command.
func signalContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx
}

func run(args []string, environ []string, stdout, stderr io.Writer) int {
	return cli.Main(signalContext(), args, environ, os.Stdin, stdout, stderr)
}
