package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/ericfitz/agentmesh/internal/profile"
)

// docker runs the docker CLI. Every child gets exactly environ.
type docker struct {
	bin     string   // AGENTMESH_DOCKER, else "docker"
	environ []string // the tool's environment
}

func newDocker(environ []string) docker {
	bin, ok := profile.Getenv(environ, "AGENTMESH_DOCKER")
	if !ok {
		bin = "docker"
	}
	return docker{bin: bin, environ: environ}
}

// run starts bin with args. err is a start failure (the binary is missing, or
// the context ended); otherwise exit is the child's status.
func (d docker) run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (exit int, err error) {
	cmd := exec.CommandContext(ctx, d.bin, args...)
	cmd.Env = d.environ
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err = cmd.Run()
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ctx.Err() != nil {
			return ee.ExitCode(), ctx.Err()
		}
		return ee.ExitCode(), nil
	}
	return -1, err
}

func (d docker) cannotRun(err error) error {
	return fmt.Errorf("cannot run %q (%v): install Docker Desktop or Rancher Desktop in moby mode, or set AGENTMESH_DOCKER", d.bin, err)
}

// output is run with standard output captured; a non-zero exit is an error
// holding the first line of standard error.
func (d docker) output(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	exit, err := d.run(ctx, stdin, &out, &errb, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, d.cannotRun(err)
	}
	if exit != 0 {
		return nil, fmt.Errorf("docker %s failed (exit %d): %s", strings.Join(args, " "), exit, firstLine(errb.String()))
	}
	return out.Bytes(), nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// preflight is D1, then D2.
func (d docker) preflight(ctx context.Context) error {
	var errb bytes.Buffer
	exit, err := d.run(ctx, nil, io.Discard, &errb, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.cannotRun(err)
	}
	if exit != 0 {
		//nolint:staticcheck // the message names the product, as the plan fixes it
		return fmt.Errorf("Docker is not running or not reachable (\"docker version\" failed: %s)", firstLine(errb.String()))
	}
	exit, err = d.run(ctx, nil, io.Discard, io.Discard, "compose", "version", "--short")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.cannotRun(err)
	}
	if exit != 0 {
		return errors.New("the docker compose plugin is not available (\"docker compose version\" failed)")
	}
	return nil
}
