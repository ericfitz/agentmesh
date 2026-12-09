package secret_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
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
