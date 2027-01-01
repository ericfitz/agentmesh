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
	"github.com/ericfitz/agentmesh/internal/store/pg"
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
	DBAllowPlaintext                                                  bool // development only: relaxes the Postgres TLS rule
	DBPassword                                                        secret.String
	DBMaxOpenConns, DBMaxIdleConns                                    int
	DBConnMaxLifetime, DBConnMaxIdle, WakePollInterval                time.Duration

	// Part 2 settings (api-03: a duration carries its unit in its key).
	AgentTokenLifetime, SessionLease, SessionRetention                      time.Duration
	RegistrationTokenGrace                                                  time.Duration // 0 turns the overlap off (identity-72)
	WatchMax, CatchupMaxAge, IdempotencyRetention                           time.Duration
	CatchupMaxMessages, MaxSubscriptionsPerIdentity, MaxSessionsPerIdentity int
	TaskOwnerGrace                                                          time.Duration // task-15
	MaintenanceInterval                                                     time.Duration // health-05
	MemoryNoiseServes, MemoryNoiseGraceDays                                 int           // memory-40; 0 disables the rule
	MemoryIncorrectServes, MemoryIncorrectGraceDays                         int           // memory-40; 0 disables the rule
	InboxesEnabled, ChannelCreationOpen                                     bool          // inboxes enabled; channel_creation open
	Registration                                                            string        // "open" or "enrollment" (identity-10)
	BootstrapFile, PublicBaseURL                                            string        // "" when unset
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
	"db_allow_plaintext": "false", "db_owner": "", "db_runtime_role": "", "db_max_open_conns": "10", "db_max_idle_conns": "",
	"db_conn_max_lifetime_seconds": "1800", "db_conn_max_idle_seconds": "300",
	"wake_poll_interval_milliseconds": "250",
	// Part 2. registration, bootstrap_file and public_base_url default to unset.
	"agent_token_lifetime_minutes": "60", "registration_token_grace_minutes": "10", "task_owner_grace_minutes": "15", "maintenance_interval_seconds": "60", "inboxes": "enabled", "channel_creation": "open", "registration": "",
	"memory_noise_serves": "20", "memory_noise_grace_days": "30", "memory_incorrect_grace_days": "14", "memory_incorrect_serves": "5",
	"session_lease_seconds": "60", "session_retention_hours": "24", "watch_max_seconds": "50",
	"catchup_max_age_hours": "24", "catchup_max_messages": "100", "idempotency_retention_hours": "24",
	"max_subscriptions_per_identity": "10",
	"max_sessions_per_identity":      "10",
	"bootstrap_file":                 "", "public_base_url": "",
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
		// db_allow_plaintext is written as a bare true or false: a YAML boolean
		// is accepted for it alone, and build still takes only those two texts.
		isBool := k == "db_allow_plaintext" && vn.Tag == "!!bool"
		if vn.Kind != yaml.ScalarNode || (vn.Tag != "!!str" && vn.Tag != "!!int" && vn.Tag != "!!float" && !isBool) {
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
	// Unset, db_max_idle_conns is db_max_open_conns: a burst then reuses its
	// connections instead of logging in again (about 0.6 s each on Oracle).
	if _, ok := scalars["db_max_idle_conns"]; !ok {
		scalars["db_max_idle_conns"] = get("db_max_open_conns")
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
	c.AgentTokenLifetime = time.Duration(num("agent_token_lifetime_minutes", 1, 1440)) * time.Minute
	c.RegistrationTokenGrace = time.Duration(num("registration_token_grace_minutes", 0, 15)) * time.Minute
	c.TaskOwnerGrace = time.Duration(num("task_owner_grace_minutes", 1, 1440)) * time.Minute
	c.MaintenanceInterval = time.Duration(num("maintenance_interval_seconds", 1, 3600)) * time.Second
	c.MemoryNoiseServes = int(num("memory_noise_serves", 0, 1000000))
	c.MemoryNoiseGraceDays = int(num("memory_noise_grace_days", 0, 3650))
	c.MemoryIncorrectGraceDays = int(num("memory_incorrect_grace_days", 0, 3650))
	c.MemoryIncorrectServes = int(num("memory_incorrect_serves", 0, 1000000))
	c.SessionLease = time.Duration(num("session_lease_seconds", 5, 3600)) * time.Second
	c.SessionRetention = time.Duration(num("session_retention_hours", 1, 720)) * time.Hour
	c.WatchMax = time.Duration(num("watch_max_seconds", 1, 3600)) * time.Second
	c.CatchupMaxAge = time.Duration(num("catchup_max_age_hours", 1, 8760)) * time.Hour
	c.CatchupMaxMessages = int(num("catchup_max_messages", 1, 10000))
	c.MaxSubscriptionsPerIdentity = int(num("max_subscriptions_per_identity", 1, 100))
	c.MaxSessionsPerIdentity = int(num("max_sessions_per_identity", 1, 100))
	c.IdempotencyRetention = time.Duration(num("idempotency_retention_hours", 1, 720)) * time.Hour
	if err != nil {
		return Config{}, err
	}
	var e error
	if c.InboxesEnabled, e = enumBool(get, "inboxes", "enabled", "disabled"); e != nil {
		return Config{}, e
	}
	if c.ChannelCreationOpen, e = enumBool(get, "channel_creation", "open", "admins"); e != nil {
		return Config{}, e
	}
	c.Registration = get("registration")
	switch c.Registration {
	case "", RegistrationOpen, RegistrationEnrollment:
	default:
		return Config{}, errors.New("config: registration must be open or enrollment")
	}
	c.BootstrapFile = get("bootstrap_file")
	if c.PublicBaseURL = get("public_base_url"); c.PublicBaseURL != "" {
		u, e := checkBaseURL(c.PublicBaseURL)
		if e != nil {
			return Config{}, e
		}
		c.PublicBaseURL = u
	}
	for _, s := range list {
		p, perr := netip.ParsePrefix(s)
		if perr != nil {
			return Config{}, errors.New("config: trusted_proxies holds an item that is not a CIDR prefix")
		}
		c.TrustedProxies = append(c.TrustedProxies, p)
	}
	if c.Registration == "" {
		c.Registration = c.DefaultRegistration()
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
	switch get("db_allow_plaintext") {
	case "true":
		c.DBAllowPlaintext = true
	case "false":
	default:
		return Config{}, errors.New("config: db_allow_plaintext must be true or false")
	}
	if c.DBAllowPlaintext && c.DBEngine != dialect.Postgres {
		return Config{}, errors.New("config: db_allow_plaintext is for db_engine postgres only")
	}
	if e := checkConnect(c.DBEngine, c.DBConnect, c.DBAllowPlaintext); e != nil {
		return Config{}, e
	}
	if c.DBWalletDir != "" && c.DBEngine != dialect.Oracle {
		return Config{}, errors.New("config: db_wallet_dir is for db_engine oracle only")
	}
	if c.DBWalletDir != "" {
		if fi, err := os.Stat(c.DBWalletDir); err != nil || !fi.IsDir() {
			return Config{}, errors.New("config: db_wallet_dir must be an existing directory")
		}
		// cwallet.sso holds the client's private key, and is the one wallet
		// file go-ora reads: DSN sets no wallet password, so never
		// ewallet.p12. A missing file is the driver's to report.
		if fi, err := os.Stat(filepath.Join(c.DBWalletDir, "cwallet.sso")); err == nil && secret.CheckMode(fi) != nil {
			return Config{}, errors.New("config: db_wallet_dir: cwallet.sso must not be accessible by group or others")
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

// The registration modes (identity-10).
const (
	RegistrationOpen       = "open"
	RegistrationEnrollment = "enrollment"
)

// enumBool reads an enum key of two values: the first is true.
func enumBool(get func(string) string, key, yes, no string) (bool, error) {
	switch get(key) {
	case yes:
		return true, nil
	case no:
		return false, nil
	}
	return false, fmt.Errorf("config: %s must be %s or %s", key, yes, no)
}

// loopbackOrigin reports a base URL whose host is localhost or a loopback IP
// literal: such an origin does not by itself make the server public.
func loopbackOrigin(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Unmap().IsLoopback()
}

// DefaultRegistration is the registration mode c gets when none is configured
// (identity-10): see defaultRegistration. Load applies it; a test that builds a
// Config by hand calls it to get the same resolution.
func (c Config) DefaultRegistration() string {
	return defaultRegistration(c.Listen, len(c.TrustedProxies) > 0 || (c.PublicBaseURL != "" && !loopbackOrigin(c.PublicBaseURL)))
}

// defaultRegistration is identity-10's default when registration is unset:
// enrollment whenever trusted_proxies is set or public_base_url names a host
// other than localhost or a loopback address (the server sits behind a proxy
// or has a public name, ADR 0005 Decision 20), even on a loopback listener; otherwise open for a loopback address or a Unix socket and
// enrollment for any other.
func defaultRegistration(listen string, exposed bool) string {
	if exposed {
		return RegistrationEnrollment
	}
	if strings.HasPrefix(listen, "unix:") {
		return RegistrationOpen
	}
	if ap, err := netip.ParseAddrPort(listen); err == nil && ap.Addr().IsLoopback() {
		return RegistrationOpen
	}
	return RegistrationEnrollment
}

// checkBaseURL refuses a public_base_url that is not an origin: https, or
// http with a loopback host; a host, no credentials, query or fragment (any
// '#' in the text, an empty fragment too); the path empty or "/". It returns
// the origin without a trailing slash, which is what is stored. Its text is
// never echoed: it could hold a credential.
func checkBaseURL(s string) (string, error) {
	bad := errors.New("config: public_base_url must be an https URL, or an http URL with a loopback host, " +
		"with a host and no credentials, query, fragment or path")
	u, err := url.Parse(s)
	if err != nil || strings.Contains(s, "#") || u.Hostname() == "" || u.Opaque != "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", bad
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopbackOrigin(s)) {
		return "", bad
	}
	// Normalized: lower-case host, no empty or out-of-range port, no IPv6 zone.
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, "%") || strings.HasSuffix(u.Host, ":") {
		return "", bad
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return "", bad
		}
		host += ":" + strconv.Itoa(n)
	}
	return u.Scheme + "://" + host, nil
}

// Issuer is the authorization server's issuer identifier (identity-29): the
// public_base_url when set; otherwise the origin of the listener when it is
// plain TCP HTTP on a loopback IP address (listen takes IP literals only, so
// a host name such as localhost is never a listener; NotLocal agrees). It is never taken from a request.
// Load reads one listen key, so "exactly one listener" always holds.
func (c Config) Issuer() (string, error) {
	if c.PublicBaseURL != "" {
		return c.PublicBaseURL, nil
	}
	// The port is judged and written as the number the listener binds, so
	// 127.0.0.1:00 is refused like :0 and 127.0.0.1:08420 gives :8420.
	ap, err := netip.ParseAddrPort(c.Listen)
	if err == nil && ap.Port() != 0 && ap.Addr().Zone() == "" && !c.TLS() && ap.Addr().Unmap().IsLoopback() {
		return "http://" + netip.AddrPortFrom(ap.Addr(), ap.Port()).String(), nil
	}
	return "", errors.New("config: public_base_url is required unless the server listens on one loopback TCP address without TLS")
}

// NotLocal names the respects in which the server is not purely local
// (identity-10, ADR 0005 Decision 20), in the order listen, public_base_url,
// trusted_proxies: a listen address that is not loopback or a Unix socket, a
// public_base_url that is not a loopback origin, trusted proxies set.
func (c Config) NotLocal() []string {
	var out []string
	if !strings.HasPrefix(c.Listen, "unix:") {
		if ap, err := netip.ParseAddrPort(c.Listen); err != nil || !ap.Addr().IsLoopback() {
			out = append(out, "listen")
		}
	}
	if c.PublicBaseURL != "" && !loopbackOrigin(c.PublicBaseURL) {
		out = append(out, "public_base_url")
	}
	if len(c.TrustedProxies) > 0 {
		out = append(out, "trusted_proxies")
	}
	return out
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
// only. On Oracle it refuses anything but a full connect descriptor. On
// Postgres the rest of the judgment (hosts, keys, sslmode) is delegated to
// pg.CheckConnect.
func checkConnect(e dialect.Engine, s string, allowPlaintext bool) error {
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
		// PROTOCOL outside an ADDRESS does not count. This check cannot see a
		// redirect: there the dial guard (ora's TLS guard on every socket) is
		// the primary control, and store's session check is secondary.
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
				if !store.EqualFoldASCII(p[1], "tcps") {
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
		// Everything else (hosts, keys, sslmode) is pg.CheckConnect's: no
		// second URL parse here, which would refuse what it accepts (a
		// multi-host URL).
		return pg.CheckConnect(s, allowPlaintext)
	}
	// Any "password" at all, in any case and with any spacing (sslpassword
	// too), is refused before the string is parsed.
	if strings.Contains(strings.ToLower(s), "password") {
		return errors.New("config: db_connect must carry no credentials (no password parameter)")
	}
	return pg.CheckConnect(s, allowPlaintext)
}

// readPassword reads the one-line password file; no error holds its content.
func readPassword(path string) (secret.String, error) {
	pw, err := secret.ReadLine(path)
	if err != nil {
		switch {
		case errors.Is(err, secret.ErrEmpty):
			return secret.String{}, errors.New("config: db_password_file is empty")
		case errors.Is(err, secret.ErrMultiLine):
			return secret.String{}, errors.New("config: db_password_file must hold one line")
		case errors.Is(err, secret.ErrTooOpen):
			return secret.String{}, fmt.Errorf("config: db_password_file: %w", secret.ErrTooOpen)
		default:
			return secret.String{}, errors.New("config: db_password_file cannot be read")
		}
	}
	return pw, nil
}
