package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func runCLISplit(args ...string) (code int, stdout, stderr string) {
	var outBuf, errBuf bytes.Buffer
	code = run(context.Background(), args, nil, &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func TestAdmin_Parse(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "none.yaml")
	cases := []struct {
		args []string
		want string
	}{
		// Missing / unknown group.
		{[]string{"admin"}, "admin"},
		{[]string{"admin", "bogus", "create"}, "bogus"},
		{[]string{"admin", argSentinel, "create"}, "(argument 2)"},

		// Missing / unknown verb per group.
		{[]string{"admin", "identity"}, "identity"},
		{[]string{"admin", "identity", "drop"}, "drop"},
		{[]string{"admin", "identity", argSentinel}, "(argument 3)"},
		{[]string{"admin", "enrollment-token"}, "enrollment-token"},
		{[]string{"admin", "enrollment-token", "delete"}, "delete"},
		{[]string{"admin", "enrollment-token", argSentinel}, "(argument 3)"},
		{[]string{"admin", "admins"}, "admins"},
		{[]string{"admin", "admins", "list"}, "list"},
		{[]string{"admin", "admins", argSentinel}, "(argument 3)"},

		// Unknown flags (named when valid flag syntax, positional otherwise, never echoing value).
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--force"}, "--force"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--force=" + argSentinel}, "--force"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--" + argSentinel + "=x"}, "(argument 8)"},
		{[]string{"admin", "identity", "retire", "--config", cfg, "--name", "a", "--force"}, "--force"},
		{[]string{"admin", "identity", "reset-credential", "--config", cfg, "--name", "a", "--scope", "s"}, "--scope"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--replaces", "true"}, "--replaces"},
		{[]string{"admin", "enrollment-token", "list", "--config", cfg, "--limit", "10"}, "--limit"},
		{[]string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id", "1", "--name", "a"}, "--name"},
		{[]string{"admin", "admins", "add", "--config", cfg, "--name", "a", "--scope", "s"}, "--scope"},
		{[]string{"admin", "admins", "remove", "--config", cfg, "--name", "a", "--host", "true"}, "--host"},

		// Missing required flags.
		{[]string{"admin", "identity", "create", "--name", "a"}, "--config"},
		{[]string{"admin", "identity", "create", "--config", cfg}, "--name"},
		{[]string{"admin", "identity", "retire", "--name", "a"}, "--config"},
		{[]string{"admin", "identity", "retire", "--config", cfg}, "--name"},
		{[]string{"admin", "identity", "reset-credential", "--config", cfg}, "--name"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg}, "--uses"},
		{[]string{"admin", "enrollment-token", "list"}, "--config"},
		{[]string{"admin", "enrollment-token", "revoke", "--config", cfg}, "--id"},
		{[]string{"admin", "admins", "add", "--config", cfg}, "--name"},
		{[]string{"admin", "admins", "remove", "--config", cfg}, "--name"},

		// Repeated flags.
		{[]string{"admin", "identity", "create", "--config", cfg, "--config", cfg, "--name", "a"}, "--config"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--name", "b"}, "--name"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--scope", "s1", "--scope", "s2"}, "--scope"},
		{[]string{"admin", "identity", "retire", "--config", cfg, "--name", "a", "--name", "b"}, "--name"},
		{[]string{"admin", "identity", "reset-credential", "--config", cfg, "--name", "a", "--name", "b"}, "--name"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--uses", "2"}, "--uses"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--label", "a", "--label", "b"}, "--label"},
		{[]string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id", "1", "--id", "2"}, "--id"},
		{[]string{"admin", "admins", "add", "--config", cfg, "--name", "a", "--name", "b"}, "--name"},
		{[]string{"admin", "admins", "remove", "--config", cfg, "--name", "a", "--name", "b"}, "--name"},

		// Missing / empty flag values.
		{[]string{"admin", "identity", "create", "--config", cfg, "--name"}, "--name"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name="}, "--name"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--scope", ""}, "--scope"},
		{[]string{"admin", "identity", "create", "--config", cfg, "--name", "a", "--jwks-file="}, "--jwks-file"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", ""}, "--uses"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--expires-in="}, "--expires-in"},
		{[]string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id="}, "--id"},

		// Unexpected positional arguments.
		{[]string{"admin", "identity", "retire", "--config", cfg, "--name="}, "--name"},
		{[]string{"admin", "identity", "retire", "--config", cfg, "--name", "a", argSentinel}, "unexpected argument 8"},
		{[]string{"admin", "enrollment-token", "list", "--config", cfg, argSentinel}, "unexpected argument 6"},
		{[]string{"admin", "admins", "add", "--config", cfg, "--name", "a", argSentinel}, "unexpected argument 8"},

		// Non-integer values for integer flags (never echoing the bad value).
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", argSentinel}, "--uses"},
		{[]string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--expires-in", argSentinel}, "--expires-in"},
		{[]string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id", argSentinel}, "--id"},
	}

	for _, tc := range cases {
		code, stdout, stderr := runCLISplit(tc.args...)
		if code != exitUsage {
			t.Errorf("%v: exit = %d, want %d (stderr=%q)", tc.args, code, exitUsage, stderr)
		}
		if stdout != "" {
			t.Errorf("%v: stdout = %q, want empty on usage error", tc.args, stdout)
		}
		if !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: stderr = %q, want substring %q", tc.args, stderr, tc.want)
		}
		if strings.Contains(stderr, argSentinel) {
			t.Errorf("%v: stderr leaked sentinel %q: %q", tc.args, argSentinel, stderr)
		}
	}
}

