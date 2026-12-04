package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/keyprovider"
	"github.com/ericfitz/agentmesh/internal/names"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/store"
)

// MaxTokenLifetimeSeconds is the ceiling of token_lifetime_seconds and of an
// issuer's human_token_lifetime_seconds.
const MaxTokenLifetimeSeconds = 86400

// The shutdown settings' defaults and ranges (issue #36, ADR 0010 addendum,
// Eric 2026-11-06).
const (
	DefaultShutdownDelaySeconds   = 5
	DefaultShutdownTimeoutSeconds = 20
	MaxShutdownDelaySeconds       = 60
	MaxShutdownTimeoutSeconds     = 300
)

// Issuer is one external token issuer (Decision 57, spec 5.1): a corporate
// identity provider whose tokens are exchanged for own bearers.
type Issuer struct {
	Name       string       `json:"name"` // the handle `users add -issuer` and the bindings use
	Issuer     string       `json:"issuer"`
	JWKSURI    string       `json:"jwks_uri"`
	Audience   string       `json:"audience"`
	Algorithms []string     `json:"algorithms"`
	Claims     IssuerClaims `json:"claims"`
	// HumanTokenLifetimeSeconds is the lifetime of the human bearer minted
	// for this issuer; 0 means 900.
	HumanTokenLifetimeSeconds int `json:"human_token_lifetime_seconds"`
	// TrustUnverifiedEmail skips the verified-email check for a provider that
	// never sends the claim (ADR 0002 verified email addendum); default false.
	TrustUnverifiedEmail bool `json:"trust_unverified_email"`
}

// IssuerClaims names the provider claims that carry the email, its verified
// flag, the groups and the subject; "" means the default (email,
// email_verified, groups, sub).
type IssuerClaims struct {
	Email         string `json:"email"`
	EmailVerified string `json:"email_verified"`
	Groups        string `json:"groups"`
	Subject       string `json:"subject"`
}

