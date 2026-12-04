package deploy

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/pki/rootca"
)

// defaultLogLines is how many lines logs shows without -n.
const defaultLogLines = 100

// runStatus implements `status [-name N]`. It takes no lock and changes
// nothing. Exit 0 when every service runs and the server answers, else 1.
func runStatus(ctx context.Context, args, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	name, _, err := parseName("status", args, false, nil)
	if err != nil {
		return exitCode(stderr, err)
	}
	ok, err := status(ctx, name, environ, stdout)
	if err != nil {
		return exitCode(stderr, err)
	}
	if !ok {
		return 1
	}
	return 0
}

func status(ctx context.Context, name string, environ []string, stdout io.Writer) (healthy bool, err error) {
	s, err := openState(environ, name)
	if err != nil {
		return false, err
	}
	o, found, err := s.loadOptions()
	if err != nil {
		return false, err
	}
	d := newDocker(environ)
	if !found {
		if d.preflight(ctx) == nil && s.heldByDocker(ctx, d) {
			return false, failf("no deployment named %q in %s, but Docker holds project %s; remove it with: %s down -purge -name %s", name, s.Dir, s.Project, Program, name)
		}
		return false, failf("no deployment named %q (run %s up)", name, Program)
	}
	if err := d.preflight(ctx); err != nil {
		return false, err
	}
	svcs, err := s.services(ctx, d)
	if err != nil {
		return false, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "deployment %s (%s)\nstate %s\nurl %s\nimage %s\n", s.Name, s.Project, s.Dir, o.url(), o.Image)
	if o.PostgresDSN == "" {
		b.WriteString("postgres sibling container\n")
	} else {
		fmt.Fprintf(&b, "postgres external (%s)\n", redactedDatabase(o.PostgresDSN))
	}
	if root, err := rootca.Root(s.rootDir()); err == nil {
		fmt.Fprintf(&b, "root %s\n", pki.Thumbprint(root.Raw))
	} else {
		b.WriteString("root missing\n")
	}
	if c, ok, err := s.storedIntermediate(); err == nil && ok {
		fmt.Fprintf(&b, "intermediate until %s\n", c.NotAfter.UTC().Format(time.RFC3339))
	} else {
		b.WriteString("intermediate none\n")
	}
	if o.Human != "" {
		fmt.Fprintf(&b, "human %s (Dex %s)\n", o.Human, dexIssuer(o.DexPort))
	}
	want := []string{"server"}
	if o.PostgresDSN == "" {
		want = append(want, "postgres")
	}
	if o.Human != "" {
		want = append(want, "dex")
	}
	healthy = true
	for _, w := range want {
		st := "missing"
		for _, sv := range svcs {
			if sv.Service == w {
				st = sv.State
			}
		}
		if st != "running" {
			healthy = false
		}
		fmt.Fprintf(&b, "%s %s\n", w, st)
	}
	answering := probe(ctx, o.probeURL(), probeTimeout)
	if !answering {
		healthy = false
	}
	fmt.Fprintf(&b, "answering %s\n", map[bool]string{true: "yes", false: "no"}[answering])
	_, err = io.WriteString(stdout, b.String())
	return healthy, err
}

// heldByDocker is whether D3 or D4 shows the project; a failed call counts as no.
func (s state) heldByDocker(ctx context.Context, d docker) bool {
	if svcs, err := s.services(ctx, d); err == nil && len(svcs) > 0 {
		return true
	}
	vols, err := d.output(ctx, nil, "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+s.Project)
	return err == nil && len(strings.TrimSpace(string(vols))) > 0
}

// redactedDatabase is host:port/database of a postgres URL: no user, no
// password, no query.
func redactedDatabase(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "unreadable"
	}
	return u.Host + u.Path
}

// runLogs implements `logs [-name N] [-follow] [-n N] [server|postgres|dex]`
// (D15); the exit code is docker's.
func runLogs(ctx context.Context, args, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	var follow bool
	lines := defaultLogLines
	name, rest, err := parseName("logs", args, true, func(f *flag.FlagSet) {
		f.BoolVar(&follow, "follow", false, "")
		f.IntVar(&lines, "n", defaultLogLines, "")
	})
	svc := "server"
	if err == nil {
		switch {
		case len(rest) > 1:
			err = usagef("logs takes at most one service")
		case len(rest) == 1:
			svc = rest[0]
		}
	}
	if err == nil && svc != "server" && svc != "postgres" && svc != "dex" {
		err = usagef("logs: unknown service %q (want server, postgres or dex)", svc)
	}
	if err == nil && lines < 0 {
		err = usagef("logs: -n must not be negative")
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
		return quietCancel(ctx, stderr, err)
	}
	sub := []string{"logs"}
	if follow {
		sub = append(sub, "--follow")
	}
	sub = append(sub, "--tail", strconv.Itoa(lines), svc)
	exit, err := d.run(ctx, nil, stdout, stderr, s.compose(sub...)...)
	if err != nil {
		return quietCancel(ctx, stderr, d.cannotRun(err))
	}
	if ctx.Err() != nil {
		return 0
	}
	return exit
}

// quietCancel is exit 0 without a message when the user ended the command
// (Ctrl-C ends a follow), else err's exit code.
func quietCancel(ctx context.Context, stderr io.Writer, err error) int {
	if ctx.Err() != nil {
		return 0
	}
	return exitCode(stderr, err)
}
