package deploy

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/ericfitz/agentmesh/internal/profile"
)

func TestEnsureHuman(t *testing.T) {
	s := state{Dir: t.TempDir()}
	o, err := ensureHuman(s, options{})
	if err != nil || o.DexHash != "" {
		t.Fatal(o, err)
	}
	if _, err := os.Stat(s.path(dexPasswordFile)); !os.IsNotExist(err) {
		t.Fatalf("password written without a human: %v", err)
	}
	o, err = ensureHuman(s, options{Human: "person@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	pw := string(readFile(t, s.path(dexPasswordFile)))
	if !regexp.MustCompile(`^[0-9a-f]{24}$`).MatchString(pw) {
		t.Fatalf("password %q", pw)
	}
	if bcrypt.CompareHashAndPassword([]byte(o.DexHash), []byte(pw)) != nil {
		t.Fatal("hash does not match")
	}
	if c, _ := bcrypt.Cost([]byte(o.DexHash)); c != 10 {
		t.Fatalf("cost %d", c)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(s.path(dexPasswordFile)); st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", st.Mode())
		}
	}
	o2, err := ensureHuman(s, o)
	if err != nil || o2.DexHash != o.DexHash || string(readFile(t, s.path(dexPasswordFile))) != pw {
		t.Fatal("second call changed something")
	}
}

func TestDexTar(t *testing.T) {
	b, err := dexTar([]byte("issuer: x\n"))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(b))
	h, err := tr.Next()
	if err != nil || h.Name != "config.yaml" || h.Mode != 0o444 {
		t.Fatal(h, err)
	}
	if data, _ := io.ReadAll(tr); string(data) != "issuer: x\n" {
		t.Fatalf("%q", data)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatal("more than one entry")
	}
}