// Config is the server configuration (Decision 85, spec 6.5).
type Config struct {
	Listen       string `json:"listen"`
	Registration string `json:"registration"` // "", open, enrollment
	SQLite       string `json:"sqlite"`
	Postgres     string `json:"postgres"`

	Issuer               string   `json:"issuer"`
	TokenLifetimeSeconds int      `json:"token_lifetime_seconds"`
	JWKSRefreshSeconds   int      `json:"jwks_refresh_seconds"`
	Issuers              []Issuer `json:"issuers"`

	// The trust settings (ADR 0019 section 4.12): accepted here, required at
	// start by RequireTrust (Plan ruling 10), not by Validate.
	RootCertificateFile string `json:"root_certificate_file"`
	IntermediateKeyFile string `json:"intermediate_key_file"`
	IntermediateKeyURI  string `json:"intermediate_key_uri"`
	LeafValidityHours   int    `json:"leaf_validity_hours"`
	InstallationName    string `json:"installation_name"`

	DefaultACL      []ACLEntry `json:"default_acl"`
	ChannelCreation string     `json:"channel_creation"`

	ReceiptRetentionMinutes    int `json:"receipt_retention_minutes"`
	SessionRetentionHours      int `json:"session_retention_hours"`
	SendMessagesPerSecond      int `json:"send_messages_per_second"`
	SendKiBPerSecond           int `json:"send_kib_per_second"`
	MessageRetentionHours      int `json:"message_retention_hours"`
	TombstoneMinHours          int `json:"tombstone_min_hours"`
	TaskExpiryHours            int `json:"task_expiry_hours"`
	MemoryExpiryHours          int `json:"memory_expiry_hours"`
	EmptyChannelReapHours      int `json:"empty_channel_reap_hours"`
	ScopeIdleHours             int `json:"scope_idle_hours"`
	StatusHistoryCount         int `json:"status_history_count"`
	StatusOfflineHours         int `json:"status_offline_hours"`
	SessionLeaseSeconds        int `json:"session_lease_seconds"`
	LeaseSkewSeconds           int `json:"lease_skew_seconds"`
	WatchMaxSeconds            int `json:"watch_max_seconds"`
	WatchMergeSeconds          int `json:"watch_merge_seconds"`
	MaintenanceIntervalSeconds int `json:"maintenance_interval_seconds"`
	MaxMessageKiB              int `json:"max_message_kib"`
	ReceiveDefaultCount        int `json:"receive_default_count"`
	ReceiveMaxCount            int `json:"receive_max_count"`
	ResultDefaultKiB           int `json:"result_default_kib"`
	SQLiteBudgetMiB            int `json:"sqlite_budget_mib"`
	PostgresBudgetMiB          int `json:"postgres_budget_mib"`
	IdleWindowHours            int `json:"idle_window_hours"`
	CleanupFreePercent         int `json:"cleanup_free_percent"`

	EmbeddingEndpoint            string  `json:"embedding_endpoint"`
	EmbeddingModel               string  `json:"embedding_model"`
	EmbeddingAPIKeyFile          string  `json:"embedding_api_key_file"`
	EmbeddingAPIKeyEnv           string  `json:"embedding_api_key_env"`
	EmbeddingQueryTimeoutSeconds float64 `json:"embedding_query_timeout_seconds"`

	// Write inspection (issue #5): the webhook (endpoint and key) and the
	// core's settings.
	InspectionEndpoint       string  `json:"inspection_endpoint"`
	InspectionAPIKeyFile     string  `json:"inspection_api_key_file"`
	InspectionAPIKeyEnv      string  `json:"inspection_api_key_env"`
	InspectionTimeoutSeconds float64 `json:"inspection_timeout_seconds"`
	InspectionOnFailure      string  `json:"inspection_on_failure"`
	// InspectionNoticeTTLSeconds: 120 to 86400, see docs/ops/configuration.md.
	InspectionNoticeTTLSeconds int `json:"inspection_notice_ttl_seconds"`

	// The Slack bridge (Slack bridge spec 5.1). Both token files or neither.
	SlackAppTokenFile          string `json:"slack_app_token_file"`
	SlackBotTokenFile          string `json:"slack_bot_token_file"`
	SlackArchiveAfterDoneHours int    `json:"slack_archive_after_done_hours"`
	SlackMaxMessageChars       int    `json:"slack_max_message_chars"`
	SlackCanvasEnabled         bool   `json:"slack_canvas_enabled"`
	SlackCanvasCoalesceSeconds int    `json:"slack_canvas_coalesce_seconds"`

	// Shutdown (issue #36, ADR 0010 addendum): on SIGTERM or SIGINT the server
	// answers /v1/health 503 for ShutdownDelaySeconds (0: no delay), then
	// closes the listener and drains for at most ShutdownTimeoutSeconds.
	ShutdownDelaySeconds   int `json:"shutdown_delay_seconds"`
	ShutdownTimeoutSeconds int `json:"shutdown_timeout_seconds"`

	LogLevel string `json:"log_level"`
	// LogFile, when set, sends the server's log records to that file (rotated
	// by lumberjack) instead of standard output (ADR 0022).
	LogFile string `json:"log_file"`
}

