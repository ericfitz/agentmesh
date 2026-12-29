package bootstrapfile_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/bootstrapfile"
	"github.com/ericfitz/agentmesh/internal/secret"
)

const (
	goodSecret = "amsec_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijk123456"
	goodToken  = "amenr_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijk123456"
	sentinel   = "SENTINEL_SECRET_9f8e7d6c5b4a3210_DO_NOT_LEAK"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func genEd25519X(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(pub)
}

func assertEntryErr(t *testing.T, err error, wantEntrySubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error naming %q, got nil", wantEntrySubstr)
	}
	var ee *bootstrapfile.EntryError
	if !errors.As(err, &ee) {
		t.Fatalf("err type %T (%v), want *EntryError", err, err)
	}
	if wantEntrySubstr != "" && !strings.Contains(ee.Entry, wantEntrySubstr) && !strings.Contains(ee.Error(), wantEntrySubstr) {
		t.Fatalf("error %q does not name %q", ee.Error(), wantEntrySubstr)
	}
	if strings.HasPrefix(ee.Error(), "bootstrap:") {
		t.Fatalf("EntryError.Error() = %q, must not repeat bootstrap prefix", ee.Error())
	}
}

func TestRule_identity_64_SecretsByPath(t *testing.T) {
	dir := t.TempDir()
	secFile := writeFile(t, dir, "agent.sec", goodSecret+"\n")
	tokFile := writeFile(t, dir, "enroll.tok", goodToken+"\n")
	edX := genEd25519X(t)

	// Valid full bootstrap file loads secret_file and token_file as secret.String.
	validYAML := fmt.Sprintf(`version: 1
scopes:
  - name: pai
identities:
  - name: orchestrator
    kind: agent
    secret_file: %s
  - name: worker
    kind: agent
    scope: pai
    jwks:
      keys:
        - kty: OKP
          crv: Ed25519
          alg: EdDSA
          kid: k1
          x: %s
admins:
  - identity: orchestrator
enrollment_tokens:
  - label: ci-agents
    token_file: %s
    uses: 10
    expires_in: 600
    scope: pai
    identity_name: ci-runner
channels:
  - name: ops
    kind: chat
    acl:
      - principal: everyone
        permissions: [read, write]
      - principal: orchestrator
        permissions: [admin]
  - name: empty-acl
    kind: chat
    acl: []
  - name: default-acl
    kind: chat
`, secFile, edX, tokFile)

	bootPath := writeFile(t, dir, "bootstrap.yaml", validYAML)
	got, err := bootstrapfile.Load(bootPath)
	if err != nil {
		t.Fatalf("Load valid file: %v", err)
	}
	if got.Label != bootPath {
		t.Errorf("Label = %q, want %q", got.Label, bootPath)
	}
	if len(got.Scopes) != 1 || got.Scopes[0] != "pai" {
		t.Errorf("Scopes = %v, want [pai]", got.Scopes)
	}
	if len(got.Identities) != 2 || got.Identities[0].Secret.Reveal() != goodSecret || len(got.Identities[1].Keys) != 1 {
		t.Fatalf("Identities mismatch: %+v", got.Identities)
	}
	if len(got.Admins) != 1 || got.Admins[0] != "orchestrator" {
		t.Errorf("Admins = %v, want [orchestrator]", got.Admins)
	}
	if len(got.Tokens) != 1 || got.Tokens[0].Value.Reveal() != goodToken || got.Tokens[0].Lifetime != 600*time.Second {
		t.Fatalf("Tokens mismatch: %+v", got.Tokens)
	}
	if len(got.Channels) != 3 || got.Channels[0].DefaultACL || got.Channels[1].DefaultACL || len(got.Channels[1].ACL) != 0 || !got.Channels[2].DefaultACL {
		t.Fatalf("Channels mismatch: %+v", got.Channels)
	}
	if got.Channels[0].ACL[0].Permissions != access.Read|access.Write || !got.Channels[0].ACL[0].Group {
		t.Errorf("ACL[0] = %+v", got.Channels[0].ACL[0])
	}
	if got.Channels[0].ACL[1].Permissions != access.Admin || got.Channels[0].ACL[1].Group {
		t.Errorf("ACL[1] = %+v", got.Channels[0].ACL[1])
	}

	// Missing secret file fails naming entry.
	missingYAML := fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", filepath.Join(dir, "missing"))
	_, err = bootstrapfile.Load(writeFile(t, dir, "missing.yaml", missingYAML))
	assertEntryErr(t, err, `identities[0] "a1"`)

	// Unreadable secret file (directory path) fails naming entry.
	unreadableYAML := fmt.Sprintf("version: 1\nidentities:\n  - name: a2\n    kind: agent\n    secret_file: %s\n", dir)
	_, err = bootstrapfile.Load(writeFile(t, dir, "unreadable.yaml", unreadableYAML))
	assertEntryErr(t, err, `identities[0] "a2"`)

	// Inline secret: key fails as unknown key naming entry.
	inlineYAML := "version: 1\nidentities:\n  - name: a3\n    kind: agent\n    secret: " + goodSecret + "\n"
	_, err = bootstrapfile.Load(writeFile(t, dir, "inline.yaml", inlineYAML))
	assertEntryErr(t, err, `identities[0] "a3"`)
}

