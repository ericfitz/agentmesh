package deploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/pki/rootca"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/version"
)

// probeTimeout bounds one request of the readiness probe.
const (
	probeTimeout = 2 * time.Second
	probePoll    = 500 * time.Millisecond
)

// afterUp is called on every successful up before the summary; changed is
// false on the no-op path. It registers the human (D12 and D12b, only when something
// changed), reconciles the default profile and names the Dex password file.
var afterUp = func(ctx context.Context, s state, d docker, o options, thumbprint string, changed bool, stdout, stderr io.Writer) error {
	if o.Human != "" && (changed || o.HumanRegistered != o.Human) {
		if err := composeRun(ctx, d, s, nil, io.Discard, stderr, "exec", "-T", "server", "/agentmesh-server", "admin", "create-human", o.Human); err != nil {
			return err
		}
		// D12b: create-human binds the email but adds no users entry, and the
		// server refuses a sign-in without one. The human is not made an administrator.
		if err := composeRun(ctx, d, s, nil, io.Discard, stderr, "exec", "-T", "server", "/agentmesh-server", "admin", "users", "add", "-identity", o.Human); err != nil {
			return err
		}
		o.HumanRegistered = o.Human
		if err := s.saveOptions(o); err != nil {
			return err
		}
	}
	want := wantProfile(o, thumbprint, fmt.Sprintf(installationNameFmt, s.Name))
	line, notice, perr := reconcileProfile(filepath.Dir(s.Base), want)
	if notice != "" {
		_, _ = fmt.Fprintln(stderr, notice)
	}
	if line != "" {
		_, _ = fmt.Fprintln(stdout, line)
	}
	if o.Human != "" {
		_, _ = fmt.Fprintf(stdout, "human %s: the Dex password is in %s; sign in with agentmesh login -human\n", o.Human, s.path(dexPasswordFile))
	}
	if perr != nil {
		return &profileError{perr}
	}
	return nil
}

// profileError is a failure of the profile step: the deployment is up, so up
// prints its summary before it reports this one.
type profileError struct{ err error }

func (e *profileError) Error() string { return e.err.Error() }
func (e *profileError) Unwrap() error { return e.err }

// errSilent is a failure whose message is already printed.
var errSilent = errors.New("already reported")

// failure is an error already worded for standard error.
type failure struct{ msg string }

func (e *failure) Error() string { return e.msg }

func failf(format string, a ...any) error { return &failure{msg: fmt.Sprintf(format, a...)} }

// composeRun is one compose call (the C prefix of the docker table). Docker's
// own standard error passes through; a non-zero exit is a failure naming the
// first three arguments after the prefix.
func composeRun(ctx context.Context, d docker, s state, stdin io.Reader, stdout, stderr io.Writer, sub ...string) error {
	exit, err := d.run(ctx, stdin, stdout, stderr, s.compose(sub...)...)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return d.cannotRun(err)
	}
	if exit != 0 {
		n := min(3, len(sub))
		return failf("docker %s failed (exit %d)", strings.Join(sub[:n], " "), exit)
	}
	return nil
}

// runUp implements `agentmesh-deploy up` (ADR 0030 Decision 8, Proposals 6 and
// 7). Second run: nothing is written and nothing but the checks D3, D13 and D14
// runs. Overlapping runs: the second waits on the deployment's lock. After a
// failed run: the root and the stored intermediate are reused and the
// containers are recreated. Exit 0 done; 1 a failure; 2 a refused input.
func runUp(ctx context.Context, args, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	err := up(ctx, args, environ, stdout, stderr)
	if err == nil {
		return 0
	}
	return exitCode(stderr, err)
}

func up(ctx context.Context, args, environ []string, stdout, stderr io.Writer) error {
	name, flags, err := parseUp(args, environ)
	if err != nil {
		return err
	}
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
	now := time.Now()

	recorded, found, err := s.loadOptions()
	if err != nil {
		return err
	}
	if found {
		if _, err := rootca.Root(s.rootDir()); errors.Is(err, fs.ErrNotExist) {
			return failf("deployment %q is recorded in %s but its root CA (%s) is missing; restore it from a backup, or start over with: %s down -purge -name %s, then up",
				s.Name, s.Dir, s.rootDir(), Program, s.Name)
		}
	}
	if !found {
		if err := refuseForeign(ctx, d, s, environ); err != nil {
			return err
		}
	}
	o, err := merge(recorded, flags, version.Version)
	if err != nil {
		return err
	}
	if o.PostgresDSN == "" && o.PostgresPassword == "" {
		var b [24]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		o.PostgresPassword = hex.EncodeToString(b[:])
	}
	if o, err = ensureHuman(s, o); err != nil {
		return err
	}
	thumbprint, err := ensureRoot(s, now)
	if err != nil {
		return err
	}
	r, err := render(s, o)
	if err != nil {
		return err
	}
	files := renderedFiles(r)

	if found && reflect.DeepEqual(o, recorded) && o.Human == o.HumanRegistered && s.nothingToDo(ctx, d, o, files, now) {
		perr := afterUp(ctx, s, d, o, thumbprint, false, stdout, stderr)
		var pe *profileError
		if perr != nil && !errors.As(perr, &pe) {
			return perr
		}
		_, _ = fmt.Fprintf(stdout, "deployment %s is already running at %s; nothing changed\n", s.Name, o.url())
		return perr
	}

	if err := s.saveOptions(o); err != nil {
		return err
	}
	for _, f := range files {
		if err := writeSecret(s.path(f.name), f.data); err != nil {
			return err
		}
	}
	return s.start(ctx, d, o, flags.Wait, thumbprint, now, stdout, stderr)
}

type renderedFile struct {
	name string
	data []byte
}

