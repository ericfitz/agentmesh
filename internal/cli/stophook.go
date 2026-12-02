package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/client/localmode"
	"github.com/ericfitz/agentmesh/internal/diaglog"
	"github.com/ericfitz/agentmesh/internal/profile"
)

// hookBudget bounds a whole hook run (Decision 41, choice 8). A var so tests
// do not wait.
var hookBudget = 500 * time.Millisecond

// stopHookInput is the part of a Stop hook's stdin that RunStopHook reads.
// Claude Code and Codex send snake_case; Grok sends camelCase.
type stopHookInput struct {
	Cwd                string `json:"cwd"`
	StopHookActive     bool   `json:"stop_hook_active"`
	StopHookActiveGrok bool   `json:"stopHookActive"`
}

// hookLogQuiet is how long a hook failure silences the next ones: a failure
// is written only when no hook-*.log in the log directory (a backup counts)
// changed within this window, so a long outage leaves about six files an hour
// instead of one per turn per agent (issue #80, Eric 2026-12-02).
// A var so a test that needs every failure written can set it to zero.
var hookLogQuiet = 10 * time.Minute

// hookLogRecent reports whether a hook log in dir changed within hookLogQuiet
// of now. A directory that does not read counts as not recent (the write is
// then tried, and ignored if it fails).
func hookLogRecent(dir string, now time.Time) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "hook-") || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) < hookLogQuiet {
			return true
		}
	}
	return false
}

// hookLog records one fall-open failure as an Error record `hook fell open`
// (stage, err) in <data dir>/logs/hook-<pid>.log through diaglog (ADR 0022).
// The file is created here, on the first failure, so a successful hook leaves
// nothing behind. The open is a local file create and the write is one record,
// so the hook never waits on it. It writes nothing when a hook log changed in
// the last hookLogQuiet. Any failure to open or write is ignored: the
// hook's exit is 0 either way. The error text is capped at 1000 bytes.
func hookLog(dataDir, stage string, err error) {
	if hookLogRecent(filepath.Join(dataDir, "logs"), time.Now()) {
		return
	}
	log, _, closeLog, oerr := diaglog.Open(diaglog.Options{DataDir: dataDir, Kind: "hook", Pid: os.Getpid()})
	if oerr != nil {
		return
	}
	defer closeLog()
	msg := err.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	log.Error("hook fell open", "stage", stage, "err", msg)
}

// hookResult is what a hook's work produced: the bytes for stdout, or the
// stage and error it fell open on. Both empty is a silent success.
type hookResult struct {
	out   []byte
	stage string
	err   error
}

// runHook runs work under hookBudget and always returns 0. The work runs in a
// goroutine so that a step that ignores its context cannot hold the hook past
// the budget; its result is written here, never from the goroutine.
func runHook(ctx context.Context, environ []string, stdout io.Writer, work func(context.Context) hookResult) int {
	dataDir, derr := profile.DataDir(environ)
	ctx, cancel := context.WithTimeout(ctx, hookBudget)
	defer cancel()
	ch := make(chan hookResult, 1)
	go func() { ch <- work(ctx) }()
	select {
	case r := <-ch:
		switch {
		case r.err != nil:
			stage := r.stage
			if ctx.Err() != nil {
				stage = "budget"
			}
			if derr == nil {
				hookLog(dataDir, stage, r.err)
			}
		case len(r.out) > 0:
			_, _ = stdout.Write(r.out)
		}
	case <-ctx.Done():
		if derr == nil {
			hookLog(dataDir, "budget", ctx.Err())
		}
	}
	return 0
}

// statusRead reads the agent list for the nudge. A var so a test can stall or
// fail it.
var statusRead = func(ctx context.Context, b bus.Bus) ([]bus.AgentStatusEntry, error) {
	return b.AgentStatuses(ctx)
}

type statusResult struct {
	entries []bus.AgentStatusEntry
	err     error
}

// statusMargin is the share of hookBudget kept back from the status wait, so
// a status read that never answers is dropped before runHook's own deadline
// and the message part still goes out.
func statusMargin() time.Duration { return hookBudget / 5 }

