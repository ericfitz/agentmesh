package deploy

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func isUsage(err error) bool {
	var u *usageError
	return errors.As(err, &u)
}

func TestParseUp(t *testing.T) {
	name, f, err := parseUp(nil, nil)
	if err != nil || name != DefaultName || f.Postgres != nil || f.Image != nil || f.Listen != nil || f.Human != nil ||
		f.Port != nil || f.DexPort != nil || len(f.Set) != 0 || f.Wait != 60*time.Second {
		t.Fatalf("defaults: %q %+v %v", name, f, err)
	}
	name, f, err = parseUp([]string{"-port", "9000", "-set", "a=1", "-set", "b=2", "-name", "x"}, nil)
	if err != nil || name != "x" || f.Port == nil || *f.Port != 9000 || !reflect.DeepEqual(f.Set, []string{"a=1", "b=2"}) {
		t.Fatalf("%q %+v %v", name, f, err)
	}
	for _, args := range [][]string{{"-wait", "0"}, {"-wait", "-1s"}, {"extra"}, {"-bogus"}, {"-port", "abc"}, {"-name", "A"}} {
		if _, _, err := parseUp(args, nil); !isUsage(err) {
			t.Errorf("%v: %v", args, err)
		}
	}
	_, f, err = parseUp(nil, []string{"X=1", "AGENTMESH_DEPLOY_POSTGRES=postgres://u@h.example/db"})
	if err != nil || f.Postgres == nil || *f.Postgres != "postgres://u@h.example/db" {
		t.Fatalf("env: %+v %v", f, err)
	}
	_, f, err = parseUp([]string{"-postgres", "postgres://u@flag.example/db"}, []string{"AGENTMESH_DEPLOY_POSTGRES=postgres://u@env.example/db"})
	if err != nil || *f.Postgres != "postgres://u@flag.example/db" {
		t.Fatalf("flag wins: %+v %v", f, err)
	}
	// An empty env value is unset, not a clear request.
	if _, f, err = parseUp(nil, []string{"AGENTMESH_DEPLOY_POSTGRES="}); err != nil || f.Postgres != nil {
		t.Fatalf("empty env: %+v %v", f, err)
	}
	// An env DSN is checked like a flag one.
	if _, _, err := parseUp(nil, []string{"AGENTMESH_DEPLOY_POSTGRES=host=x"}); !isUsage(err) {
		t.Fatalf("env DSN unchecked: %v", err)
	}
}

func TestParseUpRefusals(t *testing.T) {
	secret := "s3cr3tvalue"
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"postgres://u:" + secret + "@h.example/db"}, "takes no arguments"},
		{[]string{"-image", ""}, "-image"},
		{[]string{"-image", "a b"}, "-image"},
		{[]string{"-image", `a\b`}, "-image"},
		{[]string{"-human", "a@b@c"}, "-human"},
		{[]string{"-human", "@b"}, "-human"},
		{[]string{"-human", "a@"}, "-human"},
		{[]string{"-human", "a\x01@b"}, "-human"},
		{[]string{"-listen", "::ffff:0.0.0.0"}, "-listen"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example,127.0.0.1/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/db?host=localhost"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/db?hostaddr=::1"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/db?host=a.example,127.0.0.1"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@[::ffff:127.0.0.1]/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@LOCALHOST/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@localhost./db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/db?host=/var/run/postgresql"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/db?host=a.example,/tmp"}, "host.docker.internal"},
		{[]string{"-port", "0"}, "-port"},
		{[]string{"-port", "65536"}, "-port"},
		{[]string{"-dex-port", "0"}, "-dex-port"},
		{[]string{"-listen", "0.0.0.0"}, "-listen"},
		{[]string{"-listen", "::"}, "-listen"},
		{[]string{"-listen", "host.example"}, "-listen"},
		{[]string{"-listen", ""}, "-listen"},
		{[]string{"-postgres", "host=x user=y"}, "must be a postgres:// URL"},
		{[]string{"-postgres", "postgres://u:" + secret + "@localhost/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@127.0.0.1/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@[::1]/db"}, "host.docker.internal"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/d'b"}, "single quote"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/d\nb"}, "newline"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/d\x00b"}, "NUL"},
		{[]string{"-human", "no-at"}, "-human"},
		{[]string{"-human", "a@b c"}, "-human"},
		{[]string{"-human", `a"@b`}, "-human"},
		{[]string{"-human", "a'@b"}, "-human"},
		{[]string{"-human", "-x@b"}, "-human"},
		{[]string{"-postgres", "postgres://u:" + secret + "@h.example/d\\"}, "backslash"},
		{[]string{"-image", "x\\"}, "-image"},
		{[]string{"-set", "a=" + secret + "\\"}, "backslash"},
		{[]string{"-image", "x'y"}, "-image"},
		{[]string{"-image", "x\ny"}, "-image"},
		{[]string{"-image", "x\x00y"}, "-image"},
		{[]string{"-image", "x$y"}, "-image"},
		{[]string{"-set", "x"}, "no ="},
		{[]string{"-set", "X=" + secret}, "-set"},
		{[]string{"-set", "a-b=" + secret}, "-set"},
		{[]string{"-set", "a=" + secret + "'"}, "single quote"},
		{[]string{"-set", "a=" + secret + "\n"}, "newline"},
		{[]string{"-set", "a=" + secret + "\x00"}, "NUL"},
	}
	for _, n := range []string{"listen", "postgres", "sqlite", "root_certificate_file", "intermediate_key_file", "intermediate_key_uri", "installation_name"} {
		cases = append(cases, struct {
			args []string
			want string
		}{[]string{"-set", n + "=" + secret}, "is set by agentmesh-deploy itself"})
	}
	for _, c := range cases {
		_, _, err := parseUp(c.args, nil)
		if !isUsage(err) {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %q lacks %q", c.args, err, c.want)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%q: the error shows a secret: %q", c.args, err)
		}
	}
}

