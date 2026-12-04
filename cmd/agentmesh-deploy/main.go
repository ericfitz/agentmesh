// Command agentmesh-deploy configures and deploys a local agentmesh server into Docker or Rancher Desktop and holds the offline root CA tool (ADR 0030 Decision 7); the commands are in internal/deploy.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/ericfitz/agentmesh/internal/deploy"
)

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdin, os.Stdout, os.Stderr))
}

func run(args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return deploy.Main(ctx, args, environ, stdin, stdout, stderr)
}
