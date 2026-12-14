//go:build apitest

package identity

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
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

func parseLogLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(logs, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func hasLogLine(t *testing.T, logs string, want map[string]any) bool {
	t.Helper()
	for _, rec := range parseLogLines(t, logs) {
		match := true
		for k, v := range want {
			got, ok := rec[k]
			if !ok || fmt.Sprint(got) != fmt.Sprint(v) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// withZeroLiveAdmins temporarily clears administrator flags and admin_refs on
// pre-existing live admins in the package's shared schema for tests that must
// observe LiveAdminCount == 0, restoring those exact rows in t.Cleanup so other
// tests in the run are undisturbed.
func withZeroLiveAdmins(t *testing.T, db *store.DB) {
	t.Helper()
	d := db.Dialect()
	p := d.Placeholder

	var (
		savedFlagIDs []int64
		savedRefIDs  []int64
	)
	if err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		readIDs := func(q string, args ...any) ([]int64, error) {
			rows, err := tx.QueryContext(t.Context(), q, args...)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var ids []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return nil, err
				}
				ids = append(ids, id)
			}
			return ids, rows.Err()
		}
		var err error
		savedFlagIDs, err = readIDs("SELECT id FROM identities WHERE admin = "+p(1)+" AND retired_at IS NULL", d.Bool(true))
		if err != nil {
			return err
		}
		savedRefIDs, err = readIDs("SELECT identity_id FROM admin_refs")
		if err != nil {
			return err
		}
		for _, id := range savedRefIDs {
			if _, err := tx.ExecContext(t.Context(), "DELETE FROM admin_refs WHERE identity_id = "+p(1), id); err != nil { //nolint:gosec // dialect placeholder only; id is bound
				return err
			}
		}
		for _, id := range savedFlagIDs {
			if _, err := tx.ExecContext(t.Context(), "UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), d.Bool(false), id); err != nil { //nolint:gosec // dialect placeholders only; values are bound
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("withZeroLiveAdmins: %v", err)
	}

	t.Cleanup(func() {
		ctx := context.Background()
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			for _, id := range savedFlagIDs {
				if _, err := tx.ExecContext(ctx, "UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), d.Bool(true), id); err != nil { //nolint:gosec // dialect placeholders only; values are bound
					return err
				}
			}
			for _, id := range savedRefIDs {
				var count int
				if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), id).Scan(&count); err != nil {
					return err
				}
				if count == 0 {
					if _, err := tx.ExecContext(ctx, "INSERT INTO admin_refs (identity_id, created_at) VALUES ("+p(1)+", "+d.Now()+")", id); err != nil { //nolint:gosec // dialect text and placeholder only; id is bound
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Errorf("restore live admins in cleanup: %v", err)
		}
	})
}

func runStartStepsOnSameDB(t *testing.T, env *storetest.Env, bootPath string) string {
	t.Helper()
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
	return buf.String()
}

func TestRule_identity_61_AppliedBeforeRequests(t *testing.T) {
	seed := apitest.StartReal(t)
	agentName := seed.Env.Unique("boot-agent")
	const rawSecret = "amsec_bootstrap_secret_value_for_first_request_0001" //nolint:gosec // test fixture secret
	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
    secret_file: $agent.secret
admins:
  - identity: %s
`, agentName, agentName), map[string]string{"agent.secret": rawSecret})

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})

	// First request immediately obtains a token with the declared agent's secret.
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(agentName)+":"+url.QueryEscape(rawSecret)))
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
	takenName := in.Env.Unique("taken-boot")

	// Pre-create an identity outside the bootstrap file so the bootstrap apply conflicts.
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:   takenName,
			Method: "client_secret_basic",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
`, takenName), nil)

	// Start through the real apitest startup path; it must fail naming the
	// conflicting entry and file label, and the listener must never accept.
	gotIn, addr, err := apitest.TryStartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	if err == nil || gotIn != nil {
		t.Fatalf("TryStartReal unexpectedly succeeded (in=%v, err=%v)", gotIn, err)
	}
	if !strings.Contains(err.Error(), "identities["+takenName+"]") || !strings.Contains(err.Error(), boot) {
		t.Fatalf("conflict error = %q, want entry name identities[%s] and file label %q", err.Error(), takenName, boot)
	}
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, dialErr := d.DialContext(t.Context(), "tcp", addr)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatalf("listener at %s accepted a connection despite bootstrap conflict", addr)
	}
}

