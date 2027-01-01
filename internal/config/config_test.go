package config

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

const sentinel = "SENTINEL-pw-7f3a"

// write writes the password file and a config file holding the required
// keys plus extra lines, and returns the config's path.
func write(t *testing.T, extra string) string {
	t.Helper()
	hermetic(t)
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(sentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return writeRaw(t, dir, "db_engine: postgres\n"+
		"db_connect: \"host=db.example.com port=5432 dbname=x sslmode=verify-full\"\n"+
		"db_user: app\n"+
		"db_password_file: "+pw+"\n"+
		"db_owner: owner1\n"+extra)
}

func writeRaw(t *testing.T, dir, body string) string {
	t.Helper()
	hermetic(t)
	p := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil { //nolint:gosec // a test file in the test's directory
		t.Fatal(err)
	}
	return p
}

// hermetic changes process environment variables, so a test using it must
// never call t.Parallel. It clears the PG* environment (restored afterward) and points HOME at
// an empty directory, so pgx's environment and home defaults cannot change a
// result.
func hermetic(t *testing.T) {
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

// override replaces a key's line in the file.
func withKey(key, value string) string { return key + ": " + value + "\n" }

func TestConfig_Defaults(t *testing.T) {
	c, err := Load(write(t, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"listen", c.Listen, "127.0.0.1:8420"},
		{"tls_cert_file", c.TLSCertFile, ""},
		{"tls_key_file", c.TLSKeyFile, ""},
		{"log_level", c.LogLevel, slog.LevelInfo},
		{"max_request_bytes", c.MaxRequestBytes, int64(1048576)},
		{"rate_requests_per_minute", c.RateRequestsPerMinute, 600},
		{"rate_write_bytes_per_minute", c.RateWriteBytesPerMinute, 8388608},
		{"rate_auth_per_minute", c.RateAuthPerMinute, 30},
		{"trusted_proxies", len(c.TrustedProxies), 0},
		{"db_engine", c.DBEngine, dialect.Postgres},
		{"db_user", c.DBUser, "app"},
		{"db_owner", c.DBOwner, "owner1"},
		{"db_runtime_role", c.DBRuntimeRole, ""},
		{"db_wallet_dir", c.DBWalletDir, ""},
		{"db_max_open_conns", c.DBMaxOpenConns, 10},
		{"db_max_idle_conns", c.DBMaxIdleConns, 10},
		{"db_conn_max_lifetime_seconds", c.DBConnMaxLifetime, 1800 * time.Second},
		{"db_conn_max_idle_seconds", c.DBConnMaxIdle, 300 * time.Second},
		{"wake_poll_interval_milliseconds", c.WakePollInterval, 250 * time.Millisecond},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %v, want %v", ch.name, ch.got, ch.want)
		}
	}
	if c.AuthLookups() != 5 {
		t.Errorf("AuthLookups = %d, want 5", c.AuthLookups())
	}
}

func TestConfig_IdleConnsFollowOpenConns(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		env        []string
		want       int
	}{
		{"open from the file", withKey("db_max_open_conns", "4"), nil, 4},
		{"open from the environment", withKey("db_max_open_conns", "4"), []string{EnvPrefix + "DB_MAX_OPEN_CONNS=25"}, 25},
		{"idle set", withKey("db_max_open_conns", "4") + withKey("db_max_idle_conns", "3"), nil, 3},
	} {
		c, err := Load(write(t, tc.body), tc.env)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.DBMaxIdleConns != tc.want {
			t.Errorf("%s: DBMaxIdleConns = %d, want %d", tc.name, c.DBMaxIdleConns, tc.want)
		}
	}
}

