package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/server/cmd"
	"github.com/ericfitz/agentmesh/internal/version"
)

func runCapture(args, environ []string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, environ, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunVersion(t *testing.T) {
	for _, a := range []string{"version", "-v", "--version"} {
		code, out, errs := runCapture([]string{a}, nil)
		if code != 0 || out != version.Version+"\n" || errs != "" {
			t.Fatalf("%s: code %d stdout %q stderr %q", a, code, out, errs)
		}
	}
}

func TestRunServesWithoutACommand(t *testing.T) {
	code, _, errs := runCapture(nil, nil)
	if code != 2 || !strings.Contains(errs, "exactly one of sqlite or postgres is required") {
		t.Fatalf("code %d stderr %q", code, errs)
	}
}

func TestRunReadsTheEnvironmentWithoutArguments(t *testing.T) {
	env := []string{"AGENTMESH_SERVER_SQLITE=" + filepath.Join(t.TempDir(), "x.db")}
	code, _, errs := runCapture(nil, env)
	if code != 2 || !strings.Contains(errs, "listen is required") {
		t.Fatalf("code %d stderr %q", code, errs)
	}
}

func TestRunAdmin(t *testing.T) {
	code, _, errs := runCapture([]string{"admin"}, nil)
	if code != 2 || !strings.Contains(errs, "a subcommand is required") {
		t.Fatalf("code %d stderr %q", code, errs)
	}
}

func TestRunRefusesTheServerWord(t *testing.T) {
	for _, args := range [][]string{{"server"}, {"server", "admin", "users", "list"}} {
		code, out, errs := runCapture(args, nil)
		if code != 2 || !strings.Contains(errs, `unexpected argument "server"`) || out != "" {
			t.Fatalf("%v: code %d stdout %q stderr %q", args, code, out, errs)
		}
	}
}

func TestRunHelp(t *testing.T) {
	for _, a := range []string{"help", "-h"} {
		code, out, errs := runCapture([]string{a}, nil)
		if code != 0 || !strings.Contains(out, "-listen") || !strings.Contains(out, "-registration") || errs != "" {
			t.Fatalf("%s: code %d stdout %q stderr %q", a, code, out, errs)
		}
	}
}

// TestServerSignalHelper is the child process of TestServerSecondSignal: it
// stands in for `agentmesh-server` between the first signal and the second.
func TestServerSignalHelper(t *testing.T) {
	if os.Getenv("AGENTMESH_TEST_SERVER_SIGNAL_HELPER") != "1" {
		t.Skip("child process of TestServerSecondSignal")
	}
	forceExitAfter = time.Second
	ctx := serverSignalContext()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("canceled")
	<-cmd.AbortFrom(ctx)
	fmt.Println("aborted")
	time.Sleep(time.Minute) // a server that never returns: the forced exit must end the process
}

// The first signal cancels the context and the process stays alive (the
// server delays and drains); the second closes the abort channel (the server
// releases its locks and exits 1) and, if nothing returns, the process exits 1
// by itself after forceExitAfter (issue #36, ADR 0010 addendum decision 4).
func TestServerSecondSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT cannot be delivered to a child process on Windows")
	}
	child := exec.Command(os.Args[0], "-test.run=^TestServerSignalHelper$")
	child.Env = append(os.Environ(), "AGENTMESH_TEST_SERVER_SIGNAL_HELPER=1")
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill() })
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	waitLine := func(want string) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("child exited before printing %q", want)
				}
				if l == want {
					return
				}
			case <-timeout:
				t.Fatalf("child did not print %q", want)
			}
		}
	}
	waitLine("ready")
	if err := child.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waitLine("canceled")
	// The first signal does not end the process (default handling stays off).
	select {
	case l := <-lines:
		t.Fatalf("child printed %q after one signal", l)
	case <-time.After(300 * time.Millisecond):
	}
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitLine("aborted")
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("child ended with %v, want exit 1", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the process did not exit after the second signal")
	}
}
