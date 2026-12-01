package client

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// logRecs captures the records of an injected logger as decoded JSON.
type logRecs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logRecs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// newRecs is a JSON logger at debug level and the capture behind it.
func newRecs() (*slog.Logger, *logRecs) {
	r := &logRecs{}
	return slog.New(slog.NewJSONHandler(r, &slog.HandlerOptions{Level: slog.LevelDebug})), r
}

// raw is everything written, for a content check.
func (l *logRecs) raw() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// all is one map per record; a line that is not one JSON object fails the test.
func (l *logRecs) all(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.raw()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not a JSON record: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// find is the records with this msg.
func (l *logRecs) find(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range l.all(t) {
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}
