package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/fileacl"
	"github.com/ericfitz/agentmesh/internal/filelock"
	"github.com/ericfitz/agentmesh/internal/profile"
)

// DefaultName is the deployment name when -name is not given.
const DefaultName = "default"

// maxNameLen is the longest deployment name.
const maxNameLen = 32

// validName is the rule ^[a-z0-9][a-z0-9-]{0,31}$.
func validName(name string) error {
	if name == "" || len(name) > maxNameLen {
		return fmt.Errorf("deployment name %q: want 1 to %d characters", name, maxNameLen)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' && i > 0
		if !ok {
			return fmt.Errorf("deployment name %q: want lower-case letters, digits and hyphens, starting with a letter or digit (^[a-z0-9][a-z0-9-]{0,%d}$)", name, maxNameLen-1)
		}
	}
	return nil
}

// state is the paths of one deployment.
type state struct {
	Name    string // the deployment name
	Project string // "agentmesh-deploy-" + Name
	Base    string // <config dir>/deploy
	Dir     string // Base/Name
}

// openState resolves the paths; it creates nothing.
func openState(environ []string, name string) (state, error) {
	if err := validName(name); err != nil {
		return state{}, err
	}
	cfg, err := profile.ConfigDir(environ)
	if err != nil {
		return state{}, err
	}
	base := filepath.Join(cfg, "deploy")
	return state{Name: name, Project: "agentmesh-deploy-" + name, Base: base, Dir: filepath.Join(base, name)}, nil
}

// compose is the prefix C of the docker calls table, then args.
func (s state) compose(args ...string) []string {
	return append([]string{"compose", "-p", s.Project, "-f", s.path("compose.yml"), "--project-directory", s.Dir}, args...)
}

func (s state) path(name string) string { return filepath.Join(s.Dir, name) }

// lockPoll is how often acquire retries.
const lockPoll = 250 * time.Millisecond

// acquire takes Base/<Name>.lock: TryLock every 250 ms until it holds the lock
// or ctx ends. The first refusal writes the waiting notice to notice. release
// closes the file (and so drops the lock); the file is never deleted.
func acquire(ctx context.Context, s state, notice io.Writer) (release func(), err error) {
	if err := os.MkdirAll(s.Base, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(s.Base, s.Name+".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	warned := false
	for {
		ok, err := filelock.TryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
		if ok {
			return func() { _ = f.Close() }, nil
		}
		if !warned {
			warned = true
			_, _ = fmt.Fprintf(notice, "%s: waiting for another %s command on deployment %q (lock %s)\n", Program, Program, s.Name, path)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

// writeSecret writes data owner-only.
func writeSecret(path string, data []byte) error {
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return err
	}
	return fileacl.OwnerOnly(path)
}

// service is one container of the project (D3).
type service struct{ Service, State, ID string }

// services lists the project's containers (D3). Compose prints one JSON object
// per line or, in other versions, one array.
func (s state) services(ctx context.Context, d docker) ([]service, error) {
	out, err := d.output(ctx, nil, "compose", "-p", s.Project, "ps", "-a", "--format", "json")
	if err != nil {
		return nil, err
	}
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil, nil
	}
	if out[0] == '[' {
		var list []service
		if err := json.Unmarshal(out, &list); err != nil {
			return nil, fmt.Errorf("docker compose ps: unreadable output: %w", err)
		}
		return list, nil
	}
	var list []service
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var sv service
		if err := json.Unmarshal([]byte(line), &sv); err != nil {
			return nil, fmt.Errorf("docker compose ps: unreadable output: %w", err)
		}
		list = append(list, sv)
	}
	return list, nil
}
