// Command agentmesh-server is the API server and its host commands (ADR 0030 Decision 6). It is built into the container image only; the commands are in internal/server/cmd.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ericfitz/agentmesh/internal/server/cmd"
	"github.com/ericfitz/agentmesh/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func run(args, environ []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "version", "-v", "--version":
			_, _ = fmt.Fprintln(stdout, version.Version)
			return 0
		case "help":
			args = []string{"-h"}
		}
	}
	return cmd.Run(serverSignalContext(), args, environ, stdout, stderr)
}

// forceExitAfter is how long `agentmesh-server` waits, after a second signal,
// for the server to release its locks and return before it exits anyway.
var forceExitAfter = 15 * time.Second

// serverSignalContext (issue #36): the first SIGINT or SIGTERM cancels the
// context. The signals stay caught: the second closes the channel the context
// carries (cmd.WithAbort), so the server skips its delay and drain, releases
// its locks and exits 1. A process still alive forceExitAfter after the second
// signal exits 1.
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
