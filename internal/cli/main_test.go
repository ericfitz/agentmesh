package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestMain runs the tests from an empty directory: the commands find the
// nearest .local/agentmesh.json from the working directory, so a checkout
// where `agentmesh config` has run would otherwise select its profile.
//
// It also guards the real harness CLIs: fake claude, codex and grok scripts
// come first on PATH and record any call in a marker file; a run that reached
// one through a real seam (exec.LookPath and exec.Command) fails after the
// tests finish. Tests inject their own LookPath and Run; none may rely on the
// defaults. On Windows the fakes are .cmd batch files, which exec.LookPath
// finds through PATHEXT.
func TestMain(m *testing.M) { os.Exit(runInEmptyDir(m)) }

func runInEmptyDir(m *testing.M) int {
	dir, err := os.MkdirTemp("", "agentmesh-cli-test-")
	if err == nil {
		err = os.Chdir(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	marker, err := installCLIGuard(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain:", err)
		return 1
	}
	code := m.Run()
	if marker != "" {
		if calls, err := os.ReadFile(marker); err == nil {
			fmt.Fprintf(os.Stderr, "FAIL: a test reached a real harness CLI through the default seams:\n%s", calls)
			return 1
		}
	}
	return code
}

// installCLIGuard puts fake harness CLIs first on PATH and returns the marker
// file they append to.
func installCLIGuard(dir string) (string, error) {
	bin := filepath.Join(dir, "guard-bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return "", err
	}
	marker := filepath.Join(dir, "cli-guard-marker")
	for _, name := range []string{"claude", "codex", "grok"} {
		file, script := name, "#!/bin/sh\necho \""+name+" $*\" >> '"+marker+"'\nexit 1\n"
		if runtime.GOOS == "windows" {
			file, script = name+".cmd", "@echo "+name+" %* >> \""+marker+"\"\r\n@exit /b 1\r\n"
		}
		if err := os.WriteFile(filepath.Join(bin, file), []byte(script), 0o755); err != nil {
			return "", err
		}
	}
	return marker, os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// help and version that cannot be written are exit 1 (issue #44).
func TestHelpVersionStdoutFailure(t *testing.T) {
	for _, a := range []string{"help", "version", "-h", "--version"} {
		var e bytes.Buffer
		if code := Main(context.Background(), []string{a}, nil, strings.NewReader(""), failWriter{}, &e); code != 1 || !strings.Contains(e.String(), "broken pipe") {
			t.Errorf("%s: code %d, stderr %q", a, code, e.String())
		}
	}
}
