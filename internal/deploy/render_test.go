package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func parseYAML(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	return m
}

func sub(t *testing.T, m map[string]any, keys ...string) map[string]any {
	t.Helper()
	for _, k := range keys {
		next, ok := m[k].(map[string]any)
		if !ok {
			t.Fatalf("no %s in %v", k, m)
		}
		m = next
	}
	return m
}

func list(v any) []any { l, _ := v.([]any); return l }

func siblingOptions() options {
	return options{Version: 1, Image: "img:1", Listen: "127.0.0.1", Port: 8420, PostgresPassword: strings.Repeat("ab", 24)}
}

func TestRenderSibling(t *testing.T) {
	s := testState(t)
	o := siblingOptions()
	r, err := render(s, o)
	if err != nil {
		t.Fatal(err)
	}
	c := parseYAML(t, r.Compose)
	if c["name"] != s.Project {
		t.Fatalf("name %v", c["name"])
	}
	svcs := sub(t, c, "services")
	if len(svcs) != 2 {
		t.Fatalf("services %v", svcs)
	}
	srv := sub(t, svcs, "server")
	if srv["image"] != "img:1" || !reflect.DeepEqual(list(srv["env_file"]), []any{"server.env"}) ||
		!reflect.DeepEqual(list(srv["volumes"]), []any{"trust:/trust"}) ||
		!reflect.DeepEqual(list(srv["ports"]), []any{"127.0.0.1:8420:8420"}) ||
		srv["restart"] != "unless-stopped" || srv["stop_grace_period"] != "60s" {
		t.Fatalf("server %v", srv)
	}
	if _, ok := srv["command"]; ok {
		t.Fatal("command")
	}
	if _, ok := srv["extra_hosts"]; ok {
		t.Fatal("extra_hosts")
	}
	dep := sub(t, srv, "depends_on")
	if len(dep) != 1 || sub(t, dep, "postgres")["condition"] != "service_healthy" {
		t.Fatalf("depends_on %v", dep)
	}
	pg := sub(t, svcs, "postgres")
	if pg["image"] != postgresImage || !reflect.DeepEqual(list(pg["env_file"]), []any{"postgres.env"}) ||
		!reflect.DeepEqual(list(pg["volumes"]), []any{"pgdata:/var/lib/postgresql/data"}) {
		t.Fatalf("postgres %v", pg)
	}
	if _, ok := pg["ports"]; ok {
		t.Fatal("postgres ports")
	}
	if !reflect.DeepEqual(list(sub(t, pg, "healthcheck")["test"]), []any{"CMD-SHELL", "pg_isready -U agentmesh -d agentmesh"}) {
		t.Fatalf("healthcheck %v", pg["healthcheck"])
	}
	if vols := sub(t, c, "volumes"); len(vols) != 2 || !hasKey(vols, "trust") || !hasKey(vols, "pgdata") {
		t.Fatalf("volumes %v", vols)
	}
	want := "AGENTMESH_SERVER_LISTEN='0.0.0.0:8420'\n" +
		"AGENTMESH_SERVER_POSTGRES='postgres://agentmesh:" + o.PostgresPassword + "@postgres:5432/agentmesh?sslmode=disable'\n" +
		"AGENTMESH_SERVER_ISSUER='http://localhost:8420'\n" +
		"AGENTMESH_SERVER_REGISTRATION='open'\n" +
		"AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE='/trust/root.pem'\n" +
		"AGENTMESH_SERVER_INTERMEDIATE_KEY_FILE='/trust/intermediate.key'\n" +
		"AGENTMESH_SERVER_INSTALLATION_NAME='deploy-x'\n"
	if string(r.ServerEnv) != want {
		t.Fatalf("server.env\n%s\nwant\n%s", r.ServerEnv, want)
	}
	if string(r.PostgresEnv) != "POSTGRES_DB='agentmesh'\nPOSTGRES_USER='agentmesh'\nPOSTGRES_PASSWORD='"+o.PostgresPassword+"'\n" || r.Dex != nil {
		t.Fatalf("postgres.env %q dex %q", r.PostgresEnv, r.Dex)
	}

	o.Settings = map[string]string{"zeta": "z", "issuer": "https://i.example", "registration": "enrollment", "alpha": "a b"}
	r, err = render(s, o)
	if err != nil {
		t.Fatal(err)
	}
	env := string(r.ServerEnv)
	if strings.Count(env, "_ISSUER=") != 1 || !strings.Contains(env, "AGENTMESH_SERVER_ISSUER='https://i.example'\n") ||
		!strings.Contains(env, "AGENTMESH_SERVER_REGISTRATION='enrollment'\n") ||
		!strings.HasSuffix(env, "AGENTMESH_SERVER_INSTALLATION_NAME='deploy-x'\nAGENTMESH_SERVER_ALPHA='a b'\nAGENTMESH_SERVER_ZETA='z'\n") {
		t.Fatalf("settings\n%s", env)
	}
}

