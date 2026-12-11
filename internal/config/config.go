// Package config loads the server's configuration: a YAML file of flat keys,
// each of which AGENTMESH_SERVER_<KEY> in the environment overrides. Unknown
// keys and unknown AGENTMESH_SERVER_ variables are refused, naming them.
// Errors name keys and never hold a password or a connect string.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// EnvPrefix is the prefix of the variables that override keys.
const EnvPrefix = "AGENTMESH_SERVER_"

// Config is the validated configuration.
type Config struct {
	Listen                                                            string // <IP literal>:<port> or unix:<absolute path>
	TLSCertFile, TLSKeyFile                                           string
	LogLevel                                                          slog.Level
	MaxRequestBytes                                                   int64
	RateRequestsPerMinute, RateWriteBytesPerMinute, RateAuthPerMinute int
	TrustedProxies                                                    []netip.Prefix
	DBEngine                                                          dialect.Engine
	DBConnect, DBUser, DBPasswordFile, DBWalletDir                    string
	DBOwner, DBRuntimeRole                                            string
	DBPassword                                                        secret.String
	DBMaxOpenConns, DBMaxIdleConns                                    int
	DBConnMaxLifetime, DBConnMaxIdle, WakePollInterval                time.Duration
}

// AuthLookups is the bound on server-token lookups at once (api-34): half
// the pool, rounded down; db_max_open_conns is at least 2, so it is at least 1.
func (c Config) AuthLookups() int { return c.DBMaxOpenConns / 2 }

// TLS reports whether a certificate and key are configured.
func (c Config) TLS() bool { return c.TLSCertFile != "" }

// Store is the store configuration of c.
func (c Config) Store() store.Config {
	return store.Config{
		Engine: c.DBEngine, Connect: c.DBConnect, User: c.DBUser, WalletDir: c.DBWalletDir, Owner: c.DBOwner,
		Password: c.DBPassword, MaxOpenConns: c.DBMaxOpenConns, MaxIdleConns: c.DBMaxIdleConns,
		ConnMaxLifetime: c.DBConnMaxLifetime, ConnMaxIdleTime: c.DBConnMaxIdle,
	}
}

// keys are the known keys with their defaults ("" is none). trusted_proxies
// is the one list.
var keys = map[string]string{
	"listen": "127.0.0.1:8420", "tls_cert_file": "", "tls_key_file": "", "log_level": "info",
	"max_request_bytes": "1048576", "rate_requests_per_minute": "600",
	"rate_write_bytes_per_minute": "8388608", "rate_auth_per_minute": "30", "trusted_proxies": "",
	"db_engine": "", "db_connect": "", "db_user": "", "db_password_file": "", "db_wallet_dir": "",
	"db_owner": "", "db_runtime_role": "", "db_max_open_conns": "10", "db_max_idle_conns": "2",
	"db_conn_max_lifetime_seconds": "1800", "db_conn_max_idle_seconds": "300",
	"wake_poll_interval_milliseconds": "250",
}

const listKey = "trusted_proxies"

// keyName and envName are the forms an unknown item must have to be named
// in an error; anything else is reported without its text.
var (
	keyName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	envName = regexp.MustCompile(`^AGENTMESH_SERVER_[A-Za-z0-9_]{1,64}$`)
)

// decode reads the one YAML document of data: a mapping of known keys to
// scalars, and trusted_proxies to a list. Errors never quote the file.
func decode(data []byte) (scalars map[string]string, list []string, err error) {
	scalars = map[string]string{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return scalars, nil, nil
		}
		// yaml's text may quote the file's content: only its line is printed.
		var le *yaml.LoadError
		if errors.As(err, &le) && le.Mark.Line > 0 {
			return nil, nil, fmt.Errorf("config: --config: YAML error at line %d", le.Mark.Line)
		}
		return nil, nil, errors.New("config: --config: YAML error")
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("config: --config: must hold one YAML document")
	}
	m := &root
	if m.Kind == yaml.DocumentNode && len(m.Content) == 1 {
		m = m.Content[0]
	}
	if m.Kind != yaml.MappingNode {
		return nil, nil, errors.New("config: --config: not a YAML mapping of keys to values")
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(m.Content); i += 2 {
		kn, vn := m.Content[i], m.Content[i+1]
		if kn.Kind != yaml.ScalarNode || kn.Tag == "!!null" || kn.Value == "" {
			return nil, nil, fmt.Errorf("config: line %d: an empty or null key", kn.Line)
		}
		k := kn.Value
		if _, ok := keys[k]; !ok {
			if !keyName.MatchString(k) {
				return nil, nil, fmt.Errorf("config: line %d: an unknown key", kn.Line)
			}
			return nil, nil, fmt.Errorf("config: unknown key %s", k)
		}
		if seen[k] {
			return nil, nil, fmt.Errorf("config: %s is given twice", k)
		}
		seen[k] = true
		if k == listKey {
			if vn.Kind == yaml.ScalarNode && vn.Tag == "!!null" {
				continue
			}
			if vn.Kind != yaml.SequenceNode {
				return nil, nil, fmt.Errorf("config: %s must be a list of CIDR prefixes", k)
			}
			for _, it := range vn.Content {
				if it.Kind != yaml.ScalarNode || it.Tag != "!!str" {
					return nil, nil, fmt.Errorf("config: %s must be a list of CIDR prefixes", k)
				}
				list = append(list, it.Value)
			}
			continue
		}
		if vn.Kind != yaml.ScalarNode || (vn.Tag != "!!str" && vn.Tag != "!!int" && vn.Tag != "!!float") {
			return nil, nil, fmt.Errorf("config: %s must be a string or an integer", k)
		}
		scalars[k] = vn.Value
	}
	return scalars, list, nil
}

