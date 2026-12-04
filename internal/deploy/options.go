package deploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
)

// Defaults of a deployment.
const (
	defaultListen  = "127.0.0.1"
	defaultPort    = 8420
	defaultDexPort = 5556
	defaultWait    = 60 * time.Second
	optionsVersion = 1
	imageRepo      = "ghcr.io/ericfitz/agentmesh-server"
)

// usageError is a refused input; exitCode (main.go) prints it and exits 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{msg: fmt.Sprintf(format, a...)} }

// options is everything a deployment is made from; deployment.json holds it, owner-only.
type options struct {
	Version          int    `json:"version"` // 1; any other value is refused on load
	Image            string `json:"image"`
	Listen           string `json:"listen"`
	Port             int    `json:"port"`
	PostgresDSN      string `json:"postgres_dsn,omitempty"`      // empty: the sibling container
	PostgresPassword string `json:"postgres_password,omitempty"` // the sibling's, 48 hex characters
	Human            string `json:"human,omitempty"`
	DexPort          int    `json:"dex_port,omitempty"`
	DexHash          string `json:"dex_hash,omitempty"` // bcrypt of the password in dex-password
	// HumanRegistered is the address D12 and D12b last registered; up runs both until it equals Human.
	HumanRegistered string            `json:"human_registered,omitempty"`
	Settings        map[string]string `json:"settings,omitempty"` // the -set pairs
}

// upFlags is what one `up` command line gave; a nil pointer is "not given".
type upFlags struct {
	Postgres, Image, Listen, Human *string
	Port, DexPort                  *int
	Set                            []string // "name=value", in order
	Wait                           time.Duration
}

// reservedSettings are the settings agentmesh-deploy sets itself.
var reservedSettings = map[string]bool{
	"listen": true, "postgres": true, "sqlite": true, "root_certificate_file": true,
	"intermediate_key_file": true, "intermediate_key_uri": true, "installation_name": true,
}

var settingName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

type setFlag []string

func (s *setFlag) String() string     { return "" }
func (s *setFlag) Set(v string) error { *s = append(*s, v); return nil }

// parseUp parses one command line and checks each given value on its own;
// it needs no state, so `up` refuses a bad flag before it calls docker.
func parseUp(args, environ []string) (name string, f upFlags, err error) {
	set := flag.NewFlagSet("agentmesh-deploy up", flag.ContinueOnError)
	set.SetOutput(io.Discard)
	var (
		postgres, image, listen, human string
		port, dexPort                  int
		sets                           setFlag
	)
	set.StringVar(&name, "name", DefaultName, "")
	set.StringVar(&postgres, "postgres", "", "")
	set.StringVar(&image, "image", "", "")
	set.StringVar(&listen, "listen", "", "")
	set.StringVar(&human, "human", "", "")
	set.IntVar(&port, "port", 0, "")
	set.IntVar(&dexPort, "dex-port", 0, "")
	set.Var(&sets, "set", "")
	set.DurationVar(&f.Wait, "wait", defaultWait, "")
	if err := set.Parse(args); err != nil {
		return "", upFlags{}, usagef("up: %s", flagMessage(err))
	}
	if set.NArg() > 0 {
		return "", upFlags{}, usagef("up takes no arguments (an argument was given)")
	}
	if f.Wait <= 0 {
		return "", upFlags{}, usagef("-wait must be positive")
	}
	if err := validName(name); err != nil {
		return "", upFlags{}, &usageError{msg: err.Error()}
	}
	set.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "postgres":
			f.Postgres = &postgres
		case "image":
			f.Image = &image
		case "listen":
			f.Listen = &listen
		case "human":
			f.Human = &human
		case "port":
			f.Port = &port
		case "dex-port":
			f.DexPort = &dexPort
		}
	})
	if f.Postgres == nil {
		for _, kv := range environ {
			if v, ok := strings.CutPrefix(kv, "AGENTMESH_DEPLOY_POSTGRES="); ok && v != "" {
				f.Postgres = &v
			}
		}
	}
	f.Set = sets
	if err := f.check(); err != nil {
		return "", upFlags{}, err
	}
	return name, f, nil
}

// flagMessage is the flag package's error without echoing a value it could not parse.
func flagMessage(err error) string {
	s := err.Error()
	if strings.Contains(s, "invalid value") {
		if i := strings.Index(s, "for flag"); i >= 0 {
			return "invalid value " + s[i:]
		}
	}
	return s
}

