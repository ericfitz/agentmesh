package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvName(t *testing.T) {
	if got := EnvName("token_lifetime_seconds"); got != "AGENTMESH_SERVER_TOKEN_LIFETIME_SECONDS" {
		t.Errorf("EnvName = %q", got)
	}
}

const (
	issuersA = `[{"name":"a","issuer":"https://a.example","jwks_uri":"https://a.example/j","audience":"x","algorithms":["ES256"]}]`
	issuersB = `[{"name":"b","issuer":"https://b.example","jwks_uri":"https://b.example/j","audience":"y","algorithms":["EdDSA"]}]`
	issuersC = `[{"name":"c","issuer":"https://c.example","jwks_uri":"https://c.example/j","audience":"z","algorithms":["RS256"]}]`
	aclA     = `[{"identity":"everyone","permissions":["read"]}]`
	aclB     = `[{"identity":"admins","permissions":["admin"]}]`
	aclC     = `[{"identity":"everyone","permissions":["write"]}]`
)

func TestPrecedenceTable(t *testing.T) {
	cases := []struct {
		setting, file, env, flag string // file is the JSON literal
		get                      func(Config) string
	}{
		{"listen", `"f:1"`, "e:2", "g:3", func(c Config) string { return c.Listen }},
		{"registration", `"enrollment"`, "open", "enrollment", func(c Config) string { return c.Registration }},
		{"token_lifetime_seconds", `10`, "20", "30", func(c Config) string { return strconv.Itoa(c.TokenLifetimeSeconds) }},
		{"channel_creation", `"admins"`, "open", "admins", func(c Config) string { return c.ChannelCreation }},
		{"slack_canvas_enabled", "false", "true", "false", func(c Config) string { return strconv.FormatBool(c.SlackCanvasEnabled) }},
		{"slack_canvas_coalesce_seconds", "10", "20", "30", func(c Config) string { return strconv.Itoa(c.SlackCanvasCoalesceSeconds) }},
		{"shutdown_delay_seconds", "10", "20", "30", func(c Config) string { return strconv.Itoa(c.ShutdownDelaySeconds) }},
		{"shutdown_timeout_seconds", "10", "20", "30", func(c Config) string { return strconv.Itoa(c.ShutdownTimeoutSeconds) }},
		{"issuers", issuersA, issuersB, issuersC, func(c Config) string { return c.Issuers[0].Audience }},
		{"default_acl", aclA, aclB, aclC, func(c Config) string { return c.DefaultACL[0].Identity + ":" + c.DefaultACL[0].Permissions[0] }},
	}
	for _, tc := range cases {
		t.Run(tc.setting, func(t *testing.T) {
			path := writeFile(t, `{"sqlite":"/x.db","`+tc.setting+`":`+tc.file+`}`)
			env := []string{EnvName(tc.setting) + "=" + tc.env}
			flags := Overrides{tc.setting: tc.flag}
			fileOnly, err := Load(path, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			withEnv, err := Load(path, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			all, err := Load(path, env, flags)
			if err != nil {
				t.Fatal(err)
			}
			fo, we, al := tc.get(fileOnly), tc.get(withEnv), tc.get(all)
			envOnly, err := Load("", env, Overrides{"sqlite": "/x.db"})
			if err != nil {
				t.Fatal(err)
			}
			flagOnly, err := Load("", nil, Overrides{"sqlite": "/x.db", tc.setting: tc.flag})
			if err != nil {
				t.Fatal(err)
			}
			if we != tc.get(envOnly) || al != tc.get(flagOnly) {
				t.Errorf("precedence wrong: env layer %q (want %q), flag layer %q (want %q)", we, tc.get(envOnly), al, tc.get(flagOnly))
			}
			if fo == we || we == al {
				t.Errorf("layers indistinguishable: file %q env %q flag %q", fo, we, al)
			}
		})
	}
	// Concrete values for the scalar layers.
	path := writeFile(t, `{"sqlite":"/x.db","listen":"f:1"}`)
	c, err := Load(path, []string{"AGENTMESH_SERVER_LISTEN=e:2"}, Overrides{"listen": "g:3"})
	if err != nil || c.Listen != "g:3" {
		t.Errorf("flag layer: %q, %v", c.Listen, err)
	}
	c, err = Load(path, []string{"AGENTMESH_SERVER_LISTEN=e:2"}, nil)
	if err != nil || c.Listen != "e:2" {
		t.Errorf("env layer: %q, %v", c.Listen, err)
	}
	c, err = Load(path, nil, nil)
	if err != nil || c.Listen != "f:1" {
		t.Errorf("file layer: %q, %v", c.Listen, err)
	}
}

func TestLoadFileRules(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json"), nil, Overrides{"sqlite": "x"}); err == nil {
		t.Error("a missing named file accepted")
	}
	c, err := Load("", nil, Overrides{"sqlite": "x"})
	if err != nil || c.TokenLifetimeSeconds != 3600 {
		t.Errorf("path \"\" should give defaults: %+v, %v", c, err)
	}
	cases := []struct{ name, body, want string }{
		{"empty", "  \n", "file is empty, expected a JSON object"},
		{"unknown key", `{"sqlite":"x","colour":"red"}`, "colour"},
		{"null value", `{"sqlite":"x","listen":null}`, `"listen" must not be null`},
		{"two objects", `{"sqlite":"x"} {"sqlite":"y"}`, "must contain exactly one JSON object"},
		{"junk after", `{"sqlite":"x"} junk`, "must contain exactly one JSON object"},
		{"array", `[1]`, "array"},
		{"null file", `null`, "must be a JSON object, not null"},
		{"bound", `{"sqlite":"x","max_message_kib":0}`, "max_message_kib must be between 1 and 1024, got 0"},
		{"member case", `{"sqlite":"x","Listen":"a:1"}`, `unknown member "Listen"`},
		{"member repeated", `{"sqlite":"x","listen":"a:1","listen":"b:2"}`, `member "listen" repeated`},
		{"nested member case", `{"sqlite":"x","issuers":[{"name":"n","issuer":"https://i","JWKS_URI":"https://i/j","audience":"a"}]}`, `issuers[0]: unknown member "JWKS_URI"`},
		{"nested member repeated", `{"sqlite":"x","default_acl":[{"identity":"everyone","identity":"pat","permissions":["read"]}]}`, `default_acl[0]: member "identity" repeated`},
		{"claims member repeated", `{"sqlite":"x","issuers":[{"name":"n","issuer":"https://i","jwks_uri":"https://i/j","audience":"a","claims":{"email":"a","email":"b"}}]}`, `issuers[0].claims: member "email" repeated`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tc.body), nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load = %v, want error containing %q", err, tc.want)
			}
		})
	}
	// A file's list replaces the default rather than merging into it.
	c, err = Load(writeFile(t, `{"sqlite":"x","default_acl":`+aclA+`}`), nil, nil)
	if err != nil || len(c.DefaultACL) != 1 || len(c.DefaultACL[0].Permissions) != 1 {
		t.Errorf("default_acl from file: %+v, %v", c.DefaultACL, err)
	}
}