var protocolPattern = regexp.MustCompile(`(?i)\(\s*PROTOCOL\s*=\s*([^)\s]*)`)

// addressStart finds the opening of an (ADDRESS=...) group; ADDRESS_LIST
// does not match.
var addressStart = regexp.MustCompile(`(?i)\(\s*ADDRESS\s*=`)

// readFile reads the configuration file. Its errors name the --config option
// and the failure, never the path.
func readFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("config: --config: the file is not found")
	case err != nil:
		return nil, errors.New("config: --config: the file is unreadable")
	case !fi.Mode().IsRegular():
		return nil, errors.New("config: --config: not a regular file")
	}
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, errors.New("config: --config: the file is unreadable")
	}
	return data, nil
}

// addressGroups returns the text of each (ADDRESS=...) group of an Oracle
// descriptor, its parentheses matched; ok is false when one is not closed.
func addressGroups(s string) (groups []string, ok bool) {
	for _, loc := range addressStart.FindAllStringIndex(s, -1) {
		depth := 0
		end := -1
		for i := loc[0]; i < len(s) && end < 0; i++ {
			switch s[i] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = i
				}
			}
		}
		if end < 0 {
			return nil, false
		}
		groups = append(groups, s[loc[0]:end+1])
	}
	return groups, true
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// Load reads the file at path, applies the AGENTMESH_SERVER_ variables of
// env (KEY=VALUE entries) and validates the result. The password is read
// from db_password_file, one trailing newline trimmed.
func Load(path string, env []string) (Config, error) {
	data, err := readFile(path)
	if err != nil {
		return Config{}, err
	}
	scalars, list, err := decode(data)
	if err != nil {
		return Config{}, err
	}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, EnvPrefix) {
			continue
		}
		k := strings.ToLower(strings.TrimPrefix(name, EnvPrefix))
		if _, ok := keys[k]; !ok || strings.ToUpper(k) != strings.TrimPrefix(name, EnvPrefix) {
			if !envName.MatchString(name) {
				return Config{}, errors.New("config: an unknown " + EnvPrefix + " environment variable")
			}
			return Config{}, fmt.Errorf("config: unknown environment variable %s", name)
		}
		if k == listKey {
			list = nil
			if value == "" {
				continue
			}
			for _, it := range strings.Split(value, ",") {
				it = strings.TrimSpace(it)
				if it == "" {
					return Config{}, fmt.Errorf("config: %s has an empty item", k)
				}
				list = append(list, it)
			}
			continue
		}
		scalars[k] = value
	}
	get := func(k string) string {
		if v, ok := scalars[k]; ok {
			return v
		}
		return keys[k]
	}
	return build(get, list)
}