func TestRule_identity_65_UnknownKeyFails(t *testing.T) {
	dir := t.TempDir()
	secFile := writeFile(t, dir, "s", goodSecret+"\n")
	tokFile := writeFile(t, dir, "t", goodToken+"\n")
	edX := genEd25519X(t)

	cases := []struct {
		name      string
		yaml      string
		wantEntry string
	}{
		{"top-level", "version: 1\nextra: true\n", "bootstrap_file"},
		{"scope", "version: 1\nscopes:\n  - name: s1\n    foo: bar\n", "scopes[0]"},
		{"identity", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n    bogus: 1\n", secFile), `identities[0] "a1"`},
		{"jwks object", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    jwks:\n      extra: 1\n      keys:\n        - kty: OKP\n          crv: Ed25519\n          alg: EdDSA\n          x: %s\n", edX), `identities[0] "a1".jwks`},
		{"jwks private d member", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    jwks:\n      keys:\n        - kty: OKP\n          crv: Ed25519\n          alg: EdDSA\n          x: %s\n          d: %s\n", edX, edX), `identities[0] "a1".jwks.keys[0]`},
		{"admin ref", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\nadmins:\n  - identity: a1\n    extra: 1\n", secFile), "admins[0]"},
		{"enrollment token", fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t1\n    token_file: %s\n    uses: 1\n    expires_at: 2027-01-01T00:00:00Z\n", tokFile), `enrollment_tokens[0] "t1"`},
		{"channel", "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    topic: hi\n", `channels[0] "ops"`},
		{"acl entry", "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [read]\n        extra: 1\n", `channels[0] "ops".acl[0]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(tc.yaml))
			assertEntryErr(t, err, tc.wantEntry)
		})
	}
}

func TestBootstrap_UnimplementedEntriesFail(t *testing.T) {
	dir := t.TempDir()
	secFile := writeFile(t, dir, "s", goodSecret+"\n")

	cases := []struct {
		name      string
		yaml      string
		wantEntry string
	}{
		{"users", "version: 1\nusers:\n  - issuer: https://idp.example.com\n    group: g\n", "users"},
		{"admin issuer", "version: 1\nadmins:\n  - issuer: https://idp.example.com\n    email: a@b.com\n", "admins[0]"},
		{"admin email", "version: 1\nadmins:\n  - email: a@b.com\n", "admins[0]"},
		{"admin group", "version: 1\nadmins:\n  - group: g\n", "admins[0]"},
		{"admin subject", "version: 1\nadmins:\n  - subject: sub\n", "admins[0]"},
		{"human identity", "version: 1\nidentities:\n  - name: eric\n    kind: human\n    issuer: https://idp.example.com\n    email: e@example.com\n", `identities[0] "eric"`},
		{"agent with issuer", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n    issuer: https://idp.example.com\n", secFile), `identities[0] "a1"`},
		{"agent with email", fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n    email: a@example.com\n", secFile), `identities[0] "a1"`},
		{"tasks channel", "version: 1\nchannels:\n  - name: work\n    kind: tasks\n", `channels[0] "work"`},
		{"memory channel", "version: 1\nchannels:\n  - name: mem\n    kind: memory\n", `channels[0] "mem"`},
		{"relay permission", "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [read, relay]\n", `channels[0] "ops".acl[0]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(tc.yaml))
			assertEntryErr(t, err, tc.wantEntry)
		})
	}
}

func TestBootstrap_TokenLabelRequired(t *testing.T) {
	dir := t.TempDir()
	tokFile := writeFile(t, dir, "t", goodToken+"\n")

	for name, y := range map[string]string{
		"missing label": fmt.Sprintf("version: 1\nenrollment_tokens:\n  - token_file: %s\n    uses: 1\n", tokFile),
		"empty label":   fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: \"\"\n    token_file: %s\n    uses: 1\n", tokFile),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(y))
			assertEntryErr(t, err, "enrollment_tokens[0]")
		})
	}
}