// Default returns the defaults; the core values come from core.Defaults.
func Default() Config {
	d := core.Defaults()
	return Config{
		TokenLifetimeSeconds: 3600,
		JWKSRefreshSeconds:   300,

		LeafValidityHours: 168,

		ShutdownDelaySeconds:   DefaultShutdownDelaySeconds,
		ShutdownTimeoutSeconds: DefaultShutdownTimeoutSeconds,

		DefaultACL:      shippedDefault(),
		ChannelCreation: d.ChannelCreation,
		LogLevel:        "info",

		SlackArchiveAfterDoneHours: 168,
		SlackMaxMessageChars:       3000,
		SlackCanvasEnabled:         true,
		SlackCanvasCoalesceSeconds: 30,

		ReceiptRetentionMinutes:      d.ReceiptRetentionMinutes,
		SessionRetentionHours:        d.SessionRetentionHours,
		SendMessagesPerSecond:        d.SendMessagesPerSecond,
		SendKiBPerSecond:             d.SendKiBPerSecond,
		MessageRetentionHours:        d.MessageRetentionHours,
		TombstoneMinHours:            d.TombstoneMinHours,
		TaskExpiryHours:              d.TaskExpiryHours,
		MemoryExpiryHours:            d.MemoryExpiryHours,
		EmptyChannelReapHours:        d.EmptyChannelReapHours,
		ScopeIdleHours:               d.ScopeIdleHours,
		StatusHistoryCount:           d.StatusHistoryCount,
		StatusOfflineHours:           d.StatusOfflineHours,
		SessionLeaseSeconds:          d.SessionLeaseSeconds,
		LeaseSkewSeconds:             d.LeaseSkewSeconds,
		WatchMaxSeconds:              d.WatchMaxSeconds,
		WatchMergeSeconds:            d.WatchMergeSeconds,
		MaintenanceIntervalSeconds:   d.MaintenanceIntervalSeconds,
		MaxMessageKiB:                d.MaxMessageKiB,
		ReceiveDefaultCount:          d.ReceiveDefaultCount,
		ReceiveMaxCount:              d.ReceiveMaxCount,
		ResultDefaultKiB:             d.ResultDefaultKiB,
		SQLiteBudgetMiB:              d.SQLiteBudgetMiB,
		PostgresBudgetMiB:            d.PostgresBudgetMiB,
		IdleWindowHours:              d.IdleWindowHours,
		CleanupFreePercent:           d.CleanupFreePercent,
		EmbeddingQueryTimeoutSeconds: d.EmbeddingQueryTimeoutSeconds,
		InspectionTimeoutSeconds:     d.InspectionTimeoutSeconds,
		InspectionOnFailure:          d.InspectionOnFailure,
		InspectionNoticeTTLSeconds:   d.InspectionNoticeTTLSeconds,
	}
}

// fields maps each json name to its struct field index, in struct order.
func fields() (names []string, index map[string]int) {
	t := reflect.TypeFor[Config]()
	index = make(map[string]int, t.NumField())
	for i := range t.NumField() {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		names = append(names, name)
		index[name] = i
	}
	return names, index
}

// Settings lists every json setting name in struct order.
func Settings() []string {
	names, _ := fields()
	return names
}

// Core maps the configuration onto core.Config. DefaultACL is nil when the
// list equals the shipped default, so store.DefaultACL applies unchanged.
func (c Config) Core() (core.Config, error) {
	if err := ValidateDefaultACL(c.DefaultACL); err != nil {
		return core.Config{}, err
	}
	cc := core.Config{
		SessionLeaseSeconds:          c.SessionLeaseSeconds,
		LeaseSkewSeconds:             c.LeaseSkewSeconds,
		SessionRetentionHours:        c.SessionRetentionHours,
		WatchMaxSeconds:              c.WatchMaxSeconds,
		WatchMergeSeconds:            c.WatchMergeSeconds,
		MaintenanceIntervalSeconds:   c.MaintenanceIntervalSeconds,
		ChannelCreation:              c.ChannelCreation,
		MessageRetentionHours:        c.MessageRetentionHours,
		TombstoneMinHours:            c.TombstoneMinHours,
		TaskExpiryHours:              c.TaskExpiryHours,
		MemoryExpiryHours:            c.MemoryExpiryHours,
		EmptyChannelReapHours:        c.EmptyChannelReapHours,
		ScopeIdleHours:               c.ScopeIdleHours,
		StatusHistoryCount:           c.StatusHistoryCount,
		StatusOfflineHours:           c.StatusOfflineHours,
		ReceiptRetentionMinutes:      c.ReceiptRetentionMinutes,
		MaxMessageKiB:                c.MaxMessageKiB,
		SendMessagesPerSecond:        c.SendMessagesPerSecond,
		SendKiBPerSecond:             c.SendKiBPerSecond,
		ReceiveDefaultCount:          c.ReceiveDefaultCount,
		ReceiveMaxCount:              c.ReceiveMaxCount,
		ResultDefaultKiB:             c.ResultDefaultKiB,
		SQLiteBudgetMiB:              c.SQLiteBudgetMiB,
		PostgresBudgetMiB:            c.PostgresBudgetMiB,
		IdleWindowHours:              c.IdleWindowHours,
		CleanupFreePercent:           c.CleanupFreePercent,
		EmbeddingModel:               c.EmbeddingModel,
		EmbeddingQueryTimeoutSeconds: c.EmbeddingQueryTimeoutSeconds,
		InspectionTimeoutSeconds:     c.InspectionTimeoutSeconds,
		InspectionOnFailure:          c.InspectionOnFailure,
		InspectionNoticeTTLSeconds:   c.InspectionNoticeTTLSeconds,
	}
	if !IsShippedDefault(c.DefaultACL) {
		cc.DefaultACL = DefaultACLFunc(c.DefaultACL)
	}
	return cc, nil
}