func makeEd25519JWKSJSON(t *testing.T, omitAlg bool) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k := map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"kid": "k1",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
	if !omitAlg {
		k["alg"] = "EdDSA"
	}
	b, err := json.Marshal(map[string]any{"keys": []any{k}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAdmin_LoadJWKSFile(t *testing.T) {
	dir := t.TempDir()

	// Valid JWKS with and without explicit alg.
	for _, omitAlg := range []bool{false, true} {
		p := filepath.Join(dir, fmt.Sprintf("ok-%v.json", omitAlg))
		if err := os.WriteFile(p, []byte(makeEd25519JWKSJSON(t, omitAlg)), 0o600); err != nil {
			t.Fatal(err)
		}
		keys, reason := loadJWKSFile(p)
		if reason != "" {
			t.Fatalf("loadJWKSFile(omitAlg=%v): %s", omitAlg, reason)
		}
		if len(keys) != 1 || keys[0].Alg != "EdDSA" {
			t.Fatalf("loadJWKSFile(omitAlg=%v) = %+v", omitAlg, keys)
		}
	}

	// File > 64 KiB rejected before parsing, never echoing file content.
	const fileSentinel = "SECRET-JWKS-BYTES-99"
	big := filepath.Join(dir, "big.json")
	payload := fileSentinel + strings.Repeat(" ", maxJWKSFileBytes+10)
	if err := os.WriteFile(big, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	_, reason := loadJWKSFile(big)
	if !strings.Contains(reason, "64 KiB") {
		t.Fatalf("expected 64 KiB message, got %q", reason)
	}
	if strings.Contains(reason, fileSentinel) {
		t.Fatalf("error leaked file bytes: %q", reason)
	}

	// Invalid JSON / unknown field "d" / empty keys / uppercase KEYS: never quote bytes.
	badCases := []struct {
		name string
		body string
	}{
		{"invalid json", `{not-json ` + fileSentinel},
		{"unknown private d", `{"keys":[{"kty":"OKP","crv":"Ed25519","alg":"EdDSA","x":"` + fileSentinel + `","d":"` + fileSentinel + `"}]}`},
		{"empty keys", `{"keys":[]}`},
		{"uppercase KEYS", `{"KEYS":[]}`},
		{"trailing token", makeEd25519JWKSJSON(t, false) + ` {"extra":"` + fileSentinel + `"}`},
	}
	for _, tc := range badCases {
		p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, reason := loadJWKSFile(p)
		if !strings.Contains(reason, "--jwks-file") {
			t.Errorf("%s: error %q does not name --jwks-file", tc.name, reason)
		}
		if strings.Contains(reason, fileSentinel) {
			t.Errorf("%s: error leaked file content: %q", tc.name, reason)
		}
	}

	// Missing file.
	if _, reason := loadJWKSFile(filepath.Join(dir, "missing.json")); reason == "" {
		t.Fatal("expected error for missing file")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAdmin_WriteJSON_SecretLost(t *testing.T) {
	const secretVal = "amsec_NEVER_PRINT_ON_STDERR_42" //nolint:gosec // test sentinel value
	var stderr bytes.Buffer
	code := writeJSON(failingWriter{}, &stderr, "admin identity create",
		map[string]string{"client_secret": secretVal},
		"committed, but failed writing credentials to stdout; secret lost (run reset-credential)")
	if code != exitFailure {
		t.Fatalf("code = %d, want %d", code, exitFailure)
	}
	if !strings.Contains(stderr.String(), "committed") || !strings.Contains(stderr.String(), "reset-credential") {
		t.Fatalf("stderr = %q, want committed + recovery guidance", stderr.String())
	}
	if strings.Contains(stderr.String(), secretVal) {
		t.Fatalf("stderr leaked secret: %q", stderr.String())
	}
}

func TestAdmin_HostProblemMapping(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		ctxEnded  bool
		wantCode  problem.Code
		retryable bool
	}{
		{"retired -> conflict", ports.ErrRetired, false, problem.Conflict, false},
		{"scoped -> conflict", identities.ErrScoped, false, problem.Conflict, false},
		{"reserved -> conflict", identities.ErrReserved, false, problem.Conflict, false},
		{"name taken -> conflict", identities.ErrNameTaken, false, problem.Conflict, false},
		{"scope not open -> conflict", identities.ErrScopeNotOpen, false, problem.Conflict, false},
		{"not found -> not_found", ports.ErrNotFound, false, problem.NotFound, false},
		{"deadline -> unavailable retryable", context.DeadlineExceeded, true, problem.Unavailable, true},
		{"inner deadline with live txCtx -> unavailable retryable", context.DeadlineExceeded, false, problem.Unavailable, true},
		{"inner deadline joined with ORA-01013 and ErrNotRetried -> unavailable retryable", errors.Join(context.DeadlineExceeded, &network.OracleError{ErrCode: 1013}, store.ErrNotRetried), false, problem.Unavailable, true},
		{"oracle ORA-01013 with ended txCtx -> unavailable retryable", &network.OracleError{ErrCode: 1013}, true, problem.Unavailable, true},
		{"oracle conn reset with ended txCtx -> unavailable retryable", network.ErrConnReset, true, problem.Unavailable, true},
		{"oracle ORA-01013 without ended ctx -> internal", &network.OracleError{ErrCode: 1013}, false, problem.Internal, true},
		{"commit unknown overrides ended ctx", fmt.Errorf("commit: %w", store.ErrCommitUnknown), true, problem.Unavailable, false},
	}
	for _, tc := range cases {
		pe := hostProblem(nil, tc.err, tc.ctxEnded)
		if pe.Code != tc.wantCode || pe.Retryable != tc.retryable {
			t.Errorf("%s: got (%s, retryable=%v), want (%s, retryable=%v)", tc.name, pe.Code, pe.Retryable, tc.wantCode, tc.retryable)
		}
	}

	// ErrCommitUnknown: outcome unknown + allocated id + audit commit_unknown=true,
	// never "refused", and never leaks a secret-bearing error string onto stderr
	// even when called with a canceled txCtx (hostAudit detaches cancellation).
	const secretSentinel = "amenr_SECRET_NEVER_ON_STDERR_77" //nolint:gosec // test sentinel value
	endedCtx, cancelEnded := context.WithCancel(context.Background())
	cancelEnded()
	var stderr bytes.Buffer
	code := failHostProblem(endedCtx, &stderr, "admin enrollment-token create",
		"create_enrollment_token", "42", nil,
		fmt.Errorf("commit %s: %w", secretSentinel, store.ErrCommitUnknown), 42)
	if code != exitFailure {
		t.Fatalf("code = %d, want %d", code, exitFailure)
	}
	if strings.Contains(stderr.String(), secretSentinel) {
		t.Fatalf("stderr leaked secret sentinel on commit_unknown: %q", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected audit + stderr lines, got %q", stderr.String())
	}
	var audit map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &audit); err != nil {
		t.Fatalf("parse audit line %q: %v", lines[0], err)
	}
	if audit["audit"] != true || audit["actor"] != "host" || audit["commit_unknown"] != true || audit["target"] != "42" {
		t.Fatalf("unexpected audit line: %v", audit)
	}
	if _, ok := audit["os_uid"]; !ok {
		t.Fatalf("missing os_uid in audit line: %v", audit)
	}
	msgLine := lines[1]
	if !strings.Contains(msgLine, "commit outcome unknown") || !strings.Contains(msgLine, "target 42, allocated id 42") {
		t.Fatalf("stderr = %q, want outcome unknown + allocated id 42", msgLine)
	}
	if strings.Contains(strings.ToLower(msgLine), "refused") {
		t.Fatalf("stderr must not report commit_unknown as refused: %q", msgLine)
	}
	if strings.Contains(msgLine, "(retryable)") {
		t.Fatalf("commit_unknown must not be marked retryable: %q", msgLine)
	}

	// Ended txCtx (non-commit_unknown) records cancel_cause in audit line and marks retryable.
	for _, tc := range []struct {
		name      string
		err       error
		makeCtx   func() (context.Context, context.CancelFunc)
		wantCause string
	}{
		{
			name: "deadline_exceeded",
			err:  &network.OracleError{ErrCode: 1013},
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			wantCause: "deadline_exceeded",
		},
		{
			name: "inner_deadline_exceeded",
			err:  errors.Join(context.DeadlineExceeded, &network.OracleError{ErrCode: 1013}, store.ErrNotRetried),
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.Background(), func() {}
			},
			wantCause: "deadline_exceeded",
		},
		{
			name: "inner_canceled",
			err:  errors.Join(context.Canceled, &network.OracleError{ErrCode: 1013}, store.ErrNotRetried),
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.Background(), func() {}
			},
			wantCause: "canceled",
		},
		{
			name: "canceled",
			err:  network.ErrConnReset,
			makeCtx: func() (context.Context, context.CancelFunc) {
				c, cancel := context.WithCancel(context.Background())
				cancel()
				return c, cancel
			},
			wantCause: "canceled",
		},
	} {
		t.Run("cancel_cause/"+tc.name, func(t *testing.T) {
			cctx, cancel := tc.makeCtx()
			defer cancel()
			var buf bytes.Buffer
			code := failHostProblem(cctx, &buf, "admin identity retire", "retire_identity", "alice", nil, tc.err, 0)
			if code != exitFailure {
				t.Fatalf("code = %d, want %d", code, exitFailure)
			}
			if !strings.Contains(buf.String(), "(retryable)") {
				t.Fatalf("expected retryable stderr, got %q", buf.String())
			}
			audits := parseAuditLines(t, buf.String())
			if len(audits) != 1 || audits[0]["outcome"] != "unavailable" || audits[0]["cancel_cause"] != tc.wantCause {
				t.Fatalf("unexpected cancel audit line: %v", audits)
			}
		})
	}

	// Config-load failure before reaching the store exits 1 with no audit line.
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	c2, out2, err2 := runCLISplit("admin", "admins", "add", "--config", missingCfg, "--name", "alice")
	if c2 != exitFailure || out2 != "" || !strings.Contains(err2, "configuration") {
		t.Fatalf("missing config: code=%d stdout=%q stderr=%q", c2, out2, err2)
	}
	if audits := parseAuditLines(t, err2); len(audits) != 0 {
		t.Fatalf("missing config must not emit an audit line, got %v", audits)
	}
}

func TestAdmin_ValidationBeforeDB(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "unused.yaml")
	cases := []struct {
		name string
		args []string
		op   string
	}{
		{"invalid name", []string{"admin", "identity", "create", "--config", cfg, "--name", "BAD_NAME_" + argSentinel}, "create_identity"},
		{"reserved name", []string{"admin", "identity", "create", "--config", cfg, "--name", "server"}, "create_identity"},
		{"invalid scope", []string{"admin", "identity", "create", "--config", cfg, "--name", "ok-agent", "--scope", "BAD_" + argSentinel}, "create_identity"},
		{"retire invalid name", []string{"admin", "identity", "retire", "--config", cfg, "--name", "BAD_" + argSentinel}, "retire_identity"},
		{"reset invalid name", []string{"admin", "identity", "reset-credential", "--config", cfg, "--name", "BAD_" + argSentinel}, "reset_credential"},
		{"uses zero", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "0"}, "create_enrollment_token"},
		{"uses over max", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1001"}, "create_enrollment_token"},
		{"expires-in zero", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--expires-in", "0"}, "create_enrollment_token"},
		{"expires-in over 7d", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--expires-in", "604801"}, "create_enrollment_token"},
		{"invalid label", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--label", "BAD_" + argSentinel}, "create_enrollment_token"},
		{"reserved identity-name", []string{"admin", "enrollment-token", "create", "--config", cfg, "--uses", "1", "--identity-name", "server"}, "create_enrollment_token"},
		{"revoke id zero", []string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id", "0"}, "revoke_enrollment_token"},
		{"revoke id negative", []string{"admin", "enrollment-token", "revoke", "--config", cfg, "--id", "-5"}, "revoke_enrollment_token"},
		{"admins add invalid name", []string{"admin", "admins", "add", "--config", cfg, "--name", "BAD_" + argSentinel}, "add_admin"},
		{"admins remove invalid name", []string{"admin", "admins", "remove", "--config", cfg, "--name", "BAD_" + argSentinel}, "remove_admin"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLISplit(tc.args...)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, exitFailure, stderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if !strings.Contains(stderr, "validation") {
				t.Fatalf("stderr = %q, want validation", stderr)
			}
			if strings.Contains(stderr, argSentinel) {
				t.Fatalf("stderr leaked raw unvalidated input: %q", stderr)
			}
			audits := parseAuditLines(t, stderr)
			if len(audits) != 1 {
				t.Fatalf("audit lines = %d, want 1 (%q)", len(audits), stderr)
			}
			if audits[0]["actor"] != "host" || audits[0]["operation"] != tc.op || audits[0]["outcome"] != "validation" {
				t.Fatalf("unexpected audit line: %v", audits[0])
			}
		})
	}
}

func parseAuditLines(t *testing.T, stderr string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["audit"] == true {
			out = append(out, m)
		}
	}
	return out
}