func TestBootstrap_SecretFileTrailingNewline(t *testing.T) {
	dir := t.TempDir()

	for name, content := range map[string]string{
		"lf":   goodSecret + "\n",
		"crlf": goodSecret + "\r\n",
	} {
		t.Run("accept/"+name, func(t *testing.T) {
			sf := writeFile(t, dir, "ok-"+name, content)
			f, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", sf)))
			if err != nil {
				t.Fatalf("Parse(%s): %v", name, err)
			}
			if f.Identities[0].Secret.Reveal() != goodSecret {
				t.Fatalf("secret mismatch for %s", name)
			}
		})
	}

	for name, content := range map[string]string{
		"double newline": goodSecret + "\n\n",
		"leading space":  " " + goodSecret + "\n",
		"trailing space": goodSecret + " \n",
	} {
		t.Run("refuse/"+name, func(t *testing.T) {
			sf := writeFile(t, dir, "bad-"+name, content)
			_, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", sf)))
			assertEntryErr(t, err, `identities[0] "a1"`)
		})
	}
}

func TestBootstrap_Bounds(t *testing.T) {
	dir := t.TempDir()
	secFile := writeFile(t, dir, "s", goodSecret+"\n")
	tokFile1 := writeFile(t, dir, "t1", "amenr_"+strings.Repeat("1", 43)+"\n")
	tokFile2 := writeFile(t, dir, "t2", "amenr_"+strings.Repeat("2", 43)+"\n")
	tokFile3 := writeFile(t, dir, "t3", "amenr_"+strings.Repeat("3", 43)+"\n")

	// version: 2 and missing version and non-decimal integers fail.
	_, err := bootstrapfile.Parse("boot.yaml", []byte("version: 2\n"))
	assertEntryErr(t, err, "version")
	_, err = bootstrapfile.Parse("boot.yaml", []byte("scopes: []\n"))
	assertEntryErr(t, err, "version")
	_, err = bootstrapfile.Parse("boot.yaml", []byte("version: 0x1\n"))
	assertEntryErr(t, err, "version")
	_, err = bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1_0\n", tokFile1)))
	assertEntryErr(t, err, `enrollment_tokens[0] "t"`)

	// Agent with neither secret_file nor jwks is accepted (secret generated at apply time, identity.md:190-191).
	fGen, err := bootstrapfile.Parse("boot.yaml", []byte("version: 1\nidentities:\n  - name: gen\n    kind: agent\n"))
	if err != nil {
		t.Fatalf("agent without secret_file/jwks refused: %v", err)
	}
	if len(fGen.Identities) != 1 || !fGen.Identities[0].Secret.IsZero() || len(fGen.Identities[0].Keys) != 0 {
		t.Fatalf("generated-secret agent = %+v, want zero Secret and nil Keys", fGen.Identities)
	}

	// 4097-byte path fails.
	longPath := "/" + strings.Repeat("a", 4096)
	_, err = bootstrapfile.Load(longPath)
	assertEntryErr(t, err, "bootstrap_file")

	// 4097-byte secret_file path fails.
	_, err = bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", longPath)))
	assertEntryErr(t, err, `identities[0] "a1"`)

	// Enrollment token uses & expires_in bounds (Decision 31): default 300s, edges 1 & 604800, distinct token files.
	f, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf(`version: 1
enrollment_tokens:
  - label: def
    token_file: %s
    uses: 1
  - label: min
    token_file: %s
    uses: 1000
    expires_in: 1
  - label: max
    token_file: %s
    uses: 1
    expires_in: 604800
`, tokFile1, tokFile2, tokFile3)))
	if err != nil {
		t.Fatalf("edge token bounds: %v", err)
	}
	if f.Tokens[0].Lifetime != 300*time.Second || f.Tokens[1].Lifetime != time.Second || f.Tokens[2].Lifetime != 604800*time.Second {
		t.Fatalf("lifetimes = %v, %v, %v", f.Tokens[0].Lifetime, f.Tokens[1].Lifetime, f.Tokens[2].Lifetime)
	}

	// Accepted exact edges: 63-byte name, 4 channel segments, 256-byte channel name,
	// 256-byte secret (250-char tail), 43-char secret tail, 100 ACL entries, 1 & 10 JWKS keys.
	name63 := strings.Repeat("a", 63)
	name64 := strings.Repeat("a", 64)
	ch256 := strings.Repeat("a", 63) + "/" + strings.Repeat("b", 63) + "/" + strings.Repeat("c", 63) + "/" + strings.Repeat("d", 64-1)
	if len(ch256) != 255 {
		t.Fatalf("len(ch256) = %d", len(ch256))
	}
	ch256Exact := strings.Repeat("a", 63) + "/" + strings.Repeat("b", 63) + "/" + strings.Repeat("c", 63) + "/" + strings.Repeat("d", 63) // 255B (max with 4 valid 63B components)
	sec256 := writeFile(t, dir, "s256", "amsec_"+strings.Repeat("A", 250)+"\n")
	sec42 := writeFile(t, dir, "s42", "amsec_"+strings.Repeat("A", 42)+"\n")
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf(
		"version: 1\nscopes:\n  - name: %s\nidentities:\n  - name: %s\n    kind: agent\n    secret_file: %s\nchannels:\n  - name: %s\n    kind: chat\n",
		name63, name63, sec256, ch256Exact))); err != nil {
		t.Fatalf("exact accepted edges failed: %v", err)
	}

	// 10-key JWKS accepted, 11-key and 0-key JWKS rejected.
	var jwks10, jwks11 strings.Builder
	jwks10.WriteString("version: 1\nidentities:\n  - name: jk\n    kind: agent\n    jwks:\n      keys:\n")
	jwks11.WriteString("version: 1\nidentities:\n  - name: jk\n    kind: agent\n    jwks:\n      keys:\n")
	for i := range 10 {
		k := fmt.Sprintf("        - kty: OKP\n          crv: Ed25519\n          alg: EdDSA\n          kid: k%d\n          x: %s\n", i, genEd25519X(t))
		jwks10.WriteString(k)
		jwks11.WriteString(k)
	}
	fmt.Fprintf(&jwks11, "        - kty: OKP\n          crv: Ed25519\n          alg: EdDSA\n          kid: k10\n          x: %s\n", genEd25519X(t))
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(jwks10.String())); err != nil {
		t.Fatalf("10-key JWKS refused: %v", err)
	}
	_, err = bootstrapfile.Parse("boot.yaml", []byte(jwks11.String()))
	assertEntryErr(t, err, `identities[0] "jk".jwks`)

	// Bound and rejection table: every entry checked with assertEntryErr naming the failing entry.
	for name, tc := range map[string]struct {
		yaml      string
		wantEntry string
	}{
		"uses 0":                {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 0\n", tokFile1), `enrollment_tokens[0] "t"`},
		"uses 1001":             {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1001\n", tokFile1), `enrollment_tokens[0] "t"`},
		"expires_in 0":          {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    expires_in: 0\n", tokFile1), `enrollment_tokens[0] "t"`},
		"expires_in 604801":     {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    expires_in: 604801\n", tokFile1), `enrollment_tokens[0] "t"`},
		"missing token_file":    {"version: 1\nenrollment_tokens:\n  - label: t\n    uses: 1\n", `enrollment_tokens[0] "t"`},
		"bad token scope":       {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    scope: general\n", tokFile1), `enrollment_tokens[0] "t"`},
		"bad token id_name":     {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    identity_name: server\n", tokFile1), `enrollment_tokens[0] "t"`},
		"dup token label":       {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n  - label: t\n    token_file: %s\n    uses: 1\n", tokFile1, tokFile2), `enrollment_tokens[1] "t"`},
		"dup token value":       {fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t1\n    token_file: %s\n    uses: 1\n  - label: t2\n    token_file: %s\n    uses: 1\n", tokFile1, tokFile1), `enrollment_tokens[1] "t2"`},
		"channel general":       {"version: 1\nchannels:\n  - name: general\n    kind: chat\n", `channels[0] "general"`},
		"channel dm":            {"version: 1\nchannels:\n  - name: dm/a1\n    kind: chat\n", `channels[0] "dm/a1"`},
		"channel 5 segs":        {"version: 1\nchannels:\n  - name: a/b/c/d/e\n    kind: chat\n", "channels[0]"},
		"channel 257 bytes":     {"version: 1\nchannels:\n  - name: " + strings.Repeat("a", 65) + "/" + strings.Repeat("b", 64) + "/" + strings.Repeat("c", 64) + "/" + strings.Repeat("d", 61) + "\n    kind: chat\n", "channels[0]"},
		"channel missing kind":  {"version: 1\nchannels:\n  - name: ops\n", `channels[0] "ops"`},
		"channel unknown kind":  {"version: 1\nchannels:\n  - name: ops\n    kind: voice\n", `channels[0] "ops"`},
		"dup channel":           {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n  - name: ops\n    kind: chat\n", `channels[1] "ops"`},
		"undeclared admin":      {"version: 1\nadmins:\n  - identity: ghost\n", `admins[0] "ghost"`},
		"scoped admin":          {"version: 1\nscopes:\n  - name: pai\nidentities:\n  - name: a1\n    kind: agent\n    scope: pai\nadmins:\n  - identity: a1\n", `admins[0] "a1"`},
		"dup admin":             {"version: 1\nidentities:\n  - name: a1\n    kind: agent\nadmins:\n  - identity: a1\n  - identity: a1\n", `admins[1] "a1"`},
		"undeclared acl":        {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: ghost\n        permissions: [read]\n", `channels[0] "ops".acl[0]`},
		"acl bad principal":     {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: 123\n        permissions: [read]\n", `channels[0] "ops".acl[0]`},
		"acl dup principal":     {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [read]\n      - principal: everyone\n        permissions: [write]\n", `channels[0] "ops".acl[1]`},
		"acl empty permissions": {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: []\n", `channels[0] "ops".acl[0]`},
		"acl dup permission":    {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [read, read]\n", `channels[0] "ops".acl[0]`},
		"acl non-list perms":    {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: read\n", `channels[0] "ops".acl[0]`},
		"reserved identity":     {fmt.Sprintf("version: 1\nidentities:\n  - name: visible_to_owner\n    kind: agent\n    secret_file: %s\n", secFile), `identities[0] "visible_to_owner"`},
		"name 64 bytes":         {"version: 1\nidentities:\n  - name: " + name64 + "\n    kind: agent\n", "identities[0]"},
		"missing identity kind": {"version: 1\nidentities:\n  - name: a1\n", `identities[0] "a1"`},
		"unknown identity kind": {"version: 1\nidentities:\n  - name: a1\n    kind: Agent\n", `identities[0] "a1"`},
		"bad identity scope":    {"version: 1\nidentities:\n  - name: a1\n    kind: agent\n    scope: Bad!\n", `identities[0] "a1"`},
		"dup identity":          {"version: 1\nidentities:\n  - name: a1\n    kind: agent\n  - name: a1\n    kind: agent\n", `identities[1] "a1"`},
		"dup secret value":      {fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n  - name: a2\n    kind: agent\n    secret_file: %s\n", secFile, secFile), `identities[1] "a2"`},
		"secret 42-char tail":   {fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", sec42), `identities[0] "a1"`},
		"secret_file + jwks":    {fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n    jwks:\n      keys:\n        - kty: OKP\n          crv: Ed25519\n          x: %s\n", secFile, genEd25519X(t)), `identities[0] "a1"`},
		"jwks missing keys":     {"version: 1\nidentities:\n  - name: a1\n    kind: agent\n    jwks: {}\n", `identities[0] "a1".jwks`},
		"jwks 0 keys":           {"version: 1\nidentities:\n  - name: a1\n    kind: agent\n    jwks:\n      keys: []\n", `identities[0] "a1".jwks`},
		"jwks wrong curve":      {fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    jwks:\n      keys:\n        - kty: OKP\n          crv: P-256\n          x: %s\n", genEd25519X(t)), `identities[0] "a1".jwks`},
	} {
		t.Run("bound/"+name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(tc.yaml))
			assertEntryErr(t, err, tc.wantEntry)
		})
	}

	// 1000 vs 1001 list caps for scopes, identities, admins, enrollment_tokens, channels.
	var sb1000, sb1001, id1000, id1001, adm1001, tok1001, ch1000, ch1001 strings.Builder
	sb1000.WriteString("version: 1\nscopes:\n")
	sb1001.WriteString("version: 1\nscopes:\n")
	id1000.WriteString("version: 1\nidentities:\n")
	id1001.WriteString("version: 1\nidentities:\n")
	adm1001.WriteString("version: 1\nadmins:\n")
	tok1001.WriteString("version: 1\nenrollment_tokens:\n")
	ch1000.WriteString("version: 1\nchannels:\n")
	ch1001.WriteString("version: 1\nchannels:\n")
	for i := range 1000 {
		fmt.Fprintf(&sb1000, "  - name: s-%d\n", i)
		fmt.Fprintf(&sb1001, "  - name: s-%d\n", i)
		fmt.Fprintf(&id1000, "  - name: id-%d\n    kind: agent\n", i)
		fmt.Fprintf(&id1001, "  - name: id-%d\n    kind: agent\n", i)
		fmt.Fprintf(&adm1001, "  - identity: id-%d\n", i)
		fmt.Fprintf(&tok1001, "  - label: tok-%d\n    token_file: %s\n    uses: 1\n", i, tokFile1)
		fmt.Fprintf(&ch1000, "  - name: ch-%d\n    kind: chat\n", i)
		fmt.Fprintf(&ch1001, "  - name: ch-%d\n    kind: chat\n", i)
	}
	sb1001.WriteString("  - name: s-1000\n")
	id1001.WriteString("  - name: id-1000\n    kind: agent\n")
	adm1001.WriteString("  - identity: id-1000\n")
	fmt.Fprintf(&tok1001, "  - label: tok-1000\n    token_file: %s\n    uses: 1\n", tokFile1)
	ch1001.WriteString("  - name: ch-1000\n    kind: chat\n")

	if _, err := bootstrapfile.Parse("boot.yaml", []byte(sb1000.String())); err != nil {
		t.Fatalf("1000 scopes refused: %v", err)
	}
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(id1000.String())); err != nil {
		t.Fatalf("1000 identities refused: %v", err)
	}
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(ch1000.String())); err != nil {
		t.Fatalf("1000 channels refused: %v", err)
	}
	for _, over := range []struct {
		yaml, want string
	}{
		{sb1001.String(), "scopes"},
		{id1001.String(), "identities"},
		{adm1001.String(), "admins"},
		{tok1001.String(), "enrollment_tokens"},
		{ch1001.String(), "channels"},
	} {
		_, err := bootstrapfile.Parse("boot.yaml", []byte(over.yaml))
		assertEntryErr(t, err, over.want)
	}

	// 100 ACL entries accepted; 101 refused.
	var acl100, acl101 strings.Builder
	acl100.WriteString("version: 1\nidentities:\n")
	acl101.WriteString("version: 1\nidentities:\n")
	for i := range 100 {
		fmt.Fprintf(&acl100, "  - name: id-%d\n    kind: agent\n", i)
		fmt.Fprintf(&acl101, "  - name: id-%d\n    kind: agent\n", i)
	}
	acl101.WriteString("  - name: id-100\n    kind: agent\n")
	acl100.WriteString("channels:\n  - name: ops\n    kind: chat\n    acl:\n")
	acl101.WriteString("channels:\n  - name: ops\n    kind: chat\n    acl:\n")
	for i := range 100 {
		fmt.Fprintf(&acl100, "      - principal: id-%d\n        permissions: [read]\n", i)
		fmt.Fprintf(&acl101, "      - principal: id-%d\n        permissions: [read]\n", i)
	}
	acl101.WriteString("      - principal: id-100\n        permissions: [read]\n")
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(acl100.String())); err != nil {
		t.Fatalf("100 ACL entries refused: %v", err)
	}
	_, err = bootstrapfile.Parse("boot.yaml", []byte(acl101.String()))
	assertEntryErr(t, err, `channels[0] "ops".acl`)
}

func TestBootstrap_ErrorsNeverCarrySecrets(t *testing.T) {
	dir := t.TempDir()
	badFiles := map[string]string{
		"wrong prefix": writeFile(t, dir, "s1", "bad_"+sentinel+"\n"),
		"two lines":    writeFile(t, dir, "s2", "amsec_"+sentinel+"\nsecond\n"),
		"space":        writeFile(t, dir, "s3", "amsec_"+sentinel+" \n"),
		"bad char":     writeFile(t, dir, "s4", "amsec_"+sentinel+"!\n"),
	}
	for name, path := range badFiles {
		t.Run("identity/"+name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", path)))
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("error leaked sentinel: %v", err)
			}
		})
		t.Run("token/"+name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t1\n    token_file: %s\n    uses: 1\n", path)))
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("error leaked sentinel: %v", err)
			}
		})
	}
}

func TestBootstrap_YAMLHardening(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"anchor and alias": "version: 1\nscopes:\n  - &s\n    name: a\n  - *s\n",
		"merge key":        "version: 1\nscopes:\n  - <<: {name: a}\n",
		"duplicate key":    "version: 1\nversion: 1\n",
		"two documents":    "version: 1\n---\nversion: 1\n",
		"2 MiB file":       "version: 1\n# " + strings.Repeat("x", 2<<20) + "\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeFile(t, dir, strings.ReplaceAll(name, " ", "_")+".yaml", body)
			if _, err := bootstrapfile.Load(p); err == nil {
				t.Fatalf("%s: expected error, got nil", name)
			}
		})
	}

	t.Run("non-regular bootstrap file refused", func(t *testing.T) {
		if _, err := bootstrapfile.Load(dir); err == nil {
			t.Fatal("expected error when bootstrap_file is a directory")
		}
	})

	t.Run("oversized secret and token refused", func(t *testing.T) {
		bigSec := writeFile(t, dir, "big.sec", "amsec_"+strings.Repeat("A", 251)+"\n")
		y1 := "version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: " + bigSec + "\n"
		if _, err := bootstrapfile.Parse("bigsec.yaml", []byte(y1)); err == nil {
			t.Fatal("expected error for 257-byte secret")
		}
		bigTok := writeFile(t, dir, "big.tok", "amenr_"+strings.Repeat("B", 251)+"\n")
		y2 := "version: 1\nenrollment_tokens:\n  - label: t1\n    token_file: " + bigTok + "\n    uses: 1\n"
		if _, err := bootstrapfile.Parse("bigtok.yaml", []byte(y2)); err == nil {
			t.Fatal("expected error for 257-byte enrollment token")
		}
	})

	t.Run("echoed unknown key and permission truncated", func(t *testing.T) {
		longKey := strings.Repeat("k", 200)
		_, err := bootstrapfile.Parse("longkey.yaml", []byte("version: 1\n"+longKey+": 1\n"))
		if err == nil || len(err.Error()) > 160 || !strings.Contains(err.Error(), "...") {
			t.Fatalf("long unknown key err = %v (len=%d), want truncated", err, len(fmt.Sprint(err)))
		}
		longPerm := strings.Repeat("p", 200)
		y := "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [" + longPerm + "]\n"
		_, err = bootstrapfile.Parse("longperm.yaml", []byte(y))
		if err == nil || len(err.Error()) > 160 || !strings.Contains(err.Error(), "...") {
			t.Fatalf("long unknown perm err = %v (len=%d), want truncated", err, len(fmt.Sprint(err)))
		}
	})
}

func FuzzParse(f *testing.F) {
	fuzzSec := "amsec_" + sentinel
	fuzzTok := "amenr_" + sentinel
	readStub := func(path string) (secret.String, error) {
		switch path {
		case "/stub/sec":
			return secret.New(fuzzSec), nil
		case "/stub/tok":
			return secret.New(fuzzTok), nil
		default:
			return secret.String{}, errors.New("cannot be read")
		}
	}
	f.Add([]byte("version: 1\n"))
	f.Add([]byte("version: 1\nscopes:\n  - name: pai\nidentities:\n  - name: orch\n    kind: agent\n    secret_file: /stub/sec\nadmins:\n  - identity: orch\n"))
	f.Add([]byte("version: 1\nidentities:\n  - name: keyag\n    kind: agent\n    jwks:\n      keys:\n        - kty: OKP\n          crv: Ed25519\n          alg: EdDSA\n          kid: k1\n          x: 11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo\n"))
	f.Add([]byte("version: 1\nenrollment_tokens:\n  - label: ci\n    token_file: /stub/tok\n    uses: 5\n    expires_in: 60\n"))
	f.Add([]byte("version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: [read, write]\n"))
	f.Add([]byte("version: 1\n---\nversion: 1\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := bootstrapfile.ParseWithReader("fuzz.yaml", data, readStub)
		if err != nil {
			var ee *bootstrapfile.EntryError
			if !errors.As(err, &ee) {
				t.Fatalf("non-EntryError: %T (%v)", err, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("error leaked secret sentinel: %v", err)
			}
			return
		}
		if out := fmt.Sprintf("%v %+v %#v", got, got, got); strings.Contains(out, sentinel) {
			t.Fatal("formatted result shows the secret sentinel")
		}
		if got.Label != "fuzz.yaml" {
			t.Fatalf("Label = %q, want fuzz.yaml", got.Label)
		}
	})
}

func TestBootstrap_RejectBranches(t *testing.T) {
	const channel = "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: everyone\n        permissions: "
	for name, tc := range map[string]struct{ yaml, want string }{
		"empty document":       {"", "empty YAML document"},
		"invalid UTF-8":        {"version: 1\n# \xff\n", "not valid UTF-8"},
		"invalid YAML":         {"version: 1\nscopes: [\n", "invalid YAML at line "},
		"non-string key":       {"version: 1\n2: x\n", "must be a string"},
		"permission integer":   {channel + "[1]\n", "permission must be a string"},
		"invalid scope name":   {"version: 1\nscopes:\n  - name: Bad\n", "name must be a valid"},
		"duplicate scope name": {"version: 1\nscopes:\n  - name: a\n  - name: a\n", "duplicate scope name"},
		"scopes not a list":    {"version: 1\nscopes: a\n", "scopes: must be a list"},
		"identities scalar":    {"version: 1\nidentities: a\n", "identities: must be a list"},
		"admins mapping":       {"version: 1\nadmins: {}\n", "admins: must be a list"},
		"tokens scalar":        {"version: 1\nenrollment_tokens: 1\n", "enrollment_tokens: must be a list"},
		"channels scalar":      {"version: 1\nchannels: a\n", "channels: must be a list"},
		"acl scalar":           {"version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl: a\n", "acl: must be a list"},
		"jwks keys scalar":     {"version: 1\nidentities:\n  - name: a\n    kind: agent\n    jwks:\n      keys: a\n", "keys: must be a list"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(tc.yaml))
			assertEntryErr(t, err, tc.want)
		})
	}
}

func TestBootstrap_ExactEdges(t *testing.T) {
	label := strings.Repeat("a", 4096)
	if _, err := bootstrapfile.Parse(label, []byte("version: 1\n")); err != nil {
		t.Fatalf("4096-byte label refused: %v", err)
	}
	for _, bad := range []string{label + "a", "", "a\nb"} {
		_, err := bootstrapfile.Parse(bad, []byte("version: 1\n"))
		assertEntryErr(t, err, "path must be")
	}

	doc := "version: 1\n#"
	atLimit := []byte(doc + strings.Repeat("x", 1<<20-len(doc)))
	if _, err := bootstrapfile.Parse("boot.yaml", atLimit); err != nil {
		t.Fatalf("1 MiB file refused: %v", err)
	}
	_, err := bootstrapfile.Parse("boot.yaml", append(atLimit, 'x'))
	assertEntryErr(t, err, "exceeds 1 MiB")

	// An echoed key is cut after 64 bytes.
	key := strings.Repeat("k", 64)
	_, err = bootstrapfile.Parse("boot.yaml", []byte("version: 1\n"+key+": 1\n"))
	assertEntryErr(t, err, `"`+key+`"`)
	_, err = bootstrapfile.Parse("boot.yaml", []byte("version: 1\n"+key+"k: 1\n"))
	assertEntryErr(t, err, `"`+key+`..."`)

	// 1000 admins and 1000 enrollment tokens are accepted.
	var ids, admins, toks strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&ids, "  - name: id-%d\n    kind: agent\n", i)
		fmt.Fprintf(&admins, "  - identity: id-%d\n", i)
		fmt.Fprintf(&toks, "  - label: tok-%d\n    token_file: /stub/%d\n    uses: 1\n", i, i)
	}
	y := "version: 1\nidentities:\n" + ids.String() + "admins:\n" + admins.String() + "enrollment_tokens:\n" + toks.String()
	f, err := bootstrapfile.ParseWithReader("boot.yaml", []byte(y), func(path string) (secret.String, error) {
		return secret.New(goodToken + strings.TrimPrefix(path, "/stub/")), nil
	})
	if err != nil || len(f.Admins) != 1000 || len(f.Tokens) != 1000 {
		t.Fatalf("1000 admins and tokens: %d, %d, %v", len(f.Admins), len(f.Tokens), err)
	}
}