func TestConfig_AuthLookupsHalfRoundedDown(t *testing.T) {
	for open, want := range map[string]int{"2": 1, "3": 1, "11": 5} {
		c, err := Load(write(t, withKey("db_max_open_conns", open)+withKey("db_max_idle_conns", "1")), nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.AuthLookups() != want {
			t.Errorf("db_max_open_conns %s: AuthLookups = %d, want %d", open, c.AuthLookups(), want)
		}
	}
}

func TestConfig_UnknownKey(t *testing.T) {
	_, err := Load(write(t, withKey("listen_port", "1")), nil)
	if err == nil || !strings.Contains(err.Error(), "listen_port") {
		t.Fatalf("err = %v, want one naming listen_port", err)
	}
}

func TestConfig_UnknownEnv(t *testing.T) {
	_, err := Load(write(t, ""), []string{"PATH=/bin", "AGENTMESH_SERVER_LISTEN_PORT=1"})
	if err == nil || !strings.Contains(err.Error(), "AGENTMESH_SERVER_LISTEN_PORT") {
		t.Fatalf("err = %v, want one naming AGENTMESH_SERVER_LISTEN_PORT", err)
	}
	_, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_log_level=debug"})
	if err == nil || !strings.Contains(err.Error(), "AGENTMESH_SERVER_log_level") {
		t.Fatalf("wrong case: err = %v, want one naming AGENTMESH_SERVER_log_level", err)
	}
}

func TestConfig_EnvOverrides(t *testing.T) {
	c, err := Load(write(t, withKey("log_level", "warn")), []string{
		"AGENTMESH_SERVER_LOG_LEVEL=debug",
		"AGENTMESH_SERVER_DB_MAX_OPEN_CONNS=20",
		"AGENTMESH_SERVER_LISTEN=[::1]:9000",
		"AGENTMESH_SERVER_TRUSTED_PROXIES= 10.0.0.0/8 , fd00::/8",
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.LogLevel != slog.LevelDebug || c.DBMaxOpenConns != 20 || c.Listen != "[::1]:9000" {
		t.Errorf("got level %v, open %d, listen %q", c.LogLevel, c.DBMaxOpenConns, c.Listen)
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	if len(c.TrustedProxies) != 2 || c.TrustedProxies[0] != want[0] || c.TrustedProxies[1] != want[1] {
		t.Errorf("TrustedProxies = %v, want %v", c.TrustedProxies, want)
	}
}

func TestConfig_TrustedProxiesEnv(t *testing.T) {
	base := write(t, withKey("trusted_proxies", "[\"10.0.0.0/8\"]"))
	c, err := Load(base, []string{"AGENTMESH_SERVER_TRUSTED_PROXIES="})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TrustedProxies) != 0 {
		t.Errorf("empty value: TrustedProxies = %v, want empty", c.TrustedProxies)
	}
	for _, v := range []string{"10.0.0.0/8,,fd00::/8", "10.0.0.0/8,", "10.0.0.1", "nope/8"} {
		_, err := Load(base, []string{"AGENTMESH_SERVER_TRUSTED_PROXIES=" + v})
		if err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
			t.Errorf("%q: err = %v, want one naming trusted_proxies", v, err)
		}
	}
	c, err = Load(base, nil)
	if err != nil || len(c.TrustedProxies) != 1 {
		t.Errorf("file list: %v, %v", c.TrustedProxies, err)
	}
}

func TestConfig_Bounds(t *testing.T) {
	rows := []struct{ key, line string }{
		{"listen", withKey("listen", "localhost:8420")},
		{"listen", withKey("listen", "\":8420\"")},
		{"listen", withKey("listen", "127.0.0.1")},
		{"listen", withKey("listen", "127.0.0.1:70000")},
		{"listen", withKey("listen", "unix:relative.sock")},
		{"tls_cert_file", withKey("tls_cert_file", "/c.pem")},
		{"tls_key_file", withKey("tls_key_file", "/k.pem")},
		{"log_level", withKey("log_level", "trace")},
		{"max_request_bytes", withKey("max_request_bytes", "1023")},
		{"max_request_bytes", withKey("max_request_bytes", "16777217")},
		{"rate_requests_per_minute", withKey("rate_requests_per_minute", "0")},
		{"rate_write_bytes_per_minute", withKey("rate_write_bytes_per_minute", "1048575")},
		{"rate_auth_per_minute", withKey("rate_auth_per_minute", "0")},
		{"trusted_proxies", withKey("trusted_proxies", "[\"10.0.0.1\"]")},
		{"db_engine", "db_engine: mysql\n"},
		{"db_password", withKey("db_password", sentinel)},
		{"db_connect", withKey("db_connect", "\"postgres://app:"+sentinel+"@127.0.0.1/x\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 password="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?password="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host='unterminated\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 password\\t="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 password\\v="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 password\\f="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 password\\r="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 sslpassword="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1 PassWord="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?sslpassword="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?PassWord="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?%70assword="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?%50ASSWORD="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?password;x="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?a=%zz&password="+sentinel+"\"")},
		{"db_connect", withKey("db_connect", "\"postgres://app@127.0.0.1/x\"")},
		// '@' anywhere: pgx ends userinfo at an '@' before the first '/', even
		// inside what url.Parse reads as a query.
		{"db_connect", withKey("db_connect", "\"postgres://h?x=u:p@h2\"")},
		{"db_connect", withKey("db_connect", "\"postgres://h:5432?sslmode=require@x\"")},
		{"db_connect", withKey("db_connect", "\"postgresql://h/db%40x\"")},
		{"db_connect", withKey("db_connect", "\"postgres://h/db?x=%40y\"")},
		// A control character: go-ora removes CR and LF before it reads addresses.
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1\\tport=5432\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1\\nport=5432\"")},
		{"db_connect", withKey("db_connect", "\"host=127.0.0.1\\x7fport=5432\"")},
		{"db_connect", withKey("db_connect", "\"postgres://127.0.0.1/x?a=b\\r\\nc=d\"")},
		{"registration_token_grace_minutes", withKey("registration_token_grace_minutes", "-1")},
		{"registration_token_grace_minutes", withKey("registration_token_grace_minutes", "16")},
		{"registration_token_grace_minutes", withKey("registration_token_grace_minutes", "soon")},
		{"db_wallet_dir", withKey("db_wallet_dir", "/w")},
		{"db_owner", withKey("db_owner", "Owner")},
		{"db_runtime_role", withKey("db_runtime_role", "1role")},
		{"db_max_open_conns", withKey("db_max_open_conns", "1")},
		{"db_max_open_conns", withKey("db_max_open_conns", "101")},
		{"db_max_idle_conns", withKey("db_max_idle_conns", "0")},
		{"db_max_idle_conns", withKey("db_max_idle_conns", "11")},
		{"db_max_idle_conns", withKey("db_max_idle_conns", `""`)},
		{"db_conn_max_lifetime_seconds", withKey("db_conn_max_lifetime_seconds", "0")},
		{"db_conn_max_idle_seconds", withKey("db_conn_max_idle_seconds", "0")},
		{"wake_poll_interval_milliseconds", withKey("wake_poll_interval_milliseconds", "0")},
		{"wake_poll_interval_milliseconds", withKey("wake_poll_interval_milliseconds", "501")},
		{"db_max_open_conns", withKey("db_max_open_conns", "ten")},
	}
	for i, r := range rows {
		// The name never holds the line: some lines hold the sentinel.
		t.Run(r.key+"/"+strconv.Itoa(i), func(t *testing.T) {
			// A later duplicate key is a YAML error: drop the default line first.
			path := write(t, "")
			body, _ := os.ReadFile(path) //nolint:gosec // the test's own file
			lines := strings.Split(string(body), "\n")
			var kept []string
			for _, l := range lines {
				if !strings.HasPrefix(l, r.key+":") {
					kept = append(kept, l)
				}
			}
			p := writeRaw(t, filepath.Dir(path), strings.Join(kept, "\n")+r.line)
			_, err := Load(p, nil)
			if err == nil || !strings.Contains(err.Error(), r.key) {
				t.Fatalf("err = %v, want one naming %s", err, r.key)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("err holds the sentinel: %v", err)
			}
		})
	}
	t.Run("required", func(t *testing.T) {
		for _, key := range []string{"db_engine", "db_connect", "db_user", "db_password_file", "db_owner"} {
			path := write(t, "")
			body, _ := os.ReadFile(path) //nolint:gosec // the test's own file
			var kept []string
			for _, l := range strings.Split(string(body), "\n") {
				if !strings.HasPrefix(l, key+":") {
					kept = append(kept, l)
				}
			}
			_, err := Load(writeRaw(t, filepath.Dir(path), strings.Join(kept, "\n")), nil)
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("without %s: err = %v", key, err)
			}
		}
	})
	t.Run("env_holds_sentinel", func(t *testing.T) {
		_, err := Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_CONNECT=postgres://u:" + sentinel + "@h/x"})
		if err == nil || !strings.Contains(err.Error(), "db_connect") || strings.Contains(err.Error(), sentinel) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestConfig_PasswordFile(t *testing.T) {
	c, err := Load(write(t, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.DBPassword.Reveal() != sentinel {
		t.Fatalf("password not trimmed of its newline")
	}
	if s := c.Store(); s.Password.Reveal() != sentinel || s.MaxOpenConns != 10 || s.Owner != "owner1" {
		t.Fatalf("Store() = %+v", s)
	}
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, pw := range []string{empty, filepath.Join(dir, "missing")} {
		_, err := Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_PASSWORD_FILE=" + pw})
		if err == nil || !strings.Contains(err.Error(), "db_password_file") || strings.Contains(err.Error(), sentinel) {
			t.Errorf("%s: err = %v", pw, err)
		}
	}
	// Two lines: the second would be in the password; refuse it without echoing.
	two := filepath.Join(dir, "two")
	if err := os.WriteFile(two, []byte(sentinel+"\nmore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_PASSWORD_FILE=" + two})
	if err == nil || !strings.Contains(err.Error(), "db_password_file") || strings.Contains(err.Error(), sentinel) {
		t.Errorf("two lines: err = %v", err)
	}
	open := filepath.Join(dir, "open")
	if err := os.WriteFile(open, []byte(sentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o640); err != nil { //nolint:gosec // the mode under test
		t.Fatal(err)
	}
	_, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_PASSWORD_FILE=" + open})
	if !errors.Is(err, secret.ErrTooOpen) || strings.Contains(err.Error(), sentinel) {
		t.Errorf("mode 0640: err = %v, want ErrTooOpen", err)
	}
}

func TestConfig_BadFile(t *testing.T) {
	dir := t.TempDir()
	for _, body := range []string{"- a\n- b\n", "listen: [\n", "trusted_proxies: {a: 1}\n"} {
		_, err := Load(writeRaw(t, dir, body), nil)
		if err == nil {
			t.Errorf("%q: accepted", body)
		}
	}
	if _, err := Load(filepath.Join(dir, "nope.yaml"), nil); err == nil {
		t.Error("missing file accepted")
	}
}

// oracleConfig writes an Oracle configuration with connect and, unless it
// is "-", wallet as db_wallet_dir.
func oracleConfig(t *testing.T, connect, wallet string) string {
	t.Helper()
	path := write(t, "")
	body, _ := os.ReadFile(path) //nolint:gosec // the test's own file
	s := strings.Replace(string(body), "db_engine: postgres", "db_engine: oracle", 1)
	s = strings.Replace(s, "\"host=db.example.com port=5432 dbname=x sslmode=verify-full\"", "\""+connect+"\"", 1)
	if wallet != "-" {
		s += "db_wallet_dir: " + wallet + "\n"
	}
	return writeRaw(t, filepath.Dir(path), s)
}

func TestConfig_OracleConnect(t *testing.T) {
	wallet := t.TempDir()
	tcps := "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCPS)(HOST=h)(PORT=1522))(CONNECT_DATA=(SERVICE_NAME=s)))"
	if _, err := Load(oracleConfig(t, tcps, wallet), nil); err != nil {
		t.Fatalf("a TCPS descriptor with a wallet directory: %v", err)
	}
	lower := strings.ReplaceAll(tcps, "PROTOCOL=TCPS", "protocol = tcps")
	if _, err := Load(oracleConfig(t, lower, wallet), nil); err != nil {
		t.Fatalf("a lower-case TCPS descriptor: %v", err)
	}
	list := "(DESCRIPTION=(ADDRESS_LIST=( address =(PROTOCOL=TCPS)(HOST=a)(PORT=1))(ADDRESS=(HOST=b)(PORT=2)(PROTOCOL=tcps)))(CONNECT_DATA=(SERVICE_NAME=s)))"
	if _, err := Load(oracleConfig(t, list, wallet), nil); err != nil {
		t.Fatalf("an address list, every address TCPS: %v", err)
	}
	open := t.TempDir()
	sso := filepath.Join(open, "cwallet.sso")
	if err := os.WriteFile(sso, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(oracleConfig(t, tcps, open), nil); err != nil {
		t.Fatalf("a private cwallet.sso: %v", err)
	}
	if err := os.Chmod(sso, 0o640); err != nil { //nolint:gosec // the mode under test
		t.Fatal(err)
	}
	file := filepath.Join(wallet, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rows := []struct{ key, connect, wallet string }{
		{"db_connect", "mydb_high", wallet},
		{"db_connect", "(DESCRIPTION=(PASSWORD=" + sentinel + ")(ADDRESS=(PROTOCOL=TCPS)(HOST=h)(PORT=1522)))", wallet},
		{"db_connect", "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=h)(PORT=1521)))", wallet},
		{"db_connect", "(DESCRIPTION=(ADDRESS=(HOST=h)(PORT=1521)))", wallet},
		{"db_connect", "(DESCRIPTION=(ADDRESS_LIST=(ADDRESS=(PROTOCOL=TCPS)(HOST=a)(PORT=1))(ADDRESS=(PROTOCOL=tcp)(HOST=b)(PORT=2))))", wallet},
		// Each ADDRESS must hold its own PROTOCOL=TCPS; one elsewhere does not count.
		{"db_connect", "(DESCRIPTION=(ADDRESS_LIST=(ADDRESS=(PROTOCOL=TCPS)(HOST=a)(PORT=1))(ADDRESS=(HOST=b)(PORT=2))))", wallet},
		{"db_connect", "(DESCRIPTION=(ADDRESS=(HOST=b)(PORT=2))(CONNECT_DATA=(SERVICE_NAME=s)(PROTOCOL=TCPS)))", wallet},
		{"db_connect", "(DESCRIPTION=(PROTOCOL=TCPS)(ADDRESS=(HOST=b)(PORT=2))(CONNECT_DATA=(SERVICE_NAME=s)))", wallet},
		{"db_connect", "(DESCRIPTION=(PROTOCOL=TCPS)(CONNECT_DATA=(SERVICE_NAME=s)))", wallet},
		{"db_connect", "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCPS)(HOST=a)(PORT=1)", wallet},
		// A multiline descriptor: go-ora removes CR and LF before it reads the
		// addresses, so the second ADDRESS holds PROTOCOL=TCP split by a newline.
		{"db_connect", "(DESCRIPTION=(ADDRESS_LIST=(ADDRESS=(PROTOCOL=TCPS)(HOST=a)(PORT=1))\\n(ADDRESS=(PROTOCOL=TCPS)(HOST=b)(PORT=2)(PROTO\\nCOL=TCP))))", wallet},
		{"db_connect", "(DESCRIPTION=\\r\\n(ADDRESS=(PROTOCOL=TCPS)(HOST=a)(PORT=1)))", wallet},
		// The keyword match is ASCII only: U+017F folds to 's' in Unicode.
		{"db_connect", "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP\u017f)(HOST=a)(PORT=1)))", wallet},
		{"db_wallet_dir", tcps, filepath.Join(wallet, "missing")},
		{"db_wallet_dir", tcps, file},
		{"cwallet.sso", tcps, open},
	}
	for i, r := range rows {
		t.Run(r.key+"/"+strconv.Itoa(i), func(t *testing.T) {
			_, err := Load(oracleConfig(t, r.connect, r.wallet), nil)
			if err == nil || !strings.Contains(err.Error(), r.key) || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("err = %v, want one naming %s without the sentinel", err, r.key)
			}
		})
	}
}

func TestConfig_YAMLShape(t *testing.T) {
	rows := []struct{ extra, want string }{
		{"---\nlisten: 127.0.0.1:2\n", "one YAML document"},
		{"~: 1\n", "empty or null key"},
		{"\"\": 1\n", "empty or null key"},
	}
	for i, r := range rows {
		_, err := Load(write(t, r.extra), nil)
		if err == nil || !strings.Contains(err.Error(), r.want) {
			t.Errorf("row %d: err = %v, want one saying %q", i, err, r.want)
		}
	}
}

func TestConfig_TooLarge(t *testing.T) {
	for _, v := range []string{"99999999999", "99999999999999999999"} {
		_, err := Load(write(t, withKey("rate_auth_per_minute", v)), nil)
		if err == nil || !strings.Contains(err.Error(), "rate_auth_per_minute must be from 1 to 2147483647") {
			t.Errorf("%s: err = %v, want the key with its range", v, err)
		}
	}
	_, err := Load(write(t, withKey("rate_auth_per_minute", "0")), nil)
	if err == nil || !strings.Contains(err.Error(), "rate_auth_per_minute must be at least 1") {
		t.Errorf("0: err = %v", err)
	}
}

func TestConfig_DuplicateKey(t *testing.T) {
	// Both values are valid: the refusal is for the repeat alone.
	_, err := Load(write(t, "log_level: info\nlog_level: warn\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "log_level is given twice") {
		t.Fatalf("err = %v, want log_level is given twice", err)
	}
}

// marker stands for text that must never be printed.
const marker = "MARKER-cfg-91q"

func TestConfig_NonPlainNamesHidden(t *testing.T) {
	_, err := Load(write(t, "Bad-"+marker+": 1\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "an unknown key") || strings.Contains(err.Error(), marker) {
		t.Errorf("key: err = %v, want an unknown key without its text", err)
	}
	_, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_Bad-" + marker + "=1"})
	if err == nil || !strings.Contains(err.Error(), "unknown AGENTMESH_SERVER_ environment variable") || strings.Contains(err.Error(), marker) {
		t.Errorf("env: err = %v, want an unknown variable without its text", err)
	}
}

// TestConfig_FileErrorsHidePath: errors about the configuration file name
// the --config option and the failure, never the path or the file's text.
func TestConfig_FileErrorsHidePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), marker)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable.yaml")
	if err := os.WriteFile(unreadable, []byte("listen: 127.0.0.1:1\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	rows := []struct{ path, body, want string }{
		{filepath.Join(dir, "missing.yaml"), "", "--config: the file is not found"},
		{dir, "", "--config: not a regular file"},
		{unreadable, "", "--config: the file is unreadable"},
		{"", "log_level: [" + marker + "\n", "--config: YAML error at line"},
		{"", "listen: 1\n---\nlisten: " + marker + "\n", "--config: must hold one YAML document"},
		{"", "- " + marker + "\n", "--config: not a YAML mapping"},
	}
	for i, r := range rows {
		if r.path == unreadable && os.Geteuid() == 0 {
			t.Logf("row %d skipped: root reads a mode 0o000 file", i)
			continue
		}
		p := r.path
		if p == "" {
			p = writeRaw(t, dir, r.body)
		}
		_, err := Load(p, nil)
		if err == nil || !strings.Contains(err.Error(), r.want) || strings.Contains(err.Error(), marker) {
			t.Errorf("row %d: err = %v, want %q without the path or the text", i, err, r.want)
		}
	}
}

// connectLine is a db_connect line in the file, double-quoted.
func connectLine(v string) string { return withKey("db_connect", strconv.Quote(v)) }

// withoutKey writes the base configuration minus key, plus extra.
func withoutKey(t *testing.T, key, extra string) string {
	t.Helper()
	path := write(t, "")
	body, _ := os.ReadFile(path) //nolint:gosec // the test's own file
	var kept []string
	for _, l := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(l, key+":") {
			kept = append(kept, l)
		}
	}
	return writeRaw(t, filepath.Dir(path), strings.Join(kept, "\n")+extra)
}

func TestLoad_AllowPlaintextValues(t *testing.T) {
	c, err := Load(write(t, ""), nil)
	if err != nil || c.DBAllowPlaintext {
		t.Fatalf("default: err %v, allow %v; want off", err, c.DBAllowPlaintext)
	}
	for v, want := range map[string]bool{"true": true, "false": false} {
		c, err := Load(write(t, withKey("db_allow_plaintext", v)), nil)
		if err != nil || c.DBAllowPlaintext != want {
			t.Errorf("%s: err %v, allow %v", v, err, c.DBAllowPlaintext)
		}
	}
	for _, v := range []string{"yes", "True", "1", `""`} {
		_, err := Load(write(t, withKey("db_allow_plaintext", v)), nil)
		if err == nil || !strings.Contains(err.Error(), "db_allow_plaintext") {
			t.Errorf("%s: err = %v, want one naming db_allow_plaintext", v, err)
		}
	}
	// Ruling 6: the environment may turn it on, and its value is held to the same rule.
	c, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=true"})
	if err != nil || !c.DBAllowPlaintext {
		t.Errorf("env true: err %v, allow %v", err, c.DBAllowPlaintext)
	}
	_, err = Load(write(t, ""), []string{"AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=yes"})
	if err == nil || !strings.Contains(err.Error(), "db_allow_plaintext") {
		t.Errorf("env yes: err = %v", err)
	}
}

func TestLoad_AllowPlaintextOracle(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "db_engine: oracle\ndb_connect: \"(DESCRIPTION=(ADDRESS=(PROTOCOL=TCPS)(HOST=h)(PORT=1522)))\"\n" +
		"db_user: app\ndb_password_file: " + pw + "\ndb_owner: owner1\ndb_allow_plaintext: true\n"
	_, err := Load(writeRaw(t, dir, body), nil)
	if err == nil || err.Error() != "config: db_allow_plaintext is for db_engine postgres only" {
		t.Fatalf("err = %v", err)
	}
	// The environment variable is held to the same rule (ruling 6).
	_, err = Load(writeRaw(t, dir, strings.Replace(body, "db_allow_plaintext: true\n", "", 1)),
		[]string{"AGENTMESH_SERVER_DB_ALLOW_PLAINTEXT=true"})
	if err == nil || err.Error() != "config: db_allow_plaintext is for db_engine postgres only" {
		t.Errorf("env true on oracle: err = %v", err)
	}
	_, err = Load(writeRaw(t, dir, strings.Replace(body, "true", "false", 1)), nil)
	if err != nil {
		t.Errorf("false on oracle: %v", err)
	}
}

func TestLoad_PostgresTLS(t *testing.T) {
	const plain = "host=db.example.com port=5432 dbname=x sslmode=disable"
	if _, err := Load(withoutKey(t, "db_connect", connectLine(plain)), nil); err == nil || !strings.Contains(err.Error(), "db_connect") {
		t.Errorf("sslmode=disable, setting off: err = %v, want a refusal", err)
	}
	if _, err := Load(withoutKey(t, "db_connect", connectLine(plain)+withKey("db_allow_plaintext", "true")), nil); err != nil {
		t.Errorf("sslmode=disable, setting on: %v", err)
	}
	// No sslmode at all, and the URL form, are held to the same rule.
	for _, c := range []string{"host=db.example.com dbname=x", "postgres://db.example.com/x"} {
		if _, err := Load(withoutKey(t, "db_connect", connectLine(c)), nil); err == nil {
			t.Errorf("%s: loaded without sslmode=verify-full", c)
		}
		if _, err := Load(withoutKey(t, "db_connect", connectLine(c)+withKey("db_allow_plaintext", "true")), nil); err != nil {
			t.Errorf("%s with the setting on: %v", c, err)
		}
	}
	// The setting relaxes only the TLS rule: passfile is refused either way.
	for _, on := range []string{"false", "true"} {
		line := connectLine("host=db.example.com sslmode=verify-full passfile=/x/pgpass") + withKey("db_allow_plaintext", on)
		_, err := Load(withoutKey(t, "db_connect", line), nil)
		if err == nil || !strings.Contains(err.Error(), "passfile") || strings.Contains(err.Error(), "/x/pgpass") {
			t.Errorf("passfile, setting %s: err = %v, want one naming passfile", on, err)
		}
	}
	// A key outside the allow-list is refused with the setting on.
	line := connectLine("host=db.example.com sslmode=disable options=-csearch_path=x") + withKey("db_allow_plaintext", "true")
	if _, err := Load(withoutKey(t, "db_connect", line), nil); err == nil {
		t.Error("a key outside the allow-list loaded with the setting on")
	}
}

// A multi-host URL that verifies TLS on every host loads: the configuration
// check leaves hosts and keys to pg.CheckConnect, which accepts it, and holds
// no URL parse of its own that would refuse it. The credential refusals stay.
func TestLoad_PostgresMultiHostURL(t *testing.T) {
	const multi = "postgres://a.example.com:5432,b.example.com/x?sslmode=verify-full"
	if _, err := Load(withoutKey(t, "db_connect", connectLine(multi)), nil); err != nil {
		t.Errorf("multi-host URL: %v", err)
	}
	for _, c := range []string{
		"postgres://u@a.example.com:5432,b.example.com/x?sslmode=verify-full",
		"postgres://a.example.com:5432,b.example.com/x?sslmode=verify-full&Password=x",
		"postgres://a.example.com:5432,b.example.com/x?sslmode=disable",
	} {
		if _, err := Load(withoutKey(t, "db_connect", connectLine(c)), nil); err == nil {
			t.Errorf("%s: loaded", c)
		}
	}
}

// part2Keys classifies each key part 2 adds (api-03): a duration carries its
// unit in its name; the rest are enums, a count, a file or a URL.
var part2Keys = map[string]string{
	"agent_token_lifetime_minutes":     "minutes",
	"registration_token_grace_minutes": "minutes",
	"task_owner_grace_minutes":         "minutes",
	"maintenance_interval_seconds":     "seconds",
	"memory_noise_serves":              "count",
	"memory_noise_grace_days":          "days",
	"memory_incorrect_grace_days":      "days",
	"memory_incorrect_serves":          "count",
	"session_lease_seconds":            "seconds",
	"session_retention_hours":          "hours",
	"watch_max_seconds":                "seconds",
	"catchup_max_age_hours":            "hours",
	"idempotency_retention_hours":      "hours",
	"inboxes":                          "enum",
	"channel_creation":                 "enum",
	"registration":                     "enum",
	"catchup_max_messages":             "count",
	"max_subscriptions_per_identity":   "count",
	"max_sessions_per_identity":        "count",
	"bootstrap_file":                   "file",
	"public_base_url":                  "url",
}

func TestConfig_Part2Settings(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		c, err := Load(write(t, ""), nil)
		if err != nil {
			t.Fatal(err)
		}
		checks := []struct {
			name      string
			got, want any
		}{
			{"agent_token_lifetime_minutes", c.AgentTokenLifetime, 60 * time.Minute},
			{"registration_token_grace_minutes", c.RegistrationTokenGrace, 10 * time.Minute},
			{"task_owner_grace_minutes", c.TaskOwnerGrace, 15 * time.Minute},
			{"maintenance_interval_seconds", c.MaintenanceInterval, 60 * time.Second},
			{"memory_noise_serves", c.MemoryNoiseServes, 20},
			{"memory_noise_grace_days", c.MemoryNoiseGraceDays, 30},
			{"memory_incorrect_grace_days", c.MemoryIncorrectGraceDays, 14},
			{"memory_incorrect_serves", c.MemoryIncorrectServes, 5},
			{"session_lease_seconds", c.SessionLease, 60 * time.Second},
			{"session_retention_hours", c.SessionRetention, 24 * time.Hour},
			{"watch_max_seconds", c.WatchMax, 50 * time.Second},
			{"catchup_max_age_hours", c.CatchupMaxAge, 24 * time.Hour},
			{"idempotency_retention_hours", c.IdempotencyRetention, 24 * time.Hour},
			{"catchup_max_messages", c.CatchupMaxMessages, 100},
			{"max_subscriptions_per_identity", c.MaxSubscriptionsPerIdentity, 10},
			{"max_sessions_per_identity", c.MaxSessionsPerIdentity, 10},
			{"inboxes", c.InboxesEnabled, true},
			{"channel_creation", c.ChannelCreationOpen, true},
			{"registration", c.Registration, "open"},
			{"bootstrap_file", c.BootstrapFile, ""},
			{"public_base_url", c.PublicBaseURL, ""},
		}
		for _, k := range checks {
			if k.got != k.want {
				t.Errorf("%s = %v, want %v", k.name, k.got, k.want)
			}
		}
	})
	t.Run("bounds", func(t *testing.T) {
		edges := []struct {
			key    string
			lo, hi int
		}{
			{"agent_token_lifetime_minutes", 1, 1440},
			{"registration_token_grace_minutes", 0, 15},
			{"task_owner_grace_minutes", 1, 1440},
			{"maintenance_interval_seconds", 1, 3600},
			{"memory_noise_serves", 0, 1000000},
			{"memory_noise_grace_days", 0, 3650},
			{"memory_incorrect_grace_days", 0, 3650},
			{"memory_incorrect_serves", 0, 1000000},
			{"session_lease_seconds", 5, 3600},
			{"session_retention_hours", 1, 720},
			{"watch_max_seconds", 1, 3600},
			{"catchup_max_age_hours", 1, 8760},
			{"catchup_max_messages", 1, 10000},
			{"max_subscriptions_per_identity", 1, 100},
			{"max_sessions_per_identity", 1, 100},
			{"idempotency_retention_hours", 1, 720},
		}
		for _, e := range edges {
			for _, ok := range []int{e.lo, e.hi} {
				if _, err := Load(write(t, withKey(e.key, strconv.Itoa(ok))), nil); err != nil {
					t.Errorf("%s: %d refused: %v", e.key, ok, err)
				}
			}
			for _, bad := range []int{e.lo - 1, e.hi + 1} {
				_, err := Load(write(t, withKey(e.key, strconv.Itoa(bad))), nil)
				if err == nil || !strings.Contains(err.Error(), e.key) {
					t.Errorf("%s: %d: err = %v, want one naming the key", e.key, bad, err)
				}
			}
			if _, err := Load(write(t, withKey(e.key, "soon")), nil); err == nil || !strings.Contains(err.Error(), e.key) {
				t.Errorf("%s: a non-integer: err = %v", e.key, err)
			}
		}
	})
	t.Run("enums", func(t *testing.T) {
		for _, c := range []struct{ key, ok, bad string }{
			{"inboxes", "disabled", "off"},
			{"channel_creation", "admins", "closed"},
			{"registration", "enrollment", "closed"},
		} {
			if _, err := Load(write(t, withKey(c.key, c.ok)), nil); err != nil {
				t.Errorf("%s: %s refused: %v", c.key, c.ok, err)
			}
			if _, err := Load(write(t, withKey(c.key, c.bad)), nil); err == nil || !strings.Contains(err.Error(), c.key) {
				t.Errorf("%s: %s: err = %v, want one naming the key", c.key, c.bad, err)
			}
		}
		c, err := Load(write(t, withKey("inboxes", "disabled")+withKey("channel_creation", "admins")), nil)
		if err != nil || c.InboxesEnabled || c.ChannelCreationOpen {
			t.Errorf("inboxes disabled, channel_creation admins: %+v, %v", c, err)
		}
	})
	t.Run("registration resolves from the listen address", func(t *testing.T) {
		for listen, want := range map[string]string{
			"127.0.0.1:8420":     "open",
			"[::1]:8420":         "open",
			"unix:/tmp/am.sock":  "open",
			"0.0.0.0:8420":       "enrollment",
			"10.1.2.3:8420":      "enrollment",
			"[2001:db8::1]:8420": "enrollment",
		} {
			c, err := Load(write(t, withKey("listen", strconv.Quote(listen))), nil)
			if err != nil || c.Registration != want {
				t.Errorf("listen %s: registration %q, %v; want %s", listen, c.Registration, err, want)
			}
		}
		c, err := Load(write(t, withKey("listen", "0.0.0.0:8420")+withKey("registration", "open")), nil)
		if err != nil || c.Registration != "open" {
			t.Errorf("a configured mode overrides the default: %q, %v", c.Registration, err)
		}
	})
	t.Run("registration default with a proxy or a public name", func(t *testing.T) {
		// Unset registration on loopback resolves to enrollment once either is set.
		for name, extra := range map[string]string{
			"trusted_proxies": withKey("trusted_proxies", "[10.0.0.0/8]"),
			"public_base_url": withKey("public_base_url", "https://am.example.com"),
		} {
			c, err := Load(write(t, withKey("listen", "127.0.0.1:8420")+extra), nil)
			if err != nil || c.Registration != "enrollment" {
				t.Errorf("%s on loopback: %q, %v; want enrollment", name, c.Registration, err)
			}
			c, err = Load(write(t, withKey("listen", "127.0.0.1:8420")+withKey("registration", "open")+extra), nil)
			if err != nil || c.Registration != "open" {
				t.Errorf("%s with registration open: %q, %v; want open", name, c.Registration, err)
			}
		}
	})
	t.Run("a loopback public_base_url does not force enrollment", func(t *testing.T) {
		for _, u := range []string{"http://localhost:8420", "https://LOCALHOST", "http://127.0.0.1:8420", "http://[::1]:8420/"} {
			c, err := Load(write(t, withKey("listen", "127.0.0.1:8420")+withKey("public_base_url", strconv.Quote(u))), nil)
			if err != nil || c.Registration != "open" {
				t.Errorf("%s: registration %q, %v; want open", u, c.Registration, err)
			}
		}
		// A loopback origin does not soften a non-loopback listener, and a proxy list still forces enrollment.
		c, err := Load(write(t, withKey("listen", "0.0.0.0:8420")+withKey("public_base_url", "http://localhost:8420")), nil)
		if err != nil || c.Registration != "enrollment" {
			t.Errorf("0.0.0.0 with a loopback origin: %q, %v", c.Registration, err)
		}
		c, err = Load(write(t, withKey("listen", "127.0.0.1:8420")+withKey("public_base_url", "http://localhost:8420")+withKey("trusted_proxies", "[10.0.0.0/8]")), nil)
		if err != nil || c.Registration != "enrollment" {
			t.Errorf("a loopback origin with trusted_proxies: %q, %v", c.Registration, err)
		}
	})
	t.Run("environment overrides", func(t *testing.T) {
		c, err := Load(write(t, ""), []string{"AGENTMESH_SERVER_SESSION_LEASE_SECONDS=90", "AGENTMESH_SERVER_REGISTRATION=enrollment"})
		if err != nil || c.SessionLease != 90*time.Second || c.Registration != "enrollment" {
			t.Errorf("%v, %+v", err, c)
		}
	})
	t.Run("public_base_url", func(t *testing.T) {
		c, err := Load(write(t, withKey("public_base_url", "https://am.example.com")), nil)
		if err != nil || c.PublicBaseURL != "https://am.example.com" {
			t.Errorf("%q, %v", c.PublicBaseURL, err)
		}
		// A path is refused (the issuer is an origin); a trailing slash is dropped.
		c, err = Load(write(t, withKey("public_base_url", "https://am.example.com/")), nil)
		if err != nil || c.PublicBaseURL != "https://am.example.com" {
			t.Errorf("stored form %q, %v", c.PublicBaseURL, err)
		}
		for _, bad := range []string{"am.example.com", "ftp://am.example.com", "https://user:pw@am.example.com", "https://am.example.com/?q=1", "https://", "https://am.example.com/#", "https://am.example.com/#frag", "https://am.example.com/a#b", "http://:8420", "https://:443/"} {
			_, err := Load(write(t, withKey("public_base_url", strconv.Quote(bad))), nil)
			if err == nil || !strings.Contains(err.Error(), "public_base_url") || strings.Contains(err.Error(), "pw@") {
				t.Errorf("%q: err = %v, want one naming the key and echoing no credential", bad, err)
			}
		}
	})
	t.Run("api-03 units", func(t *testing.T) {
		for k, class := range part2Keys {
			if _, ok := keys[k]; !ok {
				t.Errorf("%s is not a known key", k)
			}
			switch class {
			case "minutes", "seconds", "hours", "days":
				if !strings.HasSuffix(k, "_"+class) {
					t.Errorf("%s is a duration in %s and must end in _%s", k, class, class)
				}
			case "enum", "count", "file", "url":
			default:
				t.Errorf("%s has the unknown class %q", k, class)
			}
		}
		// Every key part 2 added is classified: a new key needs a row above.
		known := map[string]bool{
			"listen": true, "tls_cert_file": true, "tls_key_file": true, "log_level": true, "max_request_bytes": true,
			"rate_requests_per_minute": true, "rate_write_bytes_per_minute": true, "rate_auth_per_minute": true,
			"trusted_proxies": true, "db_engine": true, "db_connect": true, "db_user": true, "db_password_file": true,
			"db_wallet_dir": true, "db_allow_plaintext": true, "db_owner": true, "db_runtime_role": true,
			"db_max_open_conns": true, "db_max_idle_conns": true, "db_conn_max_lifetime_seconds": true,
			"db_conn_max_idle_seconds": true, "wake_poll_interval_milliseconds": true,
		}
		for k := range keys {
			if _, ok := part2Keys[k]; !ok && !known[k] {
				t.Errorf("key %s is neither a part 1 key nor classified in part2Keys", k)
			}
		}
	})
}
