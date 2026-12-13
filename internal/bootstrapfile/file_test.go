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
	tokFile := writeFile(t, dir, "t", goodToken+"\n")

	// version: 2 fails.
	_, err := bootstrapfile.Parse("boot.yaml", []byte("version: 2\n"))
	assertEntryErr(t, err, "version")

	// 4097-byte path fails.
	longPath := "/" + strings.Repeat("a", 4096)
	_, err = bootstrapfile.Load(longPath)
	assertEntryErr(t, err, "bootstrap_file")

	// 4097-byte secret_file path fails.
	_, err = bootstrapfile.Parse("boot.yaml", []byte(fmt.Sprintf("version: 1\nidentities:\n  - name: a1\n    kind: agent\n    secret_file: %s\n", longPath)))
	assertEntryErr(t, err, `identities[0] "a1"`)

	// Enrollment token uses & expires_in bounds (Decision 31): default 300s, edges 1 & 604800, over/under refused.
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
`, tokFile, tokFile, tokFile)))
	if err != nil {
		t.Fatalf("edge token bounds: %v", err)
	}
	if f.Tokens[0].Lifetime != 300*time.Second || f.Tokens[1].Lifetime != time.Second || f.Tokens[2].Lifetime != 604800*time.Second {
		t.Fatalf("lifetimes = %v, %v, %v", f.Tokens[0].Lifetime, f.Tokens[1].Lifetime, f.Tokens[2].Lifetime)
	}
	for name, y := range map[string]string{
		"uses 0":            fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 0\n", tokFile),
		"uses 1001":         fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1001\n", tokFile),
		"expires_in 0":      fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    expires_in: 0\n", tokFile),
		"expires_in 604801": fmt.Sprintf("version: 1\nenrollment_tokens:\n  - label: t\n    token_file: %s\n    uses: 1\n    expires_in: 604801\n", tokFile),
		"channel general":   "version: 1\nchannels:\n  - name: general\n    kind: chat\n",
		"channel dm":        "version: 1\nchannels:\n  - name: dm/a1\n    kind: chat\n",
		"channel 5 segs":    "version: 1\nchannels:\n  - name: a/b/c/d/e\n    kind: chat\n",
		"undeclared admin":  "version: 1\nadmins:\n  - identity: ghost\n",
		"undeclared acl":    "version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl:\n      - principal: ghost\n        permissions: [read]\n",
		"reserved identity": fmt.Sprintf("version: 1\nidentities:\n  - name: visible_to_owner\n    kind: agent\n    secret_file: %s\n", secFile),
	} {
		t.Run("bound/"+name, func(t *testing.T) {
			_, err := bootstrapfile.Parse("boot.yaml", []byte(y))
			if err == nil {
				t.Fatalf("%s: expected error, got nil", name)
			}
		})
	}

	// 1001 scopes refused; 1000 accepted.
	var sb1000, sb1001 strings.Builder
	sb1000.WriteString("version: 1\nscopes:\n")
	sb1001.WriteString("version: 1\nscopes:\n")
	for i := range 1000 {
		fmt.Fprintf(&sb1000, "  - name: s-%d\n", i)
		fmt.Fprintf(&sb1001, "  - name: s-%d\n", i)
	}
	sb1001.WriteString("  - name: s-1000\n")
	if _, err := bootstrapfile.Parse("boot.yaml", []byte(sb1000.String())); err != nil {
		t.Fatalf("1000 scopes refused: %v", err)
	}
	assertEntryErr(t, func() error {
		_, err := bootstrapfile.Parse("boot.yaml", []byte(sb1001.String()))
		return err
	}(), "scopes")

	// 101 ACL entries refused.
	var acl101 strings.Builder
	acl101.WriteString("version: 1\nidentities:\n")
	for i := range 101 {
		fmt.Fprintf(&acl101, "  - name: id-%d\n    kind: agent\n    secret_file: %s\n", i, secFile)
	}
	acl101.WriteString("channels:\n  - name: ops\n    kind: chat\n    acl:\n")
	for i := range 101 {
		fmt.Fprintf(&acl101, "      - principal: id-%d\n        permissions: [read]\n", i)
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

func FuzzLoad(f *testing.F) {
	f.Add([]byte("version: 1\n"))
	f.Add([]byte("version: 1\nscopes:\n  - name: s1\n"))
	f.Add([]byte("version: 1\nchannels:\n  - name: ops\n    kind: chat\n    acl: []\n"))
	f.Add([]byte("version: 1\n---\nversion: 1\n"))
	f.Add([]byte("version: 1\n&a [1, *a]\n"))
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = bootstrapfile.Parse("fuzz.yaml", data)
	})
}