func TestMergeOptions(t *testing.T) {
	m, err := merge(options{}, upFlags{}, "2.1.0")
	if err != nil || m.Image != "ghcr.io/ericfitz/agentmesh-server:2.1.0" || m.Listen != "127.0.0.1" || m.Port != 8420 ||
		m.PostgresDSN != "" || m.Human != "" || m.Version != 1 || m.Settings != nil {
		t.Fatalf("first run: %+v %v", m, err)
	}
	for _, v := range []string{"2.0.0-dev", "dev", "", "2.1"} {
		_, err = merge(options{}, upFlags{}, v)
		if !isUsage(err) || !strings.Contains(err.Error(), "is not a release") || !strings.Contains(err.Error(), "-image") {
			t.Errorf("version %q: %v", v, err)
		}
	}
	if m, err = merge(options{}, upFlags{Image: sp("agentmesh-server:local")}, "2.0.0-dev"); err != nil || m.Image != "agentmesh-server:local" {
		t.Fatalf("-image on a dev build: %+v %v", m, err)
	}

	rec := options{Version: 1, Image: "i", Listen: "192.0.2.7", Port: 9000, PostgresDSN: "d", PostgresPassword: "pw",
		Human: "h@x", DexPort: 6000, DexHash: "hash", Settings: map[string]string{"a": "1", "b": "2"}}
	if m, err = merge(rec, upFlags{}, "2.0.0-dev"); err != nil || !reflect.DeepEqual(m, rec) {
		t.Fatalf("sticky: %+v %v", m, err)
	}
	if m, err = merge(rec, upFlags{Postgres: sp("")}, "2.1.0"); err != nil || m.PostgresDSN != "" || m.Human != "h@x" {
		t.Fatalf("clear dsn: %+v %v", m, err)
	}
	if m, err = merge(rec, upFlags{Human: sp("")}, "2.1.0"); err != nil || m.Human != "" || m.DexHash != "" || m.PostgresDSN != "d" {
		t.Fatalf("clear human: %+v %v", m, err)
	}
	if m, err = merge(rec, upFlags{Set: []string{"a=", "c=3"}}, "2.1.0"); err != nil || !reflect.DeepEqual(m.Settings, map[string]string{"b": "2", "c": "3"}) {
		t.Fatalf("settings: %+v %v", m, err)
	}
	if !reflect.DeepEqual(rec.Settings, map[string]string{"a": "1", "b": "2"}) {
		t.Fatalf("merge changed the recorded settings: %v", rec.Settings)
	}
	if m, err = merge(rec, upFlags{Set: []string{"a=", "b="}}, "2.1.0"); err != nil || m.Settings != nil {
		t.Fatalf("all cleared: %+v %v", m, err)
	}
	if m, err = merge(options{}, upFlags{Human: sp("h@x")}, "2.1.0"); err != nil || m.DexPort != 5556 {
		t.Fatalf("human default dex port: %+v %v", m, err)
	}
	if m, err = merge(options{}, upFlags{Human: sp("h@x"), DexPort: ip(7000)}, "2.1.0"); err != nil || m.DexPort != 7000 {
		t.Fatalf("dex port: %+v %v", m, err)
	}
	if m, err = merge(rec, upFlags{DexPort: ip(7001)}, "2.1.0"); err != nil || m.DexPort != 7001 {
		t.Fatalf("recorded human, new dex port: %+v %v", m, err)
	}
	for _, c := range []struct {
		rec options
		f   upFlags
	}{
		{options{}, upFlags{DexPort: ip(7000)}},
		{rec, upFlags{Human: sp(""), DexPort: ip(7000)}},
	} {
		if _, err = merge(c.rec, c.f, "2.1.0"); !isUsage(err) || !strings.Contains(err.Error(), "-dex-port needs -human") {
			t.Errorf("%+v: %v", c.f, err)
		}
	}
	if m, err = merge(rec, upFlags{Port: ip(1), Listen: sp("::1"), Image: sp("z")}, "2.1.0"); err != nil || m.Port != 1 || m.Listen != "::1" || m.Image != "z" {
		t.Fatalf("replace: %+v %v", m, err)
	}
	if _, err = merge(options{}, upFlags{Listen: sp("0.0.0.0")}, "2.1.0"); !isUsage(err) {
		t.Fatalf("merge accepted a wildcard: %v", err)
	}
}