func configOf(t *testing.T, f *fake) profile.Config {
	t.Helper()
	cfg, err := profile.Load(filepath.Join(f.dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestUpHuman(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	out := mustUp(t, f, port, "-human", "person@example.com")
	got := ids(f.calls())
	if got != "D1 D2 D3 D4 D5 D6 D7 D8 D9 D10 D11 D12 D12b" {
		t.Fatalf("calls %s", got)
	}
	dir := stateDirOf(f, "default")
	entries := f.tarEntries("dex")
	sum := sha256.Sum256(readFile(t, filepath.Join(dir, "dex.yaml")))
	if len(entries) != 1 || entries[0].Name != "config.yaml" || entries[0].Mode != 0o444 || entries[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("D7 tar: %+v", entries)
	}
	if f.callIndex("D7") > f.callIndex("D11") {
		t.Fatal("D7 after D11")
	}
	last := f.calls()[f.callIndex("D12")]
	if last[len(last)-1] != "person@example.com" {
		t.Fatalf("D12: %v", last)
	}
	if c := f.calls()[f.callIndex("D12b")]; f.callIndex("D12b") != f.callIndex("D12")+1 || c[len(c)-1] != "person@example.com" || c[len(c)-2] != "-identity" {
		t.Fatalf("D12b: %v", c)
	}
	pwPath := filepath.Join(dir, "dex-password")
	pw := string(readFile(t, pwPath))
	if !strings.Contains(out, "human person@example.com") || !strings.Contains(out, pwPath) || strings.Contains(out, pw) {
		t.Fatalf("stdout: %s", out)
	}
	for _, c := range f.calls() {
		if strings.Contains(strings.Join(c, " "), pw) {
			t.Fatalf("password on argv: %v", c)
		}
	}
	d := configOf(t, f).Profiles["default"]
	want := wantProfile(options{Listen: defaultListen, Port: port, Human: "person@example.com", DexPort: 5556}, d.RootThumbprint, "deploy-default")
	if d.OIDC == nil || d.OIDC.Issuer != want.OIDC.Issuer || d.OIDC.ClientID != "agentmesh-deploy" || d.RootThumbprint == "" {
		t.Fatalf("%+v", d)
	}
}

func TestUpHumanSecondRun(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port, "-human", "person@example.com")
	dex := readFile(t, filepath.Join(stateDirOf(f, "default"), "dex.yaml"))
	n := len(f.calls())
	out := mustUp(t, f, port)
	if !strings.Contains(out, "nothing changed") {
		t.Fatalf("stdout: %s", out)
	}
	for _, c := range f.calls()[n:] {
		if id := callID(c); id == "D7" || id == "D12" || id == "D12b" || !strings.Contains("D1 D2 D3 D13 D14", id) {
			t.Fatalf("unexpected call %s", id)
		}
	}
	if !bytes.Equal(dex, readFile(t, filepath.Join(stateDirOf(f, "default"), "dex.yaml"))) {
		t.Fatal("dex.yaml changed")
	}
}

func TestUpHumanCleared(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port, "-human", "person@example.com")
	n := len(f.calls())
	mustUp(t, f, port, "-human", "")
	if strings.Contains(string(readFile(t, filepath.Join(stateDirOf(f, "default"), "compose.yml"))), "  dex:") {
		t.Fatal("compose.yml still has dex")
	}
	own := f.calls()[n:]
	if !strings.Contains(ids(own), "D11") {
		t.Fatalf("second up calls: %s", ids(own))
	}
	if _, ok := f.services()["dex"]; ok {
		t.Fatalf("dex container remains: %v", f.services())
	}
	vols := strings.Join(f.volumes(), " ")
	for _, v := range []string{"dexcfg", "dexdata"} {
		if !strings.Contains(vols, v) {
			t.Errorf("volume %s gone: %s", v, vols)
		}
	}
	if configOf(t, f).Profiles["default"].OIDC == nil {
		t.Fatal("oidc was removed from the user's profile")
	}
}

// A failed D12 is retried by the next up, then the third up is a no-op.
func TestUpHumanRegistrationRetried(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	f.set("fail", map[string]int{"create-human": 1})
	if code, _, _ := upRun(f, port, "-human", "person@example.com"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	f.set("fail", map[string]int{})
	n := len(f.calls())
	code, out, errs := upPlain(f)
	if code != 0 || f.callIndexFrom("D12", n) < 0 {
		t.Fatalf("exit %d, calls %s\n%s%s", code, ids(f.calls()[n:]), out, errs)
	}
	n = len(f.calls())
	code, out, _ = upPlain(f)
	if code != 0 || !strings.Contains(out, "nothing changed") || strings.Contains(ids(f.calls()[n:]), "D12") {
		t.Fatalf("third up: %d %s %s", code, out, ids(f.calls()[n:]))
	}
}

// A failed D12b (D12 done) makes the next up run both again, then it is a no-op.
func TestUpHumanUsersAddRetried(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	f.set("fail", map[string]int{"users add": 1})
	if code, _, _ := upRun(f, port, "-human", "person@example.com"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	f.set("fail", map[string]int{})
	n := len(f.calls())
	code, out, errs := upPlain(f)
	if code != 0 || f.callIndexFrom("D12", n) < 0 || f.callIndexFrom("D12b", n) < 0 {
		t.Fatalf("exit %d, calls %s\n%s%s", code, ids(f.calls()[n:]), out, errs)
	}
	n = len(f.calls())
	code, out, _ = upPlain(f)
	if code != 0 || !strings.Contains(out, "nothing changed") || strings.Contains(ids(f.calls()[n:]), "D12") {
		t.Fatalf("third up: %d %s %s", code, out, ids(f.calls()[n:]))
	}
}

func TestUpHumanEmailChanged(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port, "-human", "one@example.com")
	n := len(f.calls())
	mustUp(t, f, port, "-human", "two@example.com")
	i := f.callIndexFrom("D12", n)
	if i < 0 {
		t.Fatalf("no D12: %s", ids(f.calls()[n:]))
	}
	if c := f.calls()[i]; c[len(c)-1] != "two@example.com" {
		t.Fatalf("D12: %v", c)
	}
	if c := f.calls()[f.callIndexFrom("D12b", n)]; c[len(c)-1] != "two@example.com" {
		t.Fatalf("D12b: %v", c)
	}
}

// config.json that does not load: the deployment is up, so the summary comes first.
func TestUpBrokenConfigSaysUp(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	p := writeConfig(t, f.dir, "{")
	code, out, errs := upRun(f, port)
	if code != 1 || !strings.Contains(out, "deployment default is up at") || !strings.Contains(errs, p) {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	if b, _ := os.ReadFile(p); string(b) != "{" {
		t.Fatal("config.json changed")
	}
}

func TestUpProfileNotices(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	p := writeConfig(t, f.dir, `{"profiles":{"default":{"mode":"local"}}}`)
	before := readFile(t, p)
	code, _, errs := upRun(f, port)
	if code != 0 || !strings.Contains(errs, "local-mode") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if !bytes.Equal(before, readFile(t, p)) {
		t.Fatal("profile changed")
	}
}