func build(get func(string) string, list []string) (Config, error) {
	var c Config
	var err error
	num := func(k string, lo, hi int64) int64 {
		if err != nil {
			return 0
		}
		n, perr := strconv.ParseInt(get(k), 10, 64)
		switch {
		case errors.Is(perr, strconv.ErrRange), perr == nil && n > hi:
			err = fmt.Errorf("config: %s must be from %d to %d", k, lo, hi)
		case perr != nil:
			err = fmt.Errorf("config: %s must be an integer", k)
		case n < lo && hi == maxInt:
			err = fmt.Errorf("config: %s must be at least %d", k, lo)
		case n < lo:
			err = fmt.Errorf("config: %s must be from %d to %d", k, lo, hi)
		}
		return n
	}
	c.Listen = get("listen")
	if e := ValidListen(c.Listen); e != nil {
		return Config{}, e
	}
	c.TLSCertFile, c.TLSKeyFile = get("tls_cert_file"), get("tls_key_file")
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return Config{}, errors.New("config: tls_cert_file and tls_key_file must be set together or not at all")
	}
	switch get("log_level") {
	case "debug":
		c.LogLevel = slog.LevelDebug
	case "info":
		c.LogLevel = slog.LevelInfo
	case "warn":
		c.LogLevel = slog.LevelWarn
	case "error":
		c.LogLevel = slog.LevelError
	default:
		return Config{}, errors.New("config: log_level must be debug, info, warn or error")
	}
	c.MaxRequestBytes = num("max_request_bytes", 1024, 16<<20)
	c.RateRequestsPerMinute = int(num("rate_requests_per_minute", 1, maxInt))
	c.RateWriteBytesPerMinute = int(num("rate_write_bytes_per_minute", c.MaxRequestBytes, maxInt))
	c.RateAuthPerMinute = int(num("rate_auth_per_minute", 1, maxInt))
	c.DBMaxOpenConns = int(num("db_max_open_conns", 2, 100))
	c.DBMaxIdleConns = int(num("db_max_idle_conns", 1, int64(max(c.DBMaxOpenConns, 1))))
	c.DBConnMaxLifetime = time.Duration(num("db_conn_max_lifetime_seconds", 1, maxSeconds)) * time.Second
	c.DBConnMaxIdle = time.Duration(num("db_conn_max_idle_seconds", 1, maxSeconds)) * time.Second
	c.WakePollInterval = time.Duration(num("wake_poll_interval_milliseconds", 1, 500)) * time.Millisecond
	if err != nil {
		return Config{}, err
	}
	for _, s := range list {
		p, perr := netip.ParsePrefix(s)
		if perr != nil {
			return Config{}, errors.New("config: trusted_proxies holds an item that is not a CIDR prefix")
		}
		c.TrustedProxies = append(c.TrustedProxies, p)
	}

	for _, k := range []string{"db_engine", "db_connect", "db_user", "db_password_file", "db_owner"} {
		if get(k) == "" {
			return Config{}, fmt.Errorf("config: %s is required", k)
		}
	}
	c.DBEngine = dialect.Engine(get("db_engine"))
	if !c.DBEngine.Valid() {
		return Config{}, errors.New("config: db_engine must be postgres or oracle")
	}
	c.DBConnect, c.DBUser, c.DBWalletDir = get("db_connect"), get("db_user"), get("db_wallet_dir")
	if e := checkConnect(c.DBEngine, c.DBConnect); e != nil {
		return Config{}, e
	}
	if c.DBWalletDir != "" && c.DBEngine != dialect.Oracle {
		return Config{}, errors.New("config: db_wallet_dir is for db_engine oracle only")
	}
	if c.DBWalletDir != "" {
		if fi, err := os.Stat(c.DBWalletDir); err != nil || !fi.IsDir() {
			return Config{}, errors.New("config: db_wallet_dir must be an existing directory")
		}
	}
	c.DBOwner, c.DBRuntimeRole = get("db_owner"), get("db_runtime_role")
	if !namePattern.MatchString(c.DBOwner) {
		return Config{}, errors.New("config: db_owner must match ^[a-z][a-z0-9_]{0,29}$")
	}
	if c.DBRuntimeRole != "" && !namePattern.MatchString(c.DBRuntimeRole) {
		return Config{}, errors.New("config: db_runtime_role must match ^[a-z][a-z0-9_]{0,29}$")
	}
	c.DBPasswordFile = get("db_password_file")
	pw, e := readPassword(c.DBPasswordFile)
	if e != nil {
		return Config{}, e
	}
	c.DBPassword = pw
	return c, nil
}

const (
	maxInt     = 1<<31 - 1
	maxSeconds = 1 << 30
)

// ValidListen checks the form of listen: <IP literal>:<port> (never a host
// name) or unix:<absolute path>.
func ValidListen(listen string) error {
	if p, ok := strings.CutPrefix(listen, "unix:"); ok {
		if !filepath.IsAbs(p) {
			return errors.New("config: listen: a Unix socket path must be absolute")
		}
		return nil
	}
	ap, err := netip.ParseAddrPort(listen)
	if err != nil || ap.Addr().Zone() != "" {
		return errors.New("config: listen must be <IP literal>:<port> or unix:<absolute path>")
	}
	return nil
}

