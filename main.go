// Command agentmesh coordinates agents over a local MCP server and an API server.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ericfitz/agentmesh/internal/cli"
	"github.com/ericfitz/agentmesh/internal/server/cmd"
)

const usage = cli.Usage

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

// signalContext is canceled by SIGINT or SIGTERM. Once it is canceled the
// signals are released, so a second one takes the default action and exits at
// once. It serves every command but `agentmesh server`.
func signalContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx
}

// forceExitAfter is how long `agentmesh server` waits, after a second signal,
// for the server to release its locks and return before it exits anyway.
var forceExitAfter = 15 * time.Second

// serverSignalContext is signalContext for `agentmesh server` (issue #36). The
// first SIGINT or SIGTERM cancels the context. The signals stay caught: the
// second closes the channel the context carries (cmd.WithAbort), so the server
// skips its delay and drain, releases its locks and exits 1. A process still
// alive forceExitAfter after the second signal exits 1.
func serverSignalContext() context.Context {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(context.Background())
	abort := make(chan struct{})
	go func() {
		<-sigs
		cancel()
		<-sigs
		close(abort)
		time.AfterFunc(forceExitAfter, func() { os.Exit(1) })
	}()
	return cmd.WithAbort(ctx, abort)
}

func run(args []string, environ []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "server" {
		return cmd.Run(serverSignalContext(), args[1:], environ, stdout, stderr)
	}
	return cli.Main(signalContext(), args, environ, os.Stdin, stdout, stderr)
}
