package secret_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ericfitz/agentmesh/internal/secret"
)

const sentinel = "SENTINEL-pw-7f3a"

type exported struct {
	User     string
	Password secret.String
}

type unexported struct {
	user     string
	password secret.String
}

func TestSecret_Masked(t *testing.T) {
	s := secret.New(sentinel)
	if s.Reveal() != sentinel {
		t.Fatal("Reveal does not return the value")
	}
	values := map[string]any{
		"exported":            exported{User: "u", Password: s},
		"pointer to exported": &exported{User: "u", Password: s},
		"unexported":          unexported{user: "u", password: s},
		"bare":                s,
	}
	for name, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if out := fmt.Sprintf(verb, v); strings.Contains(out, sentinel) {
				t.Errorf("%s printed with %s shows the value", name, verb)
			}
		}
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Info("m", "v", v)
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("m", "v", v)
		if strings.Contains(buf.String(), sentinel) {
			t.Errorf("%s logged through slog shows the value", name)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Errorf("%s: json.Marshal: %v", name, err)
		}
		if strings.Contains(string(out), sentinel) {
			t.Errorf("%s marshaled to JSON shows the value", name)
		}
	}
	if got := fmt.Sprint(s); got != "[redacted]" {
		t.Errorf("String() = %q, want [redacted]", got)
	}
	text, err := s.MarshalText()
	if err != nil || string(text) != "[redacted]" {
		t.Errorf("MarshalText = %q, %v", text, err)
	}
}

func TestRedact(t *testing.T) {
	base := fmt.Errorf("dial oracle://u:%s@h/x failed", sentinel)
	err := secret.Redact(base, sentinel, "oracle://u:")
	if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "oracle://u:") {
		t.Error("Redact left a value in the text")
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Error("Redact did not mark the removal")
	}
	if secret.Redact(nil, sentinel) != nil {
		t.Error("Redact(nil) is not nil")
	}
	// Empty values are ignored, not used to redact everything.
	if got := secret.Redact(fmt.Errorf("plain"), "").Error(); got != "plain" {
		t.Errorf("Redact with an empty value = %q", got)
	}
}

func TestRedact_LongestFirstAndEscaped(t *testing.T) {
	pw := "p@ss/word"
	dsn := "oracle://u:" + pw + "@h/x"
	// The password is listed first: replacing it first would leave the rest
	// of the DSN in the text.
	err := secret.Redact(fmt.Errorf("open %s failed; escaped p%%40ss%%2Fword; path p@ss%%2Fword", dsn), pw, dsn)
	got := err.Error()
	if strings.Contains(got, "oracle://u:") {
		t.Error("the DSN's remainder is left: values were not replaced longest first")
	}
	if strings.Contains(got, "p%40ss%2Fword") || strings.Contains(got, "p@ss%2Fword") {
		t.Error("a URL-escaped form of the password is left")
	}
}

func TestReadLine(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	for name, content := range map[string]string{
		"plain": sentinel,
		"lf":    sentinel + "\n",
		"crlf":  sentinel + "\r\n",
	} {
		t.Run("ok/"+name, func(t *testing.T) {
			got, err := secret.ReadLine(write(name, content))
			if err != nil {
				t.Fatalf("ReadLine(%s): %v", name, err)
			}
			if got.Reveal() != sentinel {
				t.Fatalf("ReadLine(%s) = %q, want sentinel", name, got.Reveal())
			}
		})
	}

	// Symlink to a regular file is accepted (mounted secrets are commonly symlinks).
	target := write("sym_target", sentinel+"\n")
	symPath := filepath.Join(dir, "sym_link")
	if err := os.Symlink(target, symPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got, err := secret.ReadLine(symPath); err != nil || got.Reveal() != sentinel {
		t.Fatalf("ReadLine(symlink) = (%q, %v), want sentinel", got.Reveal(), err)
	}

	// Non-regular files (directory and FIFO) are refused without blocking.
	fifoPath := filepath.Join(dir, "secret.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	for name, tc := range map[string]struct {
		path    string
		wantErr error
	}{
		"missing":         {filepath.Join(dir, "nope"), secret.ErrReadFailed},
		"directory":       {dir, secret.ErrReadFailed},
		"fifo":            {fifoPath, secret.ErrReadFailed},
		"empty":           {write("empty", ""), secret.ErrEmpty},
		"only lf":         {write("onlylf", "\n"), secret.ErrEmpty},
		"only crlf":       {write("onlycrlf", "\r\n"), secret.ErrEmpty},
		"two newlines":    {write("twonl", sentinel+"\n\n"), secret.ErrMultiLine},
		"two lines":       {write("twolines", sentinel+"\nsecond\n"), secret.ErrMultiLine},
		"lone cr":         {write("lonecr", sentinel+"\r"), secret.ErrMultiLine},
		"embedded cr":     {write("embcr", sentinel+"\rmore"), secret.ErrMultiLine},
		"oversized 64KiB": {write("huge", strings.Repeat("a", 65*1024)), secret.ErrReadFailed},
	} {
		t.Run("err/"+name, func(t *testing.T) {
			got, err := secret.ReadLine(tc.path)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ReadLine(%s) err = %v, want %v", name, err, tc.wantErr)
			}
			if !got.IsZero() {
				t.Fatalf("ReadLine(%s) returned non-zero secret on error", name)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("ReadLine(%s) error leaked sentinel: %v", name, err)
			}
		})
	}
}

func TestReadLine_Mode(t *testing.T) {
	for _, c := range []struct {
		mode os.FileMode
		want error
	}{{0o600, nil}, {0o400, nil}, {0o440, secret.ErrTooOpen}, {0o640, secret.ErrTooOpen}, {0o644, secret.ErrTooOpen}, {0o660, secret.ErrTooOpen}, {0o604, secret.ErrTooOpen}} {
		path := filepath.Join(t.TempDir(), "s")
		if err := os.WriteFile(path, []byte("value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, c.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := secret.ReadLine(path); !errors.Is(err, c.want) {
			t.Errorf("mode %o: %v, want %v", c.mode, err, c.want)
		}
	}
}
