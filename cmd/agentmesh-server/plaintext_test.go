package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// hermeticPG changes process environment variables, so a test using it must
// never call t.Parallel. It clears the PG* environment (restored afterward) and points HOME
// at an empty directory, so the Postgres driver's defaults cannot change a
// result.
func hermeticPG(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, val, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "PG") {
			_ = os.Unsetenv(name)
			t.Cleanup(func() { _ = os.Setenv(name, val) })
		}
	}
	t.Setenv("HOME", t.TempDir())
}

// warnRecords returns the records of out whose msg is the plaintext warning.
func warnRecords(t *testing.T, out string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, l := range strings.Split(out, "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == plaintextWarning {
			recs = append(recs, m)
		}
	}
	return recs
}

const plaintextExtra = "db_allow_plaintext: true\n"

// ADR 0004 Decision 3: with db_allow_plaintext on, serve writes one warn
// record to stdout before the first connection, whatever log_level says.
// The port is closed, so the first connection fails.
func TestServe_PlaintextWarn(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		env   []string
		want  int
	}{
		{"on", plaintextExtra, nil, 1},
		{"on with log_level error", plaintextExtra + "log_level: error\n", nil, 1},
		{"on from the environment", "log_level: error\n", []string{"AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=true"}, 1},
		{"off", "", nil, 0},
		{"off explicitly", "db_allow_plaintext: false\n", nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"serve", "--config", writeConfig(t, c.extra)}, c.env, &stdout, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), "store unreachable") {
				t.Fatalf("exit %d, stderr %q; want 1 with the first connection failing", code, stderr.String())
			}
			recs := warnRecords(t, stdout.String())
			if len(recs) != c.want {
				t.Fatalf("%d warn records in stdout %q, want %d", len(recs), stdout.String(), c.want)
			}
			if c.want == 1 && recs[0]["level"] != "warn" {
				t.Errorf("level = %v, want warn", recs[0]["level"])
			}
			if len(warnRecords(t, stderr.String())) != 0 {
				t.Errorf("a warn record reached stderr: %q", stderr.String())
			}
		})
	}
}

// The same for admin schema apply, which writes to its stderr.
func TestAdmin_PlaintextWarn(t *testing.T) {
	const role = "db_runtime_role: rt\n"
	cases := []struct {
		name  string
		extra string
		env   []string
		want  int
	}{
		{"on", role + plaintextExtra, nil, 1},
		{"on with log_level error", role + plaintextExtra + "log_level: error\n", nil, 1},
		{"on from the environment", role + "log_level: error\n", []string{"AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=true"}, 1},
		{"off", role, nil, 0},
		{"off explicitly", role + "db_allow_plaintext: false\n", nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := []string{"admin", "schema", "apply", "--config", writeConfig(t, c.extra)}
			code := run(context.Background(), args, c.env, &stdout, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), "store unreachable") {
				t.Fatalf("exit %d, stderr %q; want 1 with the first connection failing", code, stderr.String())
			}
			recs := warnRecords(t, stderr.String())
			if len(recs) != c.want {
				t.Fatalf("%d warn records in stderr %q, want %d", len(recs), stderr.String(), c.want)
			}
			if c.want == 1 && recs[0]["level"] != "warn" {
				t.Errorf("level = %v, want warn", recs[0]["level"])
			}
			if len(warnRecords(t, stdout.String())) != 0 {
				t.Errorf("a warn record reached stdout: %q", stdout.String())
			}
		})
	}
}