// renderedFiles are the files render made; a nil one is not part of the
// deployment and is left as it is.
func renderedFiles(r rendered) []renderedFile {
	var out []renderedFile
	for _, f := range []renderedFile{
		{"compose.yml", r.Compose}, {"server.env", r.ServerEnv}, {"postgres.env", r.PostgresEnv}, {"dex.yaml", r.Dex},
	} {
		if f.data != nil {
			out = append(out, f)
		}
	}
	return out
}

// refuseForeign is step 3: a deployment of this name that Docker holds and this
// configuration directory did not create is never adopted.
func refuseForeign(ctx context.Context, d docker, s state, environ []string) error {
	svcs, err := s.services(ctx, d)
	if err != nil {
		return err
	}
	vols, err := d.output(ctx, nil, "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+s.Project)
	if err != nil {
		return err
	}
	if len(svcs) == 0 && len(bytes.TrimSpace(vols)) == 0 {
		return nil
	}
	cfgDir, err := profile.ConfigDir(environ)
	if err != nil {
		return err
	}
	return failf("Docker already holds a deployment named %q (project %s) that this configuration directory (%s) did not create; pick another -name, or remove it with: docker compose -p %s down -v --remove-orphans",
		s.Name, s.Project, cfgDir, s.Project)
}

// nothingToDo is step 6's checks after the options: files, services, image,
// probe and intermediate, in that order, stopping at the first that fails.
func (s state) nothingToDo(ctx context.Context, d docker, o options, files []renderedFile, now time.Time) bool {
	for _, f := range files {
		b, err := atomicfile.Read(s.path(f.name))
		if err != nil || !bytes.Equal(b, f.data) {
			return false
		}
	}
	svcs, err := s.services(ctx, d)
	if err != nil {
		return false
	}
	want := []string{"server"}
	if o.PostgresDSN == "" {
		want = append(want, "postgres")
	}
	if o.Human != "" {
		want = append(want, "dex")
	}
	serverID := ""
	for _, w := range want {
		ok := false
		for _, sv := range svcs {
			if sv.Service == w && sv.State == "running" {
				ok = true
				if w == "server" {
					serverID = sv.ID
				}
			}
		}
		if !ok {
			return false
		}
	}
	have, err := d.output(ctx, nil, "inspect", "--format", "{{.Image}}", serverID)
	if err != nil {
		return false
	}
	img, err := d.output(ctx, nil, "image", "inspect", "--format", "{{.Id}}", o.Image)
	if err != nil {
		return false
	}
	if h := strings.TrimSpace(string(have)); h == "" || h != strings.TrimSpace(string(img)) {
		return false
	}
	if !probe(ctx, o.probeURL(), probeTimeout) {
		return false
	}
	return s.intermediateFresh(now)
}

// probe is whether a GET of url answers 200 within timeout.
func probe(ctx context.Context, url string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// start is steps 8 to 13.
func (s state) start(ctx context.Context, d docker, o options, wait time.Duration, thumbprint string, now time.Time, stdout, stderr io.Writer) error {
	if err := composeRun(ctx, d, s, nil, io.Discard, stderr, "up", "--no-start", "--remove-orphans"); err != nil {
		return err
	}
	tarball, err := rootTar(s)
	if err != nil {
		return err
	}
	if err := composeRun(ctx, d, s, bytes.NewReader(tarball), io.Discard, stderr, "cp", "-", "server:/trust"); err != nil {
		return err
	}
	if o.Human != "" {
		dexYAML, err := atomicfile.Read(s.path("dex.yaml"))
		if err != nil {
			return err
		}
		dt, err := dexTar(dexYAML)
		if err != nil {
			return err
		}
		if err := composeRun(ctx, d, s, bytes.NewReader(dt), io.Discard, stderr, "cp", "-", "dex:/etc/dex/deploy"); err != nil {
			return err
		}
	}
	if o.PostgresDSN == "" {
		if err := composeRun(ctx, d, s, nil, io.Discard, stderr, "up", "-d", "--wait", "postgres"); err != nil {
			return err
		}
	}
	var csr bytes.Buffer
	if err := composeRun(ctx, d, s, nil, &csr, stderr, "run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "csr"); err != nil {
		return err
	}
	cert, _, err := intermediate(s, csr.Bytes(), now)
	if err != nil {
		return err
	}
	if err := composeRun(ctx, d, s, bytes.NewReader(cert), io.Discard, stderr, "run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "install", "/dev/stdin"); err != nil {
		return err
	}
	if err := composeRun(ctx, d, s, nil, io.Discard, stderr, "up", "-d", "--remove-orphans"); err != nil {
		return err
	}
	if err := waitForServer(ctx, o.probeURL(), wait); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, _ = fmt.Fprintf(stderr, "%s: the server did not answer at %s within %s; its last log lines:\n", Program, o.probeURL(), wait)
		_ = composeRun(ctx, d, s, nil, stderr, stderr, "logs", "--tail", "20", "server")
		return errSilent
	}
	perr := afterUp(ctx, s, d, o, thumbprint, true, stdout, stderr)
	var pe *profileError
	if perr != nil && !errors.As(perr, &pe) {
		return perr
	}
	pg := "sibling container"
	if o.PostgresDSN != "" {
		pg = "external"
	}
	_, _ = fmt.Fprintf(stdout, "deployment %s is up at %s (image %s, postgres %s)\nroot thumbprint %s\n", s.Name, o.url(), o.Image, pg, thumbprint)
	return perr
}

// waitForServer polls the probe URL every 500 ms until 200 or wait.
func waitForServer(ctx context.Context, url string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return errors.New("timeout")
		}
		if probe(ctx, url, min(probeTimeout, left)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(probePoll, max(time.Until(deadline), 0))):
		}
	}
}
