package pg

import (
	"os"
	"strings"
	"testing"
	"time"
)

// hermetic clears the PG* environment (restored afterward) and points HOME at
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

const (
	goodKV  = "host=db.example.com port=5432 dbname=x sslmode=verify-full"
	goodURL = "postgres://db.example.com:5432/x?sslmode=verify-full"
)

func TestCheckConnect_Passes(t *testing.T) {
	hermetic(t)
	for _, s := range []string{goodKV, goodURL, "host='db.example.com' sslmode='verify-full'"} {
		if err := CheckConnect(s, false); err != nil {
			t.Errorf("CheckConnect(%q, false) = %v", s, err)
		}
	}
	for _, s := range []string{
		"host=127.0.0.1 dbname=x sslmode=disable",
		"host=/var/run/postgresql dbname=x",
		"host=/var/run/postgresql dbname=x sslmode=disable",
		"host=127.0.0.1 dbname=x",
	} {
		if err := CheckConnect(s, true); err != nil {
			t.Errorf("CheckConnect(%q, true) = %v", s, err)
		}
	}
}

func TestCheckConnect_RefusedKeys(t *testing.T) {
	hermetic(t)
	for _, key := range []string{"passfile", "service", "servicefile"} {
		for _, s := range []string{
			"host=h sslmode=verify-full " + key + "=SENTINEL",
			"postgres://h/x?sslmode=verify-full&" + key + "=SENTINEL",
		} {
			for _, plain := range []bool{false, true} {
				err := CheckConnect(s, plain)
				if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "SENTINEL") {
					t.Errorf("CheckConnect(%q, %v) = %v; want an error naming %s only", s, plain, err, key)
				}
			}
		}
	}
	err := CheckConnect("postgres://h/x?ssl=true", true)
	if err == nil || !strings.Contains(err.Error(), "ssl") {
		t.Errorf("?ssl=true = %v; want a refusal naming ssl", err)
	}
	if err := CheckConnect("host=h ssl=true", true); err == nil {
		t.Error("key=value ssl accepted")
	}
	// The alias spellings are not allowed even though pgx maps them.
	if err := CheckConnect("host=h database=x", true); err == nil {
		t.Error("database alias accepted")
	}
	if err := CheckConnect("postgres://u:SENTINEL@h/x", true); err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Errorf("userinfo = %v; want a refusal without the password", err)
	}
}

func TestCheckConnect_UnknownKey(t *testing.T) {
	hermetic(t)
	for _, key := range []string{"sslcert", "options", "connect_timeout"} {
		err := CheckConnect("host=h sslmode=verify-full "+key+"=1", true)
		if err == nil || !strings.Contains(err.Error(), "key "+key+" is not allowed") {
			t.Errorf("%s = %v", key, err)
		}
	}
	for _, s := range []string{"host=h SSLMODE=disable", "host=h ssé=1", "host=h a-b=1", "postgres://h/x?A%2FB=1"} {
		err := CheckConnect(s, true)
		if err == nil || err.Error() != "config: db_connect holds a key that is not allowed" {
			t.Errorf("CheckConnect(%q) = %v; want the unnamed refusal", s, err)
		}
	}
}

func TestCheckConnect_RepeatedKey(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"host=h sslmode=verify-full sslmode=disable",
		"postgres://h/x?sslmode=verify-full&sslmode=disable",
		"postgres://h/x?host=/tmp",
		"postgres://h/x?dbname=y",
		"postgres://h:1/x?port=2",
		"postgres://h/x?s%73lmode=verify-full&sslmode=disable",
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err == nil || !strings.Contains(err.Error(), "more than once") {
				t.Errorf("CheckConnect(%q, %v) = %v; want a repeat refusal", s, plain, err)
			}
		}
	}
}

func TestCheckConnect_SSLMode(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"host=h dbname=x",
		"host=h sslmode=disable", "host=h sslmode=prefer", "host=h sslmode=require", "host=h sslmode=verify-ca",
		"host=h sslmode=Verify-Full", "host=h sslmode=verify-full\\ ",
		"postgres://h/x", "postgres://h/x?sslmode=require",
	} {
		if err := CheckConnect(s, false); err == nil || !strings.Contains(err.Error(), "sslmode=verify-full") {
			t.Errorf("CheckConnect(%q, false) = %v", s, err)
		}
	}
}

func TestCheckConnect_EveryHost(t *testing.T) {
	hermetic(t)
	if err := CheckConnect("host=db.example.com,/tmp sslmode=verify-full", false); err == nil {
		t.Error("a socket host beside a TCP host passed")
	}
	if err := CheckConnect("host=a.example.com,b.example.com sslmode=verify-full", false); err != nil {
		t.Error(err)
	}
}