func TestMergeRefusesIssuersWithHuman(t *testing.T) {
	_, err := merge(options{}, upFlags{Human: sp("h@x"), Set: []string{"issuers=x"}}, "2.1.0")
	if !isUsage(err) || !strings.Contains(err.Error(), "is set by agentmesh-deploy itself (-human)") || strings.Contains(err.Error(), "=x") {
		t.Fatalf("given: %v", err)
	}
	rec := options{Human: "h@x", Settings: map[string]string{"issuers": "x"}}
	if _, err = merge(rec, upFlags{}, "2.1.0"); !isUsage(err) {
		t.Fatalf("recorded: %v", err)
	}
	if _, err = merge(options{Settings: map[string]string{"issuers": "x"}}, upFlags{}, "2.1.0"); err != nil {
		t.Fatalf("issuers without a human: %v", err)
	}
	if _, err = merge(rec, upFlags{Set: []string{"issuers="}}, "2.1.0"); err != nil {
		t.Fatalf("clearing issuers: %v", err)
	}
}

func TestURLAndRegistration(t *testing.T) {
	for _, c := range []struct {
		o                        options
		url, probe, registration string
	}{
		{options{Listen: "127.0.0.1", Port: 8420}, "http://localhost:8420", "http://127.0.0.1:8420/v1/discover", "open"},
		{options{Listen: "192.0.2.7", Port: 8420}, "http://192.0.2.7:8420", "http://192.0.2.7:8420/v1/discover", "enrollment"},
		{options{Listen: "192.0.2.7", Port: 8420, Settings: map[string]string{"registration": "open"}}, "http://192.0.2.7:8420", "http://192.0.2.7:8420/v1/discover", "open"},
		{options{Listen: "::1", Port: 8420}, "http://[::1]:8420", "http://[::1]:8420/v1/discover", "open"},
	} {
		if c.o.url() != c.url || c.o.probeURL() != c.probe || c.o.registration() != c.registration {
			t.Errorf("%+v: %s %s %s", c.o, c.o.url(), c.o.probeURL(), c.o.registration())
		}
	}
}

func testState(t *testing.T) state {
	t.Helper()
	s, err := openState([]string{"AGENTMESH_CONFIG_DIR=" + t.TempDir()}, "x")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOptionsRoundTrip(t *testing.T) {
	s := testState(t)
	if _, found, err := s.loadOptions(); found || err != nil {
		t.Fatalf("absent: %v %v", found, err)
	}
	o := options{Version: 1, Image: "i", Listen: "127.0.0.1", Port: 8420, PostgresDSN: "d", PostgresPassword: "p",
		Human: "h@x", DexPort: 5556, DexHash: "$2a$x", Settings: map[string]string{"a": "1"}}
	if err := s.saveOptions(o); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.loadOptions()
	if err != nil || !found || !reflect.DeepEqual(got, o) {
		t.Fatalf("%+v %v %v", got, found, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.path("deployment.json"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v %v", fi, err)
		}
	}
}

func TestLoadOptionsRefusals(t *testing.T) {
	for name, body := range map[string]string{
		"version 2":  `{"version":2,"image":"i","listen":"127.0.0.1","port":1}`,
		"version 0":  `{"image":"i"}`,
		"unknown":    `{"version":1,"image":"i","bogus":1}`,
		"empty":      ``,
		"trailing":   `{"version":1} {"version":1}`,
		"not object": `[]`,
	} {
		s := testState(t)
		if err := os.MkdirAll(s.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path("deployment.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, found, err := s.loadOptions()
		if err == nil || !found || !strings.Contains(err.Error(), filepath.Join(s.Dir, "deployment.json")) {
			t.Errorf("%s: found=%v err=%v", name, found, err)
		}
	}
}

func TestMergeListenUnmapAndPorts(t *testing.T) {
	m, err := merge(options{}, upFlags{Listen: sp("::ffff:127.0.0.1")}, "2.1.0")
	if err != nil || m.Listen != "127.0.0.1" || m.registration() != "open" {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err = merge(options{}, upFlags{Human: sp("h@x"), Port: ip(5556)}, "2.1.0"); !isUsage(err) {
		t.Fatalf("port equals default dex port: %v", err)
	}
	if _, err = merge(options{}, upFlags{Human: sp("h@x"), Port: ip(7000), DexPort: ip(7000)}, "2.1.0"); !isUsage(err) {
		t.Fatalf("port equals dex port: %v", err)
	}
	if _, err = merge(options{}, upFlags{Port: ip(5556)}, "2.1.0"); err != nil {
		t.Fatalf("no human: %v", err)
	}
}
