package profile

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/names"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/repoconfig"
	"github.com/ericfitz/agentmesh/internal/strictjson"
)

// Mode says where a profile's bus lives.
type Mode string

const (
	// ModeLocal calls the server in process over a SQLite file, with no
	// authentication (Decisions 35, 36).
	ModeLocal Mode = "local"
	// ModeServer talks to a remote server with a bearer token.
	ModeServer Mode = "server"
)

// Profile is one entry of config.json.
type Profile struct {
	Name              string   `json:"-"`
	Mode              Mode     `json:"mode"`
	Server            string   `json:"server,omitempty"`
	Identity          string   `json:"identity,omitempty"`
	CredentialProcess []string `json:"credential_process,omitempty"`
	SQLite            string   `json:"sqlite,omitempty"`
	// OIDC names the corporate provider a human signs in through on a server
	// profile (spec 5.3); nil: the profile has no human sign-in.
	OIDC *OIDC `json:"oidc,omitempty"`
	// InsecureHTTP lets a server URL use http to a host other than 127.0.0.1,
	// ::1 and localhost (local testing only; spec 4.10).
	InsecureHTTP bool `json:"insecure_http,omitempty"`
	// RootThumbprint pins the trust root: 43 base64url characters, the SHA-256
	// of the root certificate (spec 4.10).
	RootThumbprint string `json:"root_thumbprint,omitempty"`
	// Installation is the installation name the client expects of the server
	// (pki.ValidInstallationName).
	Installation string `json:"installation,omitempty"`
}

// OIDC is the "oidc" object of a server profile: the provider, the public
// client registered with it and the fixed loopback redirect port.
type OIDC struct {
	Issuer       string   `json:"issuer"`
	ClientID     string   `json:"client_id"`
	RedirectPort int      `json:"redirect_port"`
	Scopes       []string `json:"scopes"`
}

// Validate checks the setting's shape. The issuer is https, or http on a
// loopback host (tests): the authorization code and the PKCE verifier must not
// cross a network in cleartext.
func (o OIDC) Validate() error {
	u, err := url.Parse(o.Issuer)
	if err != nil || u.Host == "" || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("oidc.issuer %q must be an absolute https URL", RedactURL(o.Issuer))
	}
	if u.User != nil {
		return fmt.Errorf("oidc.issuer %q must not carry credentials", RedactURL(o.Issuer))
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
		return fmt.Errorf("oidc.issuer %q must use https (http is accepted only for 127.0.0.1, ::1 and localhost)", RedactURL(o.Issuer))
	}
	if o.ClientID == "" {
		return errors.New("oidc.client_id is required")
	}
	if o.RedirectPort < 1 || o.RedirectPort > 65535 {
		return fmt.Errorf("oidc.redirect_port must be between 1 and 65535, got %d", o.RedirectPort)
	}
	if len(o.Scopes) == 0 {
		return errors.New("oidc.scopes must not be empty")
	}
	for _, sc := range o.Scopes {
		if sc == "" || strings.ContainsAny(sc, " \t\r\n") {
			return fmt.Errorf("oidc.scopes entry %q must be non-empty and contain no whitespace", sc)
		}
	}
	return nil
}

// Validate checks the profile's shape. It does not normalize: Load and Save
// strip a trailing slash from Server first.
func (p Profile) Validate() error {
	switch p.Mode {
	case ModeLocal:
		if p.Server != "" {
			return errors.New("server is only valid in server mode")
		}
		if len(p.CredentialProcess) > 0 {
			return errors.New("credential_process is only valid in server mode")
		}
		if p.OIDC != nil {
			return errors.New("oidc is only valid in server mode")
		}
		if p.InsecureHTTP {
			return errors.New("insecure_http is only valid in server mode")
		}
		if p.RootThumbprint != "" {
			return errors.New("root_thumbprint is only valid in server mode")
		}
		if p.Installation != "" {
			return errors.New("installation is only valid in server mode")
		}
	case ModeServer:
		if err := validServer(p); err != nil {
			return err
		}
		if p.RootThumbprint != "" {
			if err := ValidRootThumbprint(p.RootThumbprint); err != nil {
				return err
			}
		}
		if p.Installation != "" {
			if err := pki.ValidInstallationName(p.Installation); err != nil {
				return fmt.Errorf("installation: %w", err)
			}
		}
		if p.SQLite != "" {
			return errors.New("sqlite is only valid in local mode")
		}
		if p.OIDC != nil {
			if err := p.OIDC.Validate(); err != nil {
				return err
			}
		}
	case "":
		return errors.New(`mode is required ("local" or "server")`)
	default:
		return fmt.Errorf(`mode %q must be "local" or "server"`, string(p.Mode))
	}
	for _, w := range p.CredentialProcess {
		if w == "" {
			return errors.New("credential_process must not contain an empty word")
		}
	}
	if p.Identity != "" {
		if err := names.FileNameRule(p.Identity); err != nil {
			return fmt.Errorf("identity %q: %w", p.Identity, err)
		}
	}
	return nil
}

