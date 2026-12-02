package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/diaglog"
	"github.com/ericfitz/agentmesh/internal/testkit"
)

// logsDoc is the non-follow document.
type logsDoc struct {
	Dir   string `json:"dir"`
	Files []struct {
		Path, Kind string
		Pid        int
		Size       int64
		Modified   string
	} `json:"files"`
	Records []map[string]any `json:"records"`
}

func TestLogsListsAndMerges(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w := func(name string, lines ...string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("mcp-100.log", `{"time":"2026-12-01T10:00:00.000Z","msg":"a1"}`, `{"time":"2026-12-01T10:00:02.000Z","msg":"a3"}`)
	w("tui-200.log", `{"time":"2026-12-01T10:00:01.000Z","msg":"b2"}`, `{"time":"2026-12-01T10:00:03.000Z","msg":"b4"}`)
	w("mcp-100-2026-11-30T09-00-00.000.log", `{"time":"2026-11-30T09:00:00.000Z","msg":"old"}`)
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), nil, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	var d logsDoc
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	if d.Dir != dir || len(d.Files) != 3 {
		t.Fatalf("dir %q files %+v", d.Dir, d.Files)
	}
	var got []string
	for _, r := range d.Records {
		got = append(got, fmt.Sprint(r["msg"], "@", r["file"]))
	}
	want := "old@mcp-100-2026-11-30T09-00-00.000.log a1@mcp-100.log b2@tui-200.log a3@mcp-100.log b4@tui-200.log"
	if strings.Join(got, " ") != want {
		t.Errorf("records %v, want %s", got, want)
	}
	f := d.Files[0]
	if f.Kind == "" || f.Pid == 0 || f.Size == 0 || f.Modified == "" || f.Path == "" {
		t.Errorf("file entry incomplete: %+v", f)
	}
}