func TestCheckConnect_Socket(t *testing.T) {
	hermetic(t)
	const s = "host=/var/run/postgresql sslmode=verify-full"
	if err := CheckConnect(s, false); err == nil || !strings.Contains(err.Error(), "Unix-socket") {
		t.Errorf("socket, plaintext off = %v", err)
	}
	if err := CheckConnect(s, true); err != nil {
		t.Error(err)
	}
}

func TestCheckConnect_EnvDoesNotSatisfy(t *testing.T) {
	hermetic(t)
	t.Setenv("PGSSLMODE", "verify-full")
	if err := CheckConnect("host=db.example.com dbname=x", false); err == nil {
		t.Error("PGSSLMODE satisfied the sslmode rule")
	}
	t.Setenv("PGSSLMODE", "disable")
	if err := CheckConnect(goodKV, false); err != nil {
		t.Error(err)
	}
}

func TestCheckConnect_ValueNeverNamed(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		`host=db.example.com dbname=a\ MARKER=1 sslmode=verify-full`,
		`host=db.example.com dbname='a MARKER=1' sslmode=verify-full`,
		`host=db.example.com dbname='a\' MARKER=1' sslmode=verify-full`,
		`host=db.example.com application_name=MARKER sslmode=verify-full MARKER2`,
		`host=MARKER,,x sslmode=verify-full`,
		`host=db.example.com sslmode=MARKER`,
		`host=db.example.com port=MARKER sslmode=verify-full`,
		`postgres://db.example.com:MARKER/x?sslmode=verify-full`,
		`postgres://db.example.com/x?sslmode=verify-full&MARKER=1`,
		`postgres://db.example.com/x?sslmode=verify-full&%MARKER=1`,
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err != nil && strings.Contains(err.Error(), "MARKER") {
				t.Errorf("CheckConnect(%q, %v) names text from the string: %v", s, plain, err)
			}
		}
	}
	// A plain unknown key is named, but nothing from its value.
	if err := CheckConnect("host=h MARKER=1", true); err == nil {
		t.Error("uppercase key accepted")
	}
}

func TestCheckConnect_ControlAndFragment(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"host=db.example.com\tsslmode=verify-full",
		"host=db.example.com\nsslmode=verify-full",
		"host=db.example.com sslmode=verify-full\x00",
		"host=db.example.com sslmode=verify-full\x7f",
		"postgres://db.example.com/x?sslmode=verify-full#&sslmode=disable",
		"postgres://db.example.com/x#?sslmode=verify-full",
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err == nil {
				t.Errorf("CheckConnect(%q, %v) passed", s, plain)
			}
		}
	}
}

// TestCheckConnect_URLMultiHost pins that a multi-host URL is judged host by
// host: it passes only when every host verifies TLS.
func TestCheckConnect_URLMultiHost(t *testing.T) {
	hermetic(t)
	if err := CheckConnect("postgres://a.example.com:5432,b.example.com/x?sslmode=verify-full", false); err != nil {
		t.Errorf("two TCP hosts: %v", err)
	}
	for _, s := range []string{
		"postgres://a.example.com,/x?sslmode=verify-full",
		"postgres://a.example.com,%2Ftmp/x?sslmode=verify-full",
		"postgres://a.example.com:5432,b.example.com/x?sslmode=disable",
	} {
		if err := CheckConnect(s, false); err == nil {
			t.Errorf("CheckConnect(%q, false) passed", s)
		}
	}
}

func TestCheckConnect_Host(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"dbname=x sslmode=verify-full", "sslmode=verify-full host=", "host='' sslmode=verify-full",
		"host=a.example.com,,b.example.com sslmode=verify-full",
		"postgres:///x?sslmode=verify-full", "postgres://:5432/x?sslmode=verify-full",
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err == nil || !strings.Contains(err.Error(), "must name host") {
				t.Errorf("CheckConnect(%q, %v) = %v", s, plain, err)
			}
		}
	}
	if err := CheckConnect("postgres:///x?host=/tmp", true); err != nil {
		t.Errorf("host from the query: %v", err)
	}
}

