package deploy

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ericfitz/agentmesh/internal/profile"
)

// maxAnswer bounds what a purge confirmation reads from standard input.
const maxAnswer = 4096

// parseName parses the flags of a command that takes only -name (plus the ones
// declared by add) and no arguments.
func parseName(cmd string, args []string, argsOK bool, add func(*flag.FlagSet)) (name string, rest []string, err error) {
	set := flag.NewFlagSet(Program+" "+cmd, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	set.StringVar(&name, "name", DefaultName, "")
	if add != nil {
		add(set)
	}
	if err := set.Parse(args); err != nil {
		return "", nil, usagef("%s: %s", cmd, flagMessage(err))
	}
	if !argsOK && set.NArg() > 0 {
		return "", nil, usagef("%s takes no arguments (an argument was given)", cmd)
	}
	if err := validName(name); err != nil {
		return "", nil, &usageError{msg: err.Error()}
	}
	return name, set.Args(), nil
}

// runDown implements `down [-name N] [-purge]` (Proposal 7). Second run: with
// nothing left it says so and exits 0. Overlapping runs wait on the lock. After
// a failed run nothing is half-removed that a repeat cannot finish: D17 and D18
// are idempotent and the state directory is removed last.
func runDown(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var purge bool
	name, _, err := parseName("down", args, false, func(f *flag.FlagSet) { f.BoolVar(&purge, "purge", false, "") })
	if err == nil {
		err = down(ctx, name, purge, environ, stdin, stdout, stderr)
	}
	return exitCode(stderr, err)
}

func down(ctx context.Context, name string, purge bool, environ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	s, err := openState(environ, name)
	if err != nil {
		return err
	}
	d := newDocker(environ)
	if err := d.preflight(ctx); err != nil {
		return err
	}
	release, err := acquire(ctx, s, stderr)
	if err != nil {
		return err
	}
	defer release()
	if purge {
		return s.purge(ctx, d, environ, stdin, stdout, stderr)
	}
	svcs, err := s.services(ctx, d)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(s.Dir)
	if len(svcs) == 0 && errors.Is(statErr, fs.ErrNotExist) {
		_, _ = fmt.Fprintf(stdout, "no deployment named %q\n", s.Name)
		return nil
	}
	if err := composeDown(ctx, d, s, false, stderr); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "deployment %s is down; its volumes and trust material are kept (remove them with %s down -purge)\n", s.Name, Program)
	return nil
}

// composeDown is D17 or, with volumes, D18.
func composeDown(ctx context.Context, d docker, s state, volumes bool, stderr io.Writer) error {
	args := []string{"compose", "-p", s.Project, "down"}
	if volumes {
		args = append(args, "-v")
	}
	args = append(args, "--remove-orphans")
	exit, err := d.run(ctx, nil, io.Discard, stderr, args...)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.cannotRun(err)
	}
	if exit != 0 {
		return failf("docker compose down failed (exit %d)", exit)
	}
	return nil
}

// purge lists what goes and removes it after an exact "yes".
func (s state) purge(ctx context.Context, d docker, environ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	svcs, err := s.services(ctx, d)
	if err != nil {
		return err
	}
	vout, err := d.output(ctx, nil, "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+s.Project)
	if err != nil {
		return err
	}
	vols := strings.Fields(string(vout))
	sort.Strings(vols)
	_, statErr := os.Stat(s.Dir)
	haveDir := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	if len(svcs) == 0 && len(vols) == 0 && !haveDir {
		_, _ = fmt.Fprintf(stdout, "no deployment named %q; nothing to remove\n", s.Name)
		return nil
	}
	// The options are read only for two facts: whether the database is external
	// and where the server's URL points; an unreadable file loses neither.
	o, found, _ := s.loadOptions()

	var b strings.Builder
	fmt.Fprintf(&b, "This removes deployment %s:\n", s.Name)
	for _, sv := range svcs {
		fmt.Fprintf(&b, "  container %s\n", sv.Service)
	}
	for _, v := range vols {
		fmt.Fprintf(&b, "  volume %s\n", v)
	}
	if haveDir {
		fmt.Fprintf(&b, "  state directory %s (the root key, the passwords and the settings)\n", s.Dir)
	}
	if found && o.PostgresDSN != "" {
		b.WriteString("the external database is not touched\n")
	}
	_, _ = io.WriteString(stdout, b.String())
	_, _ = io.WriteString(stdout, "Type yes to continue: ")

	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(io.LimitReader(stdin, maxAnswer)).ReadString('\n')
		answer <- line
	}()
	var line string
	select {
	case line = <-answer:
	case <-ctx.Done():
		_, _ = fmt.Fprintf(stdout, "\n")
		_, _ = fmt.Fprintf(stderr, "%s: purge cancelled; nothing was removed\n", Program)
		return errSilent
	}
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	if line != "yes" {
		_, _ = fmt.Fprintf(stdout, "\n")
		_, _ = fmt.Fprintf(stderr, "%s: purge cancelled; nothing was removed\n", Program)
		return errSilent
	}
	if err := composeDown(ctx, d, s, true, stderr); err != nil {
		return err
	}
	if err := os.RemoveAll(s.Dir); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "deployment %s purged\n", s.Name)
	if found {
		file := filepath.Join(filepath.Dir(s.Base), "config.json")
		if cfg, err := profile.Load(file); err == nil {
			if p, ok := cfg.Profiles[profileName]; ok && p.Mode == profile.ModeServer && p.Server == o.url() {
				_, _ = fmt.Fprintf(stdout, "profile default in %s still points at it\n", file)
			}
		}
	}
	return nil
}

// runAdmin implements `admin [-name N] ARGS...`: D16 with the tool's own
// standard input, output and error; the exit code is the server command's.
func runAdmin(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	name, rest, err := parseName("admin", args, true, nil)
	if err == nil && len(rest) == 0 {
		err = usagef("admin: a server admin command is required (for example: users list)")
	}
	if err != nil {
		return exitCode(stderr, err)
	}
	s, err := openState(environ, name)
	if err != nil {
		return exitCode(stderr, err)
	}
	d := newDocker(environ)
	if err := d.preflight(ctx); err != nil {
		return exitCode(stderr, err)
	}
	if !s.serverRunning(ctx, d, &err) {
		if err == nil {
			err = failf("deployment %q is not running (%s up)", name, Program)
		}
		return exitCode(stderr, err)
	}
	exit, err := d.run(ctx, stdin, stdout, stderr, s.compose(append([]string{"exec", "-T", "server", "/agentmesh-server", "admin"}, rest...)...)...)
	if err != nil {
		if ctx.Err() != nil {
			return exitCode(stderr, ctx.Err())
		}
		return exitCode(stderr, d.cannotRun(err))
	}
	return exit
}

// serverRunning is whether D3 shows the server running; a D3 failure is stored
// in *failure.
func (s state) serverRunning(ctx context.Context, d docker, failure *error) bool {
	svcs, err := s.services(ctx, d)
	if err != nil {
		*failure = err
		return false
	}
	for _, sv := range svcs {
		if sv.Service == "server" && sv.State == "running" {
			return true
		}
	}
	return false
}
