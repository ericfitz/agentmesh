//go:build apitest

package cross

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// logRecords returns the instance's log lines that decode as JSON objects.
func logRecords(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// clearSettings empties the shared settings the run's earlier tests recorded,
// so what a test records is the first record.
func clearSettings(t *testing.T) {
	t.Helper()
	e, err := apitest.Engine()
	if err != nil {
		t.Fatal(err)
	}
	env, ok := storetest.EnvOf(e)
	if !ok {
		t.Fatalf("no %s run", e)
	}
	if _, err := env.OwnerStore().SQL().ExecContext(t.Context(), "DELETE FROM shared_settings"); err != nil {
		t.Fatal(env.OwnerStore().Describe("clear shared settings", err))
	}
}

// settingLines are the records at level that name setting.
func settingLines(recs []map[string]any, level, setting string) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["level"] == level && r["setting"] == setting {
			out = append(out, r)
		}
	}
	return out
}

// differing starts a pair whose first instance gets one and second the other
// setting; mods run once per instance, in start order.
func differing(first, second func(*config.Config)) func(*config.Config) {
	n := 0
	return func(c *config.Config) {
		n++
		if n == 1 {
			first(c)
		} else {
			second(c)
		}
	}
}

func TestRule_identity_10_SharedAcrossReplicas(t *testing.T) {
	t.Run("inboxes", func(t *testing.T) {
		clearSettings(t)
		a, b := apitest.StartRealPair(t, differing(
			func(c *config.Config) { c.InboxesEnabled = true },
			func(c *config.Config) { c.InboxesEnabled = false }))
		if got := settingLines(logRecords(t, a.LogText()), "error", "inboxes"); len(got) != 0 {
			t.Errorf("the first replica logged %v", got)
		}
		got := settingLines(logRecords(t, b.LogText()), "error", "inboxes")
		if len(got) != 1 || got[0]["audit"] != true || got[0]["recorded"] != "enabled" || got[0]["mine"] != "disabled" {
			t.Fatalf("the second replica's lines: %v", got)
		}
		if other := settingLines(logRecords(t, b.LogText()), "error", "registration"); len(other) != 0 {
			t.Errorf("registration did not differ but logged %v", other)
		}
		if status, _ := b.Do(t, "GET", "/livez", nil, nil); status != 200 {
			t.Errorf("the second replica does not serve: /livez %d", status)
		}
	})
	t.Run("registration", func(t *testing.T) {
		clearSettings(t)
		_, b := apitest.StartRealPair(t, differing(
			func(c *config.Config) { c.Registration = config.RegistrationOpen },
			func(c *config.Config) { c.Registration = config.RegistrationEnrollment }))
		got := settingLines(logRecords(t, b.LogText()), "error", "registration")
		if len(got) != 1 || got[0]["audit"] != true || got[0]["recorded"] != "open" || got[0]["mine"] != "enrollment" {
			t.Fatalf("the second replica's lines: %v", got)
		}
		if status, _ := b.Do(t, "GET", "/livez", nil, nil); status != 200 {
			t.Errorf("the second replica does not serve: /livez %d", status)
		}
	})
	t.Run("the same settings log nothing", func(t *testing.T) {
		clearSettings(t)
		a, b := apitest.StartRealPair(t)
		for _, in := range []*apitest.Instance{a, b} {
			for _, r := range logRecords(t, in.LogText()) {
				if r["level"] == "error" && r["audit"] == true {
					t.Errorf("an audit error line: %v", r)
				}
			}
		}
	})
}

func TestRule_identity_10_ExplicitOpenWarns(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, c := range []struct {
		name string
		mod  func(*config.Config)
		warn string // "" for none; else the respect the line names
	}{
		{"a public origin", func(c *config.Config) { c.PublicBaseURL = "https://mesh.example" }, "public_base_url"},
		{"trusted proxies", func(c *config.Config) { c.TrustedProxies = proxies }, "trusted_proxies"},
		{"0.0.0.0", func(c *config.Config) { c.Listen = "0.0.0.0:8420"; c.PublicBaseURL = "http://127.0.0.1:8420" }, "listen"},
		{"purely local", func(*config.Config) {}, ""},
		{"defaulted open", func(c *config.Config) { c.Registration = "" }, ""},
		{"enrollment with a public origin", func(c *config.Config) {
			c.Registration = config.RegistrationEnrollment
			c.PublicBaseURL = "https://mesh.example"
			c.TrustedProxies = proxies
			c.Listen = "0.0.0.0:8420"
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			clearSettings(t)
			in := apitest.StartReal(t, c.mod)
			var warns []map[string]any
			for _, r := range logRecords(t, in.LogText()) {
				// Only settings count: a slow database may warn as well.
				if r["level"] == "warn" && r["setting"] != nil {
					warns = append(warns, r)
				}
			}
			if c.warn == "" {
				if len(warns) != 0 {
					t.Errorf("warn lines on a server that needs none: %v", warns)
				}
				return
			}
			if len(warns) != 1 || warns[0]["setting"] != "registration" || !strings.Contains(fmt.Sprint(warns[0]["not_local"]), c.warn) {
				t.Errorf("warn lines: %v, want one naming registration and %s", warns, c.warn)
			}
		})
	}
}