func TestNewConnector_AllowList(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"host=h passfile=/x",
		"host=h database=x",
		"postgres://h/x?ssl=true",
		"host=h sslmode=disable sslmode=disable",
		"postgres://h/x?sslmode=disable&sslmode=disable",
		"host=h SSLMODE=disable",
		"dbname=x",
	} {
		if c, err := NewConnector(s, "u", "p", time.Second, nil); err == nil || c != nil {
			t.Errorf("NewConnector(%q) = %v, %v; want an error", s, c, err)
		} else if strings.Contains(err.Error(), "passfile=/x") {
			t.Errorf("error quotes the string: %v", err)
		}
	}
	if _, err := NewConnector("host='127.0.0.1' port=5432 dbname='x' sslmode=disable", "u", "p", time.Second, nil); err != nil {
		t.Errorf("the harness string: %v", err)
	}
}

// pgx reads the query with its own decoder: raw spaces are skipped and '+' is
// a literal plus. These must be judged as pgx reads them.
func TestCheckConnect_URLQueryReadLikePgx(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"postgres:///x?host= &sslmode=verify-full",
		"postgres:///x?host=a.example.com, &sslmode=verify-full",
		"postgres:///x?host= ,a.example.com&sslmode=verify-full",
		"postgres://%20/x?sslmode=verify-full",
		"host=' ' sslmode=verify-full",
		"host='a.example.com, ' sslmode=verify-full",
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err == nil || !strings.Contains(err.Error(), "must name host") {
				t.Errorf("CheckConnect(%q, %v) = %v; want must name host", s, plain, err)
			}
		}
		if _, err := checkKeys(s); err == nil || !strings.Contains(err.Error(), "must name host") {
			t.Errorf("checkKeys(%q) = %v", s, err)
		}
		if c, err := NewConnector(s, "u", "p", time.Second, nil); err == nil || c != nil {
			t.Errorf("NewConnector(%q) passed", s)
		}
	}
	// '+' is a literal plus for pgx, so these name a (bogus) host and the
	// scan agrees with pgx about it; an empty pair or a second '=' is refused.
	if keys, err := checkKeys("postgres:///x?host=+&sslmode=verify-full"); err != nil || keys["host"] != "+" {
		t.Errorf("host=+ = %v, %v", keys, err)
	}
	for _, s := range []string{
		"postgres://h/x?sslmode=verify-full&&",
		"postgres://h/x?sslmode=a=b",
		"postgres://h/x?sslmode",
	} {
		if _, err := checkKeys(s); err == nil || err.Error() != errNoParse {
			t.Errorf("checkKeys(%q) = %v; want does not parse", s, err)
		}
	}
}

func TestCheckConnect_BracketedHost(t *testing.T) {
	hermetic(t)
	const want = "config: db_connect host must not be bracketed outside URL authority; write host=::1"
	for _, s := range []string{
		"host=[::1] sslmode=verify-full",
		"host=a.example.com,[::1] sslmode=verify-full",
		"host=' [::1] ' sslmode=verify-full",
		"host=[::1]:5432 sslmode=verify-full",
		"postgres:///x?host=[::1]&sslmode=verify-full",
		"postgres:///x?host=%5B::1%5D&sslmode=verify-full",
		"postgres:///x?host=%5b::1%5d&sslmode=verify-full",
		"postgres:///x?host=a.example.com,[::1]&sslmode=verify-full",
		"postgres:///x?host=a.example.com,%5B::1%5D&sslmode=verify-full",
		"postgres:///x?host=[::1]:5432&sslmode=verify-full",
		"postgres://%5Bdb.example.com%5D/x?sslmode=verify-full",
		"postgres://[%5B::1%5D]:5432/x?sslmode=verify-full",
		"postgres://[[::1]/x?sslmode=verify-full",
		"host=[::1 sslmode=verify-full",
		"host=::1] sslmode=verify-full",
	} {
		for _, plain := range []bool{false, true} {
			if err := CheckConnect(s, plain); err == nil || err.Error() != want {
				t.Errorf("CheckConnect(%q, %v) = %v; want %q", s, plain, err, want)
			}
		}
		if c, err := NewConnector(s, "u", "p", time.Second, nil); err == nil || c != nil || err.Error() != want {
			t.Errorf("NewConnector(%q) = %v, %v; want %q", s, c, err, want)
		}
	}
	for _, s := range []string{
		"host=::1 sslmode=verify-full",
		"host=a.example.com,::1 sslmode=verify-full",
		"postgres://[::1]:5432/x?sslmode=verify-full",
		"postgres://[::1]:5432,[::2]:5432/x?sslmode=verify-full",
		"postgres:///x?host=::1&sslmode=verify-full",
		"postgres:///x?host=a.example.com,::1&sslmode=verify-full",
	} {
		if err := CheckConnect(s, false); err != nil {
			t.Errorf("CheckConnect(%q, false) = %v; want nil", s, err)
		}
	}
	// A Unix socket path containing brackets is still allowed in development mode
	// and still refused as a Unix socket when allowPlaintext is false.
	if err := CheckConnect("host=/tmp/pg[1] sslmode=disable", true); err != nil {
		t.Errorf("Unix socket with brackets (allowPlaintext=true) = %v", err)
	}
	if err := CheckConnect("host=/tmp/pg[1] sslmode=verify-full", false); err == nil || !strings.Contains(err.Error(), "Unix-socket") {
		t.Errorf("Unix socket with brackets (allowPlaintext=false) = %v; want Unix-socket refusal", err)
	}
}

