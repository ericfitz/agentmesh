package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ericfitz/agentmesh/internal/diaglog"
	"github.com/ericfitz/agentmesh/internal/profile"
)

// Bounds of `logs -n` (ADR 0022 plan ruling 7).
const (
	logsDefaultCount = 100
	logsMaxCount     = 10000
)

// logsPollInterval is how often -follow looks at the files. A var so tests do
// not wait a quarter second.
var logsPollInterval = 250 * time.Millisecond

// logsFileName is the name of a diagnostic file or lumberjack backup:
// <kind>-<pid>.log or <kind>-<pid>-<timestamp>.log (see internal/diaglog).
var logsFileName = regexp.MustCompile(`^(` + strings.Join(diaglog.Kinds, "|") + `)-(\d+)(?:-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3})?\.log$`)

// logsFile is one entry of the document's files member.
type logsFile struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Pid      int    `json:"pid"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

// logsFilter selects files by kind and pid (zero values select all).
type logsFilter struct {
	kind string
	pid  int
}

// match returns the kind and pid of path's base name when it is a diagnostic
// file the filter selects.
func (f logsFilter) match(path string) (kind string, pid int, ok bool) {
	m := logsFileName.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return "", 0, false
	}
	pid, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	if (f.kind != "" && f.kind != m[1]) || (f.pid != 0 && f.pid != pid) {
		return "", 0, false
	}
	return m[1], pid, true
}

// logsRecord is a parsed line: the members unchanged plus "file".
type logsRecord struct {
	members map[string]json.RawMessage
	at      time.Time
	file    string
	line    int
}

// parseLogsLine parses one line as a JSON object and adds the file member; a
// line that is not a JSON object is skipped.
func parseLogsLine(line []byte, file string) (map[string]json.RawMessage, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(line, &m); err != nil || m == nil {
		return nil, false
	}
	name, _ := json.Marshal(file)
	m["file"] = name
	return m, true
}

// RunLogs is `agentmesh logs [-follow] [-kind mcp|tui|hook] [-pid N] [-n COUNT]`
// (ADR 0022 plan ruling 7): it lists the client's diagnostic files and prints
// their last records, or with -follow the records that arrive. It takes
// neither -profile nor -identity. Exit 3 is a signal during -follow.
func RunLogs(ctx context.Context, args []string, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	fs := newFlagSet("logs", stderr)
	follow := fs.Bool("follow", false, "print records as they are appended, until interrupted")
	kindList := strings.Join(diaglog.Kinds, ", ")
	kind := fs.String("kind", "", "only files of this kind: "+kindList)
	pid := fs.Int("pid", 0, "only files of this process id")
	n := fs.Int("n", logsDefaultCount, fmt.Sprintf("print the last COUNT records (1 to %d; not with -follow)", logsMaxCount))
	// The flag package prints the parse error and then the usage to its output;
	// both go to a buffer, and only the usage is kept, so a bad flag prints
	// the error once (with the command prefix) followed by the usage.
	var usage bytes.Buffer
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		fs.SetOutput(&usage)
		_, _ = fmt.Fprintf(&usage, "Usage of %s:\n", fs.Name())
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.Copy(stderr, &usage)
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "agentmesh: logs: %v\n%s", err, usage.String())
		return 2
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	bad := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "agentmesh: logs: "+format+"\n", a...)
		return 2
	}
	switch {
	case fs.NArg() != 0:
		return bad("unexpected argument %q", fs.Arg(0))
	case set["kind"] && !slices.Contains(diaglog.Kinds, *kind):
		return bad("-kind %q is not one of %s", *kind, kindList)
	case set["pid"] && *pid < 1:
		return bad("-pid %d must be a positive process id", *pid)
	case set["n"] && (*n < 1 || *n > logsMaxCount):
		return bad("-n %d is outside 1 to %d", *n, logsMaxCount)
	case set["n"] && *follow:
		return bad("-n does not apply to -follow (it starts at the end of the files)")
	}
	dataDir, err := profile.DataDir(environ)
	if err != nil {
		return bad("%v", err)
	}
	dir := filepath.Join(dataDir, "logs")
	filter := logsFilter{kind: *kind, pid: *pid}
	if *follow {
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		return followLogs(ctx, dir, filter, stdout, stderr)
	}
	return printLogs(dir, filter, *n, stdout, stderr)
}

// printLogs prints the one document of the non-follow mode.
func printLogs(dir string, filter logsFilter, count int, stdout, stderr io.Writer) int {
	paths, err := diaglog.List(dir)
	if err != nil {
		return fail(stderr, fmt.Errorf("logs: listing %s: %w", dir, err))
	}
	files := []logsFile{}
	var recs []logsRecord
	for _, p := range paths {
		kind, pid, ok := filter.match(p)
		if !ok {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue // removed since the listing
		}
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fail(stderr, fmt.Errorf("logs: reading %s: %w", p, err))
		}
		files = append(files, logsFile{Path: p, Kind: kind, Pid: pid, Size: fi.Size(), Modified: fi.ModTime().UTC().Format(time.RFC3339Nano)})
		base := filepath.Base(p)
		sc := bufio.NewReader(bytes.NewReader(data))
		for i := 0; ; i++ {
			line, rerr := sc.ReadBytes('\n')
			if m, ok := parseLogsLine(line, base); ok {
				var at time.Time
				var s string
				if json.Unmarshal(m["time"], &s) == nil {
					at, _ = time.Parse(time.RFC3339Nano, s)
				}
				recs = append(recs, logsRecord{members: m, at: at, file: base, line: i})
			}
			if rerr != nil {
				break
			}
		}
	}
	sort.SliceStable(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if !a.at.Equal(b.at) {
			return a.at.Before(b.at)
		}
		if a.file != b.file {
			return a.file < b.file
		}
		return a.line < b.line
	})
	if len(recs) > count {
		recs = recs[len(recs)-count:]
	}
	out := make([]map[string]json.RawMessage, len(recs))
	for i, r := range recs {
		out[i] = r.members
	}
	b, err := json.MarshalIndent(map[string]any{"dir": dir, "files": files, "records": out}, "", "  ")
	if err != nil {
		return fail(stderr, err)
	}
	return emit(stdout, stderr, string(b)+"\n")
}

// followState is what -follow remembers of one file: how far it has read, the
// file's identity (to see a replacement) and the bytes of an unfinished line.
type followState struct {
	off     int64
	info    os.FileInfo
	partial []byte
}

// followLogs prints one record per line for lines appended to the matching
// files after it starts, until ctx ends (exit 3). It reopens a file on every
// poll rather than holding it: a handle held without FILE_SHARE_DELETE would
// make lumberjack's rename fail on Windows. A file that shrank or was replaced
// restarts from its beginning.
func followLogs(ctx context.Context, dir string, filter logsFilter, stdout, stderr io.Writer) int {
	paths, err := diaglog.List(dir)
	if err != nil {
		return fail(stderr, fmt.Errorf("logs: listing %s: %w", dir, err))
	}
	states := map[string]*followState{}
	for _, p := range paths {
		if _, _, ok := filter.match(p); !ok {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			states[p] = &followState{off: fi.Size(), info: fi}
		}
	}
	tick := time.NewTicker(logsPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return 3
		case <-tick.C:
		}
		paths, err := diaglog.List(dir)
		if err != nil {
			return fail(stderr, fmt.Errorf("logs: listing %s: %w", dir, err))
		}
		seen := map[string]bool{}
		for _, p := range paths {
			if _, _, ok := filter.match(p); !ok {
				continue
			}
			seen[p] = true
			st := states[p]
			if st == nil {
				st = adoptRenamed(states, seen, p)
				states[p] = st
			}
			lines := st.poll(p)
			base := filepath.Base(p)
			for _, line := range lines {
				m, ok := parseLogsLine(line, base)
				if !ok {
					continue
				}
				b, err := json.Marshal(m)
				if err != nil {
					continue
				}
				if code := emit(stdout, stderr, string(b)+"\n"); code != 0 {
					return code
				}
			}
		}
		for p := range states {
			if !seen[p] {
				delete(states, p)
			}
		}
	}
}

// poll reads what was appended to path since the last poll and returns the
// complete lines; an unreadable file yields none (it is tried again).
func (st *followState) poll(path string) [][]byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	if (st.info != nil && !os.SameFile(st.info, fi)) || fi.Size() < st.off {
		st.off, st.partial = 0, nil
	}
	st.info = fi
	if fi.Size() == st.off {
		return nil
	}
	if _, err := f.Seek(st.off, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil && len(data) == 0 {
		return nil
	}
	st.off += int64(len(data))
	buf := append(st.partial, data...)
	last := bytes.LastIndexByte(buf, '\n')
	if last < 0 {
		st.partial = buf
		return nil
	}
	st.partial = append([]byte(nil), buf[last+1:]...)
	return bytes.Split(buf[:last], []byte{'\n'})
}

// adoptRenamed returns the state of a path new to the follower: when it is the
// followed file under a new name (lumberjack renamed it to a backup), that
// file's state moves to the new name so only its unread tail prints; otherwise
// it is a new file, read from its start. A state is moved only from a path that
// is gone or is no longer the same file.
//
// The scan runs on the paths in the order the caller lists them (sorted by
// name, diaglog.List). When rotation renames the live file to a backup and
// makes a fresh live file in the same poll, the backup name
// (<kind>-<pid>-<timestamp>.log) sorts before the live name
// (<kind>-<pid>.log), so the backup is adopted first and the new live file
// then reads from its start; the other order would hand the old state to the
// live path. The dependence is on that name order.
func adoptRenamed(states map[string]*followState, seen map[string]bool, path string) *followState {
	fi, err := os.Stat(path)
	if err == nil {
		for old, st := range states {
			if seen[old] || st.info == nil || !os.SameFile(st.info, fi) {
				continue
			}
			delete(states, old)
			return st
		}
	}
	return &followState{}
}