func stopHookWork(ctx context.Context, environ []string, stdin io.Reader) hookResult {
	var hi stopHookInput
	if err := json.NewDecoder(stdin).Decode(&hi); err != nil {
		return hookResult{stage: "decode", err: err}
	}
	if hi.StopHookActive || hi.StopHookActiveGrok {
		return hookResult{}
	}
	dataDir, err := profile.DataDir(environ)
	if err != nil {
		return hookResult{stage: "locate", err: err}
	}
	l, err := locateSession(dataDir, "", processTable, selfPID())
	if err != nil {
		return hookResult{stage: "locate", err: err}
	}
	if l.Parked {
		return hookResult{} // decision 18: nothing wakes a parked session
	}
	// Profile and identity come from the state file only (bindProfile on zero
	// flags), never from flags, the environment or the repository file.
	// NoDiscover: the hook's budget is 500 ms, so it makes no discover call (it
	// only peeks, which carries no trust number).
	o := client.Options{Environ: environ, Cwd: hi.Cwd, NoDiscover: true}
	if err := bindProfile(&o, l); err != nil {
		return hookResult{stage: "bind", err: err}
	}
	o.Local = localmode.Open
	if testClientOptions != nil {
		testClientOptions(&o)
	}
	conn, err := client.Open(ctx, o)
	if err != nil {
		return hookResult{stage: "open", err: err}
	}
	defer func() { _ = conn.Close() }()

	// The status read runs beside Peek, inside the same budget (decision 16).
	statusCtx := ctx
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		statusCtx, cancel = context.WithDeadline(ctx, dl.Add(-statusMargin()))
		defer cancel()
	}
	statusCh := make(chan statusResult, 1)
	wantNudge := l.Primary && conn.Resolved.Hooks.StaleMinutes() > 0
	if wantNudge {
		read, b := statusRead, conn.Bus
		go func() {
			e, serr := read(statusCtx, b)
			statusCh <- statusResult{e, serr}
		}()
	}

	r, err := conn.Bus.Peek(ctx, bus.PeekInput{Session: l.Session})
	if bus.CodeOf(err) == bus.CodeSessionLapsed {
		again, rerr := resumeIfLapsed(ctx, conn.Bus, l, err)
		if rerr != nil {
			return hookResult{stage: "resume", err: rerr}
		}
		if again {
			r, err = conn.Bus.Peek(ctx, bus.PeekInput{Session: l.Session})
		}
	}
	if err != nil {
		return hookResult{stage: "peek", err: err}
	}
	nudge := ""
	if wantNudge {
		nudge = stopNudgeFor(statusCtx, statusCh, environ, conn.Resolved.Identity, conn.Resolved.Hooks.StaleMinutes())
	}
	if r.Count == 0 {
		if nudge == "" {
			return hookResult{}
		}
		return blockResult(nudge)
	}
	display := l.DisplayName
	if display == "" {
		display = conn.Resolved.Identity
	}
	names := make([]string, 0, len(r.Channels))
	for _, c := range r.Channels {
		names = append(names, c.Channel)
	}
	head := fmt.Sprintf("Agentmesh: %d new message(s) for %s on %s. Call receive "+
		"(ack the previous batch) and handle what concerns you. ", r.Count, display, strings.Join(names, ", "))
	// Codex has no idle wake (v1 ADR 0025 decision 1): it gets no wait sentence.
	tail := "Then stop."
	if !strings.HasPrefix(strings.ToLower(l.HarnessClient), "codex") {
		tail = "Then make sure a background `agentmesh wait` is running " +
			"(in a background shell; on Claude Code, Bash with run_in_background; start one if none is; it replaces any running wait or watch) " +
			"so the next message wakes you, and stop. If it exits 2, read stderr; do not loop."
	}
	if nudge != "" {
		nudge += " "
	}
	return blockResult(nudge + head + tail)
}

// blockResult is the Stop hook's one block decision.
func blockResult(reason string) hookResult {
	b, err := json.Marshal(map[string]string{"decision": "block", "reason": reason})
	if err != nil {
		return hookResult{stage: "peek", err: err}
	}
	return hookResult{out: append(b, '\n')}
}

// stopNudgeFor takes the status read's answer if it arrives before ctx ends
// and builds the nudge from the bound identity's entry; a failed or late read
// leaves one hook-<pid>.log record (stage status) and no nudge. Nothing is read, and
// nothing logged, when the nudge could not apply anyway.
func stopNudgeFor(ctx context.Context, ch <-chan statusResult, environ []string, identity string, staleMinutes int) string {
	var res statusResult
	select {
	case res = <-ch: // an answer that arrived is never dropped
	default:
		select {
		case res = <-ch:
		case <-ctx.Done():
			res.err = ctx.Err()
		}
	}
	if res.err != nil {
		if dataDir, err := profile.DataDir(environ); err == nil {
			hookLog(dataDir, "status", res.err)
		}
		return ""
	}
	var entry *bus.AgentStatusEntry
	for i := range res.entries {
		if res.entries[i].Identity == identity {
			entry = &res.entries[i]
			break
		}
	}
	return stopNudge(entry, true, staleMinutes, time.Now())
}

// RunStopHook is the Stop hook (choice 8, Decision 41): when messages above
// the session's watch floor are waiting it prints
// {"decision":"block","reason":...} so the harness keeps the agent working;
// otherwise nothing. It always exits 0, falling open on any failure within
// hookBudget and leaving one record in hook-<pid>.log. It never blocks a stop the
// harness is already continuing because of a Stop hook. Its only write is the
// resume of a lapsed session.
func RunStopHook(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runHook(ctx, environ, stdout, func(ctx context.Context) hookResult {
		return stopHookWork(ctx, environ, stdin)
	})
}