// check refuses each given value that is wrong on its own.
func (f upFlags) check() error {
	if f.Port != nil {
		if err := checkPort("-port", *f.Port); err != nil {
			return err
		}
	}
	if f.DexPort != nil {
		if err := checkPort("-dex-port", *f.DexPort); err != nil {
			return err
		}
	}
	if f.Listen != nil {
		if _, err := parseListen(*f.Listen); err != nil {
			return err
		}
	}
	if f.Postgres != nil {
		if err := checkDSN(*f.Postgres); err != nil {
			return err
		}
	}
	if f.Human != nil && *f.Human != "" {
		if err := checkEmail(*f.Human); err != nil {
			return err
		}
	}
	if f.Image != nil {
		if *f.Image == "" {
			return usagef("-image: want an image reference, not an empty value")
		}
		if err := checkImage(*f.Image); err != nil {
			return err
		}
	}
	for _, kv := range f.Set {
		if err := checkSet(kv); err != nil {
			return err
		}
	}
	return nil
}

func checkPort(flagName string, p int) error {
	if p < 1 || p > 65535 {
		return usagef("%s %d: want 1 to 65535", flagName, p)
	}
	return nil
}

// parseListen is one IP address that is not unspecified.
func parseListen(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, usagef("-listen %q: want one IP address (127.0.0.1 is the default)", s)
	}
	a = a.Unmap()
	if a.IsUnspecified() {
		return netip.Addr{}, usagef("-listen %q: want one IP address, not a wildcard", s)
	}
	return a, nil
}

// badChar is whether s holds a single quote, a newline, a carriage return or a NUL, or ends in a
// backslash (Compose reads a backslash and a quote in a single-quoted value as an escaped quote).
func badChar(s string) bool {
	return strings.ContainsAny(s, "'\n\r\x00") || strings.HasSuffix(s, "\\")
}

func checkDSN(dsn string) error {
	if dsn == "" {
		return nil
	}
	if badChar(dsn) {
		return usagef("-postgres: the URL holds a single quote, a newline or a NUL, or ends in a backslash")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return usagef("-postgres: must be a postgres:// URL")
	}
	hosts := strings.Split(u.Host, ",")
	q := u.Query()
	hosts = append(hosts, strings.Split(strings.Join(append(q["host"], q["hostaddr"]...), ","), ",")...)
	for _, h := range hosts {
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
		h = strings.Trim(h, "[]")
		if h == "" {
			continue
		}
		if strings.HasPrefix(h, "/") {
			return usagef("-postgres: a unix-socket host is not reachable from the container; name host.docker.internal to reach the host's Postgres")
		}
		h = strings.TrimSuffix(strings.ToLower(h), ".")
		a, err := netip.ParseAddr(h)
		if h == "localhost" || (err == nil && (a.Unmap().IsLoopback() || a.IsUnspecified())) {
			return usagef("-postgres: the host %q is the container itself from inside Docker; name host.docker.internal to reach the host's Postgres", h)
		}
	}
	return nil
}

func checkEmail(e string) error {
	at := strings.Count(e, "@")
	bad := at != 1 || strings.HasPrefix(e, "-") || strings.HasPrefix(e, "@") || strings.HasSuffix(e, "@")
	for _, r := range e {
		if r <= ' ' || r == 0x7f || r == '"' || r == '\'' || r == '\\' {
			bad = true
		}
	}
	if bad {
		return usagef("-human: want one e-mail address with no space, quote or backslash, not starting with -")
	}
	return nil
}

func checkImage(img string) error {
	if badChar(img) {
		return usagef("-image: the reference holds a single quote, a newline or a NUL, or ends in a backslash")
	}
	for _, r := range img {
		if r <= ' ' || r == 0x7f || r == '"' || r == '\\' || r == '$' {
			return usagef("-image: the reference holds a space, a control character, a double quote, a backslash or a dollar sign")
		}
	}
	return nil
}

func checkSet(kv string) error {
	n, v, ok := strings.Cut(kv, "=")
	if !ok {
		return usagef("-set: want name=value, got a pair with no =")
	}
	if !settingName.MatchString(n) {
		return usagef("-set %q: a setting name is lower-case letters, digits and underscores, starting with a letter", n)
	}
	if reservedSettings[n] {
		return usagef("-set %s: is set by agentmesh-deploy itself", n)
	}
	if badChar(v) {
		return usagef("-set %s: the value holds a single quote, a newline or a NUL, or ends in a backslash", n)
	}
	return nil
}

var releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// merge applies f to the recorded options (zero value: first run) and checks
// the rules that need both. It makes no secret.
func merge(recorded options, f upFlags, toolVersion string) (options, error) {
	o := recorded
	o.Version = optionsVersion
	o.Settings = map[string]string{}
	for k, v := range recorded.Settings {
		o.Settings[k] = v
	}
	if f.Image != nil && *f.Image != "" {
		o.Image = *f.Image
	}
	if o.Image == "" {
		if !releaseVersion.MatchString(toolVersion) {
			return options{}, usagef("up: version %s is not a release, so there is no default image; give -image REF (make docker-image builds agentmesh-server:local)", toolVersion)
		}
		o.Image = imageRepo + ":" + toolVersion
	}
	if o.Listen == "" {
		o.Listen = defaultListen
	}
	if f.Listen != nil {
		a, err := parseListen(*f.Listen)
		if err != nil {
			return options{}, err
		}
		o.Listen = a.String()
	}
	if o.Port == 0 {
		o.Port = defaultPort
	}
	if f.Port != nil {
		o.Port = *f.Port
	}
	if f.Postgres != nil {
		o.PostgresDSN = *f.Postgres
	}
	if f.Human != nil {
		o.Human = *f.Human
		if o.Human == "" {
			o.DexHash, o.DexPort, o.HumanRegistered = "", 0, ""
		}
	}
	if f.DexPort != nil {
		if o.Human == "" {
			return options{}, usagef("-dex-port needs -human")
		}
		o.DexPort = *f.DexPort
	}
	if o.Human != "" && o.DexPort == 0 {
		o.DexPort = defaultDexPort
	}
	if o.Human != "" && o.DexPort == o.Port {
		return options{}, usagef("-port and -dex-port are both %d; give them different ports", o.Port)
	}
	for _, kv := range f.Set {
		n, v, _ := strings.Cut(kv, "=")
		if v == "" {
			delete(o.Settings, n)
		} else {
			o.Settings[n] = v
		}
	}
	if o.Human != "" {
		if _, ok := o.Settings["issuers"]; ok {
			return options{}, usagef("-set issuers: is set by agentmesh-deploy itself (-human)")
		}
	}
	if len(o.Settings) == 0 {
		o.Settings = nil
	}
	return o, nil
}

// url is the server's public URL (ruling 7).
func (o options) url() string {
	a, _ := netip.ParseAddr(o.Listen)
	host := o.Listen
	switch {
	case o.Listen == defaultListen:
		host = "localhost"
	case a.Is6():
		host = "[" + o.Listen + "]"
	}
	return "http://" + host + ":" + strconv.Itoa(o.Port)
}

// insecureHTTP is whether a profile for url() needs insecure_http: any address
// but the default 127.0.0.1 (which url() writes as localhost) and ::1 (ruling 7).
func (o options) insecureHTTP() bool {
	return o.Listen != defaultListen && o.Listen != "::1"
}

func (o options) probeURL() string {
	return "http://" + net.JoinHostPort(o.Listen, strconv.Itoa(o.Port)) + "/v1/discover"
}

// registration is the setting, else open on a loopback address and enrollment elsewhere.
func (o options) registration() string {
	if v := o.Settings["registration"]; v != "" {
		return v
	}
	if a, err := netip.ParseAddr(o.Listen); err == nil && a.IsLoopback() {
		return "open"
	}
	return "enrollment"
}

const optionsFile = "deployment.json"

// loadOptions reads deployment.json; found is false only for an absent file.
func (s state) loadOptions() (o options, found bool, err error) {
	p := s.path(optionsFile)
	data, err := atomicfile.Read(p)
	if errors.Is(err, fs.ErrNotExist) {
		return options{}, false, nil
	}
	if err != nil {
		return options{}, true, fmt.Errorf("reading %s: %w", p, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return options{}, true, fmt.Errorf("%s: %w", p, err)
	}
	if dec.More() {
		return options{}, true, fmt.Errorf("%s: trailing data", p)
	}
	if o.Version != optionsVersion {
		return options{}, true, fmt.Errorf("%s: version %d is not supported (want %d)", p, o.Version, optionsVersion)
	}
	return o, true, nil
}

// saveOptions writes deployment.json owner-only (the state directory must exist).
func (s state) saveOptions(o options) error {
	data, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return writeSecret(s.path(optionsFile), append(data, '\n'))
}

// sortedSettings lists the setting names in order.
func (o options) sortedSettings() []string {
	names := make([]string, 0, len(o.Settings))
	for n := range o.Settings {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
