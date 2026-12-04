package deploy

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/version"
)

func runMain(args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = Main(context.Background(), args, nil, strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

func TestMainVersion(t *testing.T) {
	for _, a := range []string{"version", "-v", "--version"} {
		code, out, errs := runMain(a)
		if code != 0 || out != version.Version+"\n" || errs != "" {
			t.Errorf("%s: %d %q %q", a, code, out, errs)
		}
	}
}

func TestMainHelp(t *testing.T) {
	for _, a := range []string{"help", "-h", "--help"} {
		code, out, errs := runMain(a)
		if code != 0 || errs != "" || !strings.HasPrefix(out, "usage: agentmesh-deploy <") {
			t.Fatalf("%s: %d %q %q", a, code, out, errs)
		}
		for name := range commands {
			if !strings.Contains(out, name) {
				t.Errorf("%s does not name %q", a, name)
			}
		}
	}
}

func TestMainNoCommand(t *testing.T) {
	code, out, errs := runMain()
	if code != 2 || out != "" || !strings.HasPrefix(errs, "usage: agentmesh-deploy <") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
}

func TestMainUnknownCommand(t *testing.T) {
	code, out, errs := runMain("bogus")
	if code != 2 || out != "" || errs != "agentmesh-deploy: unknown command \"bogus\"\n"+usage() {
		t.Fatalf("%d %q %q", code, out, errs)
	}
}

func TestUsageListsEveryCommand(t *testing.T) {
	first, _, _ := strings.Cut(usage(), "\n")
	want := map[string]bool{"version": true, "help": true}
	for name := range commands {
		want[name] = true
		if commandHelp[name] == "" {
			t.Errorf("commandHelp has no line for %q", name)
		}
	}
	_, list, _ := strings.Cut(first, "<")
	list, _, _ = strings.Cut(list, ">")
	got := strings.Split(list, "|")
	if len(got) != len(want) {
		t.Fatalf("first line %q lists %v, want %v", first, got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("first line lists unexpected %q", g)
		}
	}
	for name := range commandHelp {
		if _, ok := commands[name]; !ok {
			t.Errorf("commandHelp has a stale entry %q", name)
		}
	}
}

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestHelpVersionStdoutFailure(t *testing.T) {
	for _, a := range []string{"help", "version", "-h", "--version"} {
		var e bytes.Buffer
		if code := Main(context.Background(), []string{a}, nil, strings.NewReader(""), brokenPipe{}, &e); code != 1 || !strings.Contains(e.String(), "broken pipe") {
			t.Errorf("%s: code %d, stderr %q", a, code, e.String())
		}
	}
}

func TestHelpVersionRefuseArguments(t *testing.T) {
	for _, args := range [][]string{{"version", "extra"}, {"-v", "x"}, {"--version", "x"}, {"help", "x"}, {"-h", "x"}, {"--help", "x"}} {
		code, out, errs := runMain(args...)
		want := "agentmesh-deploy: " + args[0] + " takes no arguments\n" + usage()
		if code != 2 || out != "" || errs != want {
			t.Errorf("%v: %d %q %q", args, code, out, errs)
		}
	}
}

func TestCommandHelpFlag(t *testing.T) {
	for _, cmd := range []string{"up", "down", "status", "logs", "admin"} {
		for _, h := range []string{"-h", "-help", "--help"} {
			code, out, errs := runMain(cmd, h)
			if code != 0 || errs != "" || !strings.Contains(out, "usage: agentmesh-deploy "+cmd) || !strings.Contains(out, "AGENTMESH_DEPLOY_POSTGRES") {
				t.Errorf("%s %s: %d %q %q", cmd, h, code, out, errs)
			}
		}
	}
}

func TestUsageNotes(t *testing.T) {
	u := usage()
	for _, w := range []string{"AGENTMESH_DEPLOY_POSTGRES", "AGENTMESH_DOCKER", "keeps the value recorded", `-postgres ""`, `-human ""`, "-set name="} {
		if !strings.Contains(u, w) {
			t.Errorf("usage lacks %q", w)
		}
	}
}