func TestCheckConnect_EmptyHostMessage(t *testing.T) {
	hermetic(t)
	const want = "config: db_connect value must not contain an unquoted '=' (quote the value, or check for an empty key=)"
	for _, s := range []string{
		"host= sslmode=verify-full",
		"host= dbname=x sslmode=verify-full",
		"host= MARKER=1 sslmode=verify-full",
		"host==x sslmode=verify-full",
		"host=db.example.com,sslmode=verify-full",
		"host=db.example.com sslmode=verify-full application_name= sslrootcert=/nonexistent/ca.pem",
		"host=db.example.com sslmode=verify-full dbname= sslrootcert=/nonexistent/ca.pem",
		"host=db.example.com sslmode=verify-full dbname= port=6432",
		"host=db.example.com sslmode=verify-full application_name=a=b",
	} {
		for _, plain := range []bool{false, true} {
			err := CheckConnect(s, plain)
			if err == nil || err.Error() != want {
				t.Errorf("CheckConnect(%q, %v) = %v; want %q", s, plain, err, want)
			} else if strings.Contains(err.Error(), "MARKER") {
				t.Errorf("CheckConnect(%q, %v) leaked value: %v", s, plain, err)
			}
		}
		if c, err := NewConnector(s, "u", "p", time.Second, nil); err == nil || c != nil || err.Error() != want {
			t.Errorf("NewConnector(%q) = %v, %v; want %q", s, c, err, want)
		}
	}
	// Spaces around '=' with a real value remain valid libpq syntax, as do
	// single-quoted and backslash-escaped '=' values.
	for _, s := range []string{
		"host = db.example.com sslmode = verify-full",
		"host=db.example.com dbname='a=b' sslmode=verify-full",
		`host=db.example.com application_name=a\=b sslmode=verify-full`,
	} {
		if err := CheckConnect(s, false); err != nil {
			t.Errorf("CheckConnect(%q, false) = %v; want nil", s, err)
		}
	}
	if err := CheckConnect("host='/tmp/pg=1' sslmode=disable", true); err != nil {
		t.Errorf("quoted Unix socket with '=' (allowPlaintext=true) = %v; want nil", err)
	}
	if err := CheckConnect("host='/tmp/pg=1' sslmode=verify-full", false); err == nil || !strings.Contains(err.Error(), "Unix-socket") {
		t.Errorf("quoted Unix socket with '=' (allowPlaintext=false) = %v; want Unix-socket refusal", err)
	}
}

func TestCheckConnect_SSLRootCertUnreadable(t *testing.T) {
	hermetic(t)
	const want = "config: db_connect does not parse, or its sslrootcert file cannot be read"
	s := "host=db.example.com sslmode=verify-full sslrootcert=/nonexistent/SECRETPATH.pem"
	err := CheckConnect(s, false)
	if err == nil || err.Error() != want || strings.Contains(err.Error(), "SECRETPATH") {
		t.Errorf("CheckConnect = %v", err)
	}
	if err := CheckConnect("host=db.example.com sslmode=verify-full sslrootcert=system", false); err != nil {
		t.Errorf("sslrootcert=system: %v", err)
	}
}

// TestCheckConnect_URLQueryKeyForms pins that a URL query key that differs
// from "sslmode" by an encoded or decoded space (%20 is a space, + is a
// space) is not the key sslmode: both strings are refused, with the setting
// off and on, and no error names a value.
func TestCheckConnect_URLQueryKeyForms(t *testing.T) {
	hermetic(t)
	for _, s := range []string{
		"postgres://db.example.com/x?%20sslmode=verify-full",
		"postgres://db.example.com/x?sslmode=verify-full&+sslmode=disable",
	} {
		for _, plain := range []bool{false, true} {
			err := CheckConnect(s, plain)
			if err == nil {
				t.Errorf("CheckConnect(%q, %v) passed", s, plain)
				continue
			}
			if strings.Contains(err.Error(), "disable") || strings.Contains(err.Error(), "verify-full") {
				t.Errorf("CheckConnect(%q, %v) names a value: %v", s, plain, err)
			}
		}
	}
}