func TestRejectsUnknownAndMalformed(t *testing.T) {
	base := Overrides{"sqlite": "x"}
	_, err := Load("", []string{"AGENTMESH_SERVER_COLOUR=1"}, base)
	if err == nil || !strings.Contains(err.Error(), "colour") || !strings.Contains(err.Error(), "token_lifetime_seconds") {
		t.Errorf("unknown env: %v", err)
	}
	_, err = Load("", nil, Overrides{"sqlite": "x", "colour": "1"})
	if err == nil || !strings.Contains(err.Error(), "colour") || !strings.Contains(err.Error(), "flag") {
		t.Errorf("unknown flag: %v", err)
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_TOKEN_LIFETIME_SECONDS=soon"}, base)
	if err == nil || !strings.Contains(err.Error(), "token_lifetime_seconds") || !strings.Contains(err.Error(), "environment") || !strings.Contains(err.Error(), `"soon"`) {
		t.Errorf("malformed int: %v", err)
	}
	_, err = Load("", []string{`AGENTMESH_SERVER_DEFAULT_ACL=[{"identity":"everyone","permissions":[]}]`}, base)
	if err == nil || !strings.Contains(err.Error(), "default_acl") || !strings.Contains(err.Error(), "entry 0") {
		t.Errorf("empty permissions: %v", err)
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_ISSUERS=[] x"}, base)
	if err == nil {
		t.Error("trailing content in JSON text accepted")
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_ISSUERS=null"}, base)
	if err == nil {
		t.Error("null list accepted")
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_ISSUERS=" + `[{"colour":1}]`}, base)
	if err == nil {
		t.Error("unknown key inside issuers accepted")
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_ISSUERS=" + `[{"Issuer":"https://i","jwks_uri":"https://i/j","audience":"a"}]`}, base)
	if err == nil || !strings.Contains(err.Error(), `[0]: unknown member "Issuer"`) {
		t.Errorf("case-insensitive member inside issuers: %v", err)
	}
	_, err = Load("", nil, Overrides{"sqlite": "x", "default_acl": `[{"identity":"everyone","permissions":["read"],"permissions":["write"]}]`})
	if err == nil || !strings.Contains(err.Error(), `[0]: member "permissions" repeated`) || !strings.Contains(err.Error(), "flag") {
		t.Errorf("repeated member inside default_acl: %v", err)
	}
	_, err = Load("", nil, Overrides{"sqlite": "x", "issuers": `[{"name":"i","issuer":"https://i","jwks_uri":"https://i/j","audience":"a"},{"name":"k","issuer":"https://k","jwks_uri":"https://i/j","audience":"a"}]`})
	if err != nil {
		t.Errorf("two well-formed issuers rejected: %v", err)
	}
	_, err = Load("", []string{"AGENTMESH_SERVER_=x"}, base)
	if err == nil {
		t.Error("prefix without a name accepted")
	}
	c, err := Load("", []string{"HOME=/x", "AGENTMESH_OTHER=1", "AGENTMESH_SERVER_LISTEN=a:1"}, base)
	if err != nil || c.Listen != "a:1" {
		t.Errorf("unrelated variables should be ignored: %v", err)
	}
	// Embedding timeout is a float.
	c, err = Load("", nil, Overrides{"sqlite": "x", "embedding_query_timeout_seconds": "2.5"})
	if err != nil || c.EmbeddingQueryTimeoutSeconds != 2.5 {
		t.Errorf("float setting: %v %v", c.EmbeddingQueryTimeoutSeconds, err)
	}
	for _, name := range []string{"embedding_query_timeout_seconds", "inspection_timeout_seconds"} {
		for _, bad := range []string{"NaN", "nan", "Inf", "+Inf", "-Inf", "infinity"} {
			_, err = Load("", nil, Overrides{"sqlite": "x", name: bad})
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: err = %v, want a refusal naming the setting", name, bad, err)
			}
		}
	}
}

// TestIssuerSubjectsRefused: the subjects member is gone (Decision 10); the
// strict load names it.
func TestIssuerSubjectsRefused(t *testing.T) {
	body := `{"sqlite":"x","issuers":[{"name":"n","issuer":"https://i","jwks_uri":"https://i/j","audience":"a","subjects":{"s":"pat"}}]}`
	_, err := Load(writeFile(t, body), nil, nil)
	if err == nil || !strings.Contains(err.Error(), `unknown field "subjects"`) {
		t.Fatalf("Load = %v, want an unknown field \"subjects\"", err)
	}
}

// TestLoadIgnoresClientServerVariable is a regression pin, not a RED test: it
// passes before the MCP-only client exists, because the server reads only the
// AGENTMESH_SERVER_ prefix plus a setting name. AGENTMESH_SERVER is the
// client's variable (open note: mcp-only-client 9; Review Focus 5) and must
// change nothing when it is in the server's environment.
func TestLoadIgnoresClientServerVariable(t *testing.T) {
	flags := Overrides{"sqlite": "/x.db"}
	want, err := Load("", nil, flags)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Load("", []string{"AGENTMESH_SERVER=http://h:1"}, flags)
	if err != nil {
		t.Fatalf("Load with AGENTMESH_SERVER: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AGENTMESH_SERVER changed the configuration:\n got %+v\nwant %+v", got, want)
	}
	d := Default()
	d.SQLite = "/x.db"
	if !reflect.DeepEqual(got, d) {
		t.Errorf("loaded settings differ from Default() plus sqlite:\n got %+v\nwant %+v", got, d)
	}
}

func TestLoadStatusOfflineHoursEnv(t *testing.T) {
	c, err := Load("", []string{"AGENTMESH_SERVER_STATUS_OFFLINE_HOURS=5"}, Overrides{"sqlite": "/x.db"})
	if err != nil || c.StatusOfflineHours != 5 {
		t.Fatalf("status_offline_hours = %d, %v; want 5", c.StatusOfflineHours, err)
	}
}

func TestBoolSettingExact(t *testing.T) {
	for _, v := range []string{"1", "t", "TRUE", "True", "yes", ""} {
		_, err := Load("", []string{"AGENTMESH_SERVER_SLACK_CANVAS_ENABLED=" + v}, Overrides{"sqlite": "/x.db"})
		if err == nil || !strings.Contains(err.Error(), "setting slack_canvas_enabled from environment: invalid value") || !strings.Contains(err.Error(), "must be true or false") {
			t.Errorf("env %q: err = %v", v, err)
		}
		_, err = Load("", nil, Overrides{"sqlite": "/x.db", "slack_canvas_enabled": v})
		if err == nil || !strings.Contains(err.Error(), "setting slack_canvas_enabled from flag: invalid value") || !strings.Contains(err.Error(), "must be true or false") {
			t.Errorf("flag %q: err = %v", v, err)
		}
	}
	for _, v := range []string{"true", "false"} {
		c, err := Load("", []string{"AGENTMESH_SERVER_SLACK_CANVAS_ENABLED=" + v}, Overrides{"sqlite": "/x.db"})
		if err != nil || strconv.FormatBool(c.SlackCanvasEnabled) != v {
			t.Errorf("env %q: %v, %v", v, c.SlackCanvasEnabled, err)
		}
		c, err = Load("", nil, Overrides{"sqlite": "/x.db", "slack_canvas_enabled": v})
		if err != nil || strconv.FormatBool(c.SlackCanvasEnabled) != v {
			t.Errorf("flag %q: %v, %v", v, c.SlackCanvasEnabled, err)
		}
	}
	path := writeFile(t, `{"sqlite":"/x.db","slack_canvas_enabled":"true"}`)
	if _, err := Load(path, nil, nil); err == nil {
		t.Error("a JSON string accepted for a bool setting")
	}
}

// TestLoadVerifiedEmailFields: claims.email_verified and trust_unverified_email
// load from the file; a wrong type or a misspelled member is refused, and
// trust_unverified_email defaults to false.
func TestLoadVerifiedEmailFields(t *testing.T) {
	const head = `{"sqlite":"x","issuers":[{"name":"n","issuer":"https://i","jwks_uri":"https://i/j","audience":"a"`
	c, err := Load(writeFile(t, head+`,"claims":{"email_verified":"ev"},"trust_unverified_email":true}]}`), nil, nil)
	if err != nil || c.Issuers[0].Claims.EmailVerified != "ev" || !c.Issuers[0].TrustUnverifiedEmail {
		t.Fatalf("fields: %+v, %v", c.Issuers, err)
	}
	c, err = Load(writeFile(t, head+`}]}`), nil, nil)
	if err != nil || c.Issuers[0].TrustUnverifiedEmail || c.Issuers[0].Claims.EmailVerified != "" {
		t.Fatalf("defaults: %+v, %v", c.Issuers, err)
	}
	for name, body := range map[string]string{
		"string trust":   head + `,"trust_unverified_email":"yes"}]}`,
		"misspelled":     head + `,"trust_unverified_emails":true}]}`,
		"number claim":   head + `,"claims":{"email_verified":3}}]}`,
		"claims unknown": head + `,"claims":{"email_verifed":"x"}}]}`,
	} {
		if _, err := Load(writeFile(t, body), nil, nil); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLogFileSettingPrecedence(t *testing.T) {
	path := writeFile(t, `{"sqlite":"/x.db","log_file":"/f.log"}`)
	env := []string{"AGENTMESH_SERVER_LOG_FILE=/e.log"}
	for _, tc := range []struct {
		name    string
		file    string
		environ []string
		o       Overrides
		want    string
	}{
		{"default", "", nil, nil, ""},
		{"file", path, nil, nil, "/f.log"},
		{"env over file", path, env, nil, "/e.log"},
		{"flag over env", path, env, Overrides{"log_file": "/g.log"}, "/g.log"},
		{"-set form", path, env, Overrides{"log_file": "/s.log"}, "/s.log"},
	} {
		o := tc.o
		if tc.file == "" {
			o = Overrides{"sqlite": "/x.db"}
		}
		c, err := Load(tc.file, tc.environ, o)
		if err != nil || c.LogFile != tc.want {
			t.Errorf("%s: LogFile %q, %v; want %q", tc.name, c.LogFile, err, tc.want)
		}
	}
}

func TestSettingsListsLogFile(t *testing.T) {
	if !slices.Contains(Settings(), "log_file") || EnvName("log_file") != "AGENTMESH_SERVER_LOG_FILE" {
		t.Fatalf("Settings() %v, env %s", Settings(), EnvName("log_file"))
	}
	if Default().LogFile != "" {
		t.Fatalf("log_file defaults to %q, want unset", Default().LogFile)
	}
}
