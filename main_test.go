package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

func TestRunVersion(t *testing.T) {
	for _, arg := range []string{"version", "-v", "--version"} {
		var out, errb bytes.Buffer
		if code := run([]string{arg}, nil, &out, &errb); code != 0 {
			t.Fatalf("%s: exit %d, stderr %q", arg, code, errb.String())
		}
		if got := strings.TrimSpace(out.String()); got != version.Version {
			t.Fatalf("%s: printed %q, want %q", arg, got, version.Version)
		}
	}
}

func TestRunHelp(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		var out, errb bytes.Buffer
		if code := run([]string{arg}, nil, &out, &errb); code != 0 {
			t.Fatalf("%s: exit %d", arg, code)
		}
		if out.String() != usage+"\n" || errb.Len() != 0 {
			t.Fatalf("%s: stdout %q stderr %q", arg, out.String(), errb.String())
		}
	}
}

func TestRunRejectsUnknownAndEmpty(t *testing.T) {
	for _, args := range [][]string{nil, {"frobnicate"}} {
		var out, errb bytes.Buffer
		if code := run(args, nil, &out, &errb); code != 2 {
			t.Fatalf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 || !strings.Contains(errb.String(), "usage: agentmesh") {
			t.Fatalf("%v: stdout %q stderr %q", args, out.String(), errb.String())
		}
	}
	var errb bytes.Buffer
	run([]string{"frobnicate"}, nil, io.Discard, &errb)
	if !strings.Contains(errb.String(), `unknown command "frobnicate"`) {
		t.Fatalf("stderr %q lacks the unknown-command line", errb.String())
	}
}

func TestUsageListsServer(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"help"}, nil, &out, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "|server|") {
		t.Fatalf("usage %q lacks the server command", out.String())
	}
}

func TestRunServerRejectsMissingFlags(t *testing.T) {
	var errb bytes.Buffer
	if code := run([]string{"server"}, nil, io.Discard, &errb); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if !strings.Contains(errb.String(), "exactly one of sqlite or postgres is required") {
		t.Fatalf("stderr %q", errb.String())
	}
}

// TestSignalContextHelper is the child process of TestSecondSignalExits, not a
// test of its own: it stands in for `agentmesh server` draining after the
// first signal.
func TestSignalContextHelper(t *testing.T) {
	if os.Getenv("AGENTMESH_TEST_SIGNAL_HELPER") != "1" {
		t.Skip("child process of TestSecondSignalExits")
	}
	ctx := signalContext()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("canceled")
	time.Sleep(time.Minute) // the Shutdown drain the second signal must cut short
}

// After the first SIGINT cancels the context, a second must restore the default
// action and end the process at once instead of waiting out the drain
// (os/signal.NotifyContext: default handling returns only after stop is
// called).
func TestSecondSignalExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT cannot be delivered to a child process on Windows")
	}
	child := exec.Command(os.Args[0], "-test.run=^TestSignalContextHelper$")
	child.Env = append(os.Environ(), "AGENTMESH_TEST_SIGNAL_HELPER=1")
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

	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	// The stop that restores default handling runs just after the context is
	// canceled, so a signal sent too early is swallowed: repeat until it counts.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-exited:
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("child ended with %v, want death by SIGINT", err)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
				t.Fatalf("child ended with %v, want death by SIGINT", err)
			}
			return
		case <-time.After(50 * time.Millisecond):
			_ = child.Process.Signal(syscall.SIGINT)
		case <-deadline:
			t.Fatal("a second SIGINT was swallowed: the signal stop is never called")
		}
	}
}

// The twenty-three commands: the twenty-two cases of cli.Main plus server. Each is in
// the usage line and none is answered as an unknown command.
func TestUsageListsEveryCommand(t *testing.T) {
	names := []string{"install", "uninstall", "config", "register", "login", "mcp", "server", "watch", "wait", "stop-hook", "subagent-hook",
		"session", "channels", "send", "receive", "history", "search", "memories", "tasks", "status", "tui", "version", "help"}
	if len(names) != 23 {
		t.Fatalf("%d names, want 23", len(names))
	}
	for _, n := range names {
		line, _, _ := strings.Cut(usage, "\n")
		if !strings.Contains(strings.TrimSuffix(strings.TrimPrefix(line, "usage: agentmesh <"), "> [flags]"), n) {
			t.Errorf("usage lacks %q", n)
		}
		var out, errb bytes.Buffer
		// -h makes every command print its flags and exit 0 without touching
		// anything; the unknown-command exit 2 is told apart by its message.
		code := run([]string{n, "-h"}, nil, &out, &errb)
		if strings.Contains(errb.String(), "unknown command") {
			t.Errorf("%s: answered as an unknown command (exit %d)", n, code)
		}
	}
	var errb bytes.Buffer
	if code := run([]string{"frobnicate"}, nil, io.Discard, &errb); code != 2 || !strings.Contains(errb.String(), "unknown command") {
		t.Errorf("unknown command: exit %d, stderr %q", code, errb.String())
	}
}

func TestUsageListsServerAdmin(t *testing.T) {
	// A bare `server admin` prints its usage and exits 2.
	var errb bytes.Buffer
	if code := run([]string{"server", "admin"}, nil, io.Discard, &errb); code != 2 || !strings.Contains(errb.String(), "subcommand is required") {
		t.Fatalf("server admin: exit %d, stderr %q", code, errb.String())
	}
}

// TestNoUnboundedLogsRemain fails when non-test Go code under internal/ or cmd/
// imports the deleted internal/logfile or names one of the retired shared log
// files (ADR 0022: the client logs through internal/diaglog, one file per
// process).
func TestNoUnboundedLogsRemain(t *testing.T) {
	retired := []string{"internal/logfile", "hook.log", "trust.log", "provenance.log", "AGENTMESH_LOG_MAX_BYTES", "AGENTMESH_LOG_FILES"}
	var hits []string
	for _, root := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, lit := range retired {
				if bytes.Contains(b, []byte(lit)) {
					hits = append(hits, path+": "+lit)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(hits) > 0 {
		t.Fatalf("retired log names remain:\n%s", strings.Join(hits, "\n"))
	}
}

// TestServerSignalHelper is the child process of TestServerSecondSignal: it
// stands in for `agentmesh server` between the first signal and the second.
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

// TestNoRetiredServerCommandText fails when non-test Go code under internal/
// or cmd/ still names the retired `agentmesh server` command in a usage line or
// an error prefix (ADR 0030 Decision 6: the server is the agentmesh-server
// binary). The log line `agentmesh server listening on` is not one of them.
func TestNoRetiredServerCommandText(t *testing.T) {
	retired := []string{"agentmesh server admin", "agentmesh server: "}
	var hits []string
	for _, root := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, lit := range retired {
				if bytes.Contains(b, []byte(lit)) {
					hits = append(hits, path+": "+lit)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(hits) > 0 {
		t.Fatalf("retired server command text remains:\n%s", strings.Join(hits, "\n"))
	}
}