func hasKey(m map[string]any, k string) bool { _, ok := m[k]; return ok }

func TestRenderExternal(t *testing.T) {
	dsn := "postgres://u:topsecret@db.example:5432/d?sslmode=require"
	o := siblingOptions()
	o.PostgresDSN, o.PostgresPassword = dsn, ""
	r, err := render(testState(t), o)
	if err != nil {
		t.Fatal(err)
	}
	c := parseYAML(t, r.Compose)
	svcs := sub(t, c, "services")
	if len(svcs) != 1 || hasKey(sub(t, c, "volumes"), "pgdata") || r.PostgresEnv != nil {
		t.Fatalf("services %v", svcs)
	}
	srv := sub(t, svcs, "server")
	if !reflect.DeepEqual(list(srv["extra_hosts"]), []any{"host.docker.internal:host-gateway"}) || hasKey(srv, "depends_on") {
		t.Fatalf("server %v", srv)
	}
	if strings.Contains(string(r.Compose), dsn) || strings.Contains(string(r.Compose), "topsecret") {
		t.Fatal("compose holds the DSN")
	}
	if !strings.Contains(string(r.ServerEnv), "AGENTMESH_SERVER_POSTGRES='"+dsn+"'\n") {
		t.Fatalf("env\n%s", r.ServerEnv)
	}
}

func TestRenderHuman(t *testing.T) {
	o := siblingOptions()
	o.Human, o.DexPort, o.DexHash = "h@x.example", 6000, "$2a$10$abcdefghijklmnopqrstuuABCDEFGHIJKLMNOPQRSTUVWXYZ01234"
	r, err := render(testState(t), o)
	if err != nil {
		t.Fatal(err)
	}
	c := parseYAML(t, r.Compose)
	svcs := sub(t, c, "services")
	dex := sub(t, svcs, "dex")
	sum := sha256.Sum256(r.Dex)
	if dex["image"] != dexImage || !reflect.DeepEqual(list(dex["command"]), []any{"dex", "serve", "/etc/dex/deploy/config.yaml"}) ||
		!reflect.DeepEqual(list(dex["volumes"]), []any{"dexcfg:/etc/dex/deploy", "dexdata:/var/dex"}) ||
		!reflect.DeepEqual(list(dex["ports"]), []any{"127.0.0.1:6000:5556"}) ||
		sub(t, dex, "labels")["agentmesh.deploy.dex-config"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("dex %v", dex)
	}
	dep := sub(t, sub(t, svcs, "server"), "depends_on")
	if sub(t, dep, "dex")["condition"] != "service_started" || sub(t, dep, "postgres")["condition"] != "service_healthy" {
		t.Fatalf("depends_on %v", dep)
	}
	vols := sub(t, c, "volumes")
	for _, v := range []string{"trust", "pgdata", "dexcfg", "dexdata"} {
		if !hasKey(vols, v) {
			t.Errorf("volume %s missing", v)
		}
	}
	want := `AGENTMESH_SERVER_ISSUERS='[{"name":"dex","issuer":"http://localhost:6000/dex","jwks_uri":"http://dex:5556/dex/keys","audience":"agentmesh-deploy","algorithms":["RS256"],"claims":{"email":"email","subject":"sub"}}]'` + "\n"
	if !strings.Contains(string(r.ServerEnv), want) {
		t.Fatalf("env\n%s", r.ServerEnv)
	}
	d := parseYAML(t, r.Dex)
	if d["issuer"] != "http://localhost:6000/dex" || sub(t, d, "storage")["type"] != "sqlite3" ||
		sub(t, d, "storage", "config")["file"] != "/var/dex/dex.db" || sub(t, d, "web")["http"] != "0.0.0.0:5556" ||
		sub(t, d, "oauth2")["skipApprovalScreen"] != true || d["enablePasswordDB"] != true {
		t.Fatalf("dex %v", d)
	}
	pw := list(d["staticPasswords"])
	if len(pw) != 1 {
		t.Fatalf("passwords %v", pw)
	}
	p := pw[0].(map[string]any)
	if p["email"] != o.Human || p["hash"] != o.DexHash || p["username"] != "human" || p["userID"] != "agentmesh-deploy-human" {
		t.Fatalf("password %v", p)
	}
	cl := list(d["staticClients"])
	if len(cl) != 1 {
		t.Fatalf("clients %v", cl)
	}
	k := cl[0].(map[string]any)
	if k["id"] != "agentmesh-deploy" || k["public"] != true || !reflect.DeepEqual(list(k["redirectURIs"]), []any{"http://127.0.0.1:8765/callback"}) {
		t.Fatalf("client %v", k)
	}
}