func TestLogsEmptyDir(t *testing.T) {
	e := newTestEnv(t)
	for _, mk := range []bool{false, true} { // missing, then empty
		if mk {
			if err := os.MkdirAll(filepath.Join(e.DataDir, "logs"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		var out, errb bytes.Buffer
		if code := RunLogs(context.Background(), nil, e.Environ, nil, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr %q", code, errb.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if string(raw["files"]) != "[]" || string(raw["records"]) != "[]" {
			t.Errorf("files %s records %s", raw["files"], raw["records"])
		}
	}
}

func TestLogsSkipsCorruptLines(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	long := `{"time":"2026-12-01T10:00:00.500Z","msg":"long","pad":"` + strings.Repeat("z", 100<<10) + `"}`
	body := "garbage\n{\"time\":\"2026-12-01T10:00:00.000Z\",\"msg\":\"ok\"}\n{\"truncated\n" + long + "\n[1,2]\n\n{\"time\":\"2026-12-01T10:00:01.000Z\",\"msg\":\"ok2\"}"
	if err := os.WriteFile(filepath.Join(dir, "hook-7.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), nil, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	var d logsDoc
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Records) != 3 || d.Records[0]["msg"] != "ok" || d.Records[1]["msg"] != "long" || d.Records[2]["msg"] != "ok2" {
		t.Errorf("records %v", d.Records)
	}
}

func TestLogsKindFilter(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	for _, n := range []string{"mcp-1.log", "tui-2.log", "hook-3.log", "other.log"} {
		_ = os.WriteFile(filepath.Join(dir, n), []byte(`{"time":"2026-12-01T10:00:00.000Z","msg":"`+n+"\"}\n"), 0o600)
	}
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), []string{"-kind", "tui"}, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	var d logsDoc
	_ = json.Unmarshal(out.Bytes(), &d)
	if len(d.Files) != 1 || d.Files[0].Kind != "tui" || len(d.Records) != 1 || d.Records[0]["msg"] != "tui-2.log" {
		t.Errorf("doc %+v", d)
	}
	out.Reset()
	if code := RunLogs(context.Background(), nil, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	d = logsDoc{}
	_ = json.Unmarshal(out.Bytes(), &d)
	if len(d.Files) != 3 { // other.log is not a diagnostic file name
		t.Errorf("files %+v", d.Files)
	}
}

func TestLogsPidFilter(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	for _, n := range []string{"mcp-11.log", "mcp-12.log", "mcp-12-2026-11-30T09-00-00.000.log", "tui-112.log"} {
		_ = os.WriteFile(filepath.Join(dir, n), []byte(`{"time":"2026-12-01T10:00:00.000Z","msg":"x"}`+"\n"), 0o600)
	}
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), []string{"-pid", "12"}, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	var d logsDoc
	_ = json.Unmarshal(out.Bytes(), &d)
	if len(d.Files) != 2 || len(d.Records) != 2 {
		t.Errorf("doc %+v", d)
	}
	for _, f := range d.Files {
		if f.Pid != 12 {
			t.Errorf("pid %d", f.Pid)
		}
	}
}

func TestLogsCountCaps(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	var sb strings.Builder
	for i := 0; i < 150; i++ {
		fmt.Fprintf(&sb, `{"time":"2026-12-01T10:%02d:%02d.000Z","i":%d}`+"\n", i/60, i%60, i)
	}
	_ = os.WriteFile(filepath.Join(dir, "mcp-1.log"), []byte(sb.String()), 0o600)
	count := func(args ...string) []map[string]any {
		var out, errb bytes.Buffer
		if code := RunLogs(context.Background(), args, e.Environ, nil, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr %q", code, errb.String())
		}
		var d logsDoc
		_ = json.Unmarshal(out.Bytes(), &d)
		return d.Records
	}
	if r := count(); len(r) != 100 || r[99]["i"] != float64(149) || r[0]["i"] != float64(50) {
		t.Errorf("default count: %d records", len(r))
	}
	if r := count("-n", "3"); len(r) != 3 || r[0]["i"] != float64(147) {
		t.Errorf("-n 3: %v", r)
	}
	if r := count("-n", "10000"); len(r) != 150 {
		t.Errorf("-n 10000: %d", len(r))
	}
}

func TestLogsRejectsProfileFlag(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{{"-profile", "default"}, {"-identity", "pat"}} {
		var out, errb bytes.Buffer
		if code := RunLogs(context.Background(), args, e.Environ, nil, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%v: stdout %q", args, out.String())
		}
	}
	var out, errb bytes.Buffer
	if code := Main(context.Background(), []string{"logs", "-profile", "x"}, e.Environ, nil, &out, &errb); code != 2 {
		t.Errorf("Main: exit %d", code)
	}
}

func TestLogsRejectsBadFlagValues(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{
		{"-kind", "server"}, {"-kind", ""}, {"-pid", "0"}, {"-pid", "-4"}, {"-pid", "x"},
		{"-n", "0"}, {"-n", "-1"}, {"-n", "10001"}, {"-n", "5", "-follow"}, {"extra"},
	} {
		var out, errb bytes.Buffer
		if code := RunLogs(context.Background(), args, e.Environ, nil, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%v: stdout %q", args, out.String())
		}
		if !strings.HasPrefix(errb.String(), "agentmesh: logs: ") {
			t.Errorf("%v: stderr %q", args, errb.String())
		}
	}
}

func TestLogsStdoutFailure(t *testing.T) {
	e := newTestEnv(t)
	var errb bytes.Buffer
	if code := RunLogs(context.Background(), nil, e.Environ, nil, failWriter{}, &errb); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "agentmesh: writing the result to standard output failed: broken pipe") {
		t.Errorf("stderr %q", errb.String())
	}
}

// startFollow starts `logs -follow` with a short poll interval and returns its
// output and a stop func that cancels it and returns the exit code.
func startFollow(t *testing.T, e *testEnv, args ...string) (*testkit.LockedBuffer, func() int) {
	t.Helper()
	old := logsPollInterval
	logsPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { logsPollInterval = old })
	ctx, cancel := context.WithCancel(context.Background())
	out := &testkit.LockedBuffer{}
	done := make(chan int, 1)
	go func() {
		var errb bytes.Buffer
		done <- RunLogs(ctx, append([]string{"-follow"}, args...), e.Environ, nil, out, &errb)
	}()
	return out, func() int {
		cancel()
		select {
		case c := <-done:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("follow did not stop")
			return -1
		}
	}
}

// appendUntil appends a record carrying marker to path (create or append) on
// every attempt until out contains marker, or fails at the deadline. It makes
// no assumption about when the follower took its snapshot.
func appendUntil(t *testing.T, out *testkit.LockedBuffer, path, marker string, rewrite bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		line := fmt.Sprintf(`{"time":"2026-12-01T10:00:00.000Z","msg":"%s"}`+"\n", marker)
		flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if rewrite {
			flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		}
		f, err := os.OpenFile(path, flags, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(line)
		_ = f.Close()
		for j := 0; j < 20; j++ {
			if strings.Contains(out.String(), marker) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Fatalf("follow never printed %q; output %q", marker, out.String())
}

func TestLogsFollowSeesAppend(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	hist := filepath.Join(dir, "mcp-1.log")
	_ = os.WriteFile(hist, []byte(`{"time":"2026-12-01T09:00:00.000Z","msg":"history"}`+"\n"), 0o600)
	out, stop := startFollow(t, e, "-kind", "mcp")
	appendUntil(t, out, hist, "appended", false)
	appendUntil(t, out, hist, "long-"+strings.Repeat("q", 100<<10), false)
	appendUntil(t, out, filepath.Join(dir, "mcp-2.log"), "newfile", false) // a file created later
	_ = os.WriteFile(filepath.Join(dir, "tui-3.log"), []byte(`{"msg":"filtered-out"}`+"\n"), 0o600)
	if code := stop(); code != 3 {
		t.Errorf("exit %d, want 3", code)
	}
	s := out.String()
	if strings.Contains(s, "history") || strings.Contains(s, "filtered-out") {
		t.Errorf("output has history or a filtered file: %q", s)
	}
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil || m["file"] == nil {
			t.Errorf("line %q: %v", l, err)
		}
	}
}

func TestLogsFollowSurvivesRotation(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "mcp-1.log")
	_ = os.WriteFile(path, nil, 0o600)
	out, stop := startFollow(t, e)
	for i := 0; i < 5; i++ { // grow the file so the offset is large
		appendUntil(t, out, path, fmt.Sprintf("grow-padding-%d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", i), false)
	}
	appendUntil(t, out, path, "after-truncate", true) // truncate then one short line
	repl := filepath.Join(dir, "replacement.tmp")
	_ = os.WriteFile(repl, []byte(`{"msg":"after-replace","pad":"`+strings.Repeat("y", 2000)+"\"}\n"), 0o600)
	if err := os.Rename(repl, path); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "after-replace") {
		if time.Now().After(deadline) {
			t.Fatalf("replacement never followed: %q", out.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if code := stop(); code != 3 {
		t.Errorf("exit %d, want 3", code)
	}
}

// countOf counts the occurrences of marker in the follower's output.
func countOf(out *testkit.LockedBuffer, marker string) int {
	return strings.Count(out.String(), `"msg":"`+marker+`"`)
}

// A lumberjack rotation renames the followed file to a backup name and creates
// a new file under the old name: the unread tail prints once, nothing printed
// before is printed again, and the new file is read from its start.
func TestLogsFollowRenameAndCreateRotation(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "mcp-1.log")
	_ = os.WriteFile(path, []byte(`{"msg":"history"}`+"\n"), 0o600)
	out, stop := startFollow(t, e)
	appendUntil(t, out, path, "ready", false) // the follower is up; its repeats are not counted
	once := func(marker string, file string) {
		f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(`{"msg":"` + marker + `"}` + "\n")
		_ = f.Close()
	}
	once("before", path)
	waitFor := func(marker string) {
		deadline := time.Now().Add(10 * time.Second)
		for countOf(out, marker) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%q never printed: %q", marker, out.String())
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitFor("before")
	// Appending once more and renaming at once leaves the follower an unread
	// tail or none, depending on timing; both must print the marker once.
	once("tail", path)
	if err := os.Rename(path, filepath.Join(dir, "mcp-1-2026-12-01T10-00-02.000.log")); err != nil {
		t.Fatal(err)
	}
	once("fresh", path)
	waitFor("fresh")
	waitFor("tail")
	once("after", path)
	waitFor("after")
	if code := stop(); code != 3 {
		t.Errorf("exit %d, want 3", code)
	}
	for _, m := range []string{"before", "tail", "fresh", "after"} {
		if n := countOf(out, m); n != 1 {
			t.Errorf("%q printed %d times: %q", m, n, out.String())
		}
	}
	if countOf(out, "history") != 0 {
		t.Errorf("history printed: %q", out.String())
	}
}

// TestLogsBadFlagMessagePrintedOnce: an unknown flag prints the error once
// (with the command prefix) followed by the usage (issue #76 item 5).
func TestLogsBadFlagMessagePrintedOnce(t *testing.T) {
	e := newTestEnv(t)
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), []string{"-bogus"}, e.Environ, nil, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if n := strings.Count(errb.String(), "flag provided but not defined: -bogus"); n != 1 {
		t.Fatalf("error printed %d times: %q", n, errb.String())
	}
	if !strings.HasPrefix(errb.String(), "agentmesh: logs: ") || !strings.Contains(errb.String(), "Usage of agentmesh logs:") {
		t.Fatalf("stderr %q", errb.String())
	}
}

func TestLogsHelpExitsZero(t *testing.T) {
	e := newTestEnv(t)
	var out, errb bytes.Buffer
	if code := RunLogs(context.Background(), []string{"-h"}, e.Environ, nil, &out, &errb); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if out.Len() != 0 || !strings.Contains(errb.String(), "Usage of agentmesh logs:") || !strings.Contains(errb.String(), "-kind") {
		t.Fatalf("stdout %q, stderr %q", out.String(), errb.String())
	}
}

// TestLogsKnowsEveryDiaglogKind: every kind diaglog exports is listed and
// accepted by -kind, so a new kind is never swept but unlisted.
func TestLogsKnowsEveryDiaglogKind(t *testing.T) {
	for _, k := range diaglog.Kinds {
		if !logsFileName.MatchString(k + "-7.log") {
			t.Errorf("kind %q: logsFileName does not match", k)
		}
		e := newTestEnv(t)
		var out, errb bytes.Buffer
		if code := RunLogs(context.Background(), []string{"-kind", k}, e.Environ, nil, &out, &errb); code != 0 {
			t.Errorf("-kind %s: exit %d, stderr %q", k, code, errb.String())
		}
	}
}