func TestRule_identity_66_NoAdminWarning(t *testing.T) {
	in := apitest.StartReal(t)
	withZeroLiveAdmins(t, in.Store)

	wantWarn := map[string]any{"level": "warn", "msg": "no administrator exists"}

	// Start 1 with no administrator: logs "no administrator exists" at warn.
	logs1 := runStartStepsOnSameDB(t, in.Env, "")
	if !hasLogLine(t, logs1, wantWarn) {
		t.Fatalf("start 1 missing no-admin warning: %s", logs1)
	}

	// Start 2 on the same database (still no admin): logs the warning again.
	logs2 := runStartStepsOnSameDB(t, in.Env, "")
	if !hasLogLine(t, logs2, wantWarn) {
		t.Fatalf("start 2 missing no-admin warning: %s", logs2)
	}

	// Start 3 with a bootstrap file declaring an administrator: warning is absent.
	adminName := in.Env.Unique("first-admin")
	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
admins:
  - identity: %s
`, adminName, adminName), nil)
	logs3 := runStartStepsOnSameDB(t, in.Env, boot)
	if hasLogLine(t, logs3, wantWarn) {
		t.Fatalf("start 3 unexpectedly logged no-admin warning: %s", logs3)
	}

	// Retire that only administrator -> Start 4 counts retired admin as none and warns again.
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE name = "+p(1), adminName); err != nil { //nolint:gosec // dialect text and placeholder only; name is bound
		t.Fatal(err)
	}
	logs4 := runStartStepsOnSameDB(t, in.Env, "")
	if !hasLogLine(t, logs4, wantWarn) {
		t.Fatalf("start 4 with only retired admin missing no-admin warning: %s", logs4)
	}
}

func TestRule_identity_68_AdminReferenceReAdded_API(t *testing.T) {
	seed := apitest.StartReal(t)
	adminName := seed.Env.Unique("boot-adm")
	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
admins:
  - identity: %s
`, adminName, adminName), nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	readdMsg := map[string]any{"msg": "bootstrap re-added administrator reference"}
	if hasLogLine(t, in.LogText(), readdMsg) {
		t.Fatalf("first apply unexpectedly logged re-add warning: %s", in.LogText())
	}

	// Second start with reference still in place logs no re-add warning.
	logsClean := runStartStepsOnSameDB(t, in.Env, boot)
	if hasLogLine(t, logsClean, readdMsg) {
		t.Fatalf("unchanged apply logged re-add warning: %s", logsClean)
	}

	// Remove administrator reference via host RemoveAdmin.
	p := in.Store.Dialect().Placeholder
	var admID int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), adminName).Scan(&admID); err != nil {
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

	// Next start re-adds the reference and writes a warn audit line naming admins[<name>].
	logsReadd := runStartStepsOnSameDB(t, in.Env, boot)
	if !hasLogLine(t, logsReadd, map[string]any{
		"level": "warn",
		"audit": true,
		"label": boot,
		"entry": "admins[" + adminName + "]",
		"msg":   "bootstrap re-added administrator reference",
	}) {
		t.Fatalf("re-add start missing expected warn audit line: %s", logsReadd)
	}

	// Third start after re-add logs no re-add warning.
	logsAfter := runStartStepsOnSameDB(t, in.Env, boot)
	if hasLogLine(t, logsAfter, readdMsg) {
		t.Fatalf("start after re-add logged re-add warning again: %s", logsAfter)
	}
}

func TestBootstrap_AdminReferenceOfRetiredIdentity_API(t *testing.T) {
	seed := apitest.StartReal(t)
	withZeroLiveAdmins(t, seed.Store)

	adminName := seed.Env.Unique("retiring-adm")
	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
admins:
  - identity: %s
`, adminName, adminName), nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})

	// Retire this test's sole live administrator directly so zero live administrators remain.
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE name = "+p(1), adminName); err != nil { //nolint:gosec // dialect text and placeholder only; name is bound
		t.Fatal(err)
	}

	// Next start skips the retired admin reference with a warn audit line, logs
	// "no administrator exists", and opens the listener without error.
	in2 := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	logs := in2.LogText()
	if !hasLogLine(t, logs, map[string]any{
		"level": "warn",
		"audit": true,
		"label": boot,
		"entry": "admins[" + adminName + "]",
		"msg":   "bootstrap skipped administrator reference for retired identity",
	}) {
		t.Fatalf("retired admin start missing expected skip audit line: %s", logs)
	}
	if !hasLogLine(t, logs, map[string]any{
		"level": "warn",
		"msg":   "no administrator exists",
	}) {
		t.Fatalf("retired admin start missing no-admin warning: %s", logs)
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
	seed := apitest.StartReal(t)
	scopeName := seed.Env.Unique("ops-sc")
	adminName := seed.Env.Unique("audit-adm")
	boot := writeBootstrapFixture(t, fmt.Sprintf(`version: 1
scopes:
  - name: %s
identities:
  - name: %s
    kind: agent
admins:
  - identity: %s
`, scopeName, adminName, adminName), nil)

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = boot
	})
	logs := in.LogText()
	if !hasLogLine(t, logs, map[string]any{
		"level": "info",
		"audit": true,
		"label": boot,
		"msg":   "bootstrap applied",
	}) {
		t.Errorf("missing bootstrap applied audit line:\n%s", logs)
	}
	for _, entry := range []string{"scope " + scopeName, "identity " + adminName, "admin " + adminName} {
		if !hasLogLine(t, logs, map[string]any{
			"level": "info",
			"audit": true,
			"label": boot,
			"msg":   "bootstrap created entry",
			"entry": entry,
		}) {
			t.Errorf("missing bootstrap created entry audit line for %q:\n%s", entry, logs)
		}
	}
}
