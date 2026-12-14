//go:build apitest

package identity

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/wire"
)

func writeBootstrapFixture(t *testing.T, yamlBody string, secrets map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, val := range secrets {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(val+"\n"), 0o600); err != nil {
			t.Fatalf("write secret file %s: %v", name, err)
		}
		yamlBody = strings.ReplaceAll(yamlBody, "$"+name, p)
	}
	path := filepath.Join(dir, "bootstrap.yaml")
	if err := os.WriteFile(path, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write bootstrap file: %v", err)
	}
	return path
}

func clearLiveAdmins(t *testing.T, db *store.DB) {
	t.Helper()
	d := db.Dialect()
	p := d.Placeholder
	if err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "DELETE FROM admin_refs"); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), "UPDATE identities SET admin = "+p(1)+" WHERE admin = "+p(2), d.Bool(false), d.Bool(true)) //nolint:gosec // dialect placeholders only; values are bound
		return err
	}); err != nil {
		t.Fatalf("clear live admins: %v", err)
	}
}

func startInstanceOnSameDB(t *testing.T, env *storetest.Env, bootPath string) (*apitest.Instance, string) {
	t.Helper()
	// Run wire.Build + wire.RunSteps directly against env's shared schema to
	// simulate repeated server starts on the same database.
	db, err := store.Open(t.Context(), env.Config)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var buf bytes.Buffer
	log := middleware.NewLogger(&buf, slog.LevelInfo)
	cfg := config.Config{
		Listen:               "127.0.0.1:8420",
		Registration:         config.RegistrationOpen,
		InboxesEnabled:       true,
		ChannelCreationOpen:  true,
		AgentTokenLifetime:   time.Hour,
		SessionLease:         time.Minute,
		SessionRetention:     24 * time.Hour,
		WatchMax:             50 * time.Second,
		CatchupMaxAge:        24 * time.Hour,
		CatchupMaxMessages:   100,
		IdempotencyRetention: 24 * time.Hour,
		BootstrapFile:        bootPath,
	}
	app, err := wire.Build(cfg, db, log, nil)
	if err != nil {
		t.Fatalf("wire.Build: %v", err)
	}
	if err := wire.RunSteps(t.Context(), app.Steps); err != nil {
		t.Fatalf("wire.RunSteps: %v", err)
	}
	return nil, buf.String()
}

func TestRule_identity_61_AppliedBeforeRequests(t *testing.T) {
	const rawSecret = "amsec_bootstrap_secret_value_for_first_request_0001" //nolint:gosec // test fixture secret
	boot := writeBootstrapFixture(t, `version: 1
identities:
  - name: boot-agent
    kind: agent
    secret_file: $agent.secret
admins:
  - identity: boot-agent
`, map[string]string{"agent.secret": rawSecret})

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})

	// First request immediately obtains a token with the declared agent's secret.
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape("boot-agent")+":"+url.QueryEscape(rawSecret)))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, in.URL+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", basic)
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token status = %d %s, want 200", resp.StatusCode, raw)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		t.Fatalf("unmarshal token: %v (%s)", err, raw)
	}
	if !strings.HasPrefix(tok.AccessToken, "amtok_") || tok.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tok)
	}
	if strings.Contains(in.LogText(), rawSecret) {
		t.Fatal("bootstrap logs leaked secret_file value")
	}
}

func TestRule_identity_65_ConflictFailsStart(t *testing.T) {
	in := apitest.StartReal(t)

	// Pre-create an identity outside the bootstrap file so the bootstrap apply conflicts.
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:   "taken-before-boot",
			Method: "client_secret_basic",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	boot := writeBootstrapFixture(t, `version: 1
identities:
  - name: taken-before-boot
    kind: agent
`, nil)

	var buf bytes.Buffer
	log := middleware.NewLogger(&buf, slog.LevelInfo)
	cfg := config.Config{
		Listen:               "127.0.0.1:8420",
		Registration:         config.RegistrationOpen,
		InboxesEnabled:       true,
		ChannelCreationOpen:  true,
		AgentTokenLifetime:   time.Hour,
		SessionLease:         time.Minute,
		SessionRetention:     24 * time.Hour,
		WatchMax:             50 * time.Second,
		CatchupMaxAge:        24 * time.Hour,
		CatchupMaxMessages:   100,
		IdempotencyRetention: 24 * time.Hour,
		BootstrapFile:        boot,
	}
	app, err := wire.Build(cfg, in.Store, log, nil)
	if err != nil {
		t.Fatalf("wire.Build: %v", err)
	}
	err = wire.RunSteps(t.Context(), app.Steps)
	if err == nil {
		t.Fatal("expected start steps to fail on bootstrap conflict, got nil")
	}
	if !strings.Contains(err.Error(), "identities[taken-before-boot]") || !strings.Contains(err.Error(), boot) {
		t.Fatalf("conflict error = %q, want entry name and file label %q", err.Error(), boot)
	}
	if strings.Contains(buf.String(), "no administrator exists") {
		t.Fatalf("later start step ran despite bootstrap conflict: %s", buf.String())
	}
}