// Validate checks the whole configuration. It never requires Listen.
func (c Config) Validate() error {
	if (c.SQLite == "") == (c.Postgres == "") {
		return errors.New("exactly one of sqlite or postgres is required")
	}
	switch c.Registration {
	case "", "open", "enrollment":
	default:
		return fmt.Errorf("registration must be open or enrollment, got %q", c.Registration)
	}
	if c.Issuer != "" {
		u, err := url.Parse(c.Issuer)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(c.Issuer, "?#") {
			return fmt.Errorf("issuer must be an absolute http or https URL without path, query, fragment or trailing slash, got %s", safeURL(c.Issuer))
		}
	}
	if c.TokenLifetimeSeconds < 1 || c.TokenLifetimeSeconds > MaxTokenLifetimeSeconds {
		return fmt.Errorf("token_lifetime_seconds must be between 1 and %d, got %d", MaxTokenLifetimeSeconds, c.TokenLifetimeSeconds)
	}
	if err := c.checkHalfLeaf("token_lifetime_seconds", c.TokenLifetimeSeconds); err != nil {
		return err
	}
	if err := c.validateTrust(); err != nil {
		return err
	}
	if c.JWKSRefreshSeconds < 10 || c.JWKSRefreshSeconds > 86400 {
		return fmt.Errorf("jwks_refresh_seconds must be between 10 and 86400, got %d", c.JWKSRefreshSeconds)
	}
	// The Verifier accepts only the own issuer's tokens, and the token
	// endpoint picks the entry by exact iss, so an entry equal to the own
	// issuer or to another entry would be ambiguous or unreachable.
	// An unset Issuer is the bound address, known only at Run.
	first := map[string]int{}
	names := map[string]int{}
	for i, is := range c.Issuers {
		if err := validateIssuer(is); err != nil {
			return fmt.Errorf("issuers: entry %d: %w", i, err)
		}
		if err := c.checkHalfLeaf("human_token_lifetime_seconds", is.humanLifetimeSeconds()); err != nil {
			return fmt.Errorf("issuers: entry %d: %w", i, err)
		}
		if c.Issuer != "" && is.Issuer == c.Issuer {
			return fmt.Errorf("issuers: entry %d: issuer %q is the server's own issuer", i, is.Issuer)
		}
		if j, ok := first[is.Issuer]; ok {
			return fmt.Errorf("issuers: entry %d: issuer %q repeats entry %d", i, is.Issuer, j)
		}
		first[is.Issuer] = i
		if j, ok := names[is.Name]; ok {
			return fmt.Errorf("issuers: entry %d: name %q repeats entry %d", i, is.Name, j)
		}
		names[is.Name] = i
	}
	cc, err := c.Core()
	if err != nil {
		return err
	}
	if err := cc.Validate(); err != nil {
		return err
	}
	if c.ShutdownDelaySeconds < 0 || c.ShutdownDelaySeconds > MaxShutdownDelaySeconds {
		return fmt.Errorf("shutdown_delay_seconds must be between 0 and %d, got %d", MaxShutdownDelaySeconds, c.ShutdownDelaySeconds)
	}
	if c.ShutdownTimeoutSeconds < 1 || c.ShutdownTimeoutSeconds > MaxShutdownTimeoutSeconds {
		return fmt.Errorf("shutdown_timeout_seconds must be between 1 and %d, got %d", MaxShutdownTimeoutSeconds, c.ShutdownTimeoutSeconds)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level must be one of debug, info, warn, error, got %q", c.LogLevel)
	}
	if c.EmbeddingEndpoint != "" {
		if c.EmbeddingModel == "" {
			return errors.New("embedding_model is required when embedding_endpoint is set")
		}
		if !absoluteURL(c.EmbeddingEndpoint) {
			return fmt.Errorf("embedding_endpoint: must be an absolute URL with scheme and host, got %s", safeURL(c.EmbeddingEndpoint))
		}
	}
	if c.EmbeddingAPIKeyFile != "" && c.EmbeddingAPIKeyEnv != "" {
		return errors.New("at most one of embedding_api_key_file and embedding_api_key_env may be set")
	}
	if c.InspectionAPIKeyFile != "" && c.InspectionAPIKeyEnv != "" {
		return errors.New("at most one of inspection_api_key_file and inspection_api_key_env may be set")
	}
	if c.InspectionEndpoint == "" {
		// open note: write-inspection 6 (a credential with nowhere to go is refused)
		if c.InspectionAPIKeyFile != "" || c.InspectionAPIKeyEnv != "" {
			return errors.New("inspection_api_key_file and inspection_api_key_env need inspection_endpoint")
		}
	} else if err := validateInspectionEndpoint(c.InspectionEndpoint); err != nil {
		return err
	}
	if (c.SlackAppTokenFile == "") != (c.SlackBotTokenFile == "") {
		return errors.New("slack_app_token_file and slack_bot_token_file must be set together")
	}
	if c.SlackArchiveAfterDoneHours < 1 || c.SlackArchiveAfterDoneHours > 8760 {
		return fmt.Errorf("slack_archive_after_done_hours must be between 1 and 8760, got %d", c.SlackArchiveAfterDoneHours)
	}
	if c.SlackMaxMessageChars < 200 || c.SlackMaxMessageChars > 3000 {
		return fmt.Errorf("slack_max_message_chars must be between 200 and 3000, got %d", c.SlackMaxMessageChars)
	}
	if c.SlackCanvasCoalesceSeconds < 5 || c.SlackCanvasCoalesceSeconds > 600 {
		return fmt.Errorf("slack_canvas_coalesce_seconds must be between 5 and 600, got %d", c.SlackCanvasCoalesceSeconds)
	}
	return nil
}