// loopbackHost reports whether host is one of the three names for which http
// is accepted without insecure_http.
func loopbackHost(host string) bool {
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// ValidRootThumbprint checks the form of a root thumbprint: 43 base64url
// characters without padding that decode to 32 bytes.
func ValidRootThumbprint(t string) error {
	b, err := base64.RawURLEncoding.Strict().DecodeString(t)
	if err != nil || len(t) != 43 || len(b) != 32 {
		return fmt.Errorf("root_thumbprint %q must be 43 base64url characters (the SHA-256 of the root certificate, no padding)", t)
	}
	return nil
}

func validServer(p Profile) error {
	s := p.Server
	if s == "" {
		return errors.New("server is required in server mode")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("server %q must be an absolute http or https URL", RedactURL(s))
	}
	if u.User != nil {
		return fmt.Errorf("server %q must not carry credentials", RedactURL(s))
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("server %q must have no path", RedactURL(s))
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("server %q must have no query", RedactURL(s))
	}
	if u.Fragment != "" || strings.Contains(s, "#") {
		return fmt.Errorf("server %q must have no fragment", RedactURL(s))
	}
	if u.Scheme == "http" {
		if !loopbackHost(u.Hostname()) && !p.InsecureHTTP {
			return fmt.Errorf("server %q must use https (http is accepted for 127.0.0.1, ::1 and localhost, or with insecure_http: true, the flag -insecure-http, for local testing only)", RedactURL(s))
		}
	}
	return nil
}

func (p Profile) normalized() Profile {
	p.Server = strings.TrimSuffix(p.Server, "/")
	return p
}

// Config is the parsed config.json.
type Config struct {
	Path     string             `json:"-"`
	Profiles map[string]Profile `json:"profiles"`
	// TUI holds the terminal UI's settings; nil when config.json has no "tui".
	TUI *TUISettings `json:"tui,omitempty"` // pending Eric: Milestone 8 item 1
	// Hooks holds the harness hooks' settings; nil when config.json has no "hooks".
	Hooks *HookSettings `json:"hooks,omitempty"`
}

// Getenv looks name up in environ with os.Environ semantics (the last
// duplicate wins). An empty value counts as unset.
func Getenv(environ []string, name string) (string, bool) {
	val := ""
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			val = v
		}
	}
	return val, val != ""
}

// DefaultProfile is the built-in profile used when "default" is not defined.
func DefaultProfile() Profile { return Profile{Name: "default", Mode: ModeLocal} }

type configFile struct {
	Profiles map[string]Profile `json:"profiles"`
	TUI      *TUISettings       `json:"tui,omitempty"`
	Hooks    *HookSettings      `json:"hooks,omitempty"`
}