func TestRule_identity_66_NoAdminWarning(t *testing.T) {
	in := apitest.StartReal(t)
	clearLiveAdmins(t, in.Store)

	// Start 1 with no administrator: logs "no administrator exists" at warn.
	_, logs1 := startInstanceOnSameDB(t, in.Env, "")
	if !strings.Contains(logs1, `"level":"warn"`) || !strings.Contains(logs1, `"no administrator exists"`) {
		t.Fatalf("start 1 missing no-admin warning: %s", logs1)
	}

	// Start 2 on the same database (still no admin): logs the warning again.
	_, logs2 := startInstanceOnSameDB(t, in.Env, "")
	if !strings.Contains(logs2, `"level":"warn"`) || !strings.Contains(logs2, `"no administrator exists"`) {
		t.Fatalf("start 2 missing no-admin warning: %s", logs2)
	}

	// Start 3 with a bootstrap file declaring an administrator: warning is absent.
	boot := writeBootstrapFixture(t, `version: 1
identities:
  - name: first-admin
    kind: agent
admins:
  - identity: first-admin
`, nil)
	_, logs3 := startInstanceOnSameDB(t, in.Env, boot)
	if strings.Contains(logs3, `"no administrator exists"`) {
		t.Fatalf("start 3 unexpectedly logged no-admin warning: %s", logs3)
	}

	// Retire that only administrator -> Start 4 counts retired admin as none and warns again.
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE name = "+p(1), "first-admin"); err != nil { //nolint:gosec // dialect text and placeholder only; name is bound
		t.Fatal(err)
	}
	_, logs4 := startInstanceOnSameDB(t, in.Env, "")
	if !strings.Contains(logs4, `"level":"warn"`) || !strings.Contains(logs4, `"no administrator exists"`) {
		t.Fatalf("start 4 with only retired admin missing no-admin warning: %s", logs4)
	}
}

func TestRule_identity_68_AdminReferenceReAdded_API(t *testing.T) {
	boot := writeBootstrapFixture(t, `version: 1
identities:
  - name: boot-adm
    kind: agent
admins:
  - identity: boot-adm
`, nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	if strings.Contains(in.LogText(), "bootstrap re-added administrator reference") {
		t.Fatalf("first apply unexpectedly logged re-add warning: %s", in.LogText())
	}

	// Second start with reference still in place logs no re-add warning.
	_, logsClean := startInstanceOnSameDB(t, in.Env, boot)
	if strings.Contains(logsClean, "bootstrap re-added administrator reference") {
		t.Fatalf("unchanged apply logged re-add warning: %s", logsClean)
	}

	// Remove administrator reference via host RemoveAdmin.
	p := in.Store.Dialect().Placeholder
	var admID int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), "boot-adm").Scan(&admID); err != nil {
		t.Fatal(err)
	}
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		return ids.RemoveAdmin(t.Context(), tx, admID, true)
	}); err != nil {
		t.Fatal(err)
	}

	// Next start re-adds the reference and writes a warn audit line naming admins[boot-adm].
	_, logsReadd := startInstanceOnSameDB(t, in.Env, boot)
	if !strings.Contains(logsReadd, `"level":"warn"`) ||
		!strings.Contains(logsReadd, `"audit":true`) ||
		!strings.Contains(logsReadd, `"admins[boot-adm]"`) ||
		!strings.Contains(logsReadd, fmt.Sprintf(`"label":%q`, boot)) {
		t.Fatalf("re-add start missing expected warn audit line: %s", logsReadd)
	}

	// Third start after re-add logs no re-add warning.
	_, logsAfter := startInstanceOnSameDB(t, in.Env, boot)
	if strings.Contains(logsAfter, "bootstrap re-added administrator reference") {
		t.Fatalf("start after re-add logged re-add warning again: %s", logsAfter)
	}
}

func TestBootstrap_AdminReferenceOfRetiredIdentity_API(t *testing.T) {
	boot := writeBootstrapFixture(t, `version: 1
identities:
  - name: retiring-adm
    kind: agent
admins:
  - identity: retiring-adm
`, nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})

	// Clear any live admins left by earlier tests in the shared schema, then
	// retire the bound admin directly so zero live administrators remain.
	clearLiveAdmins(t, in.Store)
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE name = "+p(1), "retiring-adm"); err != nil { //nolint:gosec // dialect text and placeholder only; name is bound
		t.Fatal(err)
	}

	// Next start skips the retired admin reference with a warn audit line, logs
	// "no administrator exists", and opens the listener without error.
	in2 := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	logs := in2.LogText()
	if !strings.Contains(logs, `"level":"warn"`) ||
		!strings.Contains(logs, `"audit":true`) ||
		!strings.Contains(logs, `"admins[retiring-adm]"`) ||
		!strings.Contains(logs, `"no administrator exists"`) {
		t.Fatalf("retired admin start missing expected warnings: %s", logs)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, in2.URL+"/v1/info", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := in2.Client.Do(req)
	if err != nil {
		t.Fatalf("listener did not accept after skipped retired admin: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/info = %d, want 200", resp.StatusCode)
	}
}

func TestRule_log_05_BootstrapApply(t *testing.T) {
	boot := writeBootstrapFixture(t, `version: 1
scopes:
  - name: ops-scope
identities:
  - name: audit-admin
    kind: agent
admins:
  - identity: audit-admin
`, nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	logs := in.LogText()
	for _, want := range []string{
		`"audit":true`,
		fmt.Sprintf(`"label":%q`, boot),
		`"bootstrap applied"`,
		`"scope ops-scope"`,
		`"identity audit-admin"`,
		`"admin audit-admin"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("bootstrap audit log missing %s:\n%s", want, logs)
		}
	}
}