// Warnings lists what Validate accepts but an operator should see: an
// external issuer whose jwks_uri is plain http on a host other than loopback
// (an on-path attacker can substitute the key set). The spec states no
// transport rule for jwks_uri, so it is not refused.
func (c Config) Warnings() []string {
	var w []string
	for i, is := range c.Issuers {
		if is.TrustUnverifiedEmail {
			w = append(w, fmt.Sprintf("issuers: entry %d (%q): trust_unverified_email is true; tokens whose email the provider has not verified are accepted, so anyone who can register that email at the provider can claim its users entry", i, is.Name))
		}
		u, err := url.Parse(is.JWKSURI)
		if err != nil || !strings.EqualFold(u.Scheme, "http") || loopbackHost(u.Hostname()) {
			continue
		}
		w = append(w, fmt.Sprintf("issuers: entry %d: jwks_uri %q is plain http on a non-loopback host; anyone on the path can substitute the key set (use https)", i, safeURL(is.JWKSURI)))
	}
	return w
}

// validateInspectionEndpoint applies the rule of the profile oidc.issuer
// setting: an absolute https URL, or http on a loopback host, and no
// credentials in the URL (the key settings carry the bearer). An error never
// echoes a URL that carries or may carry credentials.
func validateInspectionEndpoint(ep string) error {
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("inspection_endpoint must be https, or http on a loopback host, got %s", safeURL(ep))
	}
	if u.User != nil {
		return errors.New("inspection_endpoint must not carry credentials in the URL; use inspection_api_key_file or inspection_api_key_env")
	}
	if u.Hostname() == "" || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") ||
		(u.Scheme == "http" && !loopbackHost(u.Hostname())) {
		return fmt.Errorf("inspection_endpoint must be https, or http on a loopback host, got %s", safeURL(ep))
	}
	return nil
}

// safeURL names a URL setting's value in an error by scheme and host only: the
// path, query string and userinfo may carry a secret. A value that does not
// parse, or has no scheme and host, is shown as "(not an absolute URL)".
func safeURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "(not an absolute URL)"
	}
	return u.Scheme + "://" + u.Host
}

func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func absoluteURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme != "" && u.Host != ""
}