// Load reads path strictly: unknown keys, null, trailing content and an empty
// file are errors naming the path. An absent file is an empty profile map.
// Every profile is validated and has its Name set.
func Load(path string) (Config, error) {
	c := Config{Path: path, Profiles: map[string]Profile{}}
	body, err := atomicfile.Read(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return c, nil
	case err != nil:
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	case len(bytes.TrimSpace(body)) == 0:
		return Config{}, fmt.Errorf("%s: file is empty, expected a JSON object", path)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var f configFile
	if err := dec.Decode(&f); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return Config{}, fmt.Errorf("%s: must contain exactly one JSON object", path)
	}
	// A top-level null, or "profiles": null, decodes without error.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return Config{}, fmt.Errorf("%s: must be a JSON object, not null", path)
	}
	if v, ok := raw["profiles"]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return Config{}, fmt.Errorf(`%s: "profiles" must not be null`, path)
	}
	// The decoder matches member names case-insensitively and lets a
	// repeated member or profile win; both are refused.
	if err := strictjson.Check(body, reflect.TypeFor[configFile]()); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if v, ok := raw["tui"]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return Config{}, fmt.Errorf(`%s: "tui" must not be null`, path)
	}
	if f.TUI != nil {
		if err := f.TUI.Validate(); err != nil {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
		c.TUI = f.TUI
	}
	if v, ok := raw["hooks"]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return Config{}, fmt.Errorf(`%s: "hooks" must not be null`, path)
	}
	if f.Hooks != nil {
		if err := f.Hooks.Validate(); err != nil {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
		c.Hooks = f.Hooks
	}
	for name, p := range f.Profiles {
		if err := repoconfig.ValidProfileName(name); err != nil {
			return Config{}, fmt.Errorf("%s: profile %q: %w", path, name, err)
		}
		p.Name = name
		p = p.normalized()
		if err := p.Validate(); err != nil {
			return Config{}, fmt.Errorf("%s: profile %q: %w", path, name, err)
		}
		c.Profiles[name] = p
	}
	return c, nil
}

// Save writes the file: the directory 0700, the file 0600, a temp file in the
// same directory synced and renamed into place. Invalid profiles are refused
// before anything is written.
func (c Config) Save() error {
	if c.Path == "" {
		return errors.New("config path is empty")
	}
	out := configFile{Profiles: make(map[string]Profile, len(c.Profiles)), TUI: c.TUI, Hooks: c.Hooks}
	if c.TUI != nil {
		if err := c.TUI.Validate(); err != nil {
			return err
		}
	}
	if c.Hooks != nil {
		if err := c.Hooks.Validate(); err != nil {
			return err
		}
	}
	for name, p := range c.Profiles {
		if err := repoconfig.ValidProfileName(name); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
		p = p.normalized()
		if err := p.Validate(); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
		out.Profiles[name] = p
	}
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(c.Path, append(body, '\n'), 0o600)
}

// Resolve returns the named profile. An undefined "default" is the built-in
// local profile; any other undefined name is an error naming the file.
func (c Config) Resolve(name string) (Profile, error) {
	if err := repoconfig.ValidProfileName(name); err != nil {
		return Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}
	if p, ok := c.Profiles[name]; ok {
		p.Name = name
		return p, nil
	}
	if name == "default" {
		return DefaultProfile(), nil
	}
	return Profile{}, fmt.Errorf("profile %q is not defined in %s", name, c.Path)
}

// SQLitePath is the profile's sqlite setting or <dataDir>/agentmesh.sqlite.
func SQLitePath(p Profile, dataDir string) string {
	if p.SQLite != "" {
		return p.SQLite
	}
	return filepath.Join(dataDir, "agentmesh.sqlite")
}

// CredentialDir is the directory holding a profile's credential files.
func CredentialDir(configDir, profileName string) string {
	return filepath.Join(configDir, "credentials", profileName)
}

// TUIColorTheme is one named set of TUI colors. Values are not validated at
// load: the TUI warns about and replaces any it cannot use.
type TUIColorTheme struct {
	Name              string `json:"name"`
	Background        string `json:"background"`
	Text              string `json:"text"`
	Dim               string `json:"dim"`
	Timestamp         string `json:"timestamp"`
	Tag               string `json:"tag"`
	Agent             string `json:"agent"`
	User              string `json:"user"`
	Memory            string `json:"memory"`
	Tasks             string `json:"tasks"`
	Health            string `json:"health"`
	Warn              string `json:"warn"`
	Error             string `json:"error"`
	Selection         string `json:"selection"`
	SelectionInactive string `json:"selection_inactive"`
	SelectionText     string `json:"selection_text"`
	Unsaved           string `json:"unsaved"`
}

// TUISettings is the "tui" object of config.json.
type TUISettings struct {
	Theme     string            `json:"theme,omitempty"`
	Themes    []TUIColorTheme   `json:"themes,omitempty"`
	Icons     string            `json:"icons,omitempty"`
	IconMap   map[string]string `json:"icon_map,omitempty"`
	RailWidth int               `json:"rail_width,omitempty"`
}

