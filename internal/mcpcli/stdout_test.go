package mcpcli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// A result that cannot be written to standard output is exit 1 with the cause
// on standard error, never exit 0 (issue #44).
func TestResultWriteFailureIsExit1(t *testing.T) {
	environ, _ := testEnviron(t)
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"version"},
		{"help"},
		{"help", "register"},
		{"config", "-server", "https://h:1", "-identity", "pat"},
	} {
		var e bytes.Buffer
		code := Main(context.Background(), args, environ, strings.NewReader(""), failWriter{}, &e)
		if code != 1 || !strings.Contains(e.String(), "broken pipe") {
			t.Errorf("%v: code %d, stderr %q", args, code, e.String())
		}
	}
}

// nthFailWriter accepts n-1 writes and fails the nth and every later one.
type nthFailWriter struct{ n, seen int }

func (w *nthFailWriter) Write(p []byte) (int, error) {
	w.seen++
	if w.seen >= w.n {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

// Each ok line of check that cannot be written is exit 1 with the cause on
// standard error, never exit 0 (issue #72, #54 item 5).
func TestCheckWriteErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	base := startServer(t)
	environ, _ := testEnviron(t)
	if code, out, errs := run([]string{"register", "-server", base, "-identity", "pat"}, environ); code != 0 {
		t.Fatalf("register: %d %q %q", code, out, errs)
	}
	for n := 1; n <= 6; n++ {
		var e bytes.Buffer
		w := &nthFailWriter{n: n}
		code := Main(context.Background(), []string{"check"}, environ, strings.NewReader(""), w, &e)
		if code != 1 || !strings.Contains(e.String(), "broken pipe") {
			t.Errorf("write %d fails: code %d, stderr %q", n, code, e.String())
		}
	}
}