func validateIssuer(is Issuer) error {
	if is.Name == "" {
		return errors.New("name is required")
	}
	if err := names.NameRule(is.Name); err != nil {
		return fmt.Errorf("name %q %s", is.Name, err)
	}
	if store.ReservedIdentity(is.Name) {
		return fmt.Errorf("name %q is reserved", is.Name)
	}
	if !absoluteURL(is.Issuer) {
		return fmt.Errorf("issuer must be an absolute URL, got %s", safeURL(is.Issuer))
	}
	if !absoluteURL(is.JWKSURI) {
		return fmt.Errorf("jwks_uri must be an absolute URL, got %s", safeURL(is.JWKSURI))
	}
	if is.Audience == "" {
		return errors.New("audience is required")
	}
	for _, a := range is.Algorithms {
		if !slices.Contains([]string{"EdDSA", "ES256", "RS256"}, a) {
			return fmt.Errorf("algorithm %q is not one of EdDSA, ES256, RS256", a)
		}
	}
	if is.HumanTokenLifetimeSeconds < 0 || is.HumanTokenLifetimeSeconds > MaxTokenLifetimeSeconds {
		return fmt.Errorf("human_token_lifetime_seconds must be 0 (the default, 900) or between 1 and %d, got %d", MaxTokenLifetimeSeconds, is.HumanTokenLifetimeSeconds)
	}
	return nil
}

// humanLifetimeSeconds is the lifetime of the human bearer: 900 when unset.
func (is Issuer) humanLifetimeSeconds() int {
	if is.HumanTokenLifetimeSeconds == 0 {
		return 900
	}
	return is.HumanTokenLifetimeSeconds
}

// LeafValidity is the validity of a server leaf certificate.
func (c Config) LeafValidity() time.Duration {
	return time.Duration(c.LeafValidityHours) * time.Hour
}

// checkHalfLeaf refuses a bearer lifetime above W/2 in seconds (spec 4.6, 4.7),
// where W is the leaf validity. A leaf hours value outside its range is
// reported by validateTrust, so it is skipped here.
func (c Config) checkHalfLeaf(name string, seconds int) error {
	if c.LeafValidityHours < 2 || c.LeafValidityHours > 720 {
		return nil
	}
	if half := c.LeafValidityHours * 1800; seconds > half {
		return fmt.Errorf("%s %d is more than half of leaf_validity_hours %d (%d seconds)", name, seconds, c.LeafValidityHours, half)
	}
	return nil
}

// validateTrust checks the trust settings that are set; RequireTrust checks
// that the ones a server needs are there.
func (c Config) validateTrust() error {
	if c.LeafValidityHours < 2 || c.LeafValidityHours > 720 {
		return fmt.Errorf("leaf_validity_hours must be between 2 and 720, got %d", c.LeafValidityHours)
	}
	if c.InstallationName != "" {
		if err := pki.ValidInstallationName(c.InstallationName); err != nil {
			return fmt.Errorf("installation_name: %w", err)
		}
	}
	if c.IntermediateKeyURI != "" {
		scheme, err := keyprovider.SchemeOf(c.IntermediateKeyURI)
		if err != nil || scheme == "" {
			if err == nil {
				err = errors.New("key URI has no scheme")
			}
			return fmt.Errorf("intermediate_key_uri (key %q): %w", keyprovider.KeyName(c.IntermediateKeyURI), err)
		}
	}
	if c.IntermediateKeyFile != "" && c.IntermediateKeyURI != "" {
		return errors.New("at most one of intermediate_key_file and intermediate_key_uri may be set")
	}
	return nil
}

// RequireTrust is nil when the trust settings a server needs are all there:
// root_certificate_file, installation_name and exactly one of
// intermediate_key_file and intermediate_key_uri (Plan ruling 10).
func (c Config) RequireTrust() error {
	if c.RootCertificateFile == "" {
		return errors.New("root_certificate_file is required")
	}
	if c.InstallationName == "" {
		return errors.New("installation_name is required")
	}
	switch {
	case c.IntermediateKeyFile == "" && c.IntermediateKeyURI == "":
		return errors.New("one of intermediate_key_file and intermediate_key_uri is required")
	case c.IntermediateKeyFile != "" && c.IntermediateKeyURI != "":
		return errors.New("only one of intermediate_key_file and intermediate_key_uri may be set")
	}
	return nil
}