// Validate checks the settings' shape. Color values and icon_map names are
// the TUI's to warn about.
func (s TUISettings) Validate() error {
	if s.RailWidth < 0 || s.RailWidth > 1000 {
		return fmt.Errorf("tui.rail_width must be between 0 and 1000, got %d", s.RailWidth)
	}
	switch s.Icons {
	case "", "emoji", "nerdfont", "custom":
	default:
		return fmt.Errorf("tui.icons must be emoji, nerdfont or custom, got %q", s.Icons)
	}
	seen := make(map[string]int, len(s.Themes))
	for i, t := range s.Themes {
		if t.Name == "" {
			return fmt.Errorf("tui.themes[%d].name must not be empty", i)
		}
		if j, dup := seen[t.Name]; dup {
			return fmt.Errorf("tui.themes[%d].name %q repeats tui.themes[%d]", i, t.Name, j)
		}
		seen[t.Name] = i
	}
	if s.Theme != "" && s.Theme != "default" {
		if _, ok := seen[s.Theme]; !ok {
			return fmt.Errorf("tui.theme %q is not default or the name of an entry of tui.themes", s.Theme)
		}
	}
	return nil
}

// DefaultStatusStaleMinutes is hooks.status_stale_minutes when it is unset.
const DefaultStatusStaleMinutes = 30

// HookSettings is the "hooks" object of config.json.
type HookSettings struct {
	// StatusStaleMinutes is how old a working status may get before the Stop
	// hook nudges the agent: 0 to 1440, 0 off; nil is the default, 30.
	StatusStaleMinutes *int `json:"status_stale_minutes,omitempty"`
}

// Validate checks the range of every set field.
func (s HookSettings) Validate() error {
	if m := s.StatusStaleMinutes; m != nil && (*m < 0 || *m > 1440) {
		return fmt.Errorf("hooks.status_stale_minutes must be between 0 and 1440, got %d", *m)
	}
	return nil
}

// StaleMinutes is the stale threshold in minutes; a nil receiver or an unset
// field answers the default.
func (s *HookSettings) StaleMinutes() int {
	if s == nil || s.StatusStaleMinutes == nil {
		return DefaultStatusStaleMinutes
	}
	return *s.StatusStaleMinutes
}

// SetTUIRailWidth loads the config at path, sets tui.rail_width (creating
// tui) and saves it, so profiles written meanwhile are kept. Load's errors
// are returned and nothing is written; an absent file is created holding
// only tui.
func SetTUIRailWidth(path string, width int) error {
	c, err := Load(path)
	if err != nil {
		return err
	}
	if c.TUI == nil {
		c.TUI = &TUISettings{}
	}
	c.TUI.RailWidth = width
	return c.Save()
}

// LoopbackHost reports whether host is one of the three names for which http
// is accepted without insecure_http.
func LoopbackHost(host string) bool { return loopbackHost(host) }

// RedactURL is s as an error message may show it: the whole user info, the
// query values and the fragment are gone, because a URL setting can carry a
// token in any of them (issue #44). A value that does not parse loses what
// precedes the last "@" of its authority part, or is named only as unparseable
// when no "://" shows where that part starts.
func RedactURL(s string) string {
	// An "@" in the parsed path, query or fragment may be the end of user info whose
	// password held a raw "/", "?" or "#" (RFC 3986 wants them encoded): the parse
	// then took "user:partial" for the host, so the value is treated as
	// unparseable and loses everything up to its last "@".
	if u, err := url.Parse(s); err == nil && !strings.Contains(u.Opaque, "@") &&
		!strings.Contains(u.RawQuery, "@") && !strings.Contains(u.Path, "@") &&
		!strings.Contains(u.RawPath, "@") && !strings.Contains(u.Fragment, "@") {
		u.User = nil
		if u.RawQuery != "" || u.ForceQuery {
			u.RawQuery = "..."
		}
		u.Fragment, u.RawFragment = "", ""
		if strings.Contains(s, "#") {
			return u.String() + "#..."
		}
		return u.String()
	}
	i := strings.Index(s, "://")
	if i < 0 {
		if strings.Contains(s, "@") {
			return "(an unparseable value with user info)"
		}
		return s
	}
	rest := s[i+3:]
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if j := strings.IndexAny(rest, "?#"); j >= 0 {
		rest = rest[:j] + "?..."
	}
	return s[:i+3] + rest
}