// checkConnect refuses credentials in the connect string, naming the key
// only, and on Oracle anything but a full connect descriptor.
func checkConnect(e dialect.Engine, s string) error {
	// No control character: go-ora removes CR and LF before it extracts
	// addresses, so a multiline descriptor reads differently to the driver
	// than to this check. Both engines are held to one line.
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return errors.New("config: db_connect must hold no control characters")
		}
	}
	if e == dialect.Oracle {
		if !strings.HasPrefix(strings.TrimSpace(s), "(") {
			return errors.New("config: db_connect must be a full Oracle connect descriptor (beginning with '('); no alias is resolved")
		}
		if strings.Contains(strings.ToLower(s), "password") {
			return errors.New("config: db_connect must carry no credentials")
		}
		// Every address must be TCPS: the server never talks to Oracle in
		// plain text. Each (ADDRESS=...) must hold its own PROTOCOL=TCPS; a
		// PROTOCOL outside an ADDRESS does not count. The session check
		// (store's checkSessionTLS) covers what this cannot: a redirect.
		groups, ok := addressGroups(s)
		if !ok || len(groups) == 0 {
			return errors.New("config: db_connect must hold at least one (ADDRESS=...) with PROTOCOL=TCPS, its parentheses matched")
		}
		for _, g := range groups {
			protos := protocolPattern.FindAllStringSubmatch(g, -1)
			if len(protos) == 0 {
				return errors.New("config: db_connect must name PROTOCOL=TCPS in every ADDRESS")
			}
			for _, p := range protos {
				if !asciiEqualFold(p[1], "tcps") {
					return errors.New("config: db_connect must name PROTOCOL=TCPS in every ADDRESS")
				}
			}
		}
		return nil
	}
	if strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://") {
		// "password" in any case, in the raw string or percent-decoded, is
		// refused before the URL is parsed: url's query parser drops pairs it
		// cannot parse (password;x=...), and its keys are case-sensitive.
		decoded, derr := url.PathUnescape(s)
		if strings.Contains(strings.ToLower(s), "password") || (derr == nil && strings.Contains(strings.ToLower(decoded), "password")) {
			return errors.New("config: db_connect must carry no credentials (no password parameter)")
		}
		if derr != nil {
			return errors.New("config: db_connect does not parse")
		}
		// No '@' at all, raw or percent-decoded: pgx ends the userinfo at an
		// '@' anywhere before the first '/', even inside what looks like a
		// query string, so url.Parse is not a safe judge of it.
		if strings.Contains(s, "@") || strings.Contains(decoded, "@") {
			return errors.New("config: db_connect must carry no '@' (no credentials, no user@)")
		}
		u, err := url.Parse(s)
		if err != nil { // url's text quotes the input: not printed
			return errors.New("config: db_connect does not parse")
		}
		if u.User != nil {
			return errors.New("config: db_connect must carry no credentials (no user@ or user:password@)")
		}
		return nil
	}
	// Any "password" at all, in any case and with any spacing (sslpassword
	// too), is refused before the string is parsed.
	if strings.Contains(strings.ToLower(s), "password") {
		return errors.New("config: db_connect must carry no credentials (no password parameter)")
	}
	_, err := keyValues(s)
	return err
}

// asciiEqualFold compares a and b ignoring ASCII case only. strings.EqualFold
// folds Unicode (U+017F equals 's'), which would accept look-alikes the
// driver does not.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// keyValues returns the keys of a libpq key=value string; values may be
// single-quoted with backslash escapes.
func keyValues(s string) ([]string, error) {
	bad := errors.New("config: db_connect does not parse as key=value pairs or a postgres:// URL")
	var out []string
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
			i++
		}
		if i == len(s) {
			return out, nil
		}
		j := i
		for j < len(s) && s[j] != '=' && s[j] != ' ' {
			j++
		}
		key := s[i:j]
		for j < len(s) && s[j] == ' ' {
			j++
		}
		if key == "" || j == len(s) || s[j] != '=' {
			return nil, bad
		}
		j++
		for j < len(s) && s[j] == ' ' {
			j++
		}
		if j < len(s) && s[j] == '\'' {
			j++
			for j < len(s) && s[j] != '\'' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				return nil, bad
			}
			j++
		} else {
			for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' {
				j++
			}
		}
		out = append(out, strings.ToLower(key))
		i = j
	}
}

// readPassword reads the one-line password file; no error holds its content.
func readPassword(path string) (secret.String, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return secret.String{}, errors.New("config: db_password_file cannot be read")
	}
	s := strings.TrimSuffix(string(b), "\n")
	s = strings.TrimSuffix(s, "\r")
	switch {
	case s == "":
		return secret.String{}, errors.New("config: db_password_file is empty")
	case strings.ContainsAny(s, "\r\n"):
		return secret.String{}, errors.New("config: db_password_file must hold one line")
	}
	return secret.New(s), nil
}
