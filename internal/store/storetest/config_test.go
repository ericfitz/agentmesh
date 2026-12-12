package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodPg = `{"host": "127.0.0.1", "port": 55433, "database": "agentmesh_test", "admin_user": "am_test_admin"}`
const goodOra = `{"connect": "(DESCRIPTION=)", "wallet_dir": "/w", "admin_user": "am_test_admin", "adb_ocid": "kept"}`

// repoWith writes .local/test-db.json holding body and returns a directory
// below the repository root to start the walk from.
func repoWith(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".local"), 0o700); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(root, ".local", "test-db.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sub := filepath.Join(root, "internal", "x")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	return sub
}

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestLoadTargets_Good(t *testing.T) {
	dir := repoWith(t, `{"postgres": `+goodPg+`, "oracle": `+goodOra+`}`)
	tg, err := loadTargets(env(map[string]string{EnvPgPW: "a", EnvAdbPW: "b"}), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(tg.engines) != 2 || tg.pg.Port != 55433 || tg.ora.User != "am_test_admin" {
		t.Errorf("targets = %+v", tg)
	}
}

func TestLoadTargets_Refuses(t *testing.T) {
	both := `{"postgres": ` + goodPg + `, "oracle": ` + goodOra + `}`
	pgWith := func(member string) string {
		return `{"postgres": ` + strings.Replace(goodPg, `"host": "127.0.0.1"`, member, 1) + `}`
	}
	pw := map[string]string{EnvPgPW: "a", EnvAdbPW: "b"}
	pgOnly := map[string]string{EnvEngines: "postgres", EnvPgPW: "a"}
	cases := []struct {
		name, body string
		vars       map[string]string
		want       string
	}{
		{"unknown engine", both, map[string]string{EnvEngines: "mysql", EnvPgPW: "a"}, `"mysql"`},
		{"duplicate engine", both, map[string]string{EnvEngines: "postgres,postgres", EnvPgPW: "a"}, "twice"},
		{"empty entry", both, map[string]string{EnvEngines: "postgres,", EnvPgPW: "a"}, `""`},
		{"unknown member", `{"postgres": ` + strings.Replace(goodPg, "}", `, "extra": 1}`, 1) + `}`, pgOnly, "extra"},
		{"missing postgres key", `{"oracle": ` + goodOra + `}`, pgOnly, "no postgres key"},
		{"missing oracle key", `{"postgres": ` + goodPg + `}`, pw, "no oracle key"},
		{"unset pg password", both, map[string]string{EnvAdbPW: "b"}, EnvPgPW},
		{"unset adb password", both, map[string]string{EnvPgPW: "a"}, EnvAdbPW},
		{"bad port", `{"postgres": ` + strings.Replace(goodPg, "55433", "70000", 1) + `}`, pgOnly, "postgres.port"},
		{"bad database", `{"postgres": ` + strings.Replace(goodPg, "agentmesh_test", "Bad-DB", 1) + `}`, pgOnly, "postgres.database"},
		{"bad admin user", `{"postgres": ` + strings.Replace(goodPg, "am_test_admin", "x'y", 1) + `}`, pgOnly, "postgres.admin_user"},
		{"non-loopback host", pgWith(`"host": "192.0.2.10"`), pgOnly, "postgres.host"},
		{"host name", pgWith(`"host": "localhost"`), pgOnly, "postgres.host"},
		{"empty host", pgWith(`"host": ""`), pgOnly, "postgres.host"},
		{"oracle admin_user ADMIN", `{"oracle": ` + strings.Replace(goodOra, `"am_test_admin"`, `"ADMIN"`, 1) + `}`, map[string]string{EnvEngines: "oracle", EnvAdbPW: "b"}, "oracle.admin_user"},
		{"oracle admin_user upper case", `{"oracle": ` + strings.Replace(goodOra, `"am_test_admin"`, `"AM_TEST_ADMIN"`, 1) + `}`, map[string]string{EnvEngines: "oracle", EnvAdbPW: "b"}, "oracle.admin_user"},
		{"missing oracle connect", `{"oracle": {"admin_user": "a"}}`, map[string]string{EnvEngines: "oracle", EnvAdbPW: "b"}, "oracle.connect"},
	}
	for _, c := range cases {
		_, err := loadTargets(env(c.vars), repoWith(t, c.body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %s", c.name, err, c.want)
		}
	}
}

func TestLoadTargets_NoLocal(t *testing.T) {
	// A tree with its own .git: the walk stops there, so no .local/ above the
	// temporary directory (such as ~/.local) can satisfy it.
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := loadTargets(env(map[string]string{EnvPgPW: "a", EnvEngines: "postgres"}), root)
	if err == nil || !strings.Contains(err.Error(), ".local/") {
		t.Errorf("err = %v, want one naming .local/", err)
	}
}