func TestRenderRefusals(t *testing.T) {
	s := testState(t)
	if _, err := render(s, options{Version: 1, Image: "i", Listen: "127.0.0.1", Port: 1}); err == nil {
		t.Error("sibling without a password accepted")
	}
	o := siblingOptions()
	o.Human = "h@x"
	if _, err := render(s, o); err == nil {
		t.Error("human without a port and hash accepted")
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	o := siblingOptions()
	o.Human, o.DexPort, o.DexHash = "h@x", 5556, "hash"
	o.Settings = map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"}
	s := testState(t)
	a, err1 := render(s, o)
	b, err2 := render(s, o)
	if err1 != nil || err2 != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("%v %v", err1, err2)
	}
}

func TestRenderNonLoopbackListen(t *testing.T) {
	for listen, want := range map[string]string{"192.0.2.7": "192.0.2.7:8420:8420", "::1": "[::1]:8420:8420"} {
		o := siblingOptions()
		o.Listen = listen
		r, err := render(testState(t), o)
		if err != nil {
			t.Fatal(err)
		}
		got := list(sub(t, sub(t, parseYAML(t, r.Compose), "services"), "server")["ports"])
		if !reflect.DeepEqual(got, []any{want}) {
			t.Errorf("%s: %v", listen, got)
		}
	}
}

func TestPostgresImageMatchesComposeExample(t *testing.T) {
	b, err := os.ReadFile("../../deploy/docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+image: (cgr\.dev/chainguard/postgres\S+)`).FindSubmatch(b)
	if m == nil || string(m[1]) != postgresImage {
		t.Fatalf("compose example %q, constant %q", m, postgresImage)
	}
}

func TestRenderRefusesHostileValues(t *testing.T) {
	for _, mod := range []func(*options){
		func(o *options) { o.Settings = map[string]string{"a": "x'; rm"} },
		func(o *options) { o.Settings = map[string]string{"a": "x\ny=1"} },
		func(o *options) { o.PostgresDSN, o.PostgresPassword = "postgres://u@h.example/d'b", "" },
		func(o *options) { o.Settings = map[string]string{"issuer": "a\x00b"} },
		func(o *options) { o.PostgresPassword = "pw'x" },
		func(o *options) { o.Settings = map[string]string{"a": "rm\\"} },
		func(o *options) { o.PostgresDSN, o.PostgresPassword = "postgres://u@h.example/d\\", "" },
	} {
		o := siblingOptions()
		mod(&o)
		_, err := render(testState(t), o)
		if err == nil {
			t.Errorf("%+v accepted", o)
			continue
		}
		for _, v := range []string{"rm", "y=1", "d'b", "a\x00b", "pw'x", "pw", "'"} {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%+v: the error shows %q: %v", o, v, err)
			}
		}
	}
}
